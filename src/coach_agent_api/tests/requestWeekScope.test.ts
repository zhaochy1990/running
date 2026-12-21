import assert from "node:assert/strict";
import test from "node:test";
import { masterPlanToContent, type ActiveMasterPlanMetadata } from "@stride/coach-agent";
import { createTestWeeklyPlanDoc,createTestCompletedOutcomeV3 } from "@stride/coach-agent/test-fixtures";
import type { PlanJob, PlanJobStatus } from "@stride/coach-agent-worker";
import {addDays,type Weekday} from "@stride/contract";
import { requestWeek } from "../src/coach/requestWeek.js";
import type { PlanJobKeyLookup, PlanJobsService } from "../src/routes/planJobs.js";

const USER_ID = "f10bc353-01ab-4db1-af9f-d9305ea9a532";
const ROW_PLAN_ID = "11111111-2222-3333-4444-555555555555";
const MASTER_ID = "99999999-8888-7777-6666-555555555555";
const W8_SATURDAY = "2026-10-03";
const W8_SUNDAY = "2026-10-04";
const W8_MONDAY = "2026-09-28";
const W9_MONDAY = "2026-10-05";

interface EnqueueCall {
  userId: string;
  jobType: "generate_rolling_block";
  inputJson: string;
  idempotencyKey?: string;
}

function activePlan(options: { blocks?: Array<[number, number]>; unavailableDays?: Weekday[] } = {}): ActiveMasterPlanMetadata {
  const { artifact } = createTestCompletedOutcomeV3({ totalWeeks: 10 });
  const content = masterPlanToContent(artifact.plan, ROW_PLAN_ID, {
    weekly_run_days_max: 6,
    available_training_windows: [],
    unavailable_days: options.unavailableDays ?? [],
    max_session_duration_min: 150,
    allows_double_sessions: false,
  });
  Object.assign(content, { master_plan_id: MASTER_ID, policy: artifact.policy, anchor: artifact.anchor });
  const blocks = options.blocks ?? [
    [1, 4],
    [5, 8],
    [9, 10],
  ];
  content.skeleton = {
    ...artifact.skeleton,
    blocks: blocks.map(([startWeek, endWeek], index) => ({
      block: index + 1,
      canonical: "foundation" as const,
      start_week: startWeek,
      end_week: endWeek,
      absorb_weeks: [],
      boundary: "phase_start" as const,
    })),
  };
  return { planId: ROW_PLAN_ID, revision: 3, status: "active", content };
}

function jobOf(key: string, status: PlanJobStatus, overrides: Partial<PlanJob> = {}): PlanJob {
  return {
    jobId: `job-${key}`,
    userId: USER_ID,
    jobType: "generate_rolling_block",
    status,
    attempts: status === "queued" ? 0 : 1,
    stage: "",
    progressPct: 0,
    inputJson:key===A_KEY_SATURDAY?JSON.stringify({request_id:"a",master_plan_id:MASTER_ID,scope:{protocol:1,kind:"block",origin:"chat",day:W8_SATURDAY,master_row_id:ROW_PLAN_ID,master_revision:3,start_week:8,end_week:8,earliest_date:W8_SUNDAY,week_starts:[W8_MONDAY],targets:[W8_MONDAY],omittable:[]}}):"{}",
    resultJson: null,
    errorCode: null,
    errorMessage: null,
    idempotencyKey: key,
    heartbeatAt: null,
    createdAt: new Date("2026-10-03T10:00:00+08:00"),
    updatedAt: new Date("2026-10-03T10:00:00+08:00"),
    completedAt: null,
    ...overrides,
  };
}

function harness(options: {
  rows?: string[];
  active?: ActiveMasterPlanMetadata | null;
  publishedWeeks?: string[];
  latePublishedWeeks?: string[];
  injury?: boolean;
  batch?: PlanJob | null;
  seeded?: PlanJob[];
} = {}) {
  const enqueued: EnqueueCall[] = [];
  const lookedUp: string[] = [];
  const jobs = new Map<string, PlanJob>((options.seeded ?? []).map((job) => [job.idempotencyKey ?? "", job]));
  const batch = options.batch ?? null;
  const planJobs: Pick<PlanJobsService, "enqueue" | "get"> & PlanJobKeyLookup = {
    enqueue: async (input) => {
      enqueued.push({ ...input, jobType: input.jobType as "generate_rolling_block" });
      const existing = jobs.get(input.idempotencyKey ?? "");
      if (existing !== undefined) return { jobId: existing.jobId, estimatedDurationSeconds: 300 };
      const created = jobOf(input.idempotencyKey ?? "", "queued", { userId: input.userId, inputJson: input.inputJson });
      jobs.set(input.idempotencyKey ?? "", created);
      return { jobId: created.jobId, estimatedDurationSeconds: 300 };
    },
    get: async (userId, jobId) => {
      const job = [...jobs.values()].find((candidate) => candidate.jobId === jobId);
      return job !== undefined && job.userId === userId ? job : null;
    },
    findByKey: async (userId, idempotencyKey) => {
      lookedUp.push(idempotencyKey);
      if (batch !== null && batch.idempotencyKey === idempotencyKey && batch.userId === userId) return batch;
      const seeded = jobs.get(idempotencyKey);
      return seeded !== undefined && seeded.userId === userId ? seeded : null;
    },
  };
  const published = options.publishedWeeks ?? [];
  let weeklyPlanReads = 0;
  const deps = {
    gateway: {
      getMasterPlanMetadataForDate: async () => options.active === undefined ? activePlan() : options.active,
      getWeeklyPlan: async (_userId: string, weekName: string) => {
        const weekStart = weekName.slice(0, 10);
        const seen = weeklyPlanReads++;
        const late = options.latePublishedWeeks ?? [];
        return published.includes(weekStart) || (seen > 0 && late.includes(weekStart)) ? (()=>{const doc=createTestWeeklyPlanDoc(9);return {...doc,sessions:doc.sessions.map(s=>s.kind==="run"?{...s,spec:{schema:"run-workout/v1",name:"E",date:s.date,note:null,type:"E",purpose:null,blocks:[{repeat:1,steps:[{step_kind:"work",duration:{kind:"distance_m",value:8000},target:{kind:"pace_s_km",low:330,high:360},note:null,hr_cap_bpm:null}]}]}}:s)};})() : null;
      },
    },
    weeklyPlans: {
      listWeeklyPlanWeeks: async () => [...(options.rows ?? []),...published,...(weeklyPlanReads>1 || enqueued.length>0 ? options.latePublishedWeeks??[]:[])].map((week_start) => ({ week_start,materialized:true, master_plan_id: MASTER_ID, revision: 1, plan_id: `plan-${week_start}` })),
      getInjuryState: async () => (options.injury === true ? { master_plan_id: MASTER_ID, mode: "reduced" as const, detail: "", maintenance_km: null, needs_verdict: false, last_checkin_day: null, last_checkin_answer: null } : null),
    },
    planJobs,
  };
  return { deps, enqueued, lookedUp, jobs };
}

const at = (day: string) => () => new Date(`${day}T10:00:00+08:00`);
const weeksUpTo = (last: number): string[] => Array.from({ length: last }, (_, index) => new Date(Date.UTC(2026, 7, 10 + index * 7)).toISOString().slice(0, 10));
const scopeOf = (call: EnqueueCall) => (JSON.parse(call.inputJson) as { scope: Record<string, unknown> }).scope;
const A_KEY_SATURDAY = `rolling:${USER_ID}:${MASTER_ID}:8:20261003`;

