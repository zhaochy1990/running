import { isDeepStrictEqual } from "node:util";
import { addDays, type LoadWeek, mondayOnOrBefore, RunWorkoutSchema, shanghaiDay, type WeeklyPlan, workoutTotals } from "@stride/contract";
import { isRunLikeActivity, normalizeSessionClass, QUALITY_SESSION_CLASSES } from "../../data/activityClassification.js";
import type { DailyTrainingLoad, DataProvider, FixedRun, ReservedWorkout, SyncCoverage } from "../../data/dataProvider.js";
import type { ContextSnapshot } from "../master_plan/context.js";
import { type AvailabilityConstraints, doubleSessionAllowed } from "../master_plan/phasing/content/schedule/availability.js";
import { DOUBLE_ADMISSION_KM } from "../master_plan/phasing/content/schedule/gates.js";
import { advancePmc, type PmcState } from "../master_plan/phasing/content/schedule/scheduler.js";
import { sessionKm } from "../master_plan/phasing/content/validators.js";
import type { PhasingActivityInput } from "../master_plan/phasing/evidence.js";
import { estimatePlannedRunLoad } from "../training_load/plannedRunLoad.js";

export async function rollingMasterForDay(source: Pick<DataProvider, "getMasterPlanMetadataForDate">, user: string, day: string, start?: string) {
  const current = await source.getMasterPlanMetadataForDate(user, day);
  if (current?.status === "active" || !start || start !== addDays(mondayOnOrBefore(day), 7)) return current;
  const next = await source.getMasterPlanMetadataForDate(user, start);
  return next?.status === "active" && next.content.start_date === start ? next : current;
}

export function knownRollingClass(a: PhasingActivityInput) {
  return ["easy", "recovery", "strides", "quality", "interval", "tempo", "long_easy", "long_quality", "race"].includes(a.strideSessionClass ?? "");
}

