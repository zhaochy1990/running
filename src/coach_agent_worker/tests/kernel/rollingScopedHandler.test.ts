import assert from "node:assert/strict";
import test from "node:test";
import { masterPlanToContent, type RollingOutcome, type RollingProjectionInput } from "@stride/coach-agent";
import { createTestCompletedOutcomeV3, createTestWeeklyPlanDoc } from "@stride/coach-agent/test-fixtures";
import { addDays, type WeeklyPlan } from "@stride/contract";
import {
  type RollingPublishChannel,
  type RollingPublishInput,
  type RollingPublishOutcome,
  RollingPublishRejectedError,
  type WeeklyPlanWeekRow,
} from "../../src/goClient/weeklyPlanClient.js";
import { PlanJobDispatcher } from "../../src/job/dispatch.js";
import { asPermanent, type Handler } from "../../src/job/errors.js";
import type { PlanJob } from "../../src/job/model.js";
import { createRollingJobHandler, type RollingHandlerDeps, type RollingProjection } from "../../src/kernel/rolling/handler.js";
import { FakePlanJobStore, FakePublisher } from "../job/fakes.js";

const USER_ID = "f10bc353-01ab-4db1-af9f-d9305ea9a532";
const ROW_PLAN_ID = "11111111-2222-3333-4444-555555555555";
const MASTER_ID = "99999999-8888-7777-6666-555555555555";
const DAY = "2026-08-19";
const NOW = () => new Date(`${DAY}T10:00:00+08:00`);

function storedContent(): Record<string, unknown> {
  const { artifact } = createTestCompletedOutcomeV3({ totalWeeks: 10 });
  const content = masterPlanToContent(artifact.plan, ROW_PLAN_ID, { weekly_run_days_max: 6 });
  Object.assign(content, { master_plan_id: MASTER_ID, policy: artifact.policy, skeleton: artifact.skeleton, anchor: artifact.anchor });
  return content;
}

function scopeOf(overrides: Record<string, unknown> = {}) {
  return {
    protocol: 1,
    kind: "block",
    origin: "chat",
    day: DAY,
    master_row_id: ROW_PLAN_ID,
    master_revision: 1,
    start_week: 3,
    end_week: 4,
    earliest_date: "2026-08-20",
    week_starts: ["2026-08-24", "2026-08-31"],
    targets: ["2026-08-24", "2026-08-31"],
    omittable: [],
    ...overrides,
  };
}

function rollingJob(scope: Record<string, unknown>, overrides: Partial<PlanJob> = {}): PlanJob {
  return FakePlanJobStore.fixture({
    userId: USER_ID,
    jobType: "generate_rolling_block",
    status: "running",
    attempts: 1,
    inputJson: JSON.stringify({ request_id: "roll-1", master_plan_id: MASTER_ID, as_of: `${DAY}T02:00:00.000Z`, scope }),
    ...overrides,
  });
}

function weekDoc(week: number): WeeklyPlan {
  const doc = createTestWeeklyPlanDoc(week) as WeeklyPlan;
  assert.equal(doc.week_name.slice(0, 10), addDays("2026-08-10", (week - 1) * 7), `fixture week ${week} starts on its plan Monday`);
  return doc;
}

function completed(weeks: number[], omittedWeeks?: string[]): RollingOutcome {
  return {
    decision: "completed",
    window: { startWeek: weeks[0] ?? 0, endWeek: weeks.at(-1) ?? 0, mode: "boundary", reason: "冻结范围" },
    skeletonNew: { weeks: [], blocks: [], recovery_policy: [], strength_policy: [], checks: [], milestones: [] },
    deviation: [],
    scheduled: {
      weeks: [],
      calendar: [],
      loadSeries: [],
      checks: [],
      scheduleChecks: [],
      repairs: [],
      distribution: [],
      source: "fallback",
      attempts: 1,
      attemptsDetail: [],
      loadMeta: { model: "exp-pmc-7-42", seed: { acute: 0, chronic: 0, source: "" }, coefficient_version: "" },
    },
    weeklyDocs: weeks.map(weekDoc),
    ...(omittedWeeks !== undefined ? { omittedWeeks } : {}),
    audit: { items: [], summary: { pass: 0, warn: 0, fail: 0 } },
    evidence: {} as never,
  };
}

const row = (weekStart: string, planId: string, revision = 1, masterPlanId: string | null = MASTER_ID): WeeklyPlanWeekRow => ({
  week_start: weekStart,
  materialized: true,
  master_plan_id: masterPlanId,
  revision,
  plan_id: planId,
});