test("a normal continuation freezes the derived block and keeps the original key", async () => {
  const h = harness({ rows: weeksUpTo(8) });
  const reply = await requestWeek(h.deps, USER_ID, "2026-09-30", "下周", at("2026-09-30"));
  assert.equal(h.enqueued.length, 1);
  const call = h.enqueued[0];
  assert.ok(call);
  assert.equal(call.idempotencyKey, `rolling:${USER_ID}:${MASTER_ID}:9:20260930`);
  assert.deepEqual(scopeOf(call), {
    protocol: 1,
    kind: "block",
    origin: "chat",
    day: "2026-09-30",
    master_row_id:ROW_PLAN_ID,master_revision: 3,
    start_week: 9,
    end_week: 10,
    earliest_date: "2026-10-01",
    week_starts: [W9_MONDAY, "2026-10-12"],
    targets: [W9_MONDAY, "2026-10-12"],
    omittable: [],
  });
  assert.deepEqual(reply.job, { job_id: `job-${call.idempotencyKey}`, week_start: W9_MONDAY });
  assert.match(reply.message, /整批排课/);
});

test("a catch-up batch that already reaches next week stays one block request", async () => {
  const h = harness({
    rows: weeksUpTo(5),
    active: activePlan({
      blocks: [
        [1, 4],
        [5, 10],
      ],
    }),
  });
  const reply = await requestWeek(h.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY));
  assert.equal(h.enqueued.length, 1);
  const call = h.enqueued[0];
  assert.ok(call);
  assert.equal(call.idempotencyKey, `rolling:${USER_ID}:${MASTER_ID}:8:20261004`);
  assert.equal(scopeOf(call).kind, "block");
  assert.deepEqual(scopeOf(call).week_starts, [W8_MONDAY, W9_MONDAY, "2026-10-12"]);
  assert.deepEqual(scopeOf(call).omittable, [W8_MONDAY]);
  assert.equal(reply.job?.week_start, W9_MONDAY);
});

test("requesting next week from the tail of a catch-up block creates a single-week target on Sunday", async () => {
  const h = harness({ rows: weeksUpTo(7) });
  const reply = await requestWeek(h.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY));
  assert.equal(h.enqueued.length, 1);
  const call = h.enqueued[0];
  assert.ok(call);
  assert.equal(call.idempotencyKey, `rolling:target:${USER_ID}:${MASTER_ID}:3:20261005:20261004`);
  assert.deepEqual(scopeOf(call), {
    protocol: 1,
    kind: "target_only",
    origin: "chat",
    day: W8_SUNDAY,
    master_row_id:ROW_PLAN_ID,master_revision: 3,
    start_week: 9,
    end_week: 9,
    earliest_date: W9_MONDAY,
    week_starts: [W9_MONDAY],
    targets: [W9_MONDAY],
    omittable: [],
  });
  assert.deepEqual(reply.job, { job_id: `job-${call.idempotencyKey}`, week_start: W9_MONDAY });
  assert.match(reply.message, /单独排下一周/);
  assert.deepEqual(h.lookedUp, [], "an omittable current week does not depend on the batch");
});

test("next week from the block tail on a Saturday waits for the running batch of this week", async () => {
  const running = harness({ rows: weeksUpTo(7), batch: jobOf(A_KEY_SATURDAY, "running") });
  const reply = await requestWeek(running.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY));
  assert.equal(running.enqueued.length, 0);
  assert.match(reply.message, /排课进行中，完成后可再请求下周/);
  assert.deepEqual(running.lookedUp, [A_KEY_SATURDAY]);

  for (const status of ["queued", "running"] as const) {
    const other = harness({ rows: weeksUpTo(7), batch: jobOf(A_KEY_SATURDAY, status) });
    assert.match((await requestWeek(other.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY))).message, /排课进行中/);
  }
});

test("without a batch the worker must independently prove the residual is omittable", async () => {
  const absent = harness({ rows: weeksUpTo(7) });
  const reply = await requestWeek(absent.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY));
  assert.equal(absent.enqueued.length,1);
  assert.deepEqual(scopeOf(absent.enqueued[0]!).targets,[W9_MONDAY]);
  assert.equal(reply.job?.week_start,W9_MONDAY);

  const failed = harness({ rows: weeksUpTo(7), batch: jobOf(A_KEY_SATURDAY, "failed", { errorCode: "rolling_evidence_missing" }) });
  const failure = await requestWeek(failed.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY));
  assert.equal(failed.enqueued.length, 1);
  assert.equal(failure.job?.week_start,W9_MONDAY);
  assert.deepEqual(scopeOf(failed.enqueued[0]!).targets,[W9_MONDAY]);
});

test("a current week whose remaining days are all unavailable counts as omittable", async () => {
  const h = harness({ rows: weeksUpTo(7), active: activePlan({ unavailableDays: ["saturday", "sunday"] }) });
  const reply = await requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY));
  assert.equal(h.enqueued.length, 1);
  const call = h.enqueued[0];
  assert.ok(call);
  assert.equal(scopeOf(call).kind, "target_only");
  assert.equal(reply.job?.week_start, W9_MONDAY);

  const published = harness({ rows: [...weeksUpTo(7), W8_MONDAY], batch: jobOf(A_KEY_SATURDAY, "running") });
  const replyPublished = await requestWeek(published.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY));
  assert.equal(published.enqueued.length, 1);
  assert.equal(replyPublished.job?.week_start, W9_MONDAY);
  assert.deepEqual(published.lookedUp, [A_KEY_SATURDAY]);
});

test("a cross-block target is refused outside the block tail, beyond a publication hole or for a published week", async () => {
  const hole = harness({ rows: [...weeksUpTo(5), "2026-09-21"] });
  const reply = await requestWeek(hole.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY));
  assert.equal(hole.enqueued.length, 0);
  assert.match(reply.message, /没有覆盖/);

  const existing = harness({ rows: [...weeksUpTo(7), W9_MONDAY] });
  const kept = await requestWeek(existing.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY));
  assert.equal(existing.enqueued.length, 0);
  assert.match(kept.message, /无法核实有效跑课/);

});

test("requesting this week freezes a single catch-up week from tomorrow and never widens to next week", async () => {
  const h = harness({ rows: weeksUpTo(7) });
  const reply = await requestWeek(h.deps, USER_ID, W8_SATURDAY, "本周", at(W8_SATURDAY));
  assert.equal(h.enqueued.length, 1);
  const call = h.enqueued[0];
  assert.ok(call);
  assert.equal(call.idempotencyKey, A_KEY_SATURDAY);
  assert.deepEqual(scopeOf(call).week_starts, [W8_MONDAY]);
  assert.equal(scopeOf(call).earliest_date, W8_SUNDAY);
  assert.deepEqual(scopeOf(call).omittable, [], "a Sunday that may still be trained on is not omittable");
  assert.deepEqual(reply.job, { job_id: `job-${A_KEY_SATURDAY}`, week_start: W8_MONDAY });
  assert.match(reply.message, /本周仅从明天起排课/);

  const sunday = harness({ rows: weeksUpTo(7) });
  const rest = await requestWeek(sunday.deps, USER_ID, W8_SUNDAY, "本周", at(W8_SUNDAY));
  assert.equal(sunday.enqueued.length, 0);
  assert.match(rest.message, /今天是周日/);
});

test("the same request replays the frozen job of the day instead of creating another", async () => {
  const key = `rolling:target:${USER_ID}:${MASTER_ID}:3:20261005:20261004`;
  const scoped = JSON.stringify({
    request_id: "r",
    master_plan_id: MASTER_ID,
    scope: { protocol: 1, kind: "target_only", origin: "chat", day: W8_SUNDAY, master_row_id:ROW_PLAN_ID,master_revision: 3, start_week: 9, end_week: 9, earliest_date: W9_MONDAY, week_starts: [W9_MONDAY], targets: [W9_MONDAY], omittable: [] },
  });
  const replay = harness({ rows: weeksUpTo(7), seeded: [jobOf(key, "running", { inputJson: scoped, stage: "published" })] });
  const reply = await requestWeek(replay.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY));
  assert.equal(replay.enqueued.length, 1, "the enqueue is idempotent on the key and resolves to the same row");
  assert.deepEqual(reply.job, { job_id: `job-${key}`, week_start: W9_MONDAY });
  assert.equal(replay.jobs.size, 1);

  const foreign = harness({
    rows: weeksUpTo(7),
    seeded: [
      jobOf(key, "queued", {
        inputJson: JSON.stringify({ request_id: "r", master_plan_id: "other-master", scope: { protocol: 1, kind: "target_only", origin: "chat", day: W8_SUNDAY, master_row_id:ROW_PLAN_ID,master_revision: 3, start_week: 9, end_week: 9, earliest_date: W9_MONDAY, week_starts: [W9_MONDAY], targets: [W9_MONDAY], omittable: [] } }),
      }),
    ],
  });
  const refused = await requestWeek(foreign.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY));
  assert.equal(refused.job, undefined);
  assert.match(refused.message, /暂时无法确认/);
});

