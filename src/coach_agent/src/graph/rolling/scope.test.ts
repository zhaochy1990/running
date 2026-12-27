import assert from "node:assert/strict";
import { test } from "node:test";
import { addDays, type LoadPlan, MasterPlanV3Schema, RACE_DISTANCES_M, type WeeklyPlan } from "@stride/contract";
import { masterPlanToContent } from "../../agents/training/content.js";
import { FrozenMasterPlanContextProvider } from "../master_plan/context.js";
import { projectZones } from "../master_plan/phasing/content/project.js";
import { advancePmc } from "../master_plan/phasing/content/schedule/scheduler.js";
import { tableFallback } from "../master_plan/phasing/fallback.js";
import { validateLoad } from "../master_plan/phasing/load/gates.js";
import { makeEvidence } from "../master_plan/phasing/testSupport.js";
import { createAssessmentSnapshot, createTestCompletedOutcomeV3, createTestWeeklyPlanDoc } from "../master_plan/testFixtures.js";
import { type RollingFacts, seasonPeak, verifyRollingFacts } from "./facts.js";
import { prePlanSeedKm, runRollingProjection } from "./projection.js";
import { mondayOfWeek, mondaySlotOpen, type RollingProjectionScope, scopedPublishableDocs, scopedRollingWindow, weekIndexAt } from "./scope.js";
import { fromStoredContent } from "./storedContent.js";

function must<T>(value: T | null | undefined, label: string): T {
  assert.ok(value !== null && value !== undefined, `${label} must exist`);
  return value as T;
}

const START_DATE = "2026-08-10";
const TOTAL_WEEKS = 18;
const FINAL_QUALITY_WEEK = 13;
const SECONDS_OF = (time: string): number => {
  const [h, m, s] = time.split(":").map(Number);
  return (h ?? 0) * 3600 + (m ?? 0) * 60 + (s ?? 0);
};
const blockOf = (skeleton: LoadPlan) => ({
  raceWeek: skeleton.weeks.find((week) => week.role === "race")?.week ?? skeleton.weeks.at(-1)?.week ?? 0,
  nextBlockOf: (week: number) => {
    const row = skeleton.weeks.find((candidate) => candidate.week === week);
    if (row === undefined) return null;
    if (row.canonical === "final_quality") {
      return { startWeek: week, endWeek: skeleton.weeks.find((candidate) => candidate.role === "race")?.week ?? week };
    }
    const block = skeleton.blocks.find((candidate) => week >= candidate.start_week && week <= candidate.end_week);
    return { startWeek: week, endWeek: Math.min(block?.end_week ?? week, TOTAL_WEEKS) };
  },
});

function storedPlan(unavailableDays: Array<"thursday" | "saturday"> = ["thursday"], targetTime = "2:50:00") {
  const { artifact } = createTestCompletedOutcomeV3({ totalWeeks: TOTAL_WEEKS });
  const foundation = must(artifact.policy.phases[0], "foundation phase");
  const policy = {
    ...artifact.policy,
    phases: [
      { ...foundation, end_week: FINAL_QUALITY_WEEK - 1 },
      {
        ...foundation,
        canonical: "final_quality" as const,
        name: "专项期",
        start_week: FINAL_QUALITY_WEEK,
        end_week: TOTAL_WEEKS,
        primary_goal: "race_specificity" as const,
        block_mode: "plateau" as const,
      },
    ],
    taper_weeks: 3,
    volume_bands: [
      { phase: foundation.name, weekly_km_min: 60, weekly_km_max: 90 },
      { phase: "专项期", weekly_km_min: 70, weekly_km_max: 100 },
    ],
  };
  const content = masterPlanToContent(
    { ...artifact.plan, goal: { ...artifact.plan.goal, race_date: addDays(artifact.plan.start_date, TOTAL_WEEKS * 7 - 1), target_time: targetTime } },
    "goal-test",
    {
      weekly_run_days_max: 6,
      available_training_windows: [],
      unavailable_days: unavailableDays,
      max_session_duration_min: 150,
      allows_double_sessions: false,
    },
  );
  Object.assign(content, { policy, skeleton: artifact.skeleton, anchor: artifact.anchor });
  assert.equal(MasterPlanV3Schema.shape.availability.safeParse(content.availability).success, true);
  return {
    master: fromStoredContent({
      content: JSON.parse(JSON.stringify(content)) as Record<string, unknown>,
      masterPlanId: "plan-test",
      lastGeneratedWeek: FINAL_QUALITY_WEEK - 1,
    }),
    skeleton: artifact.skeleton,
  };
}

function stableActivities() {
  return Array.from({ length: 28 + TOTAL_WEEKS }, (_, index) =>
    Array.from({ length: 6 }, (_, day) => ({
      shanghaiDay: addDays(START_DATE, (index - 28) * 7 + day),
      name: "稳定有氧训练",
      sport: "run",
      distanceM: 80000 / 6,
      strideSessionClass: "easy",
      durationS: 4000,
    })),
  ).flat();
}

function deterministicDeps(existingWeeklyDoc?: (weekStart: string) => Promise<WeeklyPlan | null>, restFrom?: string) {
  const modelCalls: number[] = [];
  const modelRows: { qualitySessions: number; qualityFamily: string }[] = [];
  return {
    modelCalls,
    modelRows,
    deps: {
      contextProvider: Object.assign(new FrozenMasterPlanContextProvider(createAssessmentSnapshot(), stableActivities()), {
        async loadRollingFacts(_id: string, start: string, end: string, _fixedThrough?: string): Promise<RollingFacts> {
          const activities = stableActivities()
            .filter((a) => a.shanghaiDay >= start && a.shanghaiDay <= end && (!restFrom || a.shanghaiDay < restFrom))
            .map((a) => ({
              ...a,
              labelId: a.shanghaiDay,
              date: new Date(a.shanghaiDay),
              strideDose: 66,
              algorithmVersion: 2,
              calibrationId: null,
              loadCoverage: "complete",
            }));
          const loads = Array.from({ length: 35 }, (_, i) => {
            const date = addDays(end, -i);
            const run = activities.some((a) => a.shanghaiDay === date);
            return {
              date,
              trainingDose: run ? 66 : 0,
              coverageStatus: run ? "complete" : "rest_confirmed",
              algorithmVersion: 2,
              calibrationId: null,
              acuteLoad: 74,
              chronicLoad: 68,
              form: -6,
              loadRatio: 1.09,
            };
          });
          let pmc = { acute: 74, chronic: 90 };
          for (const load of [...loads].reverse()) {
            pmc = advancePmc(pmc, load.trainingDose);
            load.acuteLoad = pmc.acute;
            load.chronicLoad = pmc.chronic;
          }
          return { activities, loads, fixed: [] };
        },
      }),
      models: {
        phasingModel: {
          invoke: async () => {
            throw new Error("滚动不重跑 L2");
          },
        },
        contentModel: {
          invoke: async (input: { rows: Array<{ week: number; qualitySessions: number; qualityFamily: string }> }) => {
            modelRows.push(...input.rows);
            modelCalls.push(...input.rows.map((row) => row.week));
            throw new Error("使用既有确定性模板兜底");
          },
        },
      },
      existingWeeklyDoc: existingWeeklyDoc ?? (async () => null),
    },
  };
}

function scopeOf(overrides: Partial<RollingProjectionScope> = {}): RollingProjectionScope {
  return {
    kind: "block",
    day: "2026-10-28",
    earliestDate: "2026-10-29",
    weekStarts: ["2026-11-02", "2026-11-09", "2026-11-16", "2026-11-23", "2026-11-30", "2026-12-07"],
    targets: ["2026-11-02", "2026-11-09", "2026-11-16", "2026-11-23", "2026-11-30", "2026-12-07"],
    omittable: [],
    fixedWeeks: [],
    ...overrides,
  };
}

const runScoped = (
  master: ReturnType<typeof storedPlan>["master"],
  deps: ReturnType<typeof deterministicDeps>["deps"],
  scope: RollingProjectionScope,
  asOf = `${scope.day}T10:00:00+08:00`,
) => runRollingProjection(deps, { userId: "athlete-test", master, asOf, scope });

const runDates = (doc: WeeklyPlan): string[] => doc.sessions.filter((session) => session.kind === "run").map((session) => session.date);

test("weekIndexAt maps plan Mondays to week numbers and rejects anything else", () => {
  assert.equal(weekIndexAt(START_DATE, START_DATE), 1);
  assert.equal(weekIndexAt(START_DATE, "2026-11-02"), 13);
  assert.equal(weekIndexAt(START_DATE, "2026-11-03"), null);
  assert.equal(weekIndexAt(START_DATE, "2026-08-03"), 0);
  assert.equal(weekIndexAt(START_DATE, "not-a-date"), null);
  assert.equal(mondayOfWeek(START_DATE, 13), "2026-11-02");
});

