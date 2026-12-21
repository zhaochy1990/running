import assert from "node:assert/strict";
import test from "node:test";
import { createTestWeeklyPlanDoc } from "@stride/coach-agent/test-fixtures";
import type { PlanJob, PlanJobStatus } from "@stride/coach-agent-worker";
import type { WeeklyPlan } from "@stride/contract";
import { createApp } from "../src/app.js";
import type { RollingAttributionDeps } from "../src/coach/rollingAttribution.js";
import type { PlanJobsService } from "../src/routes/planJobs.js";

const USER_ID = "athlete-1";
const ROW_PLAN_ID = "11111111-2222-3333-4444-555555555555";
const MASTER_ID = "99999999-8888-7777-6666-555555555555";
const WEEK = "2026-08-24";
const DAY = "2026-08-19";

const SCOPE = {
  protocol: 1,
  kind: "target_only",
  origin: "chat",
  day: DAY,
  master_row_id:ROW_PLAN_ID,master_revision: 3,
  start_week: 3,
  end_week: 3,
  earliest_date: WEEK,
  week_starts: [WEEK],
  targets: [WEEK],
  omittable: [],
};

function runSpec(date: string): WeeklyPlan["sessions"][number]["spec"] {
  return {
    schema: "run-workout/v1",
    name: "Easy run",
    date,
    note: null,
    type: "E",
    purpose: null,
    blocks: [
      {
        repeat: 1,
        steps: [{ step_kind: "work", duration: { kind: "distance_m", value: 8000 }, target: { kind: "pace_s_km", low: 330, high: 360 }, note: null, hr_cap_bpm: null }],
      },
    ],
  } as never;
}

function weekDoc(withRuns: boolean): Record<string, unknown> {
  const doc = createTestWeeklyPlanDoc(3) as WeeklyPlan;
  const sessions = doc.sessions.map((session) => (session.kind === "run" ? { ...session, spec: withRuns ? runSpec(session.date) : null } : session));
  return JSON.parse(JSON.stringify({ ...doc, sessions })) as Record<string, unknown>;
}

function rollingJob(status: PlanJobStatus, overrides: Partial<PlanJob> = {}): PlanJob {
  return {
    jobId: "job-1",
    userId: USER_ID,
    jobType: "generate_rolling_block",
    status,
    attempts: 1,
    stage: "outputting",
    progressPct: status === "done" ? 100 : 10,
    inputJson: JSON.stringify({ request_id: "r", master_plan_id: MASTER_ID, as_of: `${DAY}T02:00:00.000Z`, scope: SCOPE }),
    resultJson: null,
    errorCode: null,
    errorMessage: null,
    idempotencyKey: `rolling:target:${USER_ID}:${MASTER_ID}:3:20260824:20260819`,
    heartbeatAt: null,
    createdAt: new Date(DAY),
    updatedAt: new Date(DAY),
    completedAt: status === "done" || status === "failed" ? new Date(DAY) : null,
    ...overrides,
  };
}

const DELIVERED = JSON.stringify({
  decision: "completed",
  master_plan_id: MASTER_ID,
  master_revision: 3,
  weekly_weeks: [{ week_start: WEEK, plan_id: "plan-1", revision: 1, replaced: false }],
  publish_verified: true,
});

function harness(options: { job: PlanJob; revision?: number; masterId?: string; row?: { planId: string; revision: number } | null; doc?: "usable" | "empty" | "none" }) {
  const service: PlanJobsService = {
    enqueue: async () => {
      throw new Error("not used");
    },
    get: async () => options.job,
  };
  const rolling: RollingAttributionDeps = {
    gateway: {
      getMasterPlanMetadataForDate: async () => ({
        planId: ROW_PLAN_ID,
        revision: options.revision ?? 3,
        status: "active",
        content: { master_plan_id: options.masterId ?? MASTER_ID },
      }),
      getWeeklyPlan: async () => {
        const doc = options.doc ?? "usable";
        return doc === "none" ? null : weekDoc(doc !== "empty");
      },
    },
    weeklyPlans: {
      listWeeklyPlanWeeks: async () => (options.row === null ? [] : [{ week_start: WEEK, materialized:true,master_plan_id: MASTER_ID, revision: options.row?.revision ?? 1, plan_id: options.row?.planId ?? "plan-1" }]),
    },
  };
  return createApp({
    jwtVerifier: { verify: async () => ({ userId: USER_ID, isAdmin: false }) },
    coachInvoker: {
      invoke: async () => {
        throw new Error("must not invoke coach");
      },
      streamEvents: () => {
        throw new Error("must not stream");
      },
    },
    planJobs: service,
    rollingAttribution: rolling,
  });
}

