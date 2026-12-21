import { addDays, type LoadWeek, mondayOnOrBefore, shanghaiDay } from "@stride/contract";
import { isRunLikeActivity, normalizeSessionClass, QUALITY_SESSION_CLASSES } from "../../data/activityClassification.js";
import type { DailyTrainingLoad, SyncCoverage } from "../../data/dataProvider.js";
import { advancePmc, type PmcState } from "../master_plan/phasing/content/schedule/scheduler.js";
import type { PhasingActivityInput } from "../master_plan/phasing/evidence.js";

export interface RollingFacts {
  loads: DailyTrainingLoad[];
  coverage?: SyncCoverage | null;
  activities: (PhasingActivityInput & { labelId: string; date: Date; excludedFromPmc?: boolean; loadCoverage?: string; computedAt?: Date; syncedAt?: Date })[];
}

export function verifyRollingFacts(facts: RollingFacts | undefined, asOf: string) {
  const day = shanghaiDay(asOf);
  const monday = mondayOnOrBefore(day);
  const cutoff = Date.parse(asOf);
  if (!facts || !Number.isFinite(cutoff)) return { missing: day };
  const recent = facts.coverage?.stages.find((s) => s.stage === "recent_raw");
  const scanned = (date: string) =>
    recent?.scannedFrom &&
    recent.scannedTo &&
    recent.scannedFrom <= date &&
    date <= recent.scannedTo &&
    ["ready", "ready_with_gaps"].includes(recent.readiness) &&
    !recent.gaps.some((g) => g.from <= date && date <= g.to && g.kind !== "empty");
  const unique = new Map<string, RollingFacts["activities"][number]>();
  for (const a of facts.activities) {
    if (
      !a.labelId ||
      !Number.isFinite(a.date?.getTime()) ||
      a.date.getTime() > cutoff ||
      (a.syncedAt && a.syncedAt.getTime() > cutoff) ||
      (a.computedAt && a.computedAt.getTime() > cutoff)
    )
      return { missing: a.shanghaiDay };
    const previous = unique.get(a.labelId);
    if (previous && JSON.stringify(previous) !== JSON.stringify(a)) return { missing: a.shanghaiDay };
    unique.set(a.labelId, a);
  }
  const all = [...unique.values()];
  const activities = all.filter(isRunLikeActivity);
  const loads = new Map(facts.loads.map((l) => [l.date, l]));
  let pmc: PmcState | undefined;
  let dayStart: PmcState | undefined;
  for (let date = addDays(monday, -28); date <= day; date = addDays(date, 1)) {
    const load = loads.get(date);
    if (date === day && !all.some((a) => a.shanghaiDay === day) && load?.coverageStatus === "rest_confirmed") dayStart = pmc;
    const actual = all.filter((a) => a.shanghaiDay === date);
    if (actual.some((a) => isRunLikeActivity(a) && !(a.distanceM != null && Number.isFinite(a.distanceM) && a.distanceM > 0))) return { missing: date };
    if (load?.computedAt && !(load.computedAt.getTime() <= cutoff)) return { missing: date };
    const counted = actual.filter((a) => !a.excludedFromPmc);
    const valid = counted.every(
      (a) => a.strideDose != null && Number.isFinite(a.strideDose) && a.strideDose >= 0 && (a.loadCoverage == null || a.loadCoverage === "complete"),
    );
    if (!load || !["complete", "rest_confirmed"].includes(load.coverageStatus)) {
      if (date < day && scanned(date)) {
        pmc = undefined;
        continue;
      }
      if (!load && pmc && scanned(date) && counted.length > 0 && valid && counted.every((a) => a.loadCoverage === "complete")) {
        pmc = advancePmc(
          pmc,
          counted.reduce((sum, a) => sum + a.strideDose!, 0),
        );
        continue;
      }
      return { missing: date };
    }
    if (!valid) return { missing: date };
    const dose = counted.reduce((total, a) => total + a.strideDose!, 0);
    const { acuteLoad: acute, chronicLoad: chronic } = load;
    if (
      acute == null ||
      chronic == null ||
      !Number.isFinite(acute) ||
      !Number.isFinite(chronic) ||
      acute < 0 ||
      chronic < 0 ||
      !Number.isFinite(load.trainingDose)
    )
      return { missing: date };
    if (Math.abs(dose - load.trainingDose) > 0.0001 || (load.coverageStatus === "rest_confirmed" && actual.length)) {
      if (date !== day || !pmc || !actual.length || counted.some((a) => a.loadCoverage !== "complete") || dose <= load.trainingDose) return { missing: date };
      pmc = advancePmc(pmc, dose);
    } else pmc = { acute, chronic };
  }
  if (!pmc || pmc.chronic <= 0) return { missing: day };
  const runs = activities.filter((a) => a.shanghaiDay >= monday && a.shanghaiDay <= day);
  return { pmc, dayStart, activities, runs, monday, km: runs.reduce((n, a) => n + a.distanceM! / 1000, 0) };
}

export function cannotCompleteWeek(runs: PhasingActivityInput[], remaining: number[], maxDays: number, quality: number, double: boolean, day: string) {
  if (!remaining.length || new Set(runs.map((a) => a.shanghaiDay)).size >= maxDays) return true;
  const classes = runs.map((a) => normalizeSessionClass(a.strideSessionClass));
  if (classes.some((c) => c == null || !["easy", "recovery", "strides", ...QUALITY_SESSION_CLASSES].includes(c))) return false;
  if (!remaining.includes(6)) return true;
  if (addDays(mondayOnOrBefore(day), 5) === day) {
    const sat = runs.filter((a) => a.shanghaiDay === day);
    if (sat.some((a) => !["easy", "recovery"].includes(a.strideSessionClass ?? "")) || sat.reduce((n, a) => n + (a.distanceM ?? 0), 0) > 8100) return true;
  }
  const completed = classes.filter((c) => QUALITY_SESSION_CLASSES.has(c!)).length;
  return !double && quality > completed + remaining.filter((d) => d < 5).length + 1;
}

export function seasonPeak(runs: RollingFacts["activities"], weeks: LoadWeek[], history: { monday: string; since: number }[], start: string, through: number) {
  let peak = 0;
  for (const { monday, since } of history) {
    const index = (Date.parse(monday) - Date.parse(start)) / 604800000;
    const week = weeks[index];
    if (!week || week.week > through || week.role === "race" || week.role === "taper") continue;
    for (const run of runs) {
      const kind = normalizeSessionClass(run.strideSessionClass);
      if (
        (kind === "long_easy" || kind === "long_quality") &&
        run.date.getTime() >= since &&
        mondayOnOrBefore(run.shanghaiDay) === monday &&
        run.durationS != null &&
        run.durationS > 0 &&
        run.loadCoverage === "complete" &&
        !run.excludedFromPmc &&
        run.distanceM != null &&
        Number.isFinite(run.distanceM)
      )
        peak = Math.max(peak, run.distanceM / 1000);
    }
  }
  return peak;
}