test("only transient failures use the single daily retry", async () => {
  const key = `rolling:target:${USER_ID}:${MASTER_ID}:3:20261005:20261004`;
  const targetScope = { protocol: 1, kind: "target_only", origin: "chat", day: W8_SUNDAY, master_row_id:ROW_PLAN_ID,master_revision: 3, start_week: 9, end_week: 9, earliest_date: W9_MONDAY, week_starts: [W9_MONDAY], targets: [W9_MONDAY], omittable: [] };
  const input = JSON.stringify({ request_id: "r", master_plan_id: MASTER_ID, scope: targetScope });
  const transient = harness({ rows: weeksUpTo(7), seeded: [jobOf(key, "failed", { errorCode: "publish_failed", inputJson: input })] });
  const retried = await requestWeek(transient.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY));
  assert.deepEqual(
    transient.enqueued.map((call) => call.idempotencyKey),
    [key, `${key}:retry`],
  );
  assert.equal(retried.job?.week_start, W9_MONDAY);

  const deterministic = harness({ rows: weeksUpTo(7), seeded: [jobOf(key, "failed", { errorCode: "rolling_schedule_conflict", inputJson: input })] });
  const stopped = await requestWeek(deterministic.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY));
  assert.equal(deterministic.enqueued.length, 1);
  assert.match(stopped.message, /下周课表没有生成。按当前的可用训练日/);
  assert.equal(stopped.job, undefined);

  const exhausted = harness({ rows: weeksUpTo(7), seeded: [jobOf(key, "failed", { errorCode: "publish_failed", inputJson: input }), jobOf(`${key}:retry`, "failed", { errorCode: "publish_failed", inputJson: input })] });
  const givenUp = await requestWeek(exhausted.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY));
  assert.match(givenUp.message, /没能进入队列/);
  assert.match(givenUp.message, /重试.*用完/);
  assert.match(givenUp.message, /明天.*生成本周/);
  assert.doesNotMatch(givenUp.message, /稍后|再试/);
});

test("a finished job is reported from the stored week and its own receipt", async () => {
  const key = `rolling:target:${USER_ID}:${MASTER_ID}:3:20261005:20261004`;
  const scope = { protocol: 1, kind: "target_only", origin: "chat", day: W8_SUNDAY, master_row_id:ROW_PLAN_ID,master_revision: 3, start_week: 9, end_week: 9, earliest_date: W9_MONDAY, week_starts: [W9_MONDAY], targets: [W9_MONDAY], omittable: [] };
  const inputJson = JSON.stringify({ request_id: "r", master_plan_id: MASTER_ID, scope });
  const delivered = JSON.stringify({ decision: "completed", master_plan_id: MASTER_ID, master_revision:3, weekly_weeks: [{ week_start: W9_MONDAY, plan_id: `plan-${W9_MONDAY}`, revision: 1 }], publish_verified: true });
  const own = harness({
    rows: weeksUpTo(7),
    latePublishedWeeks: [W9_MONDAY],
    seeded: [jobOf(key, "done", { inputJson, resultJson: delivered })],
  });
  const finished = await requestWeek(own.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY));
  assert.match(finished.message, /下周课表已生成/);
  assert.equal(finished.job, undefined);
  const unverified = harness({
    rows: weeksUpTo(7),
    latePublishedWeeks: [W9_MONDAY],
    seeded: [jobOf(key, "done", { inputJson, resultJson: JSON.stringify({ decision: "completed", master_plan_id: MASTER_ID, master_revision:3, weekly_weeks: [{ week_start: W9_MONDAY }], publish_verified: false }) })],
  });
  assert.match((await requestWeek(unverified.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY))).message, /已有课表，保留了原安排/);

  const rival = harness({
    rows: weeksUpTo(7),
    publishedWeeks: [W9_MONDAY],
    seeded: [jobOf(key, "done", { inputJson, resultJson: JSON.stringify({ decision: "no_op", reason: "目标周已由并发任务发布" }) })],
  });
  assert.match((await requestWeek(rival.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY))).message, /已有课表，保留了原安排/);

  const empty = harness({ rows: weeksUpTo(7), seeded: [jobOf(key, "done", { inputJson, resultJson: JSON.stringify({ decision: "no_op", reason: "冻结周集合均已生效" }) })] });
  const missing = await requestWeek(empty.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY));
  assert.match(missing.message, /排课任务已结束，但还没查到/);
  assert.match(missing.message, /冻结周集合均已生效/);
});

test("injury, a changed day and a missing plan stop before any job is created", async () => {
  const injured = harness({ rows: weeksUpTo(7), injury: true });
  assert.match((await requestWeek(injured.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY))).message, /伤病模式/);
  const stale = harness({ rows: weeksUpTo(7) });
  assert.match((await requestWeek(stale.deps, USER_ID, W8_SUNDAY, "下周", at("2026-10-05"))).message, /日期已变化/);
  const none = harness({ rows: weeksUpTo(7), active: null });
  assert.match((await requestWeek(none.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY))).message, /没有覆盖本周的激活计划/);
  for (const h of [injured, stale, none]) assert.equal(h.enqueued.length, 0);
});

test("the coach graph still turns the reply into a weekly-plan-job card bound to the requested week", async () => {
  const h = harness({ rows: weeksUpTo(7) });
  const reply = await requestWeek(h.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY));
  assert.deepEqual(Object.keys(reply).sort(), ["binding", "job", "message"]);
  assert.deepEqual(reply.binding, { masterId:MASTER_ID,masterRowId:ROW_PLAN_ID,revision:3,target: "下周", day: W8_SUNDAY, weekStart: W9_MONDAY, jobId: reply.job?.job_id });
  assert.equal(reply.job?.week_start, W9_MONDAY);
  assert.equal((JSON.parse(h.enqueued[0]?.inputJson ?? "{}") as { master_plan_id: string }).master_plan_id, MASTER_ID);
});