class FakePublishChannel implements RollingPublishChannel {
  rows: WeeklyPlanWeekRow[] = [];
  supported = true;
  lists = 0;
  publishes: RollingPublishInput[] = [];
  outcome: (input: RollingPublishInput) => Promise<RollingPublishOutcome> = async (input) => {
    const weeks = input.weeks.map((week) => {
      const weekStart = (week as WeeklyPlan).week_name.slice(0, 10);
      this.rows.push(row(weekStart, `plan-${weekStart}`));
      return { week_start: weekStart, plan_id: `plan-${weekStart}`, revision: 1, replaced: false };
    });
    return { kind: "applied", weeks };
  };

  async listWeeklyPlanWeeks(): Promise<WeeklyPlanWeekRow[]> {
    this.lists += 1;
    return [...this.rows];
  }

  async batchApplyWeeklyPlans(): Promise<never> {
    throw new Error("a scoped job must never use the replacing batch apply");
  }

  async rollingInputs(): Promise<string | null> {
    return this.supported ? "rolling/1:test" : null;
  }

  async publishRollingWeeks(_userId: string, input: RollingPublishInput): Promise<RollingPublishOutcome> {
    this.publishes.push(input);
    return this.outcome(input);
  }
}

function harness(options: {
  scope?: Record<string, unknown>;
  rows?: WeeklyPlanWeekRow[];
  projection: (input: RollingProjectionInput) => Promise<RollingOutcome> | RollingOutcome;
  revision?: number;
  jobs?: { get(jobId: string): Promise<PlanJob | null> };
  job?: Partial<PlanJob>;
}) {
  const publish = new FakePublishChannel();
  publish.rows = [...(options.rows ?? [])];
  const observed: RollingProjectionInput[] = [];
  const projection: RollingProjection = async (_deps, input) => {
    const scopedInput = input as RollingProjectionInput;
    observed.push(scopedInput);
    return options.projection(scopedInput);
  };
  const deps: RollingHandlerDeps = {
    contextProvider: {
      loadSnapshot: async () => {
        throw new Error("fake projection must not touch the provider");
      },
      loadActivities: async () => {
        throw new Error("fake projection must not touch the provider");
      },
    },
    models: { phasingModel: { invoke: async () => ({}) }, contentModel: { invoke: async () => ({}) } } as unknown as RollingHandlerDeps["models"],
    masterPlans: {
      getMasterPlanMetadataForDate: async () => ({ planId: ROW_PLAN_ID, revision: options.revision ?? 1, status: "active", content: storedContent() }),
    },
    weeklyPlans: new FakePublishChannel(),
    weeklyDocs: { getWeeklyPlan: async () => null },
    projection,
    publish,
    ...(options.jobs !== undefined ? { jobs: options.jobs } : {}),
  };
  return { deps, publish, observed, job: rollingJob(options.scope ?? scopeOf(), options.job) };
}

function parse(result: { result: string }): Record<string, any> {
  return JSON.parse(result.result) as Record<string, any>;
}

const heartbeat = async () => {};
const permanentCode = (error: unknown): string | null => asPermanent(error)?.code ?? null;

test("a scoped job publishes only its target weeks insert-only and reports the receipt", async () => {
  const h = harness({ projection: () => completed([3, 4]) });
  const result = parse(await createRollingJobHandler(h.deps, NOW)(h.job, heartbeat));
  assert.equal(result.decision, "completed");
  assert.equal(result.master_plan_id, MASTER_ID);
  assert.equal(result.master_revision, 1);
  assert.equal(result.scope_version, "rolling-scope/1");
  assert.equal(result.publish_verified, true);
  assert.deepEqual(
    result.weekly_weeks.map((week: { week_start: string; plan_id: string; revision: number; replaced: boolean }) => [
      week.week_start,
      week.plan_id,
      week.revision,
      week.replaced,
    ]),
    [
      ["2026-08-24", "plan-2026-08-24", 1, false],
      ["2026-08-31", "plan-2026-08-31", 1, false],
    ],
  );
  assert.equal(h.publish.publishes.length, 1);
  const input = h.publish.publishes[0];
  assert.ok(input);
  assert.equal(input.masterPlanId, MASTER_ID);
  assert.equal(input.jobId, h.job.jobId);
  assert.equal(input.claimAttempt, 1);
  assert.equal(input.expectedDay, DAY);
  assert.equal(input.expectedMasterRevision, 1);
  assert.deepEqual(
    input.weeks.map((week) => (week as WeeklyPlan).week_index),
    [3, 4],
  );
  assert.deepEqual(input.boundary, [{ week_start: "2026-08-17", plan_id: "", revision: 0 }]);
  assert.equal(h.observed.length, 1);
  assert.deepEqual(h.observed[0]?.scope, {
    kind: "block",
    day: DAY,
    earliestDate: "2026-08-20",
    weekStarts: ["2026-08-24", "2026-08-31"],
    targets: ["2026-08-24", "2026-08-31"],
    omittable: [],
    fixedWeeks: [],
  });
});