test("a block scope freezes the window instead of deriving it from the published cursor", () => {
  const { skeleton } = storedPlan();
  const args = { planStartMonday: START_DATE, totalWeeks: TOTAL_WEEKS, ...blockOf(skeleton) };
  const whole = scopedRollingWindow({ ...args, scope: scopeOf(), currentWeek: 12 });
  assert.equal(whole.kind, "window");
  if (whole.kind !== "window") return;
  assert.deepEqual([whole.window.startWeek, whole.window.endWeek, whole.window.mode], [13, 18, "boundary"]);
  assert.deepEqual(whole.contextWeeks, [13, 14, 15, 16, 17, 18]);
  assert.deepEqual(whole.openTargets, [13, 14, 15, 16, 17, 18]);

  const partlyFixed = scopedRollingWindow({ ...args, scope: scopeOf({ fixedWeeks: ["2026-11-02"] }), currentWeek: 12 });
  assert.equal(partlyFixed.kind, "window");
  if (partlyFixed.kind !== "window") return;
  assert.deepEqual([partlyFixed.window.startWeek, partlyFixed.window.endWeek, ...partlyFixed.openTargets], [14, 18, 14, 15, 16, 17, 18]);

  assert.deepEqual(scopedRollingWindow({ ...args, scope: scopeOf({ fixedWeeks: scopeOf().targets }), currentWeek: 12 }), {
    kind: "no_op",
    reason: "冻结周集合均已生效，没有需要发布的周",
  });

  const behind = scopedRollingWindow({
    ...args,
    scope: scopeOf({ weekStarts: ["2026-10-26", "2026-11-02"], targets: ["2026-10-26", "2026-11-02"] }),
    currentWeek: 12,
  });
  assert.equal(behind.kind === "window" && behind.window.mode, "catch_up");

  for (const [label, scope] of [
    ["non-Monday", scopeOf({ weekStarts: ["2026-11-03"], targets: ["2026-11-03"] })],
    ["beyond the plan", scopeOf({ weekStarts: ["2026-12-21"], targets: ["2026-12-21"] })],
    ["target outside the frozen weeks", scopeOf({ targets: ["2026-10-26"] })],
    ["omittable outside the targets", scopeOf({ omittable: ["2026-10-26"] })],
    ["fixed week that is not a target", scopeOf({ fixedWeeks: ["2026-10-26"] })],
  ] as const) {
    const decision = scopedRollingWindow({ ...args, scope, currentWeek: 12 });
    assert.equal(decision.kind, "invalid", label);
    if (decision.kind === "invalid") assert.equal(decision.id, "rolling_scope_violation", label);
  }
});

test("a target-only scope solves the next block for verification but opens only the requested week", () => {
  const { skeleton } = storedPlan();
  const args = { planStartMonday: START_DATE, totalWeeks: TOTAL_WEEKS, ...blockOf(skeleton) };
  const target: RollingProjectionScope = {
    kind: "target_only",
    day: "2026-11-01",
    earliestDate: "2026-11-02",
    weekStarts: ["2026-11-02"],
    targets: ["2026-11-02"],
    omittable: [],
    fixedWeeks: [],
  };
  const decision = scopedRollingWindow({ ...args, scope: target, currentWeek: 12 });
  assert.equal(decision.kind, "window");
  if (decision.kind !== "window") return;
  assert.deepEqual([decision.window.startWeek, decision.window.endWeek], [13, 18]);
  assert.deepEqual(decision.openTargets, [13]);

  const plainBlock: RollingProjectionScope = {
    ...target,
    weekStarts: ["2026-08-24"],
    targets: ["2026-08-24"],
    earliestDate: "2026-08-24",
    day: "2026-08-19",
  };
  const inBlock = scopedRollingWindow({
    ...args,
    scope: plainBlock,
    currentWeek: 2,
    nextBlockOf: (week) => ({ startWeek: week, endWeek: 4 }),
  });
  assert.equal(inBlock.kind, "window");
  if (inBlock.kind !== "window") return;
  assert.deepEqual([inBlock.window.startWeek, inBlock.window.endWeek], [3, 4]);
  assert.deepEqual(inBlock.contextWeeks, [3, 4]);
  assert.deepEqual(inBlock.openTargets, [3]);

  const raceWeekRequest = scopedRollingWindow({
    ...args,
    scope: { ...target, weekStarts: ["2026-12-07"], targets: ["2026-12-07"], earliestDate: "2026-12-07", day: "2026-12-02" },
    currentWeek: 17,
  });
  assert.equal(raceWeekRequest.kind, "window");
  if (raceWeekRequest.kind === "window") assert.deepEqual([raceWeekRequest.window.startWeek, raceWeekRequest.window.endWeek], [18, 18]);

  for (const [label, scope, currentWeek] of [
    ["two weeks", { ...target, weekStarts: ["2026-11-02", "2026-11-09"] }, 12],
    ["omittable", { ...target, omittable: ["2026-11-02"] }, 12],
    ["not the next week", target, 11],
    ["the current week", plainBlock, 3],
    ["beyond the plan", { ...target, weekStarts: ["2026-12-14"], targets: ["2026-12-14"], earliestDate: "2026-12-14", day: "2026-12-09" }, 17],
  ] satisfies Array<[string, RollingProjectionScope, number]>) {
    const rejected = scopedRollingWindow({ ...args, scope, currentWeek });
    assert.equal(rejected.kind, "invalid", label);
    if (rejected.kind === "invalid") assert.equal(rejected.id, "rolling_scope_violation", label);
  }
});

test("publish set keeps open targets, reports omission and refuses a missing mandatory week", () => {
  const docs = [{ week_index: 14 }, { week_index: 15 }, { week_index: 9 }];
  const base = scopeOf({ weekStarts: ["2026-11-02", "2026-11-09"], targets: ["2026-11-02", "2026-11-09"] });
  assert.deepEqual(scopedPublishableDocs([{ week_index: 13 }, { week_index: 14 }], base, START_DATE), {
    kind: "publish",
    docs: [{ week_index: 13 }, { week_index: 14 }],
    omittedWeeks: [],
  });
  assert.deepEqual(scopedPublishableDocs(docs, base, START_DATE), {
    kind: "conflict",
    missingWeeks: [{ week: 13, monday: "2026-11-02" }],
  });
  assert.deepEqual(scopedPublishableDocs(docs, { ...base, omittable: ["2026-11-02"] }, START_DATE), {
    kind: "publish",
    docs: [{ week_index: 14 }],
    omittedWeeks: ["2026-11-02"],
  });
  assert.deepEqual(scopedPublishableDocs([], { ...base, omittable: ["2026-11-02"], fixedWeeks: ["2026-11-09"] }, START_DATE), {
    kind: "publish",
    docs: [],
    omittedWeeks: ["2026-11-02"],
  });
  assert.deepEqual(scopedPublishableDocs([{ week_index: 13 }], { ...base, fixedWeeks: ["2026-11-02"] }, START_DATE), {
    kind: "conflict",
    missingWeeks: [{ week: 14, monday: "2026-11-09" }],
  });
});

test("the rolling seed is taken from the four Mondays before the plan, each once", () => {
  const week = (weekStart: string, km: number) => ({ weekStart, km, race: false, postRace: false, gap: false, taperLike: false });
  const series = {
    weeks: [week("2026-07-13", 30), week("2026-07-20", 35), week("2026-07-27", 40), week("2026-08-03", 45), week(START_DATE, 37)],
    races: [],
    asOf: "2026-08-16",
  };
  assert.deepEqual(prePlanSeedKm(series, START_DATE), [30, 35, 40, 45]);
  assert.equal(prePlanSeedKm({ ...series, weeks: series.weeks.slice(2) }, START_DATE), null);
  assert.equal(prePlanSeedKm({ ...series, weeks: series.weeks.slice(1) }, START_DATE), null);
});

test("a frozen block scope publishes the same calendar as the cursor-derived window", async () => {
  const { master } = storedPlan();
  const scopedRun = deterministicDeps(async () => createTestWeeklyPlanDoc(12) as WeeklyPlan);
  const scoped = await runScoped(master, scopedRun.deps, scopeOf());
  assert.equal(scoped.decision, "completed", JSON.stringify(scoped));
  if (scoped.decision !== "completed") return;
  assert.deepEqual([scoped.window.startWeek, scoped.window.endWeek], [13, 18]);
  assert.deepEqual(
    scoped.weeklyDocs.map((doc) => doc.week_index),
    [13, 14, 15, 16, 17, 18],
  );
  assert.equal(scoped.omittedWeeks, undefined);
  for (const doc of scoped.weeklyDocs) {
    const monday = mondayOfWeek(START_DATE, doc.week_index ?? 0);
    assert.equal(doc.week_name.slice(0, 10), monday);
    for (const date of runDates(doc)) {
      assert.ok(date >= "2026-10-29" && date <= addDays(monday, 6), `${date} stays inside its frozen week and after the earliest publishable date`);
    }
  }
  assert.equal(scoped.audit.summary.fail, 0);

  const legacyRun = deterministicDeps(async () => createTestWeeklyPlanDoc(12) as WeeklyPlan);
  const legacy = await runRollingProjection(legacyRun.deps, { userId: "athlete-test", master, asOf: "2026-10-28T10:00:00+08:00" });
  assert.equal(legacy.decision, "completed");
  if (legacy.decision !== "completed") return;
  assert.deepEqual(
    scoped.weeklyDocs.map((doc) => runDates(doc)),
    legacy.weeklyDocs.map((doc) => runDates(doc)),
  );
  assert.deepEqual(
    scoped.weeklyDocs.map((doc) => doc.target_weekly_km_low),
    legacy.weeklyDocs.map((doc) => doc.target_weekly_km_low),
  );
});

