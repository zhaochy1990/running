import { isDeepStrictEqual } from "node:util";
import { addDays, type LoadWeek, mondayOnOrBefore, shanghaiDay, type WeeklyPlan } from "@stride/contract";
import { isRunLikeActivity, normalizeSessionClass, QUALITY_SESSION_CLASSES } from "../../data/activityClassification.js";
import type { DailyTrainingLoad, SyncCoverage } from "../../data/dataProvider.js";
import { advancePmc, type PmcState } from "../master_plan/phasing/content/schedule/scheduler.js";
import type { PhasingActivityInput } from "../master_plan/phasing/evidence.js";

export interface RollingFacts {
  fixed?: { index: number; status: string; label: string | null; spec: unknown }[];
  loads: DailyTrainingLoad[];
  coverage?: SyncCoverage | null;
  activities: (PhasingActivityInput & {
    labelId: string;
    date: Date;
    laps?: { lapIndex: number; lapType: string | null; distanceM: number | null; durationS: number | null }[];
    algorithmVersion?: number;
    calibrationId?: string | null;
    excludedFromPmc?: boolean;
    loadCoverage?: string;
    computedAt?: Date;
    syncedAt?: Date;
  })[];
}

export function verifyRollingFacts(facts: RollingFacts | undefined, asOf: string) {
  const day = shanghaiDay(asOf);
  const monday = mondayOnOrBefore(day);
  const cutoff = Date.parse(asOf);
  if (!facts || !Number.isFinite(cutoff)) return { missing: day };
  const readiness = facts.coverage?.readiness?.recentAnalysis;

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
  let initial: PmcState | undefined;
  let todayDose = 0;
  for (let date = addDays(monday, -28); date <= day; date = addDays(date, 1)) {
    const load = loads.get(date);
    if (date === day && !all.some((a) => a.shanghaiDay === day) && load?.coverageStatus === "rest_confirmed") dayStart = pmc;
    if (recent?.gaps.some((g) => g.from <= date && date <= g.to && g.kind !== "empty")) return { missing: date };
    const actual = all.filter((a) => a.shanghaiDay === date);
    if (actual.some((a) => isRunLikeActivity(a) && !(a.distanceM != null && Number.isFinite(a.distanceM) && a.distanceM > 0))) return { missing: date };
    if (load?.computedAt && !(load.computedAt.getTime() <= cutoff)) return { missing: date };
    const counted = actual.filter((a) => !a.excludedFromPmc);
    if (
      facts.loads.filter((l) => l.date === date).length > 1 ||
      (load && load.algorithmVersion !== 2) ||
      actual.some(
        (a) => a.algorithmVersion !== 2 || (load && a.calibrationId !== load.calibrationId) || (a.computedAt && a.syncedAt && a.computedAt < a.syncedAt),
      )
    )
      return { missing: date };
    if (counted.some((a) => a.strideDose == null || !Number.isFinite(a.strideDose) || a.strideDose < 0 || a.loadCoverage !== "complete"))
      return { missing: date };
    const dose = counted.reduce((total, a) => total + a.strideDose!, 0);
    if (date === day) {
      initial = pmc;
      todayDose = dose;
    }
    const replay =
      (!readiness || ["ready", "ready_with_gaps"].includes(readiness)) &&
      pmc &&
      counted.length > 0 &&
      scanned(date) &&
      new Set(actual.map((a) => a.calibrationId)).size === 1;
    if (!load || load.coverageStatus === "partial") {
      if (!replay || !pmc || (load && !actual.some((a) => a.excludedFromPmc))) return { missing: date };
      pmc = advancePmc(pmc, dose);
      continue;
    }
    const { acuteLoad: acute, chronicLoad: chronic, trainingDose } = load;
    if (
      acute == null ||
      chronic == null ||
      ![acute, chronic, trainingDose].every((n) => Number.isFinite(n) && n >= 0) ||
      !["complete", "rest_confirmed"].includes(load.coverageStatus)
    )
      return { missing: date };
    if (date === day && pmc && counted.length && dose > trainingDose + 0.0001 && (!recent || scanned(day))) {
      pmc = advancePmc(pmc, dose);
      continue;
    }
    if (
      Math.abs(dose - trainingDose) > 0.0001 ||
      (load.coverageStatus === "rest_confirmed") !== (actual.length === 0) ||
      actual.some((a) => a.excludedFromPmc || (a.computedAt && load.computedAt && a.computedAt > load.computedAt))
    )
      return { missing: date };
    if (pmc) {
      const expected = advancePmc(pmc, dose);
      if (Math.abs(expected.acute - acute) > 0.00011 || Math.abs(expected.chronic - chronic) > 0.00011) return { missing: date };
    }
    pmc = { acute, chronic };
  }
  if (!pmc || pmc.chronic <= 0) return { missing: day };
  const runs = activities.filter((a) => a.shanghaiDay >= monday && a.shanghaiDay <= day);
  return { pmc, fixed: facts.fixed ?? [], initial, todayDose, dayStart, activities, runs, monday, km: runs.reduce((n, a) => n + a.distanceM! / 1000, 0) };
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

export function pendingRuns(sessions: WeeklyPlan["sessions"], fixed: NonNullable<RollingFacts["fixed"]>, runs: RollingFacts["activities"]) {
  const pending: WeeklyPlan["sessions"] = [];
  const used = new Set<string>();
  for (const s of sessions) {
    const matches = fixed.filter((r) => r.index === s.session_index);
    const match = matches[0];
    if (matches.length !== 1 || !match || !s.spec || !isDeepStrictEqual(s.spec, match.spec)) return null;
    if (match.status === "pushed" && !match.label) {
      pending.push(s);
      continue;
    }
    if (
      match.status !== "completed" ||
      !match.label ||
      used.has(match.label) ||
      !runs.some((a) => a.labelId === match.label && a.shanghaiDay === s.date && !a.excludedFromPmc)
    )
      return null;
    used.add(match.label);
  }
  return pending;
}

export function completedWork(runs: RollingFacts["activities"], easy: number) {
  let quality = 0,
    intensity = 0;
  for (const a of runs) {
    if (a.excludedFromPmc) return null;
    const kind = normalizeSessionClass(a.strideSessionClass);
    if (kind === "easy" || kind === "recovery") continue;
    if (kind !== "quality" || !a.laps?.length || !a.durationS || !a.distanceM || new Set(a.laps.map((l) => l.lapIndex)).size !== a.laps.length) return null;
    let metres = 0,
      seconds = 0,
      work = 0;
    for (const l of a.laps) {
      if (!l.distanceM || !l.durationS || l.distanceM <= 0 || l.durationS <= 0 || !Number.isFinite(l.distanceM + l.durationS)) return null;
      metres += l.distanceM;
      seconds += l.durationS;
      const fast = (l.durationS * 1000) / l.distanceM < easy - 0.5;
      if (l.lapType === "work" && fast) work += l.distanceM;
      else if (fast || !["warmup", "cooldown", "recovery", "rest"].includes(l.lapType ?? "")) return null;
    }
    if (!work || Math.abs(metres - a.distanceM) > 1 || Math.abs(seconds - a.durationS) > 1) return null;
    intensity += work / 1000;
    quality++;
  }
  return { quality, intensity };
}