test("the boundary expectation freezes the week before the first published week and the effective targets", async () => {
  const beforeBatch = harness({
    scope: scopeOf({ targets: ["2026-08-31"] }),
    rows: [row("2026-08-10", "plan-w1", 2), row("2026-08-17", "plan-w2"), row("2026-08-24", "plan-w3")],
    projection: () => completed([4]),
  });
  await createRollingJobHandler(beforeBatch.deps, NOW)(beforeBatch.job, heartbeat);
  assert.deepEqual(beforeBatch.publish.publishes[0]?.boundary, [{ week_start: "2026-08-24", plan_id: "plan-w3", revision: 1 }]);
  assert.deepEqual(beforeBatch.observed[0]?.scope?.fixedWeeks, []);

  const fixedTarget = harness({ rows: [row("2026-08-24", "plan-w3")], projection: () => completed([4]) });
  const result = parse(await createRollingJobHandler(fixedTarget.deps, NOW)(fixedTarget.job, heartbeat));
  assert.deepEqual(
    result.weekly_weeks.map((week: { week_start: string }) => week.week_start),
    ["2026-08-31"],
  );
  assert.deepEqual(fixedTarget.publish.publishes[0]?.boundary, [{ week_start: "2026-08-24", plan_id: "plan-w3", revision: 1 }]);
  assert.deepEqual(fixedTarget.observed[0]?.scope?.fixedWeeks, ["2026-08-24"]);
});

test("a scoped job never publishes without the insert-only handshake", async () => {
  const h = harness({ projection: () => completed([3, 4]) });
  h.publish.supported = false;
  await assert.rejects(createRollingJobHandler(h.deps, NOW)(h.job, heartbeat), (error: unknown) => permanentCode(error) === "rolling_publish_unsupported");
  assert.equal(h.observed.length, 0);
  assert.equal(h.publish.publishes.length, 0);

  const unwired = harness({ projection: () => completed([3, 4]) });
  delete (unwired.deps as { publish?: unknown }).publish;
  await assert.rejects(
    createRollingJobHandler(unwired.deps, NOW)(unwired.job, heartbeat),
    (error: unknown) => permanentCode(error) === "rolling_publish_unsupported",
  );
});

test("a request frozen on another Shanghai day expires unless its targets are already effective", async () => {
  const later = () => new Date("2026-08-20T00:05:00+08:00");
  const expired = harness({ projection: () => completed([3, 4]) });
  await assert.rejects(
    createRollingJobHandler(expired.deps, later)(expired.job, heartbeat),
    (error: unknown) => permanentCode(error) === "rolling_state_changed" && /frozen on 2026-08-19/.test(String(error)),
  );
  assert.equal(expired.observed.length, 0);
  assert.equal(expired.publish.publishes.length, 0);

  const effective = harness({ rows: [row("2026-08-24", "plan-w3"), row("2026-08-31", "plan-w4")], projection: () => completed([3, 4]) });
  const result = parse(await createRollingJobHandler(effective.deps, later)(effective.job, heartbeat));
  assert.equal(result.decision, "no_op");
  assert.deepEqual(result.weekly_weeks, [
    { week_start: "2026-08-24", plan_id: "plan-w3", revision: 1 },
    { week_start: "2026-08-31", plan_id: "plan-w4", revision: 1 },
  ]);
  assert.equal(effective.publish.publishes.length, 0);
});

test("a master plan revision that moved since the freeze stops the job before generation", async () => {
  const h = harness({ projection: () => completed([3, 4]), revision: 2 });
  await assert.rejects(createRollingJobHandler(h.deps, NOW)(h.job, heartbeat), (error: unknown) => {
    assert.equal(permanentCode(error), "rolling_state_changed");
    assert.match(String(error), /revision is 2/);
    return true;
  });
  assert.equal(h.observed.length, 0);
});