async function poll(app: ReturnType<typeof createApp>, query = `?week_start=${WEEK}`): Promise<{ status: number; body: Record<string, any> }> {
  const response = await app.request(`/api/users/me/coach/plan-jobs/job-1${query}`, { headers: { authorization: "Bearer x" } });
  return { status: response.status, body: (await response.json()) as Record<string, any> };
}

test("a queued, running and failed rolling job reports its own state for the requested week", async () => {
  for (const [status, state] of [
    ["queued", "pending"],
    ["running", "pending"],
    ["failed", "failed"],
  ] as const) {
    const { status: http, body } = await poll(harness({ job: rollingJob(status), row: null }));
    assert.equal(http, 200);
    assert.deepEqual(body.rolling, { master_plan_id: MASTER_ID, master_revision: 3, week_start: WEEK, state, scope_version: "rolling-scope/1" });
    assert.equal(body.rolling.state, state);
  }
});

test("delivered requires the job receipt to match the stored week identity and a verified completion", async () => {
  const delivered = await poll(harness({ job: rollingJob("done", { resultJson: DELIVERED }), row: { planId: "plan-1", revision: 1 } }));
  assert.equal(delivered.body.rolling.state, "delivered");
  assert.equal(delivered.body.result_json, DELIVERED, "a verified result reaches clients unchanged");

  const replacedSince = await poll(harness({ job: rollingJob("done", { resultJson: DELIVERED }), row: { planId: "plan-1", revision: 2 } }));
  assert.equal(replacedSince.body.rolling.state, "available");

  const anotherPlan = await poll(harness({ job: rollingJob("done", { resultJson: DELIVERED }), row: { planId: "plan-9", revision: 1 } }));
  assert.equal(anotherPlan.body.rolling.state, "available");

  const unverified = await poll(
    harness({
      job: rollingJob("done", { resultJson: JSON.stringify({ decision: "completed", master_plan_id: MASTER_ID, weekly_weeks: [{ week_start: WEEK, plan_id: "plan-1", revision: 1 }], publish_verified: false }) }),
    }),
  );
  assert.equal(unverified.body.rolling.state, "available");

  const concurrent = await poll(
    harness({ job: rollingJob("done", { resultJson: JSON.stringify({ decision: "no_op", master_plan_id: MASTER_ID, reason: "目标周已由并发任务发布" }) }) }),
  );
  assert.equal(concurrent.body.rolling.state, "available");
  assert.equal(concurrent.status, 200);
});

test("a week that is missing, empty or unverifiable is never reported as available", async () => {
  assert.equal((await poll(harness({ job: rollingJob("done", { resultJson: DELIVERED }), row: null }))).body.rolling.state, "unverified");
  assert.equal((await poll(harness({ job: rollingJob("done", { resultJson: DELIVERED }), doc: "none" }))).body.rolling.state, "unverified");
  assert.equal((await poll(harness({ job: rollingJob("done", { resultJson: DELIVERED }), doc: "empty" }))).body.rolling.state, "unverified");
  assert.equal(
    (await poll(harness({ job: rollingJob("done", { resultJson: null }) }))).body.rolling.state,
    "available",
    "a lost receipt over an existing usable week is at most available",
  );
});

test("a plan that moved on makes the old binding stale even when the week exists", async () => {
  const revision = await poll(harness({ job: rollingJob("done", { resultJson: DELIVERED }), revision: 4 }));
  assert.equal(revision.body.rolling.state, "stale");
  const switched = await poll(harness({ job: rollingJob("done", { resultJson: DELIVERED }), masterId: "another-master" }));
  assert.equal(switched.body.rolling.state, "stale");
});