export interface RollingFacts {
  fixed?: FixedRun[];
  reserved?: ReservedWorkout[];
  loads: DailyTrainingLoad[];
  coverage?: SyncCoverage | null;
  activities: (PhasingActivityInput & {
    labelId: string;
    date: Date;
    laps?: { lapIndex: number; lapType: string | null; exerciseType?: number | null; distanceM: number | null; durationS: number | null }[];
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

  const late = facts.fixed?.find((r) => [r.pushedAt, r.updatedAt].some((t) => t && !(t.getTime() <= cutoff)));
  if (late) return { missing: late.date, watch: true };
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
    if (!load) {
      if (!replay || !pmc) return { missing: date };
      pmc = advancePmc(pmc, dose);
      continue;
    }
    const partial = load.coverageStatus === "partial";
    if (
      partial &&
      (!replay ||
        !actual.some((a) => a.excludedFromPmc) ||
        !load.computedAt ||
        actual.some((a) => !a.computedAt || !Number.isFinite(a.computedAt.getTime()) || a.computedAt > load.computedAt!))
    )
      return { missing: date };
    const { acuteLoad: acute, chronicLoad: chronic, trainingDose } = load;
    if (
      acute == null ||
      chronic == null ||
      ![acute, chronic, trainingDose].every((n) => Number.isFinite(n) && n >= 0) ||
      !["complete", "rest_confirmed", "partial"].includes(load.coverageStatus)
    )
      return { missing: date };
    if (!partial && date === day && pmc && counted.length && dose > trainingDose + 0.0001 && (!recent || scanned(day))) {
      pmc = advancePmc(pmc, dose);
      continue;
    }
    if (
      Math.abs(dose - trainingDose) > 0.0001 ||
      (load.coverageStatus === "rest_confirmed") !== (actual.length === 0) ||
      actual.some((a) => (!partial && a.excludedFromPmc) || (a.computedAt && load.computedAt && a.computedAt > load.computedAt))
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
  return {
    pmc,
    calendarRead: Array.isArray(facts.fixed) && Array.isArray(facts.reserved),
    reserved: facts.reserved ?? [],
    fixed: facts.fixed ?? [],
    initial,
    todayDose,
    dayStart,
    activities,
    runs,
    monday,
    km: runs.reduce((n, a) => n + a.distanceM! / 1000, 0),
  };
}

export function reservedCalendar(rows: ReservedWorkout[], firstOpen: string | undefined) {
  const ordered = [...rows].sort((a, b) => a.date.localeCompare(b.date) || a.id.localeCompare(b.id));
  const conflict = ordered.find((r) => (!r.watch && r.kind === "run" && firstOpen && r.date >= firstOpen) || r.kind === "strength");
  return { ordered, conflict };
}

export function verifiedReservedRun(
  r: ReservedWorkout,
  calibration: ContextSnapshot["running_calibration"],
  asOf: string,
  firstOpen: string,
  dayClear: boolean,
) {
  const parsed = RunWorkoutSchema.safeParse(r.spec);
  const day = shanghaiDay(asOf),
    cutoff = Date.parse(asOf);
  if (
    !r.id ||
    r.date < day ||
    (r.date === day && !dayClear) ||
    r.date >= firstOpen ||
    r.watch ||
    r.kind !== "run" ||
    !parsed.success ||
    parsed.data.date !== r.date ||
    (!parsed.data.type && !parsed.data.blocks.every((b) => b.steps.every((s) => s.target.kind === "pace_s_km"))) ||
    (r.updatedAt && !(r.updatedAt.getTime() <= cutoff)) ||
    !calibration?.threshold_speed_mps ||
    (r.dose === null && !["high", "medium"].includes(calibration.threshold_speed_confidence)) ||
    calibration.as_of_date > day ||
    (calibration.computed_at && !(Date.parse(calibration.computed_at) <= cutoff))
  )
    return null;
  const spec = parsed.data;
  const distance = workoutTotals(spec).total_distance_m;
  const km = distance === null ? sessionKm(spec) : distance / 1000;
  if (!km || !Number.isFinite(km) || !r.meters || !(Math.abs(km * 1000 - r.meters) <= 1)) return null;
  const load = estimatePlannedRunLoad(spec, calibration.threshold_speed_mps, calibration.threshold_hr, calibration.rhr_baseline);
  if (!load || load.unestimatedSteps || !(Math.round(load.expectedDose) > 0) || (r.dose !== null && r.dose !== Math.round(load.expectedDose))) return null;
  return { spec, meters: km * 1000, dose: Math.round(load.expectedDose) };
}

export function cannotCompleteWeek(
  runs: PhasingActivityInput[],
  remaining: number[],
  maxDays: number,
  week: LoadWeek,
  availability: AvailabilityConstraints,
  day: string,
) {
  if (!remaining.length || new Set(runs.map((a) => a.shanghaiDay)).size >= maxDays) return true;
  const classes = runs.map((a) => normalizeSessionClass(a.strideSessionClass));
  if (classes.some((c) => c == null || !["easy", "recovery", "strides", ...QUALITY_SESSION_CLASSES].includes(c))) return false;
  if (week.lr != null && !remaining.includes(6)) return true;
  if (addDays(mondayOnOrBefore(day), 5) === day) {
    const sat = runs.filter((a) => a.shanghaiDay === day);
    if (sat.some((a) => !["easy", "recovery"].includes(a.strideSessionClass ?? "")) || sat.reduce((n, a) => n + (a.distanceM ?? 0), 0) > 8100) return true;
  }
  const completed = classes.filter((c) => QUALITY_SESSION_CLASSES.has(c!)).length;
  const km = runs.reduce((sum, a) => sum + (a.distanceM ?? 0) / 1000, 0);
  return (
    km >= week.km + Math.max(3, week.km * 0.03) ||
    (!doubleSessionAllowed(week.km, DOUBLE_ADMISSION_KM, availability) && week.q > completed + remaining.filter((d) => d < 5).length + 1)
  );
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

function matchesPush(spec: unknown, row: FixedRun) {
  if (isDeepStrictEqual(spec, row.spec)) return true;
  if (row.date === row.planned || typeof spec !== "object" || !spec) return false;
  const { type: _, purpose: __, ...rest } = spec as Record<string, unknown>;
  const normalized = JSON.parse(JSON.stringify(rest, (key, value) => (value === null && ["note", "hr_cap_bpm", "rest"].includes(key) ? undefined : value)));
  return isDeepStrictEqual(normalized, row.spec);
}

export function pendingRuns(sessions: WeeklyPlan["sessions"], fixed: NonNullable<RollingFacts["fixed"]>, runs: RollingFacts["activities"]) {
  const pending: WeeklyPlan["sessions"] = [];
  const used = new Set<string>();
  for (const s of sessions) {
    const matches = fixed.filter((r) => r.date === s.date && r.index === s.session_index);
    const match = matches[0];
    if (!matches.length && s.spec && !runs.some((a) => a.shanghaiDay === s.date)) {
      pending.push(s);
      continue;
    }
    if (matches.length !== 1 || !match || !s.spec || !matchesPush(s.spec, match)) return null;
    if (match.status === "pushed" && !match.label) {
      if (runs.some((a) => a.shanghaiDay === s.date && (!match.pushedAt || !a.durationS || a.date.getTime() + a.durationS * 1000 >= match.pushedAt.getTime())))
        return null;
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
    if (kind !== "quality" || !a.laps?.length || !a.durationS || !a.distanceM) return null;
    const grouped = a.laps.filter((l) => l.lapType === "type2");
    const laps = grouped.length
      ? grouped.map((l) => ({
          ...l,
          lapType: ({ 1: "warmup", 2: "work", 3: "cooldown", 4: "recovery" } as Record<number, string>)[l.exerciseType ?? 0] ?? null,
        }))
      : a.laps;
    if (new Set(laps.map((l) => l.lapIndex)).size !== laps.length) return null;
    let metres = 0,
      seconds = 0,
      work = 0;
    for (const l of laps) {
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

export function effectiveFixedWeek(doc: WeeklyPlan, monday: string, fixed: FixedRun[]) {
  return checkFixedWeek(doc, monday, fixed).doc;
}

export function checkFixedWeek(doc: WeeklyPlan, monday: string, fixed: FixedRun[]) {
  const sessions = [...doc.sessions];
  const end = addDays(monday, 6);
  const seen = new Set<string>();
  for (const row of fixed) {
    if (row.monday !== monday && !(row.date >= monday && row.date <= end) && !(row.planned >= monday && row.planned <= end)) continue;
    const key = row.planned + "-" + row.index;
    if (seen.has(key) || row.monday !== monday || mondayOnOrBefore(row.planned) !== monday || mondayOnOrBefore(row.date) !== monday)
      return { doc: null, missing: row };
    seen.add(key);
    const i = doc.sessions.findIndex((s) => s.date === row.planned && s.session_index === row.index && s.kind === "run");
    const s = doc.sessions[i];
    if (!s?.spec) return { doc: null, missing: row };
    const spec = { ...s.spec, date: row.date };
    if (!matchesPush(spec, row)) return { doc: null, missing: row };
    sessions[i] = { ...s, date: row.date, spec } as typeof s;
  }
  return { doc: { ...doc, sessions } };
}

export function longRunResidual(input: {
  monday: string;
  since: number | undefined;
  runs: RollingFacts["activities"];
  remaining: number[];
  daysMax: number;
  double: boolean;
  quality: number;
  km: number;
  target: number;
  lr: number | null;
  easy: number;
  easyFast?: number | undefined;
  capMinutes: number;
  windows: number[] | null;
}) {
  const easyFast = input.easyFast ?? input.easy;
  const longs = input.runs.filter((a) => a.strideSessionClass?.startsWith("long_"));
  const a = longs[0];
  if (
    longs.length !== 1 ||
    !a ||
    a.strideSessionClass !== "long_easy" ||
    !a.labelId ||
    input.since == null ||
    !(a.date.getTime() >= input.since) ||
    shanghaiDay(a.date.toISOString()) !== a.shanghaiDay ||
    mondayOnOrBefore(a.shanghaiDay) !== input.monday ||
    a.algorithmVersion !== 2 ||
    a.loadCoverage !== "complete" ||
    a.excludedFromPmc ||
    !(
      a.distanceM &&
      a.durationS &&
      a.strideDose &&
      a.distanceM > 0 &&
      a.durationS > 0 &&
      a.strideDose > 0 &&
      Number.isFinite(a.distanceM + a.durationS + a.strideDose)
    ) ||
    input.lr == null ||
    !(easyFast > 0 && easyFast <= input.easy)
  )
    return null;
  if (
    a.laps?.some(
      (l) =>
        ((l.lapType === "type2" && l.exerciseType === 2) || l.lapType === "work") &&
        (!l.durationS ||
          !l.distanceM ||
          l.durationS <= 0 ||
          l.distanceM <= 0 ||
          !Number.isFinite(l.durationS + l.distanceM) ||
          (l.durationS * 1000) / l.distanceM < easyFast - 0.5),
    )
  )
    return null;
  const distance = a.distanceM / 1000;
  const lacking = Math.max(0, input.quality - input.runs.filter((r) => QUALITY_SESSION_CLASSES.has(r.strideSessionClass ?? "")).length);
  const capacity = input.remaining
    .map((d) => (Math.min(input.capMinutes, input.windows?.[d] ?? Infinity) * 60) / input.easy)
    .sort((a, b) => b - a)
    .slice(0, Math.max(0, input.daysMax))
    .reduce((a, b) => a + b, 0);
  const impossible =
    !input.remaining.length ||
    input.daysMax <= 0 ||
    (!input.double &&
      (lacking > input.remaining.filter((d) => d < 5).length || (lacking === 0 && input.km + capacity < input.target - Math.max(3, input.target * 0.03))));
  return { distance, impossible };
}