test("an omittable residual week is left out and recorded, a missing mandatory week is a conflict", async () => {
  const omitted = harness({ scope: scopeOf({ omittable: ["2026-08-24"] }), projection: () => completed([4], ["2026-08-24"]) });
  const result = parse(await createRollingJobHandler(omitted.deps, NOW)(omitted.job, heartbeat));
  assert.equal(result.decision, "completed");
  assert.deepEqual(result.omitted_weeks, ["2026-08-24"]);
  assert.deepEqual(
    omitted.publish.publishes[0]?.weeks.map((week) => (week as WeeklyPlan).week_index),
    [4],
  );

  const missing = harness({ projection: () => completed([4]) });
  await assert.rejects(createRollingJobHandler(missing.deps, NOW)(missing.job, heartbeat), (error: unknown) => {
    assert.equal(permanentCode(error), "rolling_schedule_conflict");
    assert.match(String(error), /2026-08-24/);
    return true;
  });
  assert.equal(missing.publish.publishes.length, 0);
});

test("a target-only job publishes exactly the requested week even when the projection returns more", async () => {
  const target = scopeOf({
    kind: "target_only",
    start_week: 3,
    end_week: 3,
    earliest_date: "2026-08-24",
    week_starts: ["2026-08-24"],
    targets: ["2026-08-24"],
  });
  const h = harness({ scope: target, projection: () => completed([3, 4]) });
  const result = parse(await createRollingJobHandler(h.deps, NOW)(h.job, heartbeat));
  assert.deepEqual(
    result.weekly_weeks.map((week: { week_start: string }) => week.week_start),
    ["2026-08-24"],
  );
  assert.equal(h.publish.publishes[0]?.weeks.length, 1);
});

test("documents outside the authorized dates are refused before any write", async () => {
  const shifted = weekDoc(3);
  const earlyRun = shifted.sessions.find((session) => session.kind === "run");
  assert.ok(earlyRun, "the fixture week has a run");
  shifted.sessions = shifted.sessions.map((session) => (session === earlyRun ? { ...session, date: "2026-08-19" } : session));
  const h = harness({ projection: () => ({ ...completed([4]), weeklyDocs: [shifted, weekDoc(4)] }) });
  await assert.rejects(createRollingJobHandler(h.deps, NOW)(h.job, heartbeat), (error: unknown) => {
    assert.equal(permanentCode(error), "rolling_state_changed");
    assert.match(String(error), /outside its authorized dates/);
    return true;
  });
  assert.equal(h.publish.publishes.length, 0);
});

test("a week published by someone else during generation becomes a fixed boundary and triggers one recompute", async () => {
  const publish = new FakePublishChannel();
  let calls = 0;
  const deps = harness({ projection: () => completed([3, 4]) }).deps;
  deps.publish = publish;
  deps.projection = async () => {
    calls += 1;
    if (calls === 1) {
      publish.rows.push(row("2026-08-24", "plan-rival"));
      return completed([3, 4]);
    }
    return completed([4]);
  };
  const job = rollingJob(scopeOf());
  const result = parse(await createRollingJobHandler(deps, NOW)(job, heartbeat));
  assert.equal(calls, 2);
  assert.deepEqual(
    result.weekly_weeks.map((week: { week_start: string }) => week.week_start),
    ["2026-08-31"],
  );
  assert.deepEqual(
    publish.publishes[0]?.weeks.map((week) => (week as WeeklyPlan).week_index),
    [4],
  );
  assert.deepEqual(publish.publishes[0]?.boundary, [{ week_start: "2026-08-24", plan_id: "plan-rival", revision: 1 }]);
});

test("published weeks that keep changing stop the job instead of chasing them", async () => {
  const publish = new FakePublishChannel();
  let calls = 0;
  const deps = harness({ projection: () => completed([3, 4]) }).deps;
  deps.publish = publish;
  deps.projection = async () => {
    calls += 1;
    publish.rows.push(row(calls === 1 ? "2026-08-24" : "2026-08-31", `plan-${calls}`));
    return completed([3, 4]);
  };
  await assert.rejects(createRollingJobHandler(deps, NOW)(rollingJob(scopeOf()), heartbeat), (error: unknown) => {
    assert.equal(permanentCode(error), "rolling_state_changed");
    assert.match(String(error), /kept changing/);
    return true;
  });
  assert.equal(calls, 2);
  assert.equal(publish.publishes.length, 0);
});

test("losing the insert race reads the concurrent result back instead of claiming delivery", async () => {
  const h = harness({
    projection: () => completed([3, 4]),
  });
  h.publish.outcome = async () => {
    h.publish.rows.push(row("2026-08-24", "plan-rival"), row("2026-08-31", "plan-rival"));
    return { kind: "exists", weekStart: "2026-08-24", planId: "plan-rival", revision: 1 };
  };
  const result = parse(await createRollingJobHandler(h.deps, NOW)(h.job, heartbeat));
  assert.equal(result.decision, "no_op");
  assert.equal(result.publish_verified, undefined);
  assert.deepEqual(
    result.weekly_weeks.map((week: { plan_id: string }) => week.plan_id),
    ["plan-rival", "plan-rival"],
  );

  const partial = harness({ projection: () => completed([3, 4]) });
  partial.publish.outcome = async () => ({ kind: "exists", weekStart: "2026-08-24", planId: "plan-rival", revision: 1 });
  await assert.rejects(createRollingJobHandler(partial.deps, NOW)(partial.job, heartbeat), (error: unknown) => {
    assert.equal(permanentCode(error), "rolling_state_changed");
    assert.match(String(error), /2026-08-31/);
    return true;
  });
});

