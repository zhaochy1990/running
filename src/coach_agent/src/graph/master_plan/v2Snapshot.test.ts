import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import {
  addDays,
  buildDisplayPhases,
  type DisplayPhase,
  displayPhaseAtWeek,
  type LoadPlan,
  type LoadRole,
  MasterPlanGraphRequest,
  MasterPlanSchema,
  type PhaseDivisionIntent,
} from "@stride/contract";
import { masterPlanToContent } from "../../agents/training/content.js";
import { ContextSnapshotSchema, createMasterPlanGraph, FrozenMasterPlanContextProvider, type GoalAssessment } from "./index.js";
import type { ScheduledOutcome } from "./phasing/content/generate.js";
import { createAssessmentSnapshot, createTestGoalAssessment, createTestRequest } from "./testFixtures.js";
import { buildV2Snapshot } from "./v2Snapshot.js";

const startMonday = "2026-11-30";
const scheduled: ScheduledOutcome = {
  weeks: [],
  calendar: [],
  loadSeries: [],
  loadMeta: { model: "exp-pmc-7-42", seed: { acute: 50, chronic: 50, source: "test" }, coefficient_version: "lsq-20261029" },
  checks: [],
  scheduleChecks: [],
  repairs: [],
  distribution: [],
  source: "fallback",
  attempts: 1,
  attemptsDetail: [],
};

const halfMarathonPhases: PhaseDivisionIntent["phases"] = [
  {
    canonical: "recovery",
    name: "恢复期（赛后卸疲劳）",
    start_week: 1,
    end_week: 1,
    primary_goal: "recovery",
    training_goal: "赛后恢复",
    block_mode: "light",
    rationale: "近期参赛",
  },
  {
    canonical: "foundation",
    name: "基础",
    start_week: 2,
    end_week: 5,
    primary_goal: "aerobic_base",
    training_goal: "建立有氧基础",
    block_mode: "progressive",
    rationale: "先恢复体量",
  },
  {
    canonical: "early_quality",
    name: "早期质量",
    start_week: 6,
    end_week: 7,
    primary_goal: "speed",
    training_goal: "练习重复跑",
    block_mode: "progressive_quality",
    rationale: "建立跑姿经济性",
  },
  {
    canonical: "transition_quality",
    name: "过渡质量",
    start_week: 8,
    end_week: 11,
    primary_goal: "threshold",
    training_goal: "练习阈值跑",
    block_mode: "progressive_quality",
    rationale: "递进到专项",
  },
  {
    canonical: "final_quality",
    name: "最终质量",
    start_week: 12,
    end_week: 16,
    primary_goal: "race_specificity",
    training_goal: "马拉松专项，末段减量",
    block_mode: "plateau",
    rationale: "兑现比赛状态",
  },
];

function snapshot(phases: PhaseDivisionIntent["phases"], taperStart: number, taperWeeks: number) {
  const endWeek = phases.at(-1)!.end_week;
  const request = MasterPlanGraphRequest.parse(createTestRequest());
  request.goals = [
    {
      ...request.goals[0]!,
      distance: "HM",
      target_time: "1:30:00",
      race_date: addDays(startMonday, endWeek * 7 - 1),
    },
  ];
  const skeleton: LoadPlan = {
    weeks: phases.flatMap((phase, index) =>
      Array.from({ length: phase.end_week - phase.start_week + 1 }, (_, offset) => {
        const week = phase.start_week + offset;
        const role: LoadRole = week === endWeek ? "race" : week >= taperStart ? "taper" : "progress";
        return { week, canonical: phase.canonical, role, block: index + 1, km: 40 + week, lr: 15, q: 1 };
      }),
    ),
    blocks: [],
    recovery_policy: [],
    strength_policy: [],
    checks: [],
    milestones: [],
  };
  return MasterPlanSchema.parse(
    buildV2Snapshot({
      policy: { phases, taper_weeks: taperWeeks, gates: [], milestones: [], volume_bands: [] },
      skeleton,
      scheduled,
      request,
      planStartMonday: startMonday,
      generatedAt: "2026-11-27T00:00:00Z",
    }),
  );
}