test("a scoped run anchors pace bands at the current week instead of replaying past growth", async () => {
  const { master } = storedPlan(["thursday"], "2:25:00");
  const run = deterministicDeps(async () => createTestWeeklyPlanDoc(12) as WeeklyPlan);
  const scoped = await runScoped(master, run.deps, scopeOf());
  assert.equal(scoped.decision, "completed", JSON.stringify(scoped));
  if (scoped.decision !== "completed") return;
  const vdot = scoped.evidence.current_capability.vdot;
  assert.ok(vdot !== null);
  const targetSec = SECONDS_OF(master.race.targetTime);
  const easyBandOf = (weekCount: number, index: number) => {
    const band = projectZones(vdot, targetSec, RACE_DISTANCES_M.FM, weekCount).weeks[index]?.zones.easy;
    assert.ok(band, "projection carries the easy band");
    return band;
  };
  const easyPace = (doc: WeeklyPlan): number | null => {
    const easy = doc.sessions.find((session) => session.kind === "run" && session.spec?.type === "E");
    const spec = easy?.spec;
    const target = spec != null && "blocks" in spec ? spec.blocks[0]?.steps[0]?.target : undefined;
    return target?.kind === "pace_s_km" ? (target.low ?? null) : null;
  };
  const legacy = await runRollingProjection(run.deps, { userId: "athlete-test", master, asOf: "2026-10-28T10:00:00+08:00" });
  assert.equal(legacy.decision, "completed", JSON.stringify(legacy));
  if (legacy.decision !== "completed") return;
  const CURRENT_WEEK = 12;
  let distinguished = 0;
  for (const [index, doc] of scoped.weeklyDocs.entries()) {
    const week = doc.week_index ?? 0;
    const anchored = easyBandOf(TOTAL_WEEKS - CURRENT_WEEK + 1, week - CURRENT_WEEK);
    const replayed = easyBandOf(TOTAL_WEEKS, week - 1);
    const scopedPace = easyPace(doc);
    const legacyPace = easyPace(legacy.weeklyDocs[index] ?? doc);
    assert.ok(scopedPace !== null && legacyPace !== null, `week ${week} schedules an easy run in both runs`);
    if (scopedPace === null || legacyPace === null) continue;
    const anchoredLow = anchored[0] ?? 0;
    const anchoredHigh = anchored[1] ?? scopedPace;
    const replayedLow = replayed[0] ?? 0;
    const replayedHigh = replayed[1] ?? legacyPace;
    assert.ok(scopedPace >= anchoredLow - 1 && scopedPace <= anchoredHigh + 1, `week ${week}: scoped pace ${scopedPace} inside the anchored band ${anchored}`);
    assert.ok(legacyPace >= replayedLow - 1 && legacyPace <= replayedHigh + 1, `week ${week}: legacy pace ${legacyPace} inside the replayed band ${replayed}`);
    if (anchoredLow !== replayedLow) {
      distinguished += 1;
      assert.ok(scopedPace >= legacyPace, `week ${week}: the anchored band is never faster than the band replayed from plan start`);
    }
  }
  assert.ok(distinguished > 0, "the fixture separates the two projections");
});

test("a scope frozen on another Shanghai day stops before any generation", async () => {
  const { master } = storedPlan();
  const run = deterministicDeps();
  const outcome = await runScoped(master, run.deps, scopeOf(), "2026-10-29T00:05:00+08:00");
  assert.equal(outcome.decision, "infeasible");
  if (outcome.decision !== "infeasible") return;
  assert.equal(outcome.failedChecks[0]?.id, "rolling_day_changed");
  assert.deepEqual(run.modelCalls, []);
});

test("an omittable residual week is left out when nothing publishable remains in it", async () => {
  const { master } = storedPlan(["thursday", "saturday"]);
  const run = deterministicDeps();
  const sunday = "2026-11-08";
  const scope = scopeOf({
    day: sunday,
    earliestDate: "2026-11-09",
    weekStarts: ["2026-11-02", "2026-11-09"],
    targets: ["2026-11-02", "2026-11-09"],
    omittable: ["2026-11-02"],
  });
  const outcome = await runScoped(master, run.deps, scope);
  assert.equal(outcome.decision, "completed", JSON.stringify(outcome));
  if (outcome.decision !== "completed") return;
  assert.equal(outcome.window.mode, "catch_up");
  assert.deepEqual(
    outcome.weeklyDocs.map((doc) => doc.week_index),
    [14],
  );
  assert.deepEqual(outcome.omittedWeeks, ["2026-11-02"]);
  assert.ok(runDates(outcome.weeklyDocs[0]!).every((date) => date >= "2026-11-09"));

  const mandatory = deterministicDeps();
  const conflict = await runScoped(master, mandatory.deps, { ...scope, omittable: [] });
  assert.equal(conflict.decision, "infeasible", JSON.stringify(conflict));
  if (conflict.decision !== "infeasible") return;
  assert.equal(conflict.failedChecks[0]?.id, "rolling_schedule_conflict");
  assert.match(conflict.failedChecks[0]?.detail ?? "", /第 13 周/);
});

test("an isolated Sunday LR cannot satisfy the remaining weekly volume and quality quota", async () => {
  const { master } = storedPlan(["thursday", "saturday"]);
  const run = deterministicDeps();
  const scope = scopeOf({
    day: "2026-11-06",
    earliestDate: "2026-11-07",
    weekStarts: ["2026-11-02", "2026-11-09"],
    targets: ["2026-11-02", "2026-11-09"],
    omittable: ["2026-11-02"],
  });
  const outcome = await runScoped(master, run.deps, scope);
  assert.equal(outcome.decision, "completed", JSON.stringify(outcome));
  if (outcome.decision !== "completed") return;
  assert.deepEqual(
    outcome.weeklyDocs.map((doc) => doc.week_index),
    [14],
  );
  assert.deepEqual(outcome.omittedWeeks, ["2026-11-02"]);
});

test("a target-only request verifies the next block and publishes exactly the requested week", async () => {
  const { master } = storedPlan();
  const run = deterministicDeps();
  const target: RollingProjectionScope = {
    kind: "target_only",
    day: "2026-11-01",
    earliestDate: "2026-11-02",
    weekStarts: ["2026-11-02"],
    targets: ["2026-11-02"],
    omittable: [],
    fixedWeeks: [],
  };
  const outcome = await runScoped(master, run.deps, target);
  assert.equal(outcome.decision, "completed", JSON.stringify(outcome));
  if (outcome.decision !== "completed") return;
  assert.deepEqual([outcome.window.startWeek, outcome.window.endWeek], [13, 18]);
  assert.deepEqual(
    outcome.weeklyDocs.map((doc) => doc.week_index),
    [13],
  );
  assert.deepEqual(
    outcome.scheduled.weeks.map((week) => week.week),
    [13, 14, 15, 16, 17, 18],
  );
  assert.ok(
    outcome.audit.items.every((item) => !/W1[4-8]/.test(item.item)),
    "the audit describes only the published week",
  );
  assert.equal(outcome.audit.summary.fail, 0);

  const block = await runScoped(master, deterministicDeps().deps, scopeOf({ day: target.day, earliestDate: target.earliestDate }));
  if (block.decision !== "completed") {
    assert.fail(JSON.stringify(block));
    return;
  }
  assert.deepEqual(runDates(must(outcome.weeklyDocs[0], "target week doc")), runDates(must(block.weeklyDocs[0], "block week doc")));
  assert.deepEqual(must(outcome.weeklyDocs[0], "target week doc").sessions, must(block.weeklyDocs[0], "block week doc").sessions);
});

test("a target-only request whose week is already effective has nothing to publish", async () => {
  const { master } = storedPlan();
  const run = deterministicDeps();
  const outcome = await runScoped(master, run.deps, {
    kind: "target_only",
    day: "2026-11-01",
    earliestDate: "2026-11-02",
    weekStarts: ["2026-11-02"],
    targets: ["2026-11-02"],
    omittable: [],
    fixedWeeks: ["2026-11-02"],
  });
  assert.equal(outcome.decision, "no_op");
  assert.deepEqual(run.modelCalls, []);
});

test("a frozen week set that disagrees with the plan Mondays is refused before generation", async () => {
  const { master } = storedPlan();
  const run = deterministicDeps();
  const outcome = await runScoped(master, run.deps, scopeOf({ weekStarts: ["2026-12-21"], targets: ["2026-12-21"] }));
  assert.equal(outcome.decision, "infeasible");
  if (outcome.decision !== "infeasible") return;
  assert.equal(outcome.failedChecks[0]?.id, "rolling_scope_violation");
  assert.deepEqual(run.modelCalls, []);
});

test("the boundary before a frozen week reads the published previous week once", async () => {
  const { master } = storedPlan();
  const asked: string[] = [];
  const weekStart = mondayOfWeek(START_DATE, FINAL_QUALITY_WEEK - 1);
  const previous = createTestWeeklyPlanDoc(FINAL_QUALITY_WEEK - 1) as WeeklyPlan;
  const run = deterministicDeps(async (monday) => {
    asked.push(monday);
    return monday === weekStart ? previous : null;
  });
  const outcome = await runScoped(master, run.deps, scopeOf({ weekStarts: ["2026-11-02"], targets: ["2026-11-02"] }));
  assert.equal(outcome.decision, "completed", JSON.stringify(outcome));
  if (outcome.decision !== "completed") return;
  assert.deepEqual(asked, [weekStart]);
  assert.deepEqual(
    outcome.weeklyDocs.map((doc) => doc.week_index),
    [13],
  );
});

