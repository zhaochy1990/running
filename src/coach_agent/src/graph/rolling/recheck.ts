import type { LoadWeek } from "@stride/contract";
import { easyMidOfZones, hasQualitySegment } from "../master_plan/phasing/content/derive.js";
import type { ContentWeekRow } from "../master_plan/phasing/content/doctrine.js";
import type { ScheduledOutcome } from "../master_plan/phasing/content/generate.js";
import { courseDose, DEFAULT_DOSE_COEFFICIENTS } from "../master_plan/phasing/content/schedule/dose.js";
import { sessionKm } from "../master_plan/phasing/content/validators.js";
import { type LoadInput, rollingSeed } from "../master_plan/phasing/load/expand.js";
import { validateLoad } from "../master_plan/phasing/load/gates.js";
import { bandOf } from "../master_plan/phasing/load/reachability.js";
import { HM_LONG_RUN_MAX_KM, HM_TAPER_LONG_RUN_MAX_KM } from "../master_plan/phasing/racePolicy.js";
import { longRunMaxKmOfZone } from "../master_plan/phasing/sessionCaps.js";

const floor = (n: number) => Math.floor(n * 10) / 10;

export function loadChecks(input: LoadInput, weeks: LoadWeek[], written?: ReadonlySet<number>) {
  return validateLoad(
    input.intent,
    weeks,
    rollingSeed(input.baseline, input.recentWeeksKm),
    input.historyKm?.length ?? 0,
    input.distance,
    input.longRunMaxKm,
    input.returnSeed,
    input.confirmedLongRunKm,
    written,
  );
}

export function repairLoad(input: LoadInput, weeks: LoadWeek[]) {
  const future = weeks.slice(input.historyKm?.length ?? 0);
  const groups = new Map<number, LoadWeek[]>();
  const recovery = new Set(weeks.filter((w) => w.canonical === "recovery").map((w) => w.block));
  for (const phase of input.intent.phases) {
    const band = bandOf(input.intent, phase);
    const progress = future.filter((w) => w.week >= phase.start_week && w.week <= phase.end_week && w.role === "progress" && w.canonical !== "recovery");
    const last = progress.at(-1)?.lr;
    for (const w of progress) {
      if (last != null && w.lr != null) w.lr = Math.min(w.lr, last + 2.5);
      if (band && w.km > band.weekly_km_max + 2) w.km = band.weekly_km_max;
    }
  }
  for (const w of future) {
    if ((w.role === "progress" || w.role === "taper") && !recovery.has(w.block)) groups.set(w.block, [...(groups.get(w.block) ?? []), w]);
  }
  let previous: LoadWeek[] = [];
  const avg = (ws: LoadWeek[]) => ws.reduce((s, w) => s + w.km, 0) / ws.length;
  for (const group of groups.values()) {
    if (previous.length) {
      const limit = avg(previous) * 1.25 + 2;
      const phase = input.intent.phases.find((p) => p.canonical === group[0]!.canonical);
      const band = phase && bandOf(input.intent, phase);
      const higher = previous[0]!.canonical !== group[0]!.canonical && band && avg(previous) < band.weekly_km_min - 2;
      const ratio = limit / avg(group);
      if (!higher && ratio < 1) for (const w of group) w.km = floor(w.km * ratio);
    }
    previous = group;
  }
  for (const w of future) if (w.lr != null) w.lr = Math.min(w.lr, floor(w.km * (w.km < 60 ? 0.42 : 0.36)));
  return loadChecks(input, weeks);
}