test("a bound status follow-up verifies the active plan without queueing", async () => {
  const key = `rolling:target:${USER_ID}:${MASTER_ID}:3:20261005:20261004`;
  const scope = {
    protocol: 1,
    kind: "target_only",
    origin: "chat",
    day: W8_SUNDAY,
    master_row_id:ROW_PLAN_ID,master_revision: 3,
    start_week: 9,
    end_week: 9,
    earliest_date: W9_MONDAY,
    week_starts: [W9_MONDAY],
    targets: [W9_MONDAY],
    omittable: [],
  };
  const inputJson = JSON.stringify({ request_id: "r", master_plan_id: MASTER_ID, scope });
  const binding = { target: "下周" as const, day: W8_SUNDAY, weekStart: W9_MONDAY, jobId: `job-${key}` };
  const delivered = JSON.stringify({ decision: "completed", master_plan_id: MASTER_ID, master_revision:3, weekly_weeks: [{ week_start: W9_MONDAY, plan_id: `plan-${W9_MONDAY}`, revision: 1 }], publish_verified: true });
  const cases: Array<[PlanJobStatus, Partial<PlanJob>, "none" | "published", RegExp]> = [
    ["queued", { inputJson }, "none", /还在排课/],
    ["running", { inputJson }, "none", /还在排课/],
    ["failed", { inputJson, errorCode: "rolling_state_changed" }, "none", /下周课表没有生成。计划状态在排课期间发生了变化/],
    ["done", { inputJson, resultJson: delivered }, "published", /下周课表已生成/],
    ["done", { inputJson, resultJson: delivered }, "none", /排课任务已结束，但还没查到/],
  ];
  for (const [status, overrides, published, pattern] of cases) {
    const h = harness({ rows: weeksUpTo(7), publishedWeeks: published === "published" ? [W9_MONDAY] : [], seeded: [jobOf(key, status, overrides)] });
    const reply = await requestWeek(h.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY), { mode: "status", binding });
    assert.match(reply.message, pattern, status);
    assert.equal(h.enqueued.length, 0, `${status} status must not enqueue`);
    assert.deepEqual(reply.binding, binding, "the follow-up keeps the same binding");
  }

  const otherTarget = harness({ rows: weeksUpTo(7), seeded: [jobOf(key, "queued", { inputJson })] });
  const reopened = await requestWeek(otherTarget.deps, USER_ID, W8_SUNDAY, "下周", at(W8_SUNDAY), {
    mode: "status",
    binding: { target: "本周", day: W8_SUNDAY, weekStart: W8_MONDAY, jobId: `job-${key}` },
  });
  assert.equal(otherTarget.enqueued.length, 0, "status cannot enqueue for an unrelated target");
  assert.equal(reopened.binding?.target, "下周");

  const refused = harness({ rows: weeksUpTo(7), batch: jobOf(A_KEY_SATURDAY, "running") });
  const blocked = await requestWeek(
    refused.deps,
    USER_ID,
    W8_SATURDAY,
    "下周",
    at(W8_SATURDAY),
    { binding: { target: "下周", day: W8_SATURDAY, weekStart: W9_MONDAY } },
  );
  assert.equal(blocked.binding?.jobId, undefined, "a refused request stores its target without a job");
  assert.deepEqual(blocked.binding, { masterId:MASTER_ID,masterRowId:ROW_PLAN_ID,revision:3,target: "下周", day: W8_SATURDAY, weekStart: W9_MONDAY });
  assert.equal((await requestWeek(refused.deps, USER_ID, "2026-10-05", "下周", at(W8_SUNDAY))).binding, undefined, "a stale day stores nothing");
});

test("a same-day block-tail publish cannot expand next week's authorization",async()=>{
  const first=harness({rows:weeksUpTo(7)});
  await requestWeek(first.deps,USER_ID,W8_SATURDAY,"本周",at(W8_SATURDAY));
  const h=harness({rows:weeksUpTo(8),batch:jobOf(A_KEY_SATURDAY,"done",{inputJson:first.enqueued[0]!.inputJson})});
  await requestWeek(h.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY));
  assert.equal(scopeOf(h.enqueued[0]!).kind,"target_only");
  assert.deepEqual(scopeOf(h.enqueued[0]!).targets,[W9_MONDAY]);
});


test("S2 a failed A does not suppress X and a resolved dependency permits only the original X retry",async()=>{
 const a=harness({rows:weeksUpTo(7)});
 const job=await requestWeek(a.deps,USER_ID,W8_SATURDAY,"本周",at(W8_SATURDAY));
 const batch=a.jobs.get(A_KEY_SATURDAY)!;
 assert.equal(batch.jobId,job.job?.job_id);
 batch.status="failed";batch.errorCode="rolling_schedule_conflict";
 const x=await requestWeek(a.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY));
 assert.equal(x.job?.week_start,W9_MONDAY);
 const key=a.enqueued[1]!.idempotencyKey!;
 const prior=a.jobs.get(key)!;
 prior.status="failed";prior.errorCode="rolling_dependency_pending";
 batch.status="done";
 const b=harness({rows:weeksUpTo(8),seeded:[batch,prior]});
 const next=await requestWeek(b.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY));
 assert.equal(next.job?.job_id,"job-"+key+":retry");
 assert.deepEqual(scopeOf(b.enqueued.at(-1)!),scopeOf(a.enqueued[1]!));
});

test("S3 verified previous omission alone allows the following week",async()=>{
 for(const verified of [true,false]){
 const h=harness({rows:[...weeksUpTo(7),W9_MONDAY]});
 const list=h.deps.weeklyPlans.listWeeklyPlanWeeks;
 h.deps.weeklyPlans.listWeeklyPlanWeeks=async()=> (await list()).map(w=>({...w,omitted_previous:verified&&w.week_start===W9_MONDAY}));
 await requestWeek(h.deps,USER_ID,"2026-10-07","下周",at("2026-10-07"));
 assert.equal(h.enqueued.length,verified?1:0);
 }
});

test("S5 implicit retry is tied to original day and active row even if lineage is unchanged",async()=>{
 const h=harness({rows:weeksUpTo(7)});
 const first=await requestWeek(h.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY));
 const active=activePlan();
 const changed=harness({active:{...active,planId:MASTER_ID},rows:weeksUpTo(7),seeded:[...h.jobs.values()]});
 for(const day of [W8_SATURDAY,W8_SUNDAY]){
 const other=day===W8_SATURDAY?changed:h;
 await requestWeek(other.deps,USER_ID,day,"下周",at(day),{mode:"retry",binding:first.binding} as Parameters<typeof requestWeek>[5]);
 }
 assert.equal(changed.enqueued.length,0);
 assert.equal(h.enqueued.length,1);
 const status=await requestWeek(changed.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY),{mode:"status",binding:first.binding});
 assert.equal(status.job,undefined);
 assert.match(status.message,/变化/);
});

test("S5 a refusal cannot be carried into another active row, and retry cannot mint the first job",async()=>{
 const h=harness({rows:weeksUpTo(7),batch:jobOf(A_KEY_SATURDAY,"running")});
 const first=await requestWeek(h.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY));
 assert.equal(first.binding?.jobId,undefined);
 const changed=harness({rows:weeksUpTo(7),active:{...activePlan(),planId:MASTER_ID}});
 await requestWeek(changed.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY),{mode:"carry_over",binding:first.binding});
 await requestWeek(h.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY),{mode:"retry",binding:first.binding});
 assert.equal(changed.enqueued.length+h.enqueued.length,0);
});

test("S5 one evidence retry preserves the exact scope",async()=>{
 const h=harness({rows:weeksUpTo(7)});
 let refreshed=false;Object.assign(h.deps,{loadFacts:async()=>saturdayFacts(refreshed)});
 const send=(binding?:NonNullable<Awaited<ReturnType<typeof requestWeek>>["binding"]>)=>requestWeek(h.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY),binding?{mode:"retry",binding}:{});
 const first=await send();
 const fail=()=>{const j=[...h.jobs.values()].at(-1)!;j.status="failed";j.errorCode="rolling_evidence_missing";j.updatedAt=new Date(W8_SATURDAY+"T09:30:00+08:00");j.errorMessage="rolling_evidence_missing：2026-10-03 负荷待核实";};
 fail();
 await send(first.binding);assert.equal(h.jobs.size,1);
 refreshed=true;
 const second=await send(first.binding);
 assert.equal(second.job?.job_id,first.job?.job_id+":retry");
 assert.deepEqual(scopeOf(h.enqueued[0]!),scopeOf(h.enqueued[1]!));
 fail();
 await send(second.binding);
 assert.equal(h.jobs.size,2);
});

test("R2 a queued A with no remaining legal window does not block X",async()=>{
 const h=harness({rows:weeksUpTo(7),active:activePlan({unavailableDays:["sunday"]}),batch:jobOf(A_KEY_SATURDAY,"running")});
 const reply=await requestWeek(h.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY));
 assert.equal(reply.job?.week_start,W9_MONDAY);
 assert.deepEqual(scopeOf(h.enqueued[0]!).targets,[W9_MONDAY]);
});