test("a 201 without the handshake is reported as unverified and described from the read-back", async () => {
  const h = harness({ projection: () => completed([3, 4]) });
  h.publish.outcome = async (input) => {
    const weeks = (input.weeks as WeeklyPlan[]).map((week) => row(week.week_name.slice(0, 10), "plan-stored"));
    h.publish.rows.push(...weeks);
    return { kind: "unverified", weeks: [] };
  };
  const result = parse(await createRollingJobHandler(h.deps, NOW)(h.job, heartbeat));
  assert.equal(result.decision, "completed");
  assert.equal(result.publish_verified, false);
  assert.deepEqual(result.weekly_weeks, [
    { week_start: "2026-08-24", plan_id: "plan-stored", revision: 1, replaced: false },
    { week_start: "2026-08-31", plan_id: "plan-stored", revision: 1, replaced: false },
  ]);
});

test("a receipt that disagrees with the stored weeks is not reported as delivered", async () => {
  const h = harness({ projection: () => completed([3, 4]) });
  h.publish.outcome = async (input) => {
    h.publish.rows.push(row("2026-08-24", "plan-stored", 7), row("2026-08-31", "plan-stored", 7));
    return {
      kind: "applied",
      weeks: (input.weeks as WeeklyPlan[]).map((week) => ({ week_start: week.week_name.slice(0, 10), plan_id: "plan-stored", revision: 1, replaced: false })),
    };
  };
  await assert.rejects(createRollingJobHandler(h.deps, NOW)(h.job, heartbeat), (error: unknown) => {
    assert.equal(permanentCode(error), "rolling_state_changed");
    assert.match(String(error), /receipt does not match/);
    return true;
  });
});

test("a publish rejected because the run no longer owns the job abandons it silently", async () => {
  const store = new FakePlanJobStore();
  const superseded = rollingJob(scopeOf(), { attempts: 2, status: "running" });
  await store.create(superseded);
  const h = harness({
    projection: () => completed([3, 4]),
    jobs: { get: (jobId) => store.get(jobId) },
    job: { jobId: superseded.jobId },
  });
  h.publish.outcome = async () => {
    throw new RollingPublishRejectedError("rolling_job_mismatch");
  };
  const handler = createRollingJobHandler(h.deps, NOW);
  const result = await handler(h.job, heartbeat);
  assert.deepEqual(result, { result: "", abandoned: true });

  const dispatcher = new PlanJobDispatcher(
    store,
    new Map([["generate_rolling_block", handler]]),
    new FakePublisher(),
    { maxAttempts: 2, baseBackoffMs: 10, maxBackoffMs: 20 },
    { now: NOW },
  );
  await dispatcher.dispatch({ jobId: superseded.jobId, userId: USER_ID }).catch(() => undefined);
  const stored = store.rows.get(superseded.jobId);
  assert.ok(stored);
  assert.equal(stored.status, "running", "the current holder keeps the job");
  assert.equal(stored.attempts, 2);
});

test("a publish rejected while the run still owns the job fails with the stable state code", async () => {
  const h = harness({ projection: () => completed([3, 4]) });
  h.publish.outcome = async () => {
    throw new RollingPublishRejectedError("rolling_scope_violation");
  };
  await assert.rejects(createRollingJobHandler(h.deps, NOW)(h.job, heartbeat), (error: unknown) => permanentCode(error) === "rolling_state_changed");

  const unsupported = harness({ projection: () => completed([3, 4]) });
  unsupported.publish.outcome = async () => {
    throw new RollingPublishRejectedError("rolling_guard_unsupported");
  };
  await assert.rejects(
    createRollingJobHandler(unsupported.deps, NOW)(unsupported.job, heartbeat),
    (error: unknown) => permanentCode(error) === "rolling_publish_unsupported",
  );

  const dayMoved = harness({ projection: () => completed([3, 4]) });
  dayMoved.publish.outcome = async () => {
    throw new RollingPublishRejectedError("rolling_day_changed");
  };
  await assert.rejects(
    createRollingJobHandler(dayMoved.deps, NOW)(dayMoved.job, heartbeat),
    (error: unknown) => permanentCode(error) === "rolling_state_changed",
  );
});