export function measuredWeeks(scheduled: ScheduledOutcome, rows: ContentWeekRow[]) {
  return scheduled.weeks.map(({ week, sessions }) => {
    const row = rows.find((r) => r.week === week)!;
    let km = row.completedKm ?? 0,
      lr = row.completedLongKm ?? 0,
      dose = 0,
      intensity = 0,
      q = 0;
    const structure: string[] = [];
    const courses = [];
    for (const spec of sessions) {
      const distance = sessionKm(spec, easyMidOfZones(row.zones));
      const d = courseDose(spec, row.zones, DEFAULT_DOSE_COEFFICIENTS, true);
      if (distance == null || !(distance > 0) || !(d.loadPt > 0)) throw new Error("成课剂量或里程不可核实");
      const role = JSON.stringify([spec.type, spec.blocks.map((b) => [b.repeat, b.steps.map((s) => [s.step_kind, s.target, s.hr_cap_bpm, s.duration.kind])])]);
      courses.push({ role, easy: spec.type === "E", dose: d.loadPt, intensity: d.intensityKm, distance });
      km += distance;
      dose += d.loadPt;
      intensity += d.intensityKm;
      if (hasQualitySegment(spec, row.zones)) q++;
      if (spec.type === "LR") lr += distance;
      else if (spec.type !== "E") structure.push(JSON.stringify(spec.blocks));
    }
    return { week, km, lr, dose, intensity, q, courses, structure: structure.sort().join("|") };
  });
}

export function reviewLoad(
  input: LoadInput,
  weeks: LoadWeek[],
  rows: ContentWeekRow[],
  actual: ReturnType<typeof measuredWeeks>,
  repair: boolean,
  written?: ReadonlySet<number>,
) {
  const axis = weeks.map((w) => ({ ...w }));
  const seed = rollingSeed(input.baseline, input.recentWeeksKm);
  let changed = false;
  for (const { week, km, lr } of actual) {
    const w = axis[week - 1]!;
    const row = rows.find((r) => r.week === week)!;
    w.km = km;
    w.lr = lr || null;
    if (w.role === "race") continue;
    const history = input.historyKm?.length ?? 0;
    const previous = [...seed, ...axis.slice(input.returnSeed ? history : 0, week - 1).map((p) => p.km)].slice(-4);
    const maxKm = (previous.reduce((s, k) => s + k, 0) * 1.3) / 4 + 0.5;
    const share = km < 60 ? 0.42 : 0.36;
    const taperCap =
      w.role !== "taper"
        ? Infinity
        : input.distance === "HM"
          ? HM_TAPER_LONG_RUN_MAX_KM
          : 25 - 5 * axis.slice(0, week - 1).filter((p) => p.role === "taper").length;
    const cap = Math.min(input.longRunMaxKm ?? Infinity, longRunMaxKmOfZone(row.zones.easy), input.distance === "HM" ? HM_LONG_RUN_MAX_KM : Infinity, taperCap);
    if (lr > share * km + 0.5 || lr > cap || km > maxKm) {
      const limit = floor(Math.min(lr, cap, (share * (km - lr) + 0.5) / (1 - share), lr - Math.max(0, km - maxKm)));
      if (!repair || !row.longRunKm || limit <= 0 || Math.abs(limit - row.longRunKm) > 1.5) return "failed";
      row.lrLimit = limit;
      row.fillTarget = Math.min(row.totalKm, Math.min(km - lr + limit, maxKm) - (row.completedKm ?? 0));
      changed = true;
    }
  }
  if (changed) return "repair";
  return loadChecks(input, axis, written).every((c) => c.pass) ? "pass" : "failed";
}

export function reducedCourses(before: ReturnType<typeof measuredWeeks>[number]["courses"], after: typeof before) {
  const remaining = before.map((c) => ({ ...c })).sort((a, b) => a.dose - b.dose);
  for (const c of [...after].sort((a, b) => b.dose - a.dose)) {
    const i = remaining.findIndex((b) => b.role === c.role && b.dose + 1e-6 >= c.dose && b.intensity + 1e-6 >= c.intensity && b.distance + 1e-6 >= c.distance);
    if (i < 0) return false;
    const slot = remaining[i]!;
    if (!slot.easy) remaining.splice(i, 1);
    else {
      slot.dose -= c.dose;
      slot.distance -= c.distance;
      slot.intensity -= c.intensity;
    }
  }
  return remaining.every((c) => c.easy);
}