test("D03a missing, assumed or stale daily evidence stops before generation", async () => {
  for (const status of ["unknown", "partial", "rest_assumed", "stale"]) {
    const { master } = storedPlan();
    const { deps, modelCalls } = deterministicDeps();
    const provider = deps.contextProvider;
    const read = provider.loadRollingFacts;
    provider.loadRollingFacts = async (...args) => {
      const f = await read(...args);
      if (status === "stale") f.loads = f.loads.slice(-1);
      else f.loads[0]!.coverageStatus = status;
      return f;
    };
    const outcome = await runScoped(master, deps, scopeOf());
    assert.ok(outcome.decision === "infeasible" && outcome.failedChecks[0]?.id === "rolling_evidence_missing");
    assert.deepEqual(modelCalls, []);
  }
});
test("D03b a Saturday quality run excludes Sunday LR and delivers the verified next week", async () => {
  const { master } = storedPlan();
  const { deps } = deterministicDeps();
  const read = deps.contextProvider.loadRollingFacts;
  deps.contextProvider.loadRollingFacts = async (...args) => {
    const f = await read(...args);
    f.activities.at(-1)!.strideSessionClass = "quality";
    return f;
  };
  const outcome = await runScoped(
    master,
    deps,
    scopeOf({
      day: "2026-11-07",
      earliestDate: "2026-11-08",
      weekStarts: ["2026-11-02", "2026-11-09"],
      targets: ["2026-11-02", "2026-11-09"],
      omittable: ["2026-11-02"],
    }),
  );
  assert.equal(outcome.decision, "completed", JSON.stringify(outcome).slice(0, 500));
  if (outcome.decision === "completed")
    assert.deepEqual(
      outcome.weeklyDocs.map((d) => d.week_index),
      [14],
    );
});
test("D19 late second run replays the entire day once and duplicates do not count", async () => {
  const day = "2026-10-28";
  const facts = await deterministicDeps().deps.contextProvider.loadRollingFacts("u", "2026-09-01", day);
  const a = facts.activities.at(-1)!;
  a.strideDose = 40;
  a.loadCoverage = "complete";
  facts.loads[0]!.trainingDose = 40;
  const prior = { acute: facts.loads[1]!.acuteLoad!, chronic: facts.loads[1]!.chronicLoad! };
  facts.activities.push(a, { ...a, labelId: "second", strideDose: 100 });
  const result = verifyRollingFacts(facts, day + "T10:00:00+08:00");
  assert.ok(result.pmc);
  assert.deepEqual(result.pmc, advancePmc(prior, 140));
  const demo = advancePmc({ acute: 60, chronic: 50 }, 140);
  assert.equal(Math.round((100 * demo.acute) / demo.chronic), 136);
  assert.equal(result.runs.length, 4);
});

test("night scan requires an explicit future Monday window in Shanghai", () => {
  const detail = { available_training_windows: [{ day: "monday" as const, start_time: "05:45", end_time: "07:00" }] };
  assert.equal(mondaySlotOpen(detail, "2026-11-01T16:00:00Z"), true);
  assert.equal(mondaySlotOpen(detail, "2026-11-02T05:45:00+08:00"), false);
  assert.equal(mondaySlotOpen(undefined, "2026-11-02T00:00:00+08:00"), false);
  assert.equal(mondaySlotOpen(detail, "2026-11-03T00:00:00+08:00"), false);
});

test("FM peak requires a single classified run after the linked week's activation", async () => {
  const { skeleton } = storedPlan();
  const { activities } = await deterministicDeps().deps.contextProvider.loadRollingFacts("u", START_DATE, START_DATE);
  const a = { ...activities[0]!, distanceM: 23500, loadCoverage: "complete", strideSessionClass: "long_easy" };
  const linked = [{ monday: START_DATE, since: a.date.getTime() - 1 }];
  assert.equal(seasonPeak([a, a], skeleton.weeks, linked, START_DATE, 1), 23.5);
  assert.equal(seasonPeak([{ ...a, strideSessionClass: null }], skeleton.weeks, linked, START_DATE, 1), 0);
  assert.equal(seasonPeak([a], skeleton.weeks, [{ monday: START_DATE, since: a.date.getTime() + 1 }], START_DATE, 1), 0);
});

test("S1 raw readiness cannot bridge unknown Friday or an unrecomputed Saturday", async () => {
  const day = "2026-10-31";
  const asOf = day + "T20:00:00+08:00";
  const f = await deterministicDeps().deps.contextProvider.loadRollingFacts("u", "2026-09-01", day);
  const fri = addDays(day, -1);
  f.activities = f.activities.filter((a) => a.shanghaiDay !== day);
  f.coverage = { stages: [{ stage: "recent_raw", readiness: "ready", scannedFrom: "2026-09-01", scannedTo: day, gaps: [] }] } as unknown as NonNullable<
    RollingFacts["coverage"]
  >;
  const a = f.activities.find((a) => a.shanghaiDay === fri)!;
  a.strideDose = 140;
  a.loadCoverage = "complete";
  const prev = f.loads[2]!;
  const start = { acute: prev.acuteLoad!, chronic: prev.chronicLoad! };
  const stale = advancePmc(start, 0);
  Object.assign(f.loads[0]!, { coverageStatus: "rest_confirmed", trainingDose: 0, acuteLoad: stale.acute, chronicLoad: stale.chronic });
  Object.assign(f.loads[1]!, { coverageStatus: "unknown", trainingDose: 0, acuteLoad: start.acute, chronicLoad: start.chronic });
  assert.equal(verifyRollingFacts(f, asOf).missing, fri);
  const friday = advancePmc(start, 140);
  Object.assign(f.loads[1]!, { coverageStatus: "complete", trainingDose: 140, acuteLoad: friday.acute, chronicLoad: friday.chronic });
  assert.equal(verifyRollingFacts(f, asOf).missing, day);
  const saturday = advancePmc(friday, 0);
  Object.assign(f.loads[0]!, { acuteLoad: saturday.acute, chronicLoad: saturday.chronic });
  assert.deepEqual(verifyRollingFacts(f, asOf).pmc, saturday);
  const ratio = (p: typeof start) => {
    const x = advancePmc(p, 120);
    return Math.round((100 * x.acute) / x.chronic);
  };
  assert.equal(ratio(advancePmc({ acute: 60, chronic: 50 }, 0)), 121);
  assert.equal(ratio(advancePmc(advancePmc({ acute: 60, chronic: 50 }, 140), 0)), 132);
});

test("S10 partial caused by explicitly excluded activity rebuilds once only with complete sync", async () => {
  const day = "2026-10-28";
  const f = await deterministicDeps().deps.contextProvider.loadRollingFacts("u", "2026-09-01", day);
  const run = f.activities.at(-1)!;
  run.loadCoverage = "complete";
  f.activities.push({ ...run, sport: "bike", labelId: "other", excludedFromPmc: true, strideDose: null });
  f.loads[0]!.coverageStatus = "partial";
  for (const item of f.activities) item.computedAt = new Date(day + "T02:00Z");
  f.loads[0]!.computedAt = new Date(day + "T03:00Z");
  const read = () => verifyRollingFacts(f, day + "T20:00:00+08:00");
  assert.equal(read().missing, day);
  f.coverage = { stages: [{ stage: "recent_raw", readiness: "ready", scannedFrom: "2026-09-01", scannedTo: day, gaps: [] }] } as unknown as NonNullable<
    RollingFacts["coverage"]
  >;
  assert.deepEqual(read().pmc, advancePmc({ acute: f.loads[1]!.acuteLoad!, chronic: f.loads[1]!.chronicLoad! }, 66));
  run.strideDose = null;
  assert.equal(read().missing, day);
});

test("S6 equal counts without session identity cannot prove a fixed run was completed", async () => {
  const day = "2026-10-31";
  const doc = createTestWeeklyPlanDoc(12);
  const session = doc.sessions.find((s) => s.kind === "run")!;
  const run = deterministicDeps(async () => ({ ...doc, sessions: [{ ...session, date: day }] }));
  const result = await runScoped(storedPlan().master, run.deps, scopeOf({ day }));
  assert.equal(result.decision, "infeasible");
  if (result.decision === "infeasible") assert.equal(result.failedChecks[0]?.id, "rolling_evidence_missing");
  assert.equal(run.modelCalls.length, 0);
});

test("S7 a preview-only marathon peak cannot satisfy the written week's LR gate", () => {
  const weeks = Array.from({ length: 6 }, (_, i) => ({
    week: i + 1,
    block: 1,
    role: i === 5 ? "race" : "progress",
    canonical: "foundation",
    km: 80,
    lr: i === 5 ? null : i === 0 ? 18 : 25,
    q: 1,
  })) as LoadPlan["weeks"];
  const checks = validateLoad(storedPlan().master.policy, weeks, [80, 80, 80, 80], 0, "FM", undefined, undefined, 0, new Set([1]));
  assert.equal(checks.find((c) => c.id === "L3 LR曲线")?.pass, false);
  weeks[0]!.km = 50;
  assert.equal(
    validateLoad(storedPlan().master.policy, weeks, [50, 50, 50, 50], 0, "FM", undefined, false, 0, new Set([1])).find((c) => c.id === "L3 LR曲线")?.pass,
    true,
  );
});

test("S6 only a linked completed activity can remove a fixed course", async () => {
  const day = "2026-10-28";
  const { pendingRuns } = await import("./facts.js");
  const f = await deterministicDeps().deps.contextProvider.loadRollingFacts("u", "2026-09-01", day);
  const session = { kind: "run", date: day, session_index: 0, spec: { date: day, type: "E", blocks: [] } } as unknown as WeeklyPlan["sessions"][number];
  const run = f.activities.at(-1)!;
  const pushed = {
    monday: "2026-10-26",
    planned: day,
    date: day,
    pushedAt: new Date(day + "T05:00Z"),
    index: 0,
    status: "pushed",
    label: null,
    spec: session.spec,
  };
  const done = { ...pushed, status: "completed", label: run.labelId };
  assert.deepEqual(pendingRuns([session], [], []), [session]);
  assert.equal(pendingRuns([session], [], [run]), null);
  assert.deepEqual(pendingRuns([session], [pushed], [run]), [session]);
  assert.equal(pendingRuns([session], [{ ...pushed, pushedAt: new Date(day + "T00:00Z") }], [run]), null);
  assert.deepEqual(pendingRuns([session], [pushed], []), [session]);
  assert.deepEqual(pendingRuns([session], [done], [run]), []);
  assert.deepEqual(pendingRuns([session], [done], [run, { ...run, labelId: "extra" }]), []);
  assert.equal(pendingRuns([session], [done], [{ ...run, labelId: "extra" }]), null);
});

