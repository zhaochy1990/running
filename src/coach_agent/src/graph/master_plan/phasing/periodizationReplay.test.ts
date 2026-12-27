import assert from "node:assert/strict";
import { test } from "node:test";
import { addDays, buildDisplayPhases, PhaseDivisionIntentSchema } from "@stride/contract";
import { allocateWeek } from "./content/allocate.js";
import type { ContentGeneratorInput } from "./content/doctrine.js";
import { templateFallback } from "./content/fallback.js";
import { generateWeekContent, validateWeekBag } from "./content/generate.js";
import { projectZones } from "./content/project.js";
import { tableFallback } from "./fallback.js";
import { ATHLETES, applyInjuryScenario, buildAthleteEvidence } from "./fixtureLoader.js";
import { buildLoadPlan } from "./load/expand.js";
import { buildCaseContext, listLoadCases } from "./load/fixtureLoader.js";
import { makeEvidence } from "./testSupport.js";

test("新分期重放 38 组运动员场景，阶段、负荷与周课配额一致", async () => {
  const cases = await listLoadCases();
  assert.equal(cases.length, 38);
  const failed: string[] = [];
  for (const c of cases) {
    const raw = await buildAthleteEvidence(c.athlete);
    const e = c.injury ? applyInjuryScenario(raw) : raw;
    const intent = tableFallback(e, c.runwayWeeks);
    assert.deepEqual(PhaseDivisionIntentSchema.parse(intent), intent);
    const spec = ATHLETES[c.athlete];
    const ctx = await buildCaseContext(c.athlete, c.injury);
    const raceDate = addDays(e.as_of, 7 * c.runwayWeeks - 1);
    const seconds = spec.targetTime.split(":").reduce((v, n) => v * 60 + Number(n), 0);
    const projection = projectZones(e.current_capability.vdot!, seconds, 42195, c.runwayWeeks);
    const load = buildLoadPlan({
      ...ctx,
      intent,
      runwayWeeks: c.runwayWeeks,
      distance: "FM",
      raceDate,
      raceEasyPaceSKm: 300,
      weeklyRunDaysMax: spec.weeklyRunDaysMax,
    });
    const id = `${c.athlete}/${c.scenario}`;
    failed.push(...load.checks.filter((x) => !x.pass).map((x) => `${id} ${x.id} ${x.detail}`));
    assert.equal(load.weeks.at(-1)?.role, "race");
    assert.ok(load.weeks.every((w) => w.role !== "taper"));
    assert.deepEqual(
      buildDisplayPhases(intent, load).map((p) => p.id),
      intent.phases.map((p) => p.canonical),
    );
    const input: ContentGeneratorInput = {
      rows: load.weeks.map((w) => ({
        week: w.week,
        daniels: true,
        phase: w.canonical,
        role: w.role,
        totalKm: w.km,
        longRunKm: w.lr,
        qualitySessions: w.q,
        qualityFamily: w.canonical,
        zones: projection.weeks[w.week - 1]!.zones,
      })),
      athlete: { weeklyRunDaysMax: spec.weeklyRunDaysMax, weekKm: ctx.baseline.week_km, fitness: { ctl: 70, atl: 65, form: 5 } },
      race: { distance: "FM", name: "全马", date: raceDate, targetTime: spec.targetTime, goalPaceSKm: seconds / 42.195 },
      planStartMonday: e.as_of,
    };
    try {
      await generateWeekContent(input, {
        invoke: async () => {
          throw Error("offline");
        },
      });
    } catch (error) {
      failed.push(`${id} ${String(error).slice(0, 190)}`);
    }
    for (const bag of templateFallback(input)) {
      const row = input.rows[bag.week - 1]!;
      for (const issue of validateWeekBag(bag, row, input).filter((x) => !x.pass)) failed.push(`${id}/W${bag.week} ${issue.id} ${issue.detail}`);
    }
  }
  assert.deepEqual(failed, []);
});

test("未完成质量训练的极短周期保留阶段归属，赛周只排比赛和轻松跑", async () => {
  for (const distance of ["FM", "HM"] as const)
    for (const weekday of [0, 1, 6]) {
      const date = addDays("2027-02-01", weekday);
      const km = distance === "HM" ? 21.0975 : 42.195;
      const target = distance === "HM" ? 5400 : 10800;
      const input: ContentGeneratorInput = {
        rows: [
          {
            daniels: true,
            phase: "final_quality",
            week: 1,
            role: "race",
            totalKm: km,
            longRunKm: null,
            qualitySessions: 1,
            qualityFamily: "比赛",
            zones: projectZones(55, target, km * 1000, 1).weeks[0]!.zones,
          },
        ],
        athlete: { weeklyRunDaysMax: 5, weekKm: 60, fitness: { ctl: 70, atl: 65, form: 5 } },
        race: { distance, name: "目标赛", date, targetTime: distance === "HM" ? "1:30:00" : "3:00:00", goalPaceSKm: target / km },
        planStartMonday: "2027-02-01",
      };
      if (distance === "FM") {
        const bag = templateFallback(input)[0]!;
        const race = bag.courses[0]!;
        if (race.kind !== "course") throw Error("missing race");
        race.blocks[0]!.steps[0]!.duration = { kind: "distance_m", value: 40000 };
        assert.ok(validateWeekBag(bag, input.rows[0]!, input).some((c) => c.id === "FM 项目硬校验" && !c.pass));
      }
      const output = await generateWeekContent(input, {
        invoke: async () => {
          throw Error("offline");
        },
      });
      assert.deepEqual(
        output.weeks[0]!.sessions.map((x) => x.date),
        [date],
      );
    }
});