function saturdayFacts(refreshed:boolean,kind="quality"){
 const stamp=new Date(W8_SATURDAY+(refreshed?"T10:00:00+08:00":"T08:00:00+08:00"));
 const loads=Array.from({length:34},(_,i)=>({date:addDays(W8_SATURDAY,-i),trainingDose:40,acuteLoad:40,chronicLoad:40,coverageStatus:"complete",algorithmVersion:2,computedAt:stamp}));
 const activities=loads.map(({date})=>({labelId:date,shanghaiDay:date,date:new Date(date+"T06:00:00+08:00"),sport:date===W8_SATURDAY?"run":"bike",strideSessionClass:kind,distanceM:6000,durationS:1800,strideDose:40,loadCoverage:"complete",algorithmVersion:2,computedAt:stamp}));
 return {activities,loads};
}
test("S2 running A cannot block a provably omitted Saturday while easy remains dependent",async()=>{
 for(const kind of ["quality","easy"]){
 const h=harness({rows:weeksUpTo(7),batch:jobOf(A_KEY_SATURDAY,"running")});
 Object.assign(h.deps,{loadFacts:async()=>saturdayFacts(true,kind)});
 const r=await requestWeek(h.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY));
 assert.equal(Boolean(r.job),kind==="quality");
 }
});
test("S5 status never rebinds an old refusal to another row",async()=>{
 const h=harness({rows:weeksUpTo(7),batch:jobOf(A_KEY_SATURDAY,"running")});
 const first=await requestWeek(h.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY));
 const other=harness({rows:weeksUpTo(7),active:{...activePlan(),planId:MASTER_ID}});
 const status=await requestWeek(other.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY),{mode:"status",binding:first.binding});
 await requestWeek(other.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY),{mode:"carry_over",binding:status.binding});
 assert.equal(other.enqueued.length,0);
});

test("failed evidence feedback distinguishes raw gaps, pending compute, zero writes and unknown",async()=>{
 for(const [reason,pattern] of [["raw",/覆盖不完整/],["running",/分析中/],["zero",/未写入/],["unknown",/无法确认/]] as const){
 const h=harness({rows:weeksUpTo(7)});
 const first=await requestWeek(h.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY));
 const j=[...h.jobs.values()][0]!;
 j.status="failed";j.errorCode="rolling_evidence_missing";j.errorMessage="rolling_evidence_missing：2026-10-03 负荷待核实";
 const raw={...saturdayFacts(false),loads:[],coverage:reason==="raw"?{stages:[{stage:"recent_raw",gaps:[{from:W8_SATURDAY,to:W8_SATURDAY,kind:"failed"}]}]}:null};
 Object.assign(h.deps,{loadFacts:async()=>raw,latestCompute:async()=>reason});
 const reply=await requestWeek(h.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY),{mode:"status",binding:first.binding});
 assert.match(reply.message,pattern);
 assert.equal(h.jobs.size,1);
 }
});

test("W0 next week may use only the active plan starting next Monday", async () => {
  for (let i = 0; i < 7; i++) {
    const h = harness({ rows: [] }),
      day = addDays("2026-08-03", i);
    Object.assign(h.deps.gateway, { getMasterPlanMetadataForDate: async (_: string, d: string) => (d === "2026-08-10" ? activePlan() : null) });
    const reply = await requestWeek(h.deps, USER_ID, day, "下周", at(day));
    assert.equal(reply.job?.week_start, "2026-08-10", reply.message);
    assert.equal(scopeOf(h.enqueued[0]!).start_week, 1);
  }
});
test("S2 running A delegates a long run with unresolved residual capacity to the kernel", async () => {
  const h = harness({ rows: weeksUpTo(7), batch: jobOf(A_KEY_SATURDAY, "running") });
  Object.assign(h.deps, { loadFacts: async () => saturdayFacts(true, "long_easy") });
  await requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY));
  assert.deepEqual(scopeOf(h.enqueued[0]!).targets, [W9_MONDAY]);
});
test("S5 updates on Saturday do not repair Tuesday classification", async () => {
  const h = harness({ rows: weeksUpTo(7) });
  const raw = saturdayFacts(true, "easy"),
    tue = raw.activities[4]!;
  tue.sport = "run";
  tue.strideSessionClass = "unknown";
  Object.assign(h.deps, { loadFacts: async () => raw });
  const first = await requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY));
  const job = [...h.jobs.values()][0]!;
  Object.assign(job, {
    status: "failed",
    errorCode: "rolling_evidence_missing",
    updatedAt: new Date(W8_SATURDAY + "T09:30:00+08:00"),
    errorMessage: "rolling_evidence_missing：2026-09-29 分类待核实",
  });
  const retry = () => requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY), { mode: "retry", binding: first.binding });
  await retry();
  assert.equal(h.jobs.size, 1);
  tue.strideSessionClass = "easy";
  tue.computedAt = new Date(W8_SATURDAY + "T09:00:00+08:00");
  await retry();
  assert.equal(h.jobs.size, 1);
  tue.computedAt = raw.loads[4]!.computedAt;
  await retry();
  assert.equal(h.jobs.size, 2);
  assert.deepEqual(scopeOf(h.enqueued[0]!), scopeOf(h.enqueued[1]!));
});

test("S5 an effective Sunday watch correction requires matching identity and a fresh timestamp", async () => {
  const h = harness({ rows: weeksUpTo(8) });
  const raw = saturdayFacts(true, "easy"),
    doc = createTestWeeklyPlanDoc(8);
  const date = W8_SUNDAY,
    planned = addDays(W8_MONDAY, 4);
  const spec = {
    schema: "run-workout/v1",
    date: planned,
    name: "E",
    note: null,
    type: "E",
    purpose: null,
    blocks: [
      {
        repeat: 1,
        steps: [
          {
            step_kind: "work",
            duration: { kind: "distance_m", value: 8000 },
            target: { kind: "pace_s_km", low: 330, high: 360 },
            note: null,
            hr_cap_bpm: null,
          },
        ],
      },
    ],
  };
  const row = { monday: W8_MONDAY, planned, date, index: 1, status: "pushed", spec: { ...spec, date }, label: null, updatedAt: raw.loads[0]!.computedAt };
  Object.assign(h.deps.gateway, {
    getWeeklyPlan: async (_: string, w: string) =>
      w.startsWith(W8_MONDAY)
        ? { ...doc, sessions: [{ ...doc.sessions[0], date: planned, spec }, ...doc.sessions.slice(1).filter((s) => s.date !== planned)] }
        : null,
  });
  Object.assign(h.deps, { loadFacts: async () => ({ ...raw, fixed: [row] }) });
  const first = await requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY));
  const job = [...h.jobs.values()][0]!;
  Object.assign(job, {
    status: "failed",
    errorCode: "rolling_evidence_missing",
    updatedAt: new Date(W8_SATURDAY + "T09:30:00+08:00"),
    errorMessage: "rolling_evidence_missing：2026-10-04 手表推送日期或身份待核实",
  });
  const retry = () => requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY), { mode: "retry", binding: first.binding });
  await retry();
  assert.equal(h.jobs.size, 1);
  row.index = 0;
  row.updatedAt = new Date(W8_SATURDAY + "T09:00:00+08:00");
  await retry();
  assert.equal(h.jobs.size, 1);
  row.updatedAt = raw.loads[0]!.computedAt;
  await retry();
  assert.equal(h.jobs.size, 2);
  assert.deepEqual(scopeOf(h.enqueued[0]!), scopeOf(h.enqueued[1]!));
});