test("the 16-week half-marathon uses effective taper weeks and canonical names in both phase and principles output", () => {
  const plan = snapshot(halfMarathonPhases, 15, 3);
  assert.deepEqual(
    plan.display_phases?.map(({ id, name, start_week, end_week }) => [id, name, start_week, end_week]),
    [
      ["recovery", "恢复期", 1, 1],
      ["foundation", "第一阶段·基础期", 2, 5],
      ["early_quality", "第二阶段·早期质量期", 6, 7],
      ["transition_quality", "第三阶段·过渡质量期", 8, 11],
      ["final_quality", "第四阶段·最终质量期", 12, 14],
      ["taper", "赛前减量期", 15, 16],
    ],
  );
  assert.deepEqual(plan.training_principles, [
    "恢复期（W1）：赛后恢复",
    "第一阶段·基础期（W2-W5）：建立有氧基础",
    "第二阶段·早期质量期（W6-W7）：练习重复跑",
    "第三阶段·过渡质量期（W8-W11）：练习阈值跑",
    "第四阶段·最终质量期（W12-W14）：巩固比赛专项能力，练习目标比赛配速",
    "赛前减量期（W15-W16）：降低训练量、消除疲劳，保留适量的比赛配速刺激",
    "质量课隔日安排，长跑前一日轻量或休息",
    "补给与营养按比赛日方案演练（碳水、电解质、胶）",
  ]);
  for (const week of plan.weeks) {
    const spans: DisplayPhase[] | undefined = plan.display_phases?.filter((phase) => phase.start_week <= week.week_index && week.week_index <= phase.end_week);
    assert.deepEqual(
      spans?.map((phase) => phase.id),
      [week.display_phase_id],
    );
  }
  assert.equal(plan.weeks[13]?.display_phase_id, "final_quality");
  assert.equal(plan.weeks[13]?.phase_name, "taper");
});

test("short plans use the original phase number and omit an empty final quality phase", () => {
  const phase = { ...halfMarathonPhases[4]!, start_week: 1, end_week: 2 };
  const raceOnlyTaper = snapshot([phase], 2, 1);
  assert.deepEqual(
    raceOnlyTaper.display_phases?.map(({ name }) => name),
    ["第四阶段·最终质量期", "赛前减量期"],
  );
  const fullTaper = snapshot([phase], 1, 2);
  assert.deepEqual(
    fullTaper.display_phases?.map(({ id, start_week, end_week }) => [id, start_week, end_week]),
    [["taper", 1, 2]],
  );
  assert.deepEqual(
    fullTaper.weeks.map((week) => week.display_phase_id),
    ["taper", "taper"],
  );
});