test("a publish refused by a plan state change is recomputed once on the same day and scope", async () => {
  let attempts = 0;
  const h = harness({ projection: () => completed([3, 4]) });
  h.publish.outcome = async () => {
    attempts += 1;
    if (attempts === 1) throw new RollingPublishRejectedError("rolling_state_changed");
    h.publish.rows.push(row("2026-08-24", "plan-own"), row("2026-08-31", "plan-own"));
    return {
      kind: "applied",
      weeks: [
        { week_start: "2026-08-24", plan_id: "plan-own", revision: 1, replaced: false },
        { week_start: "2026-08-31", plan_id: "plan-own", revision: 1, replaced: false },
      ],
    };
  };
  const result = parse(await createRollingJobHandler(h.deps, NOW)(h.job, heartbeat));
  assert.equal(result.decision, "completed");
  assert.equal(result.publish_verified, true);
  assert.equal(h.observed.length, 2, "the schedule is rebuilt from fresh reads before the second write");
  assert.equal(attempts, 2);

  const stubborn = harness({ projection: () => completed([3, 4]) });
  stubborn.publish.outcome = async () => {
    throw new RollingPublishRejectedError("rolling_state_changed");
  };
  await assert.rejects(createRollingJobHandler(stubborn.deps, NOW)(stubborn.job, heartbeat), (error: unknown) => {
    assert.equal(permanentCode(error), "rolling_state_changed");
    return true;
  });
  assert.equal(stubborn.publish.publishes.length, 2, "never more than one recomputation");
});

test("kernel outcomes map to stable codes and temporary evidence faults stay retryable", async () => {
  const cases: Array<[RollingOutcome, string | null]> = [
    [{ decision: "infeasible", reason: "取数失败", failedChecks: [{ id: "context_unavailable", detail: "timeout" }] }, null],
    [{ decision: "infeasible", reason: "无能力", failedChecks: [{ id: "no_current_capability_vdot", detail: "as_of" }] }, "rolling_evidence_missing"],
    [{ decision: "infeasible", reason: "门未过", failedChecks: [{ id: "acwr", detail: "1.6 > 1.3" }] }, "rolling_schedule_conflict"],
    [{ decision: "infeasible", reason: "必须交付", failedChecks: [{ id: "rolling_schedule_conflict", detail: "第 3 周" }] }, "rolling_schedule_conflict"],
    [{ decision: "infeasible", reason: "跨日", failedChecks: [{ id: "rolling_day_changed", detail: "2026-08-20" }] }, "rolling_state_changed"],
  ];
  for (const [outcome, code] of cases) {
    const h = harness({ projection: () => outcome });
    await assert.rejects(createRollingJobHandler(h.deps, NOW)(h.job, heartbeat), (error: unknown) => {
      assert.equal(permanentCode(error), code, JSON.stringify(outcome));
      return true;
    });
    assert.equal(h.publish.publishes.length, 0);
  }
});

test("the Shanghai day is checked again right before publication", async () => {
  let clock = NOW();
  const h = harness({ projection: () => completed([3, 4]) });
  h.deps.projection = async () => {
    clock = new Date("2026-08-20T00:00:30+08:00");
    return completed([3, 4]);
  };
  await assert.rejects(createRollingJobHandler(h.deps, () => clock)(h.job, heartbeat), (error: unknown) => {
    assert.equal(permanentCode(error), "rolling_state_changed");
    assert.match(String(error), /before publication/);
    return true;
  });
  assert.equal(h.publish.publishes.length, 0);
});

test("a no_op projection reads the targets back and writes nothing", async () => {
  const h = harness({ rows: [row("2026-08-24", "plan-w3")], projection: () => ({ decision: "no_op", reason: "冻结周集合均已生效" }) });
  const result = parse(await createRollingJobHandler(h.deps, NOW)(h.job, heartbeat));
  assert.equal(result.decision, "no_op");
  assert.equal(result.reason, "冻结周集合均已生效");
  assert.deepEqual(result.weekly_weeks, [{ week_start: "2026-08-24", plan_id: "plan-w3", revision: 1 }]);
  assert.equal(h.publish.publishes.length, 0);
});