test("only verified catch-up receipts bridge historical gaps and each omission needs its own proof", async () => {
  const { hasPublicationHole } = await import("../src/coach/rollingScope.js");
  const rows = weeksUpTo(8)
    .map((week_start, i) => ({ week_start, materialized: true, catch_up_start: i === 5, omitted_previous: i === 2 }))
    .filter((_, i) => ![1, 3, 4].includes(i));
  const gap = () => hasPublicationHole(rows, "2026-08-10", 9);
  assert.equal(gap(), false);
  rows[2]!.catch_up_start = false;
  assert.equal(gap(), true);
  rows[2]!.catch_up_start = true;
  rows[1]!.omitted_previous = false;
  assert.equal(gap(), true);
  rows[1]!.omitted_previous = true;
  rows[2]!.materialized = false;
  assert.equal(gap(), true);
});

test("explicit state recovery uses the original scope once and requires the same day and revision", async () => {
  const h = harness({ rows: weeksUpTo(8) });
  const first = await requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY));
  const job = [...h.jobs.values()][0]!;
  Object.assign(job, { status: "failed", errorCode: "rolling_state_changed" });
  const retry = (day: string) => requestWeek(h.deps, USER_ID, day, "下周", at(day), { mode: "retry", binding: first.binding });
  await retry(W8_SUNDAY);
  assert.equal(h.jobs.size, 1);
  await retry(W8_SATURDAY);
  assert.equal(h.jobs.size, 2);
  assert.deepEqual(scopeOf(h.enqueued[0]!), scopeOf(h.enqueued[1]!));
  await retry(W8_SATURDAY);
  assert.equal(h.jobs.size, 2);
});

test("repaired reserved identity can stay on the calendar beside another course", async () => {
  for (const mode of ["fix", "remove", "legacy", "watch-removed", "mixed"]) {
    const h = harness({ rows: weeksUpTo(8) });
    const raw = saturdayFacts(true, "easy"),
      date = W8_SUNDAY;
    const spec = {
      schema: "run-workout/v1",
      name: "E",
      type: "E",
      date,
      note: null,
      blocks: [
        {
          repeat: 1,
          steps: [
            {
              step_kind: "work",
              duration: { kind: "distance_m", value: 8000 },
              target: { kind: "pace_s_km", low: 330, high: 360 },
              note: null,
              hr_cap_bpm: null,
            },
          ],
        },
      ],
    };
    const stamp = new Date(W8_SATURDAY + "T09:00:00+08:00");
    const row = { id: "course", date, kind: "run", spec, meters: 8000, dose: 1, updatedAt: stamp };
    const reserved = mode === "legacy" ? [row] : [row, { ...row, id: "other", dose: 36, updatedAt: raw.loads[0]!.computedAt }];
    Object.assign(h.deps, {
      loadFacts: async () => ({ ...raw, fixed: [], reserved }),
      loadSnapshot: async () => ({ running_calibration: { threshold_speed_mps: 4.25, as_of_date: W8_MONDAY } }),
    });
    const first = await requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY));
    const job = [...h.jobs.values()][0]!;
    Object.assign(job, {
      status: "failed",
      errorCode: "rolling_evidence_missing",
      updatedAt: new Date(W8_SATURDAY + "T09:30:00+08:00"),
      errorMessage: "rolling_evidence_missing：2026-10-04 保留的自建或手表课" + (mode === "legacy" ? "" : " [reserved:course:2026-10-05]"),
    });
    const retry = () => requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY), { mode: "retry", binding: first.binding });
    if (mode === "mixed") {
      const target = { ...row, id: "target", date: W9_MONDAY, dose: 36, spec: { ...spec, date: W9_MONDAY } };
      reserved.push(target);
      Object.assign(job, {
        errorCode: "rolling_fixed_session_conflict",
        errorMessage: "rolling_fixed_session_conflict：2026-10-05 保留的自建或手表课 [reserved:target:2026-10-05]",
      });
      assert.match((await retry()).message, /2026-10-05 .*冲突/);
      reserved.reverse();
      assert.match((await retry()).message, /2026-10-05 .*冲突/);
      reserved.shift();
      assert.match((await retry()).message, /2026-10-04 .*剂量/);
      assert.equal(h.jobs.size, 1);
    }
    await retry();
    assert.equal(h.jobs.size, 1);
    if(mode!=="watch-removed")row.updatedAt = raw.loads[0]!.computedAt;
    await retry();
    assert.equal(h.jobs.size, 1);
    if (mode !== "remove") row.dose = 36;
    else {
      reserved.shift();
      reserved[0]!.dose = 0;
      await retry();
      assert.equal(h.jobs.size, 1);
      reserved[0]!.dose = 36;
    }
    await retry();
    assert.equal(h.jobs.size, 2);
    assert.deepEqual(scopeOf(h.enqueued[0]!), scopeOf(h.enqueued[1]!));
    await retry();
    assert.equal(h.jobs.size, 2);
  }
});

test("a long_easy duration or lap repair must belong to the missing activity", async () => {
  for (const field of ["duration", "lap", "within-easy"]) {
    const h = harness({ rows: weeksUpTo(7) });
    const raw = saturdayFacts(true, "long_easy"),
      a = raw.activities[0]!;
    a.distanceM = 14000;
    const lap = { lapType: "type2", exerciseType: 2, lapIndex: 1, durationS: field === "duration" ? 350 : 200, distanceM: 1000 };
    Object.assign(a, { labelId: "long-id", durationS: field === "duration" ? null : 4800, laps: [lap] });
    Object.assign(h.deps, { loadFacts: async () => raw });
    const first = await requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY));
    const job = [...h.jobs.values()][0]!;
    const residual = {
      since: Date.parse(W8_MONDAY),
      remaining: [6],
      daysMax: 1,
      double: false,
      quality: 0,
      target: 50,
      lr: 14,
      easy: 330,
      ...(field === "within-easy" ? { easyFast: 300 } : {}),
      capMinutes: 60,
      windows: null,
    };
    Object.assign(job, {
      status: "failed",
      errorCode: "rolling_evidence_missing",
      updatedAt: new Date(W8_SATURDAY + "T09:30:00+08:00"),
      errorMessage: "rolling_evidence_missing：2026-10-03 已跑长跑 [long:long-id:" + JSON.stringify(residual) + "]",
    });
    const retry = () => requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY), { mode: "retry", binding: first.binding });
    await retry();
    assert.equal(h.jobs.size, 1);
    a.durationS = 4800;
    lap.durationS = field === "within-easy" ? 320 : 350;
    a.labelId = "other";
    await retry();
    assert.equal(h.jobs.size, 1);
    a.labelId = "long-id";
    await retry();
    assert.equal(h.jobs.size, 2);
    assert.deepEqual(scopeOf(h.enqueued[0]!), scopeOf(h.enqueued[1]!));
  }
});

test("W0 retry checks the original calendar span and does not spend a retry while either source is absent", async () => {
  const day = "2026-08-08",
    h = harness({ rows: [] });
  const raw = saturdayFacts(true);
  const shift = (d: string) => addDays(d, -56);
  for (const l of raw.loads) {
    l.date = shift(l.date);
    l.computedAt = at(day)();
  }
  for (const a of raw.activities) {
    a.shanghaiDay = shift(a.shanghaiDay);
    a.date = new Date(a.shanghaiDay + "T06:00:00+08:00");
    a.computedAt = at(day)();
  }
  let missing = "reserved";
  const ranges: string[] = [];
  Object.assign(h.deps, {
    loadFacts: async (_: string, _from: string, _day: string, through: string) => {
      ranges.push(through);
      return { ...raw, ...(missing === "fixed" ? {} : { fixed: [] }), ...(missing === "reserved" ? {} : { reserved: [] }) };
    },
  });
  const first = await requestWeek(h.deps, USER_ID, day, "下周", at(day));
  const job = [...h.jobs.values()][0]!;
  Object.assign(job, {
    status: "failed",
    errorCode: "rolling_evidence_missing",
    updatedAt: new Date(day + "T09:15:00+08:00"),
    errorMessage: "rolling_evidence_missing：2026-08-03 赛季前安排待核实 [calendar]",
  });
  const retry = () => requestWeek(h.deps, USER_ID, day, "下周", at(day), { mode: "retry", binding: first.binding });
  await retry();
  missing = "fixed";
  await retry();
  assert.equal(h.jobs.size, 1);
  missing = "";
  await retry();
  assert.equal(h.jobs.size, 2);
  assert.deepEqual(ranges, Array(3).fill("2026-09-06"));
  assert.deepEqual(scopeOf(h.enqueued[0]!), scopeOf(h.enqueued[1]!));
});

