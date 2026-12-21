import assert from "node:assert/strict";
import { test } from "node:test";
import { addDays, type LoadPlan, MasterPlanV3Schema, RACE_DISTANCES_M, type WeeklyPlan } from "@stride/contract";
import { masterPlanToContent } from "../../agents/training/content.js";
import { FrozenMasterPlanContextProvider } from "../master_plan/context.js";
import { projectZones } from "../master_plan/phasing/content/project.js";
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

function deterministicDeps(existingWeeklyDoc?: (weekStart: string) => Promise<WeeklyPlan | null>) {
  const modelCalls: number[] = [];
  return {
    modelCalls,
    deps: {
      contextProvider: Object.assign(new FrozenMasterPlanContextProvider(createAssessmentSnapshot(), stableActivities()), {
        async loadRollingFacts(_id: string, start: string, end: string): Promise<RollingFacts> {
          const activities = stableActivities()
            .filter((a) => a.shanghaiDay >= start && a.shanghaiDay <= end)
            .map((a) => ({ ...a, labelId: a.shanghaiDay, date: new Date(a.shanghaiDay), strideDose: 66 }));
          const loads = Array.from({ length: 35 }, (_, i) => {
            const date = addDays(end, -i);
            const run = activities.some((a) => a.shanghaiDay === date);
            return {
              date,
              trainingDose: run ? 66 : 0,
              coverageStatus: run ? "complete" : "rest_confirmed",
              acuteLoad: 74,
              chronicLoad: 68,
              form: -6,
              loadRatio: 1.09,
            };
          });
          return { activities, loads };
        },
      }),
      models: {
        phasingModel: {
          invoke: async () => {
            throw new Error("滚动不重跑 L2");
          },
        },
        contentModel: {
          invoke: async (input: { rows: Array<{ week: number }> }) => {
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
  const scopedRun = deterministicDeps();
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

  const legacyRun = deterministicDeps();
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
  const run = deterministicDeps();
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
  facts.loads[1]!.acuteLoad = 60;
  facts.loads[1]!.chronicLoad = 50;
  facts.activities.push(a, { ...a, labelId: "second", strideDose: 100 });
  const result = verifyRollingFacts(facts, day + "T10:00:00+08:00");
  assert.ok(result.pmc);
  assert.equal(Math.round((result.pmc.acute / result.pmc.chronic) * 100), 136);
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