test("a handler that abandons its run leaves the dispatcher transitions untouched", async () => {
  const store = new FakePlanJobStore();
  await store.create(FakePlanJobStore.fixture({ jobType: "generate_rolling_block" }));
  const handler: Handler = async () => ({ result: "", abandoned: true });
  const dispatcher = new PlanJobDispatcher(
    store,
    new Map([["generate_rolling_block", handler]]),
    new FakePublisher(),
    { maxAttempts: 2, baseBackoffMs: 10, maxBackoffMs: 20 },
    { now: NOW },
  );
  await dispatcher.dispatch({ jobId: "job-1", userId: "user-1" });
  const stored = store.rows.get("job-1");
  assert.ok(stored);
  assert.equal(stored.status, "running");
  assert.equal(store.transitions.length, 1, "only the claim was written");
});

test("a dose-only conflict consumes the same retry budget as a concurrent week", async () => {
  const h = harness({ projection: () => completed([3, 4]) });
  let reads = 0;
  h.publish.rollingInputs = async () => String(++reads);
  await assert.rejects(createRollingJobHandler(h.deps, NOW)(h.job, heartbeat), (e: unknown) => permanentCode(e) === "rolling_state_changed");
  assert.equal(h.observed.length, 2);
  assert.equal(h.publish.publishes.length, 0);
});

test("a lost write response only reads back and cannot claim delivery", async () => {
  const h = harness({ projection: () => completed([3, 4]) });
  h.publish.outcome = async () => {
    h.publish.rows.push(...["2026-08-24", "2026-08-31"].map((d) => ({ ...row(d, "stored-" + d), materialized: true })));
    throw new Error("connection lost");
  };
  const result = parse(await createRollingJobHandler(h.deps, NOW)(h.job, heartbeat));
  assert.equal(result.decision, "no_op");
  assert.equal(h.publish.publishes.length, 1);
});

test("S4 a prefix created between final read and POST triggers one suffix-only pass", async () => {
  const h = harness({ projection: () => completed([3, 4]) });
  const apply = h.publish.outcome;
  h.publish.outcome = async (input) => {
    if (h.publish.publishes.length === 1) {
      h.publish.rows.push({ ...row("2026-08-24", "other"), materialized: true });
      return { kind: "exists", weekStart: "2026-08-24", planId: "other", revision: 1 };
    }
    return apply(input);
  };
  const result = parse(await createRollingJobHandler(h.deps, NOW)(h.job, heartbeat));
  assert.deepEqual(
    h.publish.publishes.map((b) => b.weeks.map((w) => (w as WeeklyPlan).week_index)),
    [[3, 4], [4]],
  );
  assert.deepEqual(
    result.weekly_weeks.map((w: { week_start: string }) => w.week_start),
    ["2026-08-31"],
  );
});

test("S4 a rival suffix does not grant permission to backfill a hole", async () => {
  const h = harness({ projection: () => completed([3, 4]) });
  h.publish.outcome = async () => {
    h.publish.rows.push({ ...row("2026-08-31", "other"), materialized: true });
    return { kind: "exists", weekStart: "2026-08-31", planId: "other", revision: 1 };
  };
  const result = parse(await createRollingJobHandler(h.deps, NOW)(h.job, heartbeat));
  assert.equal(result.decision, "no_op");
  assert.equal(h.publish.publishes.length, 1);
});