test("S10 Wednesday quality credit requires verifiable work laps", async () => {
  const { completedWork } = await import("./facts.js");
  const day = "2026-10-28";
  const f = await deterministicDeps().deps.contextProvider.loadRollingFacts("u", "2026-09-01", day);
  const q = { ...f.activities.at(-1)!, strideSessionClass: "quality", distanceM: 8000, durationS: 2400 };
  assert.equal(completedWork([q], 300), null);
  const laps = [
    { lapIndex: 1, lapType: "work", durationS: 960, distanceM: 4000 },
    { lapIndex: 2, lapType: "cooldown", durationS: 1440, distanceM: 4000 },
  ];
  assert.deepEqual(completedWork([{ ...q, laps }], 300), { quality: 1, intensity: 4 });
  assert.equal(completedWork([{ ...q, laps: laps.slice(0, 1) }], 300), null);
});

test("S7 weekly totals cannot conceal a stronger individual session", async () => {
  const { reducedCourses } = await import("./recheck.js");
  const e = (dose: number) => ({ role: "E", easy: true, dose, distance: 6, intensity: 0 });
  assert.equal(reducedCourses([e(40), e(40)], [e(50), e(30)]), false);
  assert.equal(reducedCourses([e(40), e(40)], [e(40), e(35)]), true);
  assert.equal(reducedCourses([e(50), e(30)], [e(40), e(40)]), false);
  assert.equal(
    reducedCourses(
      [e(50)],
      [
        { ...e(25), distance: 3 },
        { ...e(24), distance: 3 },
      ],
    ),
    true,
  );
});

test("S1 reclassification and S10 missing daily increment require trustworthy calculation and sync", async () => {
  const day = "2026-10-28";
  const f = await deterministicDeps().deps.contextProvider.loadRollingFacts("u", "2026-09-01", day);
  const read = () => verifyRollingFacts(f, day + "T20:00:00+08:00");
  const a = f.activities.at(-1)!;
  a.algorithmVersion = 1;
  assert.equal(read().missing, day);
  a.algorithmVersion = 2;
  a.calibrationId = "new";
  assert.equal(read().missing, day);
  a.calibrationId = null;
  a.computedAt = new Date(day + "T06:00:00Z");
  f.loads[0]!.computedAt = new Date(day + "T05:59:00Z");
  assert.equal(read().missing, day);
  const last = f.loads.shift()!;
  assert.equal(read().missing, day);
  f.coverage = { stages: [{ stage: "recent_raw", readiness: "ready", scannedFrom: "2026-09-01", scannedTo: day, gaps: [] }] } as unknown as NonNullable<
    RollingFacts["coverage"]
  >;
  assert.deepEqual(read().pmc, { acute: last.acuteLoad, chronic: last.chronicLoad });
  f.coverage.readiness = { recentAnalysis: "running" } as NonNullable<RollingFacts["coverage"]>["readiness"];
  assert.equal(read().missing, day);
});

test("R2 Wednesday next week cannot assume an open current week was rest", async () => {
  for (const kind of ["block", "target_only"] as const) {
    const { master } = storedPlan();
    const { deps, modelCalls } = deterministicDeps();
    const result = await runScoped(master, deps, scopeOf({ kind, weekStarts: ["2026-11-02"], targets: ["2026-11-02"], earliestDate: "2026-11-02" }));
    assert.equal(result.decision, "infeasible");
    if (result.decision === "infeasible") assert.equal(result.failedChecks[0]?.id, "rolling_dependency_pending");
    assert.deepEqual(modelCalls, []);
  }
});

test("S10 a verified Wednesday quality segment leaves one M and one LR and no past session", async () => {
  const day = "2026-11-04";
  const monday = addDays(day, -2);
  for (const verified of [true, false, "daniels"] as const) {
    const { master } = storedPlan();
    if (verified === "daniels") {
      master.policy = tableFallback(makeEvidence(), 18);
      const band = master.policy.volume_bands.find((b) => b.phase === "transition_quality")!;
      band.weekly_km_min = 60;
      band.weekly_km_max = 65;
    }
    const h = deterministicDeps();
    const read = h.deps.contextProvider.loadRollingFacts;
    h.deps.contextProvider.loadRollingFacts = async (...args) => {
      const f = await read(...args);
      const q = f.activities.at(-1)!;
      q.strideSessionClass = "quality";
      if (verified)
        q.laps = [
          { lapIndex: 1, lapType: "work", durationS: 800, distanceM: 4000 },
          { lapIndex: 2, lapType: "cooldown", durationS: 3200, distanceM: q.distanceM! - 4000 },
        ];
      return f;
    };
    const outcome = await runScoped(master, h.deps, scopeOf({ day, earliestDate: addDays(day, 1), targets: [monday], weekStarts: [monday] }));
    if (!verified) {
      assert.equal(outcome.decision, "infeasible");
      if (outcome.decision === "infeasible") assert.match(outcome.reason, /2026-11-04 .*分段/);
      assert.equal(h.modelCalls.length, 0);
      continue;
    }
    assert.equal(outcome.decision, "completed");
    if (outcome.decision !== "completed") continue;
    if (verified === "daniels") {
      assert.equal(h.modelRows[0]?.qualitySessions, 0);
      assert.match(h.modelRows[0]!.qualityFamily, /仅 E/);
      continue;
    }
    const sessions = outcome.weeklyDocs[0]!.sessions;
    assert.ok(sessions.every((s) => s.date > day));
    assert.deepEqual(
      sessions.filter((s) => s.kind === "run").map((s) => s.spec?.type),
      ["M", "LR"],
    );
  }
});

test("partial must agree with the actual dose, calculation time and prior state", async () => {
  const day = "2026-10-28",
    f = await deterministicDeps().deps.contextProvider.loadRollingFacts("u", "2026-09-01", day);
  f.coverage = { stages: [{ stage: "recent_raw", readiness: "ready", scannedFrom: "2026-09-01", scannedTo: day, gaps: [] }] } as unknown as NonNullable<
    RollingFacts["coverage"]
  >;
  const a = f.activities.at(-1)!;
  f.activities.push({ ...a, labelId: "excluded", sport: "bike", excludedFromPmc: true, strideDose: null });
  const l = f.loads[0]!;
  l.coverageStatus = "partial";
  const read = () => verifyRollingFacts(f, day + "T20:00+08:00");
  for (const d of [40, 140]) {
    l.trainingDose = d;
    assert.equal(read().missing, day);
  }
  l.trainingDose = 66;
  f.activities.at(-1)!.computedAt = new Date(day + "T03:00Z");
  a.computedAt = new Date(day + "T04:00Z");
  l.computedAt = new Date(day + "T03:00Z");
  assert.equal(read().missing, day);
  l.computedAt = a.computedAt;
  assert.ok(read().pmc);
  l.acuteLoad! += 1;
  assert.equal(read().missing, day);
});

test("COROS workout groups have independent indices and kilometre laps never prove work", async () => {
  const { completedWork } = await import("./facts.js");
  const f = await deterministicDeps().deps.contextProvider.loadRollingFacts("u", "2026-09-01", "2026-10-28");
  const a = { ...f.activities.at(-1)!, strideSessionClass: "quality", durationS: 2400, distanceM: 8000 };
  const laps = [
    { lapIndex: 1, lapType: "type2", exerciseType: 2, durationS: 960, distanceM: 4000 },
    { lapIndex: 2, lapType: "type2", exerciseType: 3, durationS: 1440, distanceM: 4000 },
  ];
  const auto = laps.map((l) => ({ ...l, lapType: "autoKm" }));
  assert.deepEqual(completedWork([{ ...a, laps: [...auto, ...laps] }], 300), { quality: 1, intensity: 4 });
  for (const group of [auto, [...laps, laps[0]!], laps.map((l) => ({ ...l, exerciseType: null }))])
    assert.equal(completedWork([{ ...a, laps: group }], 300), null);
});

test("moved Friday run uses Sunday exactly once and a cross-week push blocks unowned dates", async () => {
  const { effectiveFixedWeek } = await import("./facts.js");
  const friday = "2026-10-30",
    sunday = "2026-11-01";
  const doc = createTestWeeklyPlanDoc(12) as WeeklyPlan;
  const s = doc.sessions.find((s) => s.kind === "run")!;
  const spec = { date: friday, type: "E", blocks: [] };
  doc.sessions = [{ ...s, date: friday, spec } as unknown as typeof s];
  const push = { monday: "2026-10-26", planned: friday, date: sunday, index: 0, status: "pushed", label: null, spec: { ...spec, date: sunday } };
  const moved = effectiveFixedWeek(doc, push.monday, [push]);
  assert.deepEqual(
    moved?.sessions.map((s) => s.date),
    [sunday],
  );
  const watch = { ...push, spec: { date: sunday, blocks: [] } };
  assert.deepEqual(
    effectiveFixedWeek(doc, push.monday, [watch])?.sessions.map((s) => s.date),
    [sunday],
  );
  assert.equal(effectiveFixedWeek(doc, push.monday, [{ ...watch, spec: { date: sunday, blocks: [{ repeat: 2 }] } }]), null);
  assert.equal(effectiveFixedWeek(doc, push.monday, [push, push]), null);
  assert.equal(effectiveFixedWeek(doc, push.monday, [{ ...push, date: "2026-11-02" }]), null);
  assert.equal(effectiveFixedWeek(doc, push.monday, [{ ...push, planned: "2026-10-29" }]), null);
});