test("loss of a protected catch-up predecessor blocks even if the successor is now first", async () => {
  const { hasPublicationHole } = await import("../src/coach/rollingScope.js");
  const rows = [{ week_start: "2026-08-31", broken_predecessor: true, materialized: true, omitted_previous: true }];
  assert.equal(hasPublicationHole(rows, "2026-08-10", 5), true);
  assert.equal(hasPublicationHole(rows, "2026-08-10", 4), false);
});

test("a verified ledger repair without fresh timestamps reuses only the frozen job once",async()=>{
 const h=harness({rows:weeksUpTo(8)});
 const raw=saturdayFacts(false);
 const duplicate={...raw.activities[0]!,strideDose:90};raw.activities.push(duplicate);
 Object.assign(h.deps,{loadFacts:async()=>raw});
 const first=await requestWeek(h.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY));
 Object.assign([...h.jobs.values()][0]!,{status:"failed",errorCode:"rolling_evidence_missing",updatedAt:new Date(W8_SATURDAY+"T09:30:00+08:00"),errorMessage:"rolling_evidence_missing：2026-10-03 训练负荷或同步覆盖待核实，请核对分析状态。"});
 const retry=()=>requestWeek(h.deps,USER_ID,W8_SATURDAY,"下周",at(W8_SATURDAY),{mode:"retry",binding:first.binding});
 await retry();assert.equal(h.jobs.size,1);
 raw.activities.pop();await retry();await retry();assert.equal(h.jobs.size,2);
 assert.deepEqual(scopeOf(h.enqueued[0]!),scopeOf(h.enqueued[1]!));
});

test("W6 to omitted W8 to W9 allows only W10 next with verified predecessor",async()=>{
 const h=harness({rows:weeksUpTo(6)});
 await requestWeek(h.deps,USER_ID,W8_SUNDAY,"下周",at(W8_SUNDAY));
 assert.deepEqual(scopeOf(h.enqueued[0]!).targets,[W9_MONDAY]);
 for(const verified of [true,false]){
 const next=harness({rows:[...weeksUpTo(6),W9_MONDAY]});
 const list=next.deps.weeklyPlans.listWeeklyPlanWeeks;
 next.deps.weeklyPlans.listWeeklyPlanWeeks=async()=> (await list()).map(r=>r.week_start===W9_MONDAY?{...r,omitted_previous:true,catch_up_start:verified}:r);
 await requestWeek(next.deps,USER_ID,W9_MONDAY,"下周",at(W9_MONDAY));
 assert.equal(next.enqueued.length,verified?1:0);
 if(verified)assert.deepEqual(scopeOf(next.enqueued[0]!).targets,[addDays(W9_MONDAY,7)]);
 }
});

test("work segment repair requires the original activity and explicit intervals", async () => {
  const h = harness({ rows: weeksUpTo(8) });
  const raw = saturdayFacts(false);
  const a = raw.activities[0]!;
  Object.assign(h.deps, { loadFacts: async () => raw });
  const first = await requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY));
  Object.assign([...h.jobs.values()][0]!, {
    status: "failed",
    errorCode: "rolling_evidence_missing",
    updatedAt: new Date(W8_SATURDAY + "T09:30:00+08:00"),
    errorMessage: "rolling_evidence_missing：2026-10-03 训练分段待核实 [work:2026-10-03:330]",
  });
  const retry = () => requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY), { mode: "retry", binding: first.binding });
  assert.match((await retry()).message, /训练分段/);
  const lap = { lapIndex: 1, lapType: "autoKm", distanceM: 6000, durationS: 1800 };
  Object.assign(a, { laps: [lap] });
  await retry();
  assert.equal(h.jobs.size, 1);
  lap.lapType = "work";
  a.labelId = "other";
  await retry();
  assert.equal(h.jobs.size, 1);
  a.labelId = W8_SATURDAY;
  const other = raw.activities[1]!;
  other.sport = "run";
  assert.match((await retry()).message, /2026-10-02 .*分段/);
  assert.equal(h.jobs.size, 1);
  Object.assign(other, { laps: [{ ...lap }] });
  await retry();
  await retry();
  assert.equal(h.jobs.size, 2);
  assert.deepEqual(scopeOf(h.enqueued[0]!), scopeOf(h.enqueued[1]!));
});

test("work repair rechecks the credited long before excluding it from the remaining activities", async () => {
  const h = harness({ rows: weeksUpTo(8) });
  const raw = saturdayFacts(false, "tempo");
  const quality = raw.activities[0]!,
    long = raw.activities[1]!;
  Object.assign(quality, { laps: [{ lapIndex: 1, lapType: "work", distanceM: 6000, durationS: 1800 }] });
  Object.assign(long, { sport: "run", strideSessionClass: "long_easy", distanceM: 18000, durationS: 5760 });
  const lap = { lapIndex: 1, lapType: "work", distanceM: 18000, durationS: 4500 };
  Object.assign(long, { laps: [lap] });
  const params = {
    since: Date.parse(W8_MONDAY),
    remaining: [6],
    daysMax: 1,
    double: false,
    quality: 1,
    target: 50,
    lr: 14,
    easy: 330,
    easyFast: 300,
    capMinutes: 60,
    windows: null,
  };
  Object.assign(h.deps, { loadFacts: async () => raw });
  const first = await requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY));
  Object.assign([...h.jobs.values()][0]!, {
    status: "failed",
    errorCode: "rolling_evidence_missing",
    updatedAt: new Date(W8_SATURDAY + "T09:30:00+08:00"),
    errorMessage: "rolling_evidence_missing：2026-10-03 训练分段待核实 [work:2026-10-03:330] [long:2026-10-02:" + JSON.stringify(params) + "]",
  });
  const retry = () => requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY), { mode: "retry", binding: first.binding });
  assert.match((await retry()).message, /2026-10-02 .*长跑/);
  assert.equal(h.jobs.size, 1);
  lap.durationS = 5760;
  await retry();
  await retry();
  assert.equal(h.jobs.size, 2);
  assert.deepEqual(scopeOf(h.enqueued[0]!), scopeOf(h.enqueued[1]!));
});

test("after the only retry fails, show the limit instead of reporting the old conflict as current", async () => {
  const publishedWeeks: string[] = [];
  const h = harness({ rows: weeksUpTo(8), publishedWeeks });
  const raw = saturdayFacts(true);
  const reserved = [{ id: "course", date: W9_MONDAY, kind: "run" }];
  Object.assign(h.deps, { loadFacts: async () => ({ ...raw, reserved, fixed: [] }) });
  const send = (mode: "retry" | "status", binding: Awaited<ReturnType<typeof requestWeek>>["binding"]) =>
    requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY), { mode, binding });
  const first = await requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY));
  Object.assign([...h.jobs.values()][0]!, {
    status: "failed",
    errorCode: "rolling_evidence_missing",
    errorMessage: "rolling_evidence_missing：2026-10-03 分类待核实",
    updatedAt: new Date(W8_SATURDAY + "T09:30:00+08:00"),
  });
  const second = await send("retry", first.binding);
  assert.equal(second.job?.job_id, first.job?.job_id + ":retry");
  Object.assign([...h.jobs.values()][1]!, {
    status: "failed",
    errorCode: "rolling_fixed_session_conflict",
    errorMessage: "rolling_fixed_session_conflict：2026-10-05 保留的自建或手表课 [reserved:course:2026-10-05]",
  });
  for (const mode of ["retry", "retry", "status"] as const) {
    const reply = await send(mode, second.binding);
    assert.match(reply.message, /上次.*冲突/);
    assert.match(reply.message, /10-05 至 10-11.*重试.*用完/);
    assert.match(reply.message, /明天.*生成下周/);
    assert.doesNotMatch(reply.message, /2026-10-05|再试|稍后|调整安排|当前.*冲突/);
    assert.equal(reply.job, undefined);
    reserved.length = 0;
  }
  publishedWeeks.push(W9_MONDAY);
  assert.match((await send("retry", second.binding)).message, /已有课表/);
  assert.equal(h.jobs.size, 2);
  assert.equal(h.enqueued.length, 2);
  assert.deepEqual(scopeOf(h.enqueued[0]!), scopeOf(h.enqueued[1]!));
});