test("real projection after a competing prefix consumes all seven published days once", async () => {
  const { FrozenMasterPlanContextProvider, runRollingProjection } = await import("@stride/coach-agent");
  const { createAssessmentSnapshot } = await import("@stride/coach-agent/test-fixtures");
  const runs = Array.from({ length: 190 }, (_, i) => addDays(DAY, i - 189))
    .filter((d) => new Date(d).getUTCDay() !== 0)
    .map((d) => ({
      labelId: d,
      date: new Date(d),
      shanghaiDay: d,
      name: "easy",
      sport: "run",
      distanceM: 80000 / 6,
      durationS: 4000,
      strideDose: 66,
      strideSessionClass: "easy",
      algorithmVersion: 2,
      loadCoverage: "complete",
    }));
  let state = { acute: 74, chronic: 90 };
  const advance = (dose: number) => {
    state = { acute: state.acute + (1 - Math.exp(-1 / 7)) * (dose - state.acute), chronic: state.chronic + (1 - Math.exp(-1 / 42)) * (dose - state.chronic) };
  };
  const loads = Array.from({ length: 31 }, (_, i) => {
    const date = addDays(DAY, i - 30),
      trainingDose = runs.some((a) => a.shanghaiDay === date) ? 66 : 0;
    advance(trainingDose);
    return {
      date,
      trainingDose,
      acuteLoad: state.acute,
      chronicLoad: state.chronic,
      form: 0,
      loadRatio: 1,
      coverageStatus: trainingDose ? "complete" : "rest_confirmed",
      algorithmVersion: 2,
    };
  });
  const h = harness({ projection: () => completed([3, 4]) });
  const current = createTestWeeklyPlanDoc(2);
  const docs = new Map<string, unknown>([["2026-08-17", current]]);
  h.deps.contextProvider = Object.assign(new FrozenMasterPlanContextProvider(createAssessmentSnapshot(), runs), {
    loadRollingFacts: async () => ({ activities: runs, loads }),
  });
  h.deps.weeklyDocs.getWeeklyPlan = async (_uid, start) => (docs.get(start) as WeeklyPlan) ?? null;
  h.deps.models.contentModel.invoke = async () => {
    throw new Error("offline");
  };
  const seeds: number[] = [];
  h.deps.projection = async (deps, input) => {
    const outcome = await runRollingProjection(deps, input);
    if (outcome.decision === "completed") seeds.push(outcome.scheduled.loadMeta.seed.acute);
    return outcome;
  };
  const apply = h.publish.outcome;
  h.publish.outcome = async (input) => {
    if (h.publish.publishes.length === 1) {
      const first = input.weeks[0] as WeeklyPlan;
      docs.set("2026-08-24", first);
      h.publish.rows.push({ ...row("2026-08-24", "other"), materialized: true });
      return { kind: "exists", weekStart: "2026-08-24", planId: "other", revision: 1 };
    }
    return apply(input);
  };
  await createRollingJobHandler(h.deps, NOW)(h.job, heartbeat);
  for (let i = 1; i <= 11; i++) {
    const d = addDays(DAY, i);
    const doc = docs.get(i < 5 ? "2026-08-17" : "2026-08-24") as WeeklyPlan;
    advance(doc.sessions.filter((s) => s.date === d && s.kind === "run").reduce((sum, s) => sum + s.estimated_dose!, 0));
  }
  assert.deepEqual(
    h.publish.publishes.map((p) => p.weeks.length),
    [2, 1],
  );
  assert.equal(seeds.length, 2);
  assert.ok(Math.abs(seeds[1]! - state.acute) < 1e-6, JSON.stringify({ seeds, state }));
});

test("W0 selects W1 by its frozen start and locks the prior season boundary", async () => {
  const day = "2026-08-05",
    start = "2026-08-10";
  const scope = scopeOf({ day, start_week: 1, end_week: 1, week_starts: [start], targets: [start], earliest_date: "2026-08-06" });
  const h = harness({ scope, rows: [row("2026-08-03", "old-week", 2, "prior-season")], projection: () => completed([1]) });
  const read = h.deps.masterPlans.getMasterPlanMetadataForDate;
  h.deps.masterPlans.getMasterPlanMetadataForDate = async (u, d) => (d === start ? read(u, d) : null);
  const asOf = day + "T10:00:00+08:00";
  h.job.inputJson = JSON.stringify({ ...JSON.parse(h.job.inputJson), as_of: asOf });
  await createRollingJobHandler(h.deps, () => new Date(asOf))(h.job, heartbeat);
  assert.deepEqual(h.publish.publishes[0]!.boundary, [{ week_start: "2026-08-03", plan_id: "old-week", revision: 2 }]);
});

test("the scoped worker passes only recorded activation times and same-season materialized history", async () => {
  for (const createdAt of [undefined, new Date("2026-08-08T00:00Z")]) {
    const h = harness({ rows: [{ ...row("2026-08-10", "published"), created_at: "2026-08-09T01:00Z" }], projection: () => completed([3, 4]) });
    const read = h.deps.masterPlans.getMasterPlanMetadataForDate;
    h.deps.masterPlans.getMasterPlanMetadataForDate = async (u, d) => ({ ...(await read(u, d))!, ...(createdAt ? { createdAt } : {}) });
    await createRollingJobHandler(h.deps, NOW)(h.job, heartbeat);
    assert.equal(h.observed[0]!.scope!.activeSince, createdAt?.getTime());
    assert.deepEqual(h.observed[0]!.scope!.historicalWeeks, createdAt ? [{ monday: "2026-08-10", since: Date.parse("2026-08-09T01:00Z") }] : undefined);
  }
});

test("a predecessor removed after enqueue cannot be silently bypassed by the worker", async () => {
  const h = harness({ rows: [{ ...row("2026-08-10", "prior"), broken_predecessor: true }], projection: () => completed([3, 4]) });
  await assert.rejects(createRollingJobHandler(h.deps, NOW)(h.job, heartbeat), (e: unknown) => permanentCode(e) === "rolling_state_changed");
  assert.equal(h.observed.length, 0);
  assert.equal(h.publish.publishes.length, 0);
});
