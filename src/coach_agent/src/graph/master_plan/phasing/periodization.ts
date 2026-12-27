import { addDays, mondayOnOrBefore } from "@stride/contract";
import { z } from "zod/v4";
import { isRunLikeActivity, normalizeSessionClass } from "../../../data/activityClassification.js";
import type { PhaseEvidence, PhasingActivityInput } from "./evidence.js";
import type { PhaseCanonical } from "./intent.js";

export const RecentTrainingSchema = z.object({
  weekly_run_days_last6: z.array(z.int().min(0).max(7)).length(6),
  regular_running_weeks_last6: z.int().min(0).max(6),
  longest_running_gap_days_last6: z.int().min(0).max(42),
  weekly_quality_sessions_last4: z.array(z.int().nonnegative()).length(4),
  quality_weeks_last4: z.int().min(0).max(4),
  foundation_credit: z.boolean(),
  early_quality_credit: z.boolean(),
});

export function recentTraining(rows: readonly PhasingActivityInput[], asOf: string): z.infer<typeof RecentTrainingSchema> {
  const first = addDays(mondayOnOrBefore(asOf), -42);
  const days = new Map(Array.from({ length: 42 }, (_, i) => [addDays(first, i), i] as const));
  const ran = new Set<number>();
  const quality = [0, 0, 0, 0];
  for (const row of rows) {
    const i = days.get(row.shanghaiDay);
    if (i === undefined || !isRunLikeActivity(row) || !(Number(row.distanceM) > 0)) continue;
    ran.add(i);
    const w = Math.floor(i / 7) - 2;
    const cls = normalizeSessionClass(row.strideSessionClass);
    const type = row.strideSessionSubtype;
    if (
      w >= 0 &&
      (cls === "quality" || cls === "long_quality") &&
      (((type === "R" || type === "I" || type === "T") && row.strideHasRitWork !== false) || (type === "mixed" && row.strideHasRitWork === true))
    )
      quality[w] = quality[w]! + 1;
  }
  const weekly = [0, 0, 0, 0, 0, 0];
  let gap = 0,
    longest = 0;
  for (const i of days.values()) {
    if (ran.has(i)) {
      const w = Math.floor(i / 7);
      weekly[w] = weekly[w]! + 1;
      gap = 0;
    } else longest = Math.max(longest, ++gap);
  }
  const regular = weekly.filter((n) => n >= 4).length;
  const foundation = regular >= 5 && weekly.every((n) => n > 0) && longest <= 7;
  const covered = quality.filter((n) => n > 0).length;
  return {
    weekly_run_days_last6: weekly,
    regular_running_weeks_last6: regular,
    longest_running_gap_days_last6: longest,
    weekly_quality_sessions_last4: quality,
    quality_weeks_last4: covered,
    foundation_credit: foundation,
    early_quality_credit: foundation && covered >= 3,
  };
}

const phases = ["foundation", "early_quality", "transition_quality", "final_quality"] as const;
const priority = [
  [1, 2, 3, 13, 21, 23, 25, 27, 29, 30],
  [7, 8, 9, 18, 19, 20],
  [10, 11, 12, 14, 15, 16],
  [4, 5, 6, 17, 22, 24, 26, 28],
];
const ranked = priority.flatMap((list, phase) => list.map((rank) => ({ rank, phase }))).sort((a, b) => a.rank - b.rank);
export const MAX_SEASON_WEEKS = ranked.length;

export function allocateDaniels(weeks: number, skip: 0 | 1 | 2): number[] {
  if (!Number.isInteger(weeks) || weeks < 1 || weeks > [MAX_SEASON_WEEKS, 18, 12][skip]!) throw new RangeError("备赛周数不符合阶段跳过条件");
  const counts = [0, 0, 0, 0];
  for (const { phase } of ranked.filter((item) => item.phase >= skip).slice(0, weeks)) counts[phase] = counts[phase]! + 1;
  return counts;
}

export function seasonLayout(evidence: PhaseEvidence, total: number) {
  const recovery = postRaceRecoveryGate(evidence.last_race, total) ? 1 : 0;
  const effective = total - recovery;
  const credit = evidence.recent_training;
  const skipBase = effective <= 18 && credit?.foundation_credit && !evidence.injury_return && !evidence.injuries.some((i) => /^active/i.test(i.status));
  const skipped = skipBase ? (effective <= 12 && credit.early_quality_credit ? 2 : 1) : 0;
  const sizes = allocateDaniels(effective, skipped);
  const layout: { canonical: PhaseCanonical; weeks: number }[] = [];
  if (recovery) layout.push({ canonical: "recovery", weeks: recovery });
  phases.forEach((canonical, i) => {
    if (sizes[i]) layout.push({ canonical, weeks: sizes[i]! });
  });
  const limitToEasy = effective <= 3 && skipped !== 2;
  return { layout, skipped, effective, limitToEasy };
}

export function postRaceRecoveryGate(lastRace: PhaseEvidence["last_race"], runwayWeeks: number): boolean {
  if (runwayWeeks < 2 || lastRace == null) return false;
  const { days_ago: days, distance_km: km } = lastRace;
  if (km >= 32) return days <= 14;
  if (km >= 16) return days <= 7 && runwayWeeks >= 12;
  return false;
}