test("Friday and Saturday after a verified Tuesday LR use only ordinary residual capacity", async () => {
  const { longRunResidual } = await import("./facts.js");
  const base = {
    labelId: "lr",
    date: new Date("2032-03-02T01:00Z"),
    shanghaiDay: "2032-03-02",
    sport: "run",
    name: "run",
    distanceM: 14000,
    durationS: 4900,
    strideDose: 70,
    loadCoverage: "complete",
    algorithmVersion: 2,
    strideSessionClass: "long_easy",
  };
  for (const days of [[5, 6], [6]]) {
    const input = {
      monday: "2032-03-01",
      since: Date.parse("2032-02-28"),
      runs: [base],
      remaining: days,
      daysMax: days.length,
      double: false,
      quality: 0,
      km: 14,
      target: 50,
      lr: 14,
      easy: 330,
      easyFast: 300,
      capMinutes: 60,
      windows: null,
    };
    assert.deepEqual(longRunResidual(input), { distance: 14, impossible: true });
    for (const lapType of ["type2", "work"]) {
      for (const pace of [320, 265, 0]) {
        const lap = { lapIndex: 1, lapType, exerciseType: 2, distanceM: 18000, durationS: pace * 18 };
        const run = { ...base, distanceM: 18000, durationS: 5760, laps: [lap] };
        assert.equal(longRunResidual({ ...input, runs: [run], km: 18 })?.distance, pace === 320 ? 18 : undefined);
      }
    }
    assert.equal(longRunResidual({ ...input, km: 42 })?.impossible, false);
    for (const distance of [16, 20, 22, 24, 26, 28]) {
      const r = longRunResidual({ ...input, lr: 21, km: 42, runs: [{ ...base, distanceM: distance * 1000, durationS: distance * 350 }] });
      assert.deepEqual(r, { distance, impossible: false });
    }
    for (const change of [
      { strideSessionClass: "long_quality" },
      { labelId: "" },
      { durationS: null },
      { shanghaiDay: "2032-02-24" },
      { laps: [{ lapIndex: 1, lapType: "work", distanceM: 1000, durationS: 200 }] },
      { loadCoverage: "partial" },
    ])
      assert.equal(longRunResidual({ ...input, runs: [{ ...base, ...change }] }), null);
    assert.equal(longRunResidual({ ...input, since: undefined }), null);
    assert.equal(longRunResidual({ ...input, km: 36, quality: 1 })?.impossible, true);
  }
});

test("HM Friday and Saturday after one LR publish only a safe next week for an omittable block or X", async () => {
  for (const m of ["2026-11-30", "2026-10-26", "2026-09-28"])
    for (const n of [4, 5])
      for (const kind of ["block", "target_only", "mandatory"]) {
        const day = addDays(m, n),
          next = addDays(m, 7),
          run = deterministicDeps();
        const { master } = storedPlan([], "1:25:00");
        master.race.distance = "HM";
        let distance = 14,
          completedDay = 1;
        const read = run.deps.contextProvider.loadRollingFacts;
        run.deps.contextProvider.loadRollingFacts = async (...args) => {
          const f = await read(...args);
          const a = f.activities.find((a) => a.shanghaiDay === addDays(m, completedDay))!;
          a.strideSessionClass = "long_easy";
          a.distanceM = distance * 1000;
          if (completedDay === 5) a.strideDose = distance * 5;
          a.durationS = distance * 300;
          f.activities = f.activities.filter((r) => r.shanghaiDay < m || r === a);
          f.loads.reverse();
          let p: ReturnType<typeof advancePmc> | undefined;
          for (const l of f.loads) {
            if (l.date < m) {
              p = { acute: l.acuteLoad!, chronic: l.chronicLoad! };
              continue;
            }
            const d = l.date === a.shanghaiDay ? a.strideDose! : 0;
            p = advancePmc(p!, d);
            l.acuteLoad = p.acute;
            l.chronicLoad = p.chronic;
            l.trainingDose = d;
            l.coverageStatus = d ? "complete" : "rest_confirmed";
          }
          return f;
        };
        const targets = kind === "block" ? [m, next] : kind === "target_only" ? [next] : [m];
        const s = scopeOf({
          day,
          earliestDate: kind === "target_only" ? next : addDays(day, 1),
          targets,
          weekStarts: targets,
          kind: kind === "target_only" ? kind : "block",
          activeSince: Date.parse("2026-08-09"),
          omittable: kind === "block" ? [m] : [],
        });
        const r = await runScoped(master, run.deps, s);

        if (kind === "mandatory") {
          assert.equal(r.decision, "infeasible");
          if (r.decision === "infeasible") assert.equal(r.failedChecks[0]?.id, "rolling_schedule_conflict");
          continue;
        }
        assert.equal(r.decision, "completed");
        if (r.decision !== "completed") continue;
        assert.deepEqual(
          r.weeklyDocs.map((d) => d.week_name.slice(0, 10)),
          [next],
        );
        assert.deepEqual(r.omittedWeeks, [m]);
        assert.equal(r.audit.summary.fail, 0);
        if (kind === "target_only" && n === 5 && m === "2026-09-28") {
          completedDay = 5;
          for (distance of [16, 20, 22, 24, 26, 28]) {
            const check = await runScoped(master, run.deps, s);
            assert.equal(check.decision, "completed");
            if (check.decision === "completed") {
              assert.deepEqual(
                check.weeklyDocs.map((w) => w.week_name.slice(0, 10)),
                [next],
              );
              assert.deepEqual(check.omittedWeeks, [m]);
              assert.equal(check.audit.summary.fail, 0);
            }
          }
        }
      }
});

function withCalendar(doc?: Parameters<typeof deterministicDeps>[0], courses: NonNullable<RollingFacts["reserved"]> = []) {
  const run = deterministicDeps(doc);
  const read = run.deps.contextProvider.loadRollingFacts;
  run.deps.contextProvider.loadRollingFacts = async (user, start, end, through) => {
    assert.equal(user, "athlete-test");
    assert.ok(through && through >= end);
    return { ...(await read(user, start, end, through)), reserved: courses.filter((r) => r.date >= end && r.date <= through) };
  };
  return run;
}

test("W0 replays every day up to W1 without publishing the preceding week", async () => {
  const results = [];
  for (let i = 0; i < 7; i++) {
    const { master } = storedPlan();
    master.lastGeneratedWeek = 0;
    const day = addDays("2026-08-03", i);
    const outcome = await runScoped(
      master,
      withCalendar().deps,
      scopeOf({ day, earliestDate: addDays(day, 1), weekStarts: [START_DATE], targets: [START_DATE] }),
    );
    results.push(outcome.decision === "completed" ? outcome.weeklyDocs.map((w) => w.week_name.slice(0, 10)) : outcome.reason);
  }
  assert.deepEqual(results, Array(7).fill([START_DATE]));
});

test("S2 exhausted days retain long quality without granting long run credit", async () => {
  for (const day of ["2026-10-31", "2026-11-01"]) {
    const { master } = storedPlan();
    const run = deterministicDeps();
    const read = run.deps.contextProvider.loadRollingFacts;
    run.deps.contextProvider.loadRollingFacts = async (...args) => {
      const f = await read(...args);
      const last = f.activities.at(-1)!;
      last.strideSessionClass = "long_quality";
      last.distanceM = 24000;
      if (day === "2026-11-01") {
        last.shanghaiDay = day;
        last.date = new Date(day + "T00:00Z");
        const prior = f.loads[2]!;
        let state = { acute: prior.acuteLoad!, chronic: prior.chronicLoad! };
        for (const i of [1, 0]) {
          const dose = i ? 0 : 66;
          state = advancePmc(state, dose);
          Object.assign(f.loads[i]!, {
            trainingDose: dose,
            coverageStatus: dose ? "complete" : "rest_confirmed",
            acuteLoad: state.acute,
            chronicLoad: state.chronic,
          });
        }
      }
      return f;
    };
    const outcome = await runScoped(
      master,
      run.deps,
      scopeOf({ day, earliestDate: "2026-11-02", targets: ["2026-11-02"], weekStarts: ["2026-11-02"], kind: "target_only" }),
    );
    assert.equal(outcome.decision, "completed", outcome.decision === "infeasible" ? outcome.reason : "");
    if (day === "2026-11-01" && outcome.decision === "completed") assert.ok(outcome.scheduled.calendar[0]!.sessions.every((s) => s.type === "E"));
  }
});

test("P3 checks actual and fixed Saturdays before a Friday LR moved to Sunday", async () => {
  for (const prefix of [false, true])
    for (const km of [0, 8, 9, -1]) {
      const monday = prefix ? "2026-08-10" : "2026-08-03",
        day = prefix ? "2026-08-09" : "2026-08-08",
        next = addDays(monday, 7);
      const fri = addDays(monday, 4),
        sat = addDays(monday, 5),
        sun = addDays(monday, 6);
      const doc = createTestWeeklyPlanDoc(prefix ? 1 : 0) as WeeklyPlan;
      doc.week_index = prefix ? 1 : 19;
      const session = (date: string, type: string, distance: number) =>
        ({
          ...doc.sessions[0]!,
          date,
          total_distance_m: distance * 1000,
          estimated_dose: 60,
          spec: {
            schema: "run-workout/v1",
            date,
            type,
            name: type,
            blocks: [
              {
                repeat: 1,
                steps: [
                  {
                    step_kind: "work",
                    duration: { kind: "distance_m", value: distance * 1000 },
                    target: { kind: "pace_s_km", low: type === "E" || type === "LR" ? 330 : 180, high: type === "E" || type === "LR" ? 360 : 200 },
                  },
                ],
              },
            ],
          },
        }) as WeeklyPlan["sessions"][number];
      const lr = session(fri, "LR", 14);
      doc.sessions = [lr, ...(prefix && km ? [session(sat, km < 0 ? "T" : "E", Math.abs(km))] : [])];
      const run = withCalendar(async (d) => (d === monday ? doc : null));
      const read = run.deps.contextProvider.loadRollingFacts;
      run.deps.contextProvider.loadRollingFacts = async (...args) => {
        const f = await read(...args);
        f.fixed = [{ monday, planned: fri, date: sun, index: 0, status: "pushed", label: null, spec: { ...lr.spec, date: sun } }];
        if (!prefix) {
          const a = f.activities.at(-1)!;
          a.strideSessionClass = km < 0 ? "quality" : "easy";
          a.distanceM = Math.abs(km) * 1000;
          if (!km) {
            f.activities.pop();
            const prev = f.loads[1]!;
            const p = advancePmc({ acute: prev.acuteLoad!, chronic: prev.chronicLoad! }, 0);
            Object.assign(f.loads[0]!, { acuteLoad: p.acute, chronicLoad: p.chronic, trainingDose: 0, coverageStatus: "rest_confirmed" });
          }
        }
        return f;
      };
      const { master } = storedPlan();
      master.lastGeneratedWeek = 0;
      const targets = prefix ? [monday, next] : [next];
      const r = await runScoped(
        master,
        run.deps,
        scopeOf({ day, earliestDate: addDays(day, 1), targets, weekStarts: targets, fixedWeeks: prefix ? [monday] : [], currentPublished: !prefix }),
      );
      assert.equal(
        r.decision === "infeasible" && r.reason.includes("P3"),
        km < 0 || km > 8,
        JSON.stringify([prefix, km, r.decision, r.decision === "infeasible" && r.reason]),
      );
      assert.equal(doc.sessions[0]!.date, fri);
      if (!prefix && km >= 0 && km <= 8) assert.equal(r.decision, "completed", r.decision === "infeasible" ? r.reason : "");
    }
});

