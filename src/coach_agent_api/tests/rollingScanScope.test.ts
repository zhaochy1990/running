import assert from "node:assert/strict";
import test from "node:test";
import { masterPlanToContent } from "@stride/coach-agent";
import { createTestCompletedOutcomeV3 } from "@stride/coach-agent/test-fixtures";
import type { InjuryStateRow, WeeklyPlanWeekRow } from "@stride/coach-agent-worker";
import { createRollingScanRunner, judgeUserScan, type RollingScanStore, type ScanPlanRef } from "../src/coach/rollingScan.js";

const USER_ID = "f10bc353-01ab-4db1-af9f-d9305ea9a532";
const ROW_PLAN_ID = "11111111-2222-3333-4444-555555555555";
const MASTER_ID = "99999999-8888-7777-6666-555555555555";

function scanPlan(options: { blocks?: Array<[number, number]>; unavailableDays?: string[]; revision?: number } = {}): ScanPlanRef {
  const { artifact } = createTestCompletedOutcomeV3({ totalWeeks: 10 });
  const content = masterPlanToContent(artifact.plan, ROW_PLAN_ID, {
    weekly_run_days_max: 6,
    available_training_windows: [],
    unavailable_days: (options.unavailableDays ?? []) as never,
    max_session_duration_min: 150,
    allows_double_sessions: false,
  });
  Object.assign(content, { master_plan_id: MASTER_ID, policy: artifact.policy, anchor: artifact.anchor });
  const blocks = options.blocks ?? [[1, 10]];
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
  return { userId: USER_ID, planId: ROW_PLAN_ID, revision: options.revision ?? 4, content };
}

function decisionOf(plan: ScanPlanRef, asOf: string, weeklyRows: WeeklyPlanWeekRow[] = []) {
  return judgeUserScan({ plan, context: { weeklyRows, eventWeekDoc: null, eventWeekActivities: [] }, asOf });
}

function rollingAction(decision: ReturnType<typeof decisionOf>) {
  const action = decision.actions.find((candidate) => candidate.kind === "rolling");
  assert.ok(action && action.kind === "rolling", "a rolling action is expected");
  return action;
}

test("a boundary scan freezes the next block with scan origin and tomorrow as the earliest publishable date", () => {
  const decision = decisionOf(scanPlan(), "2026-09-14T21:00:00.000+08:00",[{week_start:"2026-09-14",master_plan_id:MASTER_ID,revision:1}]);
  const action = rollingAction(decision);
  assert.equal(action.idempotencyKey, `rolling:${USER_ID}:${MASTER_ID}:7:20260914`);
  assert.deepEqual(action.input.scope, {
    protocol: 1,
    kind: "block",
    origin: "scan",
    day: "2026-09-14",
    master_row_id:ROW_PLAN_ID,master_revision: 4,
    start_week: 7,
    end_week: 10,
    earliest_date: "2026-09-15",
    week_starts: ["2026-09-21", "2026-09-28", "2026-10-05", "2026-10-12"],
    targets: ["2026-09-21", "2026-09-28", "2026-10-05", "2026-10-12"],
    omittable: [],
  });
  assert.equal(action.input.master_plan_id, MASTER_ID);
});

test("a catch-up scan marks a current week without remaining days as omittable", () => {
  const sunday = decisionOf(scanPlan(), "2026-10-04T00:10:00.000+08:00");
  assert.deepEqual([sunday.rollingWindow?.mode, sunday.rollingWindow?.startWeek, sunday.rollingWindow?.endWeek], ["catch_up", 8, 10]);
  assert.deepEqual(rollingAction(sunday).input.scope.omittable, ["2026-09-28"]);

  const saturday = decisionOf(scanPlan(), "2026-10-03T00:10:00.000+08:00");
  assert.deepEqual(rollingAction(saturday).input.scope.omittable, ["2026-09-28"], "only the worker may prove that the remaining Sunday cannot complete the week");

  const closedWeekend = decisionOf(scanPlan({ unavailableDays: ["saturday", "sunday"] }), "2026-10-03T00:10:00.000+08:00");
  assert.deepEqual(rollingAction(closedWeekend).input.scope.omittable, ["2026-09-28"]);
  assert.equal(rollingAction(closedWeekend).input.scope.earliest_date, "2026-10-04");
});

test("a scan whose whole window has passed creates nothing and says why", () => {
  const decision = decisionOf(
    scanPlan({
      blocks: [
        [1, 4],
        [5, 8],
        [9, 10],
      ],
    }),
    "2026-10-04T00:10:00.000+08:00",
  );
  assert.equal(decision.rollingWindow, null);
  assert.equal(decision.actions.some((action) => action.kind === "rolling"), false);
  assert.match(decision.rollingNote, /第 8-8 周的可排日期已全部过去/);
});

test("the scan runner hands the frozen scope to the enqueuer inside the job input", async () => {
  const plan = scanPlan();
  const enqueued: Array<{ jobType: string; inputJson: string; idempotencyKey: string }> = [];
  const store: RollingScanStore = {
    listActiveMasterPlans: async () => [plan],
    getWeeklyPlan: async () => null,
    getActivitiesByDateRange: async () => [],
  };
  const weeklyPlans = {
    listWeeklyPlanWeeks: async (): Promise<WeeklyPlanWeekRow[]> => [],
    getInjuryState: async (): Promise<InjuryStateRow | null> => null,
  };
  const runner = createRollingScanRunner({
    store,
    weeklyPlans,
    enqueue: async (input) => {
      enqueued.push({ jobType: input.jobType, inputJson: input.inputJson, idempotencyKey: input.idempotencyKey });
      return "published";
    },
  });
  const summary = await runner.runRollingScan({ asOf: "2026-09-14T21:00:00.000+08:00" });
  assert.equal(summary.rolling_enqueued, 1);
  const job = enqueued.find((call) => call.jobType === "generate_rolling_block");
  assert.ok(job);
  const input = JSON.parse(job.inputJson) as { scope: { kind: string; origin: string; targets: string[] } };
  assert.deepEqual([input.scope.kind, input.scope.origin, input.scope.targets.length], ["block", "scan", 5]);
});

test("a snapshot alone cannot advance the cursor, and the scan can only reserve an unelapsed Monday slot",()=>{
 const plan=scanPlan();
 Object.assign(plan.content.availability as object,{available_training_windows:[{day:"monday",start_time:"05:45",end_time:"07:00"}]});
 const early=decisionOf(plan,"2026-09-14T00:00:00+08:00");
 assert.equal(early.lastGeneratedWeek,0);
 assert.equal(rollingAction(early).input.scope.start_week,6);
 assert.equal(rollingAction(early).input.scope.earliest_date,"2026-09-14");
 assert.equal(rollingAction(decisionOf(plan,"2026-09-14T06:00:00+08:00")).input.scope.earliest_date,"2026-09-15");
});

test("scan after verified W8 omission resumes at W10 without filling W7",()=>{
 const plan=scanPlan({blocks:[[1,4],[5,8],[9,10]]});
 const rows=[{week_start:"2026-09-14",master_plan_id:MASTER_ID,revision:1,materialized:true},{week_start:"2026-10-05",master_plan_id:MASTER_ID,revision:1,materialized:true,omitted_previous:true,catch_up_start:true}];
 const day="2026-10-05T10:00:00+08:00";
 assert.deepEqual(rollingAction(decisionOf(plan,day,rows)).input.scope.targets,["2026-10-12"]);
 rows[1]!.catch_up_start=false;
 assert.equal(decisionOf(plan,day,rows).rollingWindow,null);
});