test("the generation graph carries the same stage boundaries into the plan and weekly documents", async () => {
  const activities = Array.from({ length: 28 }, (_, i) => ({
    shanghaiDay: addDays("2026-11-09", -7 * i),
    distanceM: 65000,
    name: "easy",
    strideSessionClass: "easy",
    sport: "run",
  }));
  const asOf = "2026-11-13T04:00:00Z";
  const request = MasterPlanGraphRequest.parse({ ...createTestRequest(), requested_as_of: asOf });
  request.goals[0]!.race_date = "2026-12-27";
  const snapshot = ContextSnapshotSchema.parse({ ...createAssessmentSnapshot(), as_of: asOf, plan_start: "2026-11-16" });
  const assessment: GoalAssessment = createTestGoalAssessment();
  assessment.material_conclusions.push({ claim: "goal_runway_limited", explanation: "The race is six weeks away", fact_ids: ["race.a.weeks_to_race"] });
  request.availability.unavailable_days = [];
  request.availability.preferred_long_run_day = "sunday";
  request.availability.available_training_windows.push({ day: "sunday", start_time: "06:00", end_time: "09:00" });
  const unavailableModel = {
    invoke: async () => {
      throw new Error("fixture fallback");
    },
  };
  const graph = createMasterPlanGraph({
    contextProvider: new FrozenMasterPlanContextProvider(snapshot, activities),
    goalAssessmentModel: { invoke: async () => assessment },
    phasingModel: unavailableModel,
    contentModel: unavailableModel,
  });
  const { outcome } = await graph.invoke({ request }, { context: { userId: "athlete-344", generationId: "display-phases" } });
  assert.equal(outcome.decision, "completed", JSON.stringify(outcome));
  if (outcome.decision !== "completed") throw new Error("expected completed");
  const { plan, skeleton, weekly_docs } = outcome.artifact;
  const phases = plan.display_phases;
  assert.ok(phases);
  assert.deepEqual(
    phases.map((p) => [p.id, p.start_week, p.end_week]),
    [
      ["foundation", 1, 3],
      ["final_quality", 4, 6],
    ],
  );
  assert.equal(plan.weeks.at(-1)?.display_phase_id, "final_quality");
  assert.equal(skeleton.weeks.at(-1)?.role, "race");
  assert.ok(!("taper_weeks" in outcome.artifact.policy));
  assert.deepEqual(
    plan.weeks.map((week) => week.target_weekly_km_low),
    skeleton.weeks.map((week) => week.km),
  );
  assert.ok(weekly_docs?.length);
  for (const week of weekly_docs) {
    assert.equal(week.display_phase_id, displayPhaseAtWeek(phases, week.week_index ?? 0)?.id);
  }
  const candidate = masterPlanToContent(plan, "11111111-2222-3333-4444-555555555555");
  assert.deepEqual(candidate.display_phases, phases);
  assert.ok(Array.isArray(candidate.weeks));
  assert.equal(candidate.weeks.at(-1)?.display_phase_id, "final_quality");
  for (const n of [7, 8, 31]) {
    const longer = { ...request, goals: [{ ...request.goals[0]!, race_date: addDays("2026-11-16", 7 * n - 1) }] };
    const { outcome: result } = await graph.invoke({ request: longer }, { context: { userId: "athlete-344", generationId: "length-" + n } });
    if (n > 30) {
      assert.equal(result.decision, "multi_cycle_required", JSON.stringify(result));
      assert.equal(result.artifact.reason, "season_too_long");
      continue;
    }
    assert.equal(result.decision, "completed", JSON.stringify(result));
    assert.equal(result.artifact.weekly_docs?.length, 3);
    assert.equal(result.artifact.plan.weeks.length, n);
    assert.equal(result.artifact.plan.display_phases?.[1]?.id, "early_quality");
  }
});

test("display phases use the first taper week in calendar order", () => {
  const fixture = JSON.parse(readFileSync(new URL("../../../../../tests/fixtures/master_plan_display_phases.json", import.meta.url), "utf8"));
  assert.deepEqual(buildDisplayPhases(fixture.policy, fixture.skeleton), fixture.display_phases);
});

test("a generated snapshot rejects a gap or an incorrect week reference in its display phases", () => {
  const plan = snapshot(halfMarathonPhases, 15, 2);
  const phases = plan.display_phases;
  assert.ok(phases);
  phases.at(-1)!.start_week++;
  assert.equal(MasterPlanSchema.safeParse(plan).success, false);
  phases.at(-1)!.start_week--;
  plan.weeks.at(-1)!.display_phase_id = "final_quality";
  assert.equal(MasterPlanSchema.safeParse(plan).success, false);
});

test("a generated snapshot rejects stages presented out of Daniels order", () => {
  const plan = snapshot(halfMarathonPhases, 15, 2);
  const phases = plan.display_phases;
  assert.ok(phases);
  const [, foundation, , , finalQuality] = phases;
  assert.ok(foundation && finalQuality);
  phases[1] = { ...foundation, id: finalQuality.id, name: finalQuality.name };
  phases[4] = { ...finalQuality, id: foundation.id, name: foundation.name };
  for (const week of plan.weeks) {
    week.display_phase_id = displayPhaseAtWeek(phases, week.week_index)?.id;
  }
  assert.equal(MasterPlanSchema.safeParse(plan).success, false);
});