test("E 槽刚好收敛也不能突破 R 训练预算", () => {
  const row = {
    daniels: true,
    phase: "early_quality",
    week: 1,
    role: "progress" as const,
    totalKm: 52,
    longRunKm: 21.6,
    qualitySessions: 1,
    qualityFamily: "R",
    zones: { ...projectZones(55, 10800, 42195, 12).weeks[0]!.zones, easy: [290, 310] as [number, number] },
  };
  const plan = allocateWeek(row, 5, false);
  assert.ok(plan.mBodyKm <= 2.6 && plan.mBodyKm > 0);
  assert.ok(Math.abs(plan.sumKm - row.totalKm) <= 3);
});

async function raceReplay(distance: "FM" | "HM", daysToRace: number, availableWeekdays: number[] | null, windowMinutes: number[] | null = null) {
  const start = "2026-10-26";
  const date = addDays(start, daysToRace);
  const n = Math.floor(daysToRace / 7) + 1;
  const km = distance === "FM" ? 42.195 : 21.0975;
  const target = distance === "FM" ? 10800 : 5400;
  const e = makeEvidence();
  if (n === 1)
    e.recent_training = {
      weekly_run_days_last6: [5, 5, 5, 5, 5, 5],
      regular_running_weeks_last6: 6,
      longest_running_gap_days_last6: 2,
      weekly_quality_sessions_last4: [1, 1, 1, 1],
      quality_weeks_last4: 4,
      foundation_credit: true,
      early_quality_credit: true,
    };
  const intent = tableFallback(e, n);
  const projection = projectZones(50, target, km * 1000, n);
  const weeklyRunDaysMax = availableWeekdays?.length ?? 6;
  const availability = { availableWeekdays, windowMinutes, allowsDoubleSessions: false };
  const params = {
    intent,
    runwayWeeks: n,
    distance,
    raceDate: date,
    weeklyRunDaysMax,
    baseline: e.habitual,
    recentWeeksKm: [60, 60, 60, 60],
    raceEasyPaceSKm: (projection.weeks.at(-1)!.zones.easy![0]! + projection.weeks.at(-1)!.zones.easy![1]!) / 2,
    availability,
  };
  const load = buildLoadPlan(params);
  assert.deepEqual(
    load.checks.filter((c) => !c.pass),
    [],
  );
  const rows = load.weeks.map((w) => ({
    daniels: true,
    distance,
    week: w.week,
    phase: w.canonical,
    role: w.role,
    totalKm: w.km,
    longRunKm: w.lr,
    qualitySessions: w.q,
    qualityFamily: w.canonical,
    zones: projection.weeks[w.week - 1]!.zones,
    ...(distance === "HM" ? { specificPaceSKm: target / km } : {}),
  }));
  const output = await generateWeekContent(
    {
      rows,
      availability,
      planStartMonday: start,
      athlete: { weeklyRunDaysMax, weekKm: 60, fitness: { ctl: 70, atl: 65, form: 5 } },
      race: { distance, name: "目标赛", date, targetTime: distance === "FM" ? "3:00:00" : "1:30:00", goalPaceSKm: target / km },
    },
    {
      invoke: async () => {
        throw Error("offline");
      },
    },
  );
  assert.equal(output.weeks.at(-1)?.sessions.at(-1)?.date, date);
  return { load, output };
}

test("周一或周二比赛时，上周日休息且不补排长跑", async () => {
  for (const distance of ["FM", "HM"] as const)
    for (const days of [7, 8, 21, 22]) {
      const { load, output } = await raceReplay(distance, days, null);
      assert.equal(load.weeks.at(-2)?.lr, null);
      assert.ok(output.weeks.at(-2)!.sessions.every((s) => s.type !== "LR" && s.date < addDays("2026-10-26", days - (days % 7) - 1)));
    }
});
test("比赛前没有可跑激活日时只保留比赛配额", async () => {
  for (const distance of ["FM", "HM"] as const) {
    const { load } = await raceReplay(distance, 6, [0, 5, 6]);
    assert.equal(load.weeks[0]?.q, 1);
    const active = await raceReplay(distance, 6, [1, 4, 6]);
    assert.equal(active.load.weeks[0]?.q, 2);
    assert.ok(active.output.weeks[0]!.sessions.every((s) => !s.note?.includes("strides")));
    assert.equal((await raceReplay(distance, 6, [1, 4, 6], [0, 15, 0, 0, 20, 0, 180])).load.weeks[0]?.q, 1);
    assert.equal((await raceReplay(distance, 6, [1, 4, 6], [0, 15, 0, 0, 60, 0, 180])).load.weeks[0]?.q, 2);
  }
});

test("三个短时窗分别计入赛前轻松跑容量", async () => {
  for (const [distance, days, available, windows] of [
    ["HM", 6, [3, 4, 5, 6], [0, 0, 0, 20, 20, 20, 240]],
    ["FM", 3, [0, 1, 2, 3], [20, 20, 20, 240, 0, 0, 0]],
  ] as const) {
    const { output } = await raceReplay(distance, days, [...available], [...windows]);
    assert.equal(output.weeks[0]!.sessions.filter((s) => s.type === "E").length, 3);
  }
});