test("W0 missing watch calendar, unreadable plan and historical gaps never decay as empty days", async () => {
  for (const missing of ["watch", "doc", "load", "classification"]) {
    const run = withCalendar(async () => {
      if (missing === "doc") throw Error("unavailable");
      return null;
    });
    const read = run.deps.contextProvider.loadRollingFacts;
    run.deps.contextProvider.loadRollingFacts = async (...args) => {
      const f = await read(...args);
      if (missing === "watch") delete f.fixed;
      if (missing === "load") f.loads.splice(1, 1);
      if (missing === "classification") f.activities.at(-2)!.strideSessionClass = null;
      return f;
    };
    const { master } = storedPlan();
    master.lastGeneratedWeek = 0;
    const r = await runScoped(master, run.deps, scopeOf({ day: "2026-08-05", earliestDate: "2026-08-06", targets: [START_DATE], weekStarts: [START_DATE] }));
    assert.equal(r.decision, "infeasible");
    assert.equal(run.modelCalls.length, 0);
    if (missing === "classification" && r.decision === "infeasible") assert.match(r.reason, /2026-08-04 分类/);
  }
});

test("daily quality distinguishes unknown, strides and long runs while a known quality segment takes priority", async () => {
  const { actualFact } = await import("../master_plan/phasing/content/schedule/boundary.js");
  const base = stableActivities()[0]!;
  const day = (...classes: (string | null)[]) =>
    actualFact(
      base.shanghaiDay,
      classes.map((strideSessionClass) => ({ ...base, strideSessionClass })),
    );
  assert.equal(day("strides").quality, false);
  assert.equal(day("long_easy").key, true);
  assert.equal(day("long_easy").quality, false);
  assert.equal(day(null, "easy").quality, null);
  assert.equal(day(null, "quality").quality, true);
  assert.equal(day("long_quality", null).quality, true);
});

test("replaying today's reserved quality checks the previous day before adding its dose", async () => {
  for (const day of ["2026-08-08", "2026-08-03"])
    for (const previous of ["quality", "easy", "strides", "long_easy", null]) {
      const spec = {
        schema: "run-workout/v1",
        name: "tempo",
        date: day,
        note: null,
        blocks: [
          {
            repeat: 1,
            steps: [
              {
                step_kind: "work",
                duration: { kind: "distance_m", value: 3000 },
                target: { kind: "pace_s_km", low: 260, high: 240 },
                note: null,
                hr_cap_bpm: null,
              },
            ],
          },
        ],
      };
      const h = withCalendar(undefined, [{ id: "today", date: day, kind: "run", spec, meters: 3000, dose: null }]);
      const snapshot = createAssessmentSnapshot();
      snapshot.running_calibration.as_of_date = addDays(day, -1);
      const frozen = new FrozenMasterPlanContextProvider(snapshot);
      h.deps.contextProvider.loadSnapshot = frozen.loadSnapshot.bind(frozen);
      const read = h.deps.contextProvider.loadRollingFacts;
      h.deps.contextProvider.loadRollingFacts = async (...args) => {
        const f = await read(...args);
        f.activities = f.activities.filter((a) => a.shanghaiDay !== day);
        const yesterday = addDays(day, -1);
        if (f.activities.at(-1)!.shanghaiDay !== yesterday) {
          f.activities.push({ ...f.activities.at(-1)!, labelId: yesterday, shanghaiDay: yesterday, date: new Date(yesterday) });
          const initial = f.loads[2]!;
          const pmc = advancePmc({ acute: initial.acuteLoad!, chronic: initial.chronicLoad! }, 66);
          Object.assign(f.loads[1]!, { acuteLoad: pmc.acute, chronicLoad: pmc.chronic, trainingDose: 66, coverageStatus: "complete" });
        }
        f.activities.at(-1)!.strideSessionClass = previous;
        const prev = f.loads[1]!;
        const p = advancePmc({ acute: prev.acuteLoad!, chronic: prev.chronicLoad! }, 0);
        Object.assign(f.loads[0]!, { acuteLoad: p.acute, chronicLoad: p.chronic, trainingDose: 0, coverageStatus: "rest_confirmed" });
        return f;
      };
      const { master } = storedPlan();
      master.lastGeneratedWeek = 0;
      const result = await runScoped(master, h.deps, scopeOf({ day, earliestDate: addDays(day, 1), targets: [START_DATE], weekStarts: [START_DATE] }));
      if (previous === "easy" || previous === "strides" || previous === "long_easy")
        assert.equal(result.decision, "completed", result.decision === "infeasible" ? previous + ": " + result.reason : previous);
      else {
        assert.match(result.decision === "infeasible" ? result.reason : "", previous ? /固定质量课相邻/ : /分类待核实/);
        assert.equal(h.modelCalls.length, 0);
      }
    }
});

test("W0 standalone course enters the seed exactly once and an unverified watch dose blocks publication", async () => {
  for (const mode of [
    "distance",
    "time",
    "low",
    "mismatch",
    "missing",
    "weak",
    "future",
    "today",
    "ambiguous",
    "target",
    "strength",
    "prefix-first",
    "target-first",
  ]) {
    const day = mode === "today" ? "2026-08-09" : "2026-08-07",
      date = mode === "target" ? START_DATE : mode === "ambiguous" ? day : "2026-08-09";
    const spec = {
      schema: "run-workout/v1",
      name: "E",
      ...(mode === "missing" ? {} : { type: "E" }),
      date,
      note: null,
      blocks: [
        {
          repeat: 1,
          steps: [
            {
              step_kind: "work",
              duration: mode === "time" ? { kind: "time_s", value: 2760 } : { kind: "distance_m", value: mode === "mismatch" ? 10000 : 8000 },
              target: { kind: "pace_s_km", low: 330, high: 360 },
              note: null,
              hr_cap_bpm: null,
            },
          ],
        },
      ],
    };
    const courses = [
      {
        id: "prior-course",
        date,
        kind: mode === "strength" ? "strength" : "run",
        spec,
        meters: mode === "mismatch" ? 5000 : 8000,
        dose: mode === "missing" || mode === "weak" ? null : mode === "low" || mode.endsWith("-first") ? 1 : mode === "mismatch" ? 45 : 36,
      },
    ];
    if (mode.endsWith("-first")) {
      courses.push({ ...courses[0]!, id: "target-course", date: START_DATE, spec: { ...spec, date: START_DATE }, dose: 36 });
      if (mode === "target-first") courses.reverse();
    }
    const run = withCalendar(undefined, courses);
    const snapshot = createAssessmentSnapshot();
    if (mode === "weak") snapshot.running_calibration.threshold_speed_confidence = "none";
    snapshot.running_calibration.as_of_date = mode === "future" ? "2026-08-10" : "2026-08-06";
    const frozen = new FrozenMasterPlanContextProvider(snapshot);
    run.deps.contextProvider.loadSnapshot = frozen.loadSnapshot.bind(frozen);
    const read = run.deps.contextProvider.loadRollingFacts;
    if (mode === "today")
      run.deps.contextProvider.loadRollingFacts = async (...args) => {
        const f = await read(...args);
        f.activities = f.activities.filter((a) => a.shanghaiDay !== day);
        const prev = f.loads[1]!;
        const p = advancePmc({ acute: prev.acuteLoad!, chronic: prev.chronicLoad! }, 0);
        Object.assign(f.loads[0]!, { acuteLoad: p.acute, chronicLoad: p.chronic, trainingDose: 0, coverageStatus: "rest_confirmed" });
        return f;
      };
    const { master } = storedPlan();
    master.lastGeneratedWeek = 0;
    const r = await runScoped(master, run.deps, scopeOf({ day, earliestDate: addDays(day, 1), targets: [START_DATE], weekStarts: [START_DATE] }));
    if (!["distance", "time", "today", "missing"].includes(mode)) {
      if (mode.endsWith("-first"))
        assert.match(r.decision === "infeasible" ? r.reason : "", /^rolling_fixed_session_conflict：2026-08-10 .*\[reserved:target-course:2026-08-10\]$/);
      if (mode === "low") assert.match(r.decision === "infeasible" ? r.reason : "", /^rolling_evidence_missing：2026-08-09 /);
      if (mode === "target" || mode === "strength") assert.match(r.decision === "infeasible" ? r.reason : "", /rolling_fixed_session_conflict：2026-08-/);
      assert.equal(r.decision, "infeasible", mode);
      assert.equal(run.modelCalls.length, 0);
      continue;
    }
    assert.equal(r.decision, "completed");
    if (r.decision !== "completed") continue;
    const first = r.scheduled.loadSeries[0]!;
    const initial = (await read("athlete-test", "2026-02-01", day, START_DATE)).loads[mode === "today" ? 1 : 0]!;
    const p =
      mode === "today"
        ? advancePmc(advancePmc({ acute: initial.acuteLoad!, chronic: initial.chronicLoad! }, 36), first.loadPt)
        : advancePmc(advancePmc(advancePmc({ acute: initial.acuteLoad!, chronic: initial.chronicLoad! }, 0), 36), first.loadPt);
    assert.equal(first.atl, Math.round(p.acute * 10) / 10);
    assert.equal(first.ctl, Math.round(p.chronic * 10) / 10);
  }
});