test("exhausting this week's request on Saturday does not suggest generating a past week on Sunday", async () => {
  const h = harness({ rows: weeksUpTo(7) });
  const first = await requestWeek(h.deps, USER_ID, W8_SATURDAY, "本周", at(W8_SATURDAY));
  const fail = () => Object.assign([...h.jobs.values()].at(-1)!, { status: "failed", errorCode: "heartbeat_timeout" });
  fail();
  const second = await requestWeek(h.deps, USER_ID, W8_SATURDAY, "本周", at(W8_SATURDAY), { mode: "retry", binding: first.binding });
  fail();
  const exhausted = await requestWeek(h.deps, USER_ID, W8_SATURDAY, "本周", at(W8_SATURDAY), { mode: "retry", binding: second.binding });
  assert.match(exhausted.message, /重试.*用完.*无法补排/);
  assert.doesNotMatch(exhausted.message, /帮我生成|再试/);
  assert.equal(h.enqueued.length, 2);
});

test("same-day generate and follow-ups on either binding report the one retry", async () => {
  for (const errorCode of ["rolling_fixed_session_conflict", "rolling_evidence_missing"]) {
    const publishedWeeks: string[] = [];
    const h = harness({ rows: weeksUpTo(8), publishedWeeks });
    const ask = (mode: "generate" | "status" | "retry", binding?: Awaited<ReturnType<typeof requestWeek>>["binding"]) =>
      requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY), { mode, binding });
    const first = await ask("generate");
    const original = [...h.jobs.values()][0]!;
    Object.assign(original, { status: "failed", errorCode, errorMessage: errorCode + "：2026-10-07 保留的自建或手表课" });
    const key = original.idempotencyKey + ":retry";
    const retry = jobOf(key, "queued", { inputJson: original.inputJson });
    h.jobs.set(key, retry);
    const resultJson = JSON.stringify({ decision: "completed", master_plan_id: MASTER_ID, master_revision: 3, publish_verified: true,
      weekly_weeks: [{ week_start: W9_MONDAY, plan_id: "plan-" + W9_MONDAY, revision: 1 }] });
    for (const status of ["queued", "running", "failed", "done"] as const) {
      Object.assign(retry, { status, errorCode: status === "failed" ? "rolling_fixed_session_conflict" : null, resultJson });
      for (const mode of ["generate", "status", "retry"] as const) {
        const reply = await ask(mode, first.binding);
        assert.equal(reply.binding?.jobId, retry.jobId, mode + status);
        assert.doesNotMatch(reply.message, /2026-10-07|调整安排后再试/);
        if (status === "failed") assert.match(reply.message, /重试.*用完/);
        else if (status === "done") assert.match(reply.message, /任务已结束/);
        else assert.equal(reply.job?.job_id, retry.jobId);
        assert.equal((await ask("status", reply.binding)).binding?.jobId, retry.jobId);
      }
    }
    assert.equal(h.enqueued.length, 1);
    assert.equal((await ask("generate")).binding?.jobId, retry.jobId);
    for (const status of ["queued", "running"] as const) {
      Object.assign(retry, { status, resultJson: null });
      const repeated = await ask("generate");
      assert.equal(repeated.job?.job_id, retry.jobId);
      assert.match(repeated.message, /还在排课/);
      assert.doesNotMatch(repeated.message, /已提交/);
      assert.equal(h.jobs.size, 2);
    }
    Object.assign(retry, { status: "done", resultJson });
    publishedWeeks.push(W9_MONDAY);
    for (const mode of ["generate", "status", "retry"] as const) {
      const reply = await ask(mode, first.binding);
      assert.match(reply.message, /已有课表|课表已生成/);
      assert.equal(reply.binding?.jobId, retry.jobId);
    }
    assert.equal(h.jobs.size, 2);
    assert.equal(h.enqueued.filter((call) => call.idempotencyKey === key).length, 0);
  }
});

test("recovery follows the later of today and the first eligible day", async () => {
  const friday = "2026-10-02";
  for (const [start, target, query, expected] of [
    [friday, "本周", friday, /明天.*生成本周/],
    [friday, "本周", W8_SATURDAY, /今天.*生成本周/],
    [friday, "本周", W8_SUNDAY, /无法补排/],
    [W8_SATURDAY, "下周", W8_SUNDAY, /今天.*生成下周/],
    [W8_SUNDAY, "下周", W8_SUNDAY, /明天.*生成本周/],
  ] as const) {
    const h = harness({ rows: weeksUpTo(target === "本周" ? 7 : 8) });
    const first = await requestWeek(h.deps, USER_ID, start, target, at(start));
    const fail = () => Object.assign([...h.jobs.values()].at(-1)!, { status: "failed", errorCode: "heartbeat_timeout" });
    fail();
    const second = await requestWeek(h.deps, USER_ID, start, target, at(start), { mode: "retry", binding: first.binding });
    fail();
    const reply = await requestWeek(h.deps, USER_ID, query, target, at(query), { mode: "status", binding: second.binding });
    assert.match(reply.message, expected);
    assert.equal(h.enqueued.length, 2);
  }
});

test("recovery rejects a retry outside the original identity and does not carry a binding to another week", async () => {
  const h = harness({ rows: weeksUpTo(8) });
  const first = await requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY));
  const original = [...h.jobs.values()][0]!;
  original.status = "failed";
  const key = original.idempotencyKey + ":retry";
  const input = JSON.parse(original.inputJson);
  const retry = jobOf(key, "running", { inputJson: original.inputJson });
  const find = h.deps.planJobs.findByKey;
  for (const change of [
    { userId: "another" },
    { idempotencyKey: key + ":retry" },
    { inputJson: JSON.stringify({ ...input, master_plan_id: ROW_PLAN_ID }) },
    ...[{ master_row_id: MASTER_ID }, { master_revision: 4 }, { day: W8_SUNDAY }, { targets: [W8_MONDAY] }, { origin: "scan" }]
      .map((patch) => ({ inputJson: JSON.stringify({ ...input, scope: { ...input.scope, ...patch } }) })),
  ]) {
    h.deps.planJobs.findByKey = async () => ({ ...retry, ...change });
    for (const mode of ["generate", "status", "retry"] as const) {
      const reply = await requestWeek(h.deps, USER_ID, W8_SATURDAY, "下周", at(W8_SATURDAY), { mode, binding: first.binding });
      assert.match(reply.message, /计划状态/);
      assert.notEqual(reply.binding?.jobId, retry.jobId);
      assert.equal(reply.job, undefined);
    }
  }
  h.deps.planJobs.findByKey = find;
  for (const [day, target] of [[W8_SATURDAY, "本周"], [W9_MONDAY, "下周"], [W9_MONDAY, "本周"]] as const) {
    const reply = await requestWeek(h.deps, USER_ID, day, target, at(day), { mode: "status", binding: first.binding });
    assert.equal(reply.binding?.jobId, undefined);
  }
  assert.equal(h.enqueued.length, 1);
});