test("a week outside the frozen targets is refused and a malformed week is rejected", async () => {
  const outside = await poll(harness({ job: rollingJob("done", { resultJson: DELIVERED }) }), "?week_start=2026-08-31");
  assert.equal(outside.status, 400);
  assert.deepEqual(outside.body, { error: "week_not_in_scope" });
  const malformed = await poll(harness({ job: rollingJob("queued") }), "?week_start=2026-8-31");
  assert.equal(malformed.status, 400);
  assert.deepEqual(malformed.body, { error: "invalid_week_start" });
});

test("polling without a target week keeps the status-only response", async () => {
  const { body } = await poll(harness({ job: rollingJob("running") }), "");
  assert.equal(body.rolling, undefined);
  assert.equal(body.status, "running");
});

test("an unverified scoped result withholds the master plan id for clients that ignore the rolling block", async () => {
  const noOp = JSON.stringify({ decision: "no_op", master_plan_id: MASTER_ID, master_revision: 3, reason: "x", weekly_weeks: [] });
  const scoped = await poll(harness({ job: rollingJob("done", { resultJson: noOp }) }), "");
  const projected = JSON.parse(scoped.body.result_json) as Record<string, unknown>;
  assert.equal(projected.master_plan_id, undefined);
  assert.equal(projected.delivery_unverified, true);
  assert.equal(projected.decision, "no_op");

  const legacy = rollingJob("done", { resultJson: noOp, inputJson: JSON.stringify({ request_id: "r", master_plan_id: MASTER_ID }) });
  const old = await poll(harness({ job: legacy }), "");
  assert.deepEqual(JSON.parse(old.body.result_json),projected);
  assert.equal(old.body.rolling, undefined);
});

test("the admin surface resolves the same binding for the athlete in the path", async () => {
  const app = createApp({
    jwtVerifier: { verify: async () => ({ userId: "admin-1", isAdmin: true }) },
    coachInvoker: {
      invoke: async () => {
        throw new Error("must not invoke coach");
      },
      streamEvents: () => {
        throw new Error("must not stream");
      },
    },
    planJobs: {
      enqueue: async () => {
        throw new Error("not used");
      },
      get: async (userId) => (userId === USER_ID ? rollingJob("done", { resultJson: DELIVERED }) : null),
    },
    rollingAttribution: {
      gateway: {
        getMasterPlanMetadataForDate: async () => ({ planId: ROW_PLAN_ID, revision: 3, status: "active", content: { master_plan_id: MASTER_ID } }),
        getWeeklyPlan: async () => weekDoc(true),
      },
      weeklyPlans: { listWeeklyPlanWeeks: async () => [{ week_start: WEEK, materialized:true,master_plan_id: MASTER_ID, revision: 1, plan_id: "plan-1" }] },
    },
  });
  const response = await app.request(`/api/admin/users/${USER_ID}/coach/plan-jobs/job-1?week_start=${WEEK}`, { headers: { authorization: "Bearer x" } });
  assert.equal(response.status, 200);
  assert.equal((((await response.json()) as Record<string, any>).rolling as { state: string }).state, "delivered");
});

test("parallel polls isolate the owner and recover an available week after lost acknowledgement", async () => {
  const [foreign, failed, wrong] = await Promise.all([
    poll(harness({job: rollingJob("done", {userId:"other",resultJson:DELIVERED})})),
    poll(harness({job:rollingJob("failed")})),
    poll(harness({job:rollingJob("done",{resultJson:DELIVERED.replace(MASTER_ID,ROW_PLAN_ID)})})),
  ]);
  assert.equal(foreign.status,404);
  assert.equal(failed.body.rolling.state,"available");
  assert.equal(wrong.body.rolling.state,"available");
  assert.equal(JSON.parse(wrong.body.result_json).master_plan_id,undefined);
});

test("S11 unbound rolling completions cannot expose legacy delivery identity",async()=>{
 for(const decision of ["completed","no_op"]){
 const job=rollingJob("done",{inputJson:"{}",resultJson:JSON.stringify({master_plan_id:MASTER_ID,decision})});
 const {body}=await poll(harness({job}),"");
 assert.equal(JSON.parse(body.result_json).master_plan_id,undefined);
 }
});