test("S1 all 29 days need evidence, including the anchor, unscanned gaps and non-running load", async () => {
  const day = "2026-11-02",
    asOf = day + "T10:00:00+08:00";
  const load = deterministicDeps().deps.contextProvider.loadRollingFacts;
  for (const i of [0, 3, 10, 20, 28]) {
    const raw = await load("u", "2026-09-01", day);
    const row = raw.loads[i]!;
    assert.ok(verifyRollingFacts(raw, asOf).pmc);
    if (i === 3) {
      row.coverageStatus = "partial";
      raw.activities.push({ ...raw.activities.at(-1)!, labelId: "bike", sport: "bike", date: new Date(row.date), shanghaiDay: row.date, strideDose: null });
    } else if (i === 10) raw.loads.splice(i, 1);
    else row.coverageStatus = "unknown";
    assert.equal(verifyRollingFacts(raw, asOf).missing, row.date);
  }
});

test("S6 same day calendar replays only pending dose and never infers a completion from equal distance", async () => {
  const day = "2026-08-08",
    monday = "2026-08-03";
  for (const mode of ["completed", "early", "unlinked", "wrong"]) {
    const doc = createTestWeeklyPlanDoc(0) as WeeklyPlan;
    const spec = {
      schema: "run-workout/v1",
      name: "E",
      type: "E",
      date: day,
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
    } as const;
    doc.sessions = [{ ...doc.sessions[0]!, date: day, total_distance_m: 8000, estimated_dose: 40, spec } as unknown as WeeklyPlan["sessions"][number]];
    const run = withCalendar(async () => doc),
      read = run.deps.contextProvider.loadRollingFacts;
    run.deps.contextProvider.loadRollingFacts = async (...args) => {
      const f = await read(...args);
      f.activities.at(-1)!.distanceM = 8000;
      if (mode !== "unlinked")
        f.fixed = [
          {
            monday,
            date: day,
            planned: day,
            index: 0,
            spec,
            status: mode === "early" ? "pushed" : "completed",
            label: mode === "early" ? null : mode === "wrong" ? "wrong" : f.activities.at(-1)!.labelId,
            ...(mode === "early" ? { pushedAt: new Date(day + "T01:30Z") } : {}),
          },
        ];
      return f;
    };
    const { master } = storedPlan();
    master.lastGeneratedWeek = 0;
    const r = await runScoped(
      master,
      run.deps,
      scopeOf({ day, currentPublished: true, earliestDate: addDays(day, 1), targets: [START_DATE], weekStarts: [START_DATE] }),
    );
    if (mode === "wrong" || mode === "unlinked") {
      assert.equal(r.decision, "infeasible");
      assert.equal(run.modelCalls.length, 0);
      continue;
    }
    assert.equal(r.decision, "completed", r.decision === "infeasible" ? r.reason : "");
    if (r.decision !== "completed") continue;
    const first = r.scheduled.loadSeries[0]!,
      prior = (await read("athlete-test", "2026-02-01", day, START_DATE)).loads[1]!;
    const p = advancePmc(advancePmc(advancePmc({ acute: prior.acuteLoad!, chronic: prior.chronicLoad! }, mode === "early" ? 106 : 66), 0), first.loadPt);
    assert.equal(first.atl, Math.round(p.acute * 10) / 10);
    assert.equal(first.ctl, Math.round(p.chronic * 10) / 10);
  }
});

test("W0 missing only the independent calendar cannot establish a free prefix on any request day", async () => {
  const decisions = [];
  for (let i = 0; i < 7; i++) {
    const { master } = storedPlan([]);
    master.lastGeneratedWeek = 0;
    const day = addDays("2026-08-03", i),
      run = deterministicDeps();
    const f = await run.deps.contextProvider.loadRollingFacts("u", "2026-02-01", day);
    delete f.reserved;
    const frozen = new FrozenMasterPlanContextProvider(createAssessmentSnapshot(), [], f);
    run.deps.contextProvider.loadRollingFacts = frozen.loadRollingFacts!;
    const result = await runScoped(master, run.deps, scopeOf({ day, earliestDate: addDays(day, 1), targets: [START_DATE], weekStarts: [START_DATE] }));
    decisions.push(result.decision === "infeasible" ? result.failedChecks[0]?.id : result.decision);
  }
  assert.deepEqual(decisions, Array(7).fill("rolling_evidence_missing"));
});

test("W0 reads both calendar sources through the frozen end and propagates either query failure", async () => {
  const { DataProviderMasterPlanContextProvider } = await import("../../data/masterPlanContextProvider.js");
  for (const mode of ["empty", "missing-push", "missing-independent", "error-push", "error-independent", "occupied"]) {
    const run = deterministicDeps(),
      day = "2026-08-09",
      end = "2026-08-16";
    const f = await run.deps.contextProvider.loadRollingFacts("athlete-test", "2026-02-01", day);
    const calls: string[][] = [];
    const base = {
      getActivitiesByDateRange: async () => f.activities,
      getDailyTrainingLoadByDateRange: async () => f.loads,
      getSyncCoverage: async () => null,
      ...(mode === "missing-push"
        ? {}
        : {
            getFixedRuns: async (...args: string[]) => {
              calls.push(args);
              if (mode === "error-push") throw Error("push");
              return [];
            },
          }),
      ...(mode === "missing-independent"
        ? {}
        : {
            getReservedWorkouts: async (...args: string[]) => {
              calls.push(args);
              if (mode === "error-independent") throw Error("independent");
              return mode === "occupied" ? [{ id: "watch", watch: true, date: START_DATE }] : [];
            },
          }),
    };
    const provider = new DataProviderMasterPlanContextProvider(base as unknown as ConstructorParameters<typeof DataProviderMasterPlanContextProvider>[0]);
    run.deps.contextProvider.loadRollingFacts = provider.loadRollingFacts.bind(provider);
    const { master } = storedPlan();
    master.lastGeneratedWeek = 0;
    const outcome = await runScoped(master, run.deps, scopeOf({ day, earliestDate: START_DATE, weekStarts: [START_DATE], targets: [START_DATE] }));
    if (mode === "empty") {
      assert.equal(outcome.decision, "completed");
      assert.deepEqual(calls, [
        ["athlete-test", "2026-08-03", end],
        ["athlete-test", day, end],
      ]);
    } else {
      assert.equal(outcome.decision, "infeasible", mode);
      if (outcome.decision === "infeasible")
        assert.equal(outcome.failedChecks[0]?.id, mode.startsWith("error") ? "context_unavailable" : "rolling_evidence_missing");
      assert.equal(run.modelCalls.length, 0);
    }
  }
});

test("第30周可按保存分期续排含恢复周的第31周比赛", async () => {
  const { master } = storedPlan([]);
  master.planStartMonday = addDays(START_DATE, -18 * 7);
  master.totalWeeks = 31;
  master.lastGeneratedWeek = 30;
  master.policy = tableFallback(makeEvidence({ last_race: { date: "2026-10-25", days_ago: 1, distance_km: 42.195 } }), 31);
  const monday = addDays(master.planStartMonday, 30 * 7);
  master.race.date = addDays(monday, 6);
  const h = deterministicDeps(async () => ({ ...createTestWeeklyPlanDoc(12), week_index: 30 }) as WeeklyPlan, monday);
  const read = h.deps.contextProvider.loadRollingFacts;
  const peakWeek = addDays(monday, -14);
  h.deps.contextProvider.loadRollingFacts = async (...args) => {
    const f = await read(...args);
    const long = f.activities.find((a) => a.shanghaiDay === peakWeek)!;
    long.strideSessionClass = "long_easy";
    long.distanceM = 24000;
    return f;
  };
  const outcome = await runScoped(
    master,
    h.deps,
    scopeOf({ historicalWeeks: [{ monday: peakWeek, since: 0 }], kind: "target_only", weekStarts: [monday], targets: [monday] }),
  );
  assert.equal(outcome.decision, "completed", outcome.decision === "infeasible" ? JSON.stringify(outcome.failedChecks) : outcome.decision);
  if (outcome.decision === "completed") assert.ok(runDates(outcome.weeklyDocs[0]!).includes(master.race.date));
  master.availability.detail = { unavailable_days: [], available_training_windows: [], allows_double_sessions: false };
  const friday = addDays(monday, 4);
  const catchup = await runScoped(
    master,
    h.deps,
    scopeOf({ day: friday, earliestDate: addDays(friday, 1), historicalWeeks: [{ monday: peakWeek, since: 0 }], weekStarts: [monday], targets: [monday] }),
  );
  assert.equal(catchup.decision, "completed", catchup.decision === "infeasible" ? JSON.stringify(catchup.failedChecks) : catchup.decision);
  if (catchup.decision === "completed") assert.deepEqual(runDates(catchup.weeklyDocs[0]!), [master.race.date]);
});
