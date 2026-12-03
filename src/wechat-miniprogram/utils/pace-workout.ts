import type { CustomWorkoutCard, WorkoutStep } from '../types/plan';
import type { PaceResult } from './paceCalculator';
import { formatPace, parsePaceSPerKm } from './raceStrategyRows';

const PACE_MARGIN_SECONDS = 3;
const MAX_PACE_MINUTE_DIGITS = 7;

export interface WorkoutPaceRange {
  label: string;
  distanceM: number;
  fast: string;
  slow: string;
  note: string | null;
}

export function workoutPaceRanges(result: PaceResult): WorkoutPaceRange[] {
  const finish = result.checkpoints[result.checkpoints.length - 1];
  const rows = result.rows.length ? result.rows : [{ ...finish, label: result.distance, pace: result.pace }];
  return rows.map((row, index) => {
    const pace = parsePaceSPerKm(row.pace, MAX_PACE_MINUTE_DIGITS) ?? 0;
    const startKm = rows[index - 1]?.end ?? 0;
    return {
      label: row.label,
      distanceM: Number(((row.end - startKm) * 1000).toFixed(3)),
      fast: formatPace(Math.max(1, pace - PACE_MARGIN_SECONDS)).replace('/km', ''),
      slow: formatPace(pace + PACE_MARGIN_SECONDS).replace('/km', ''),
      note: row.note || null,
    };
  });
}

export function buildPaceWorkout(
  ranges: WorkoutPaceRange[], date: string, saveToken: string,
): { card: CustomWorkoutCard } | { error: string } {
  const steps: WorkoutStep[] = [];
  let distanceM = 0;
  let durationS = 0;
  for (const [index, range] of ranges.entries()) {
    const fast = parsePaceSPerKm(range.fast, MAX_PACE_MINUTE_DIGITS);
    const slow = parsePaceSPerKm(range.slow, MAX_PACE_MINUTE_DIGITS);
    if (fast === null || slow === null) return { error: `请输入第 ${index + 1} 段的有效配速，例如 5:00` };
    if (fast > slow) return { error: `第 ${index + 1} 段的快端用时应小于或等于慢端` };
    steps.push({
      step_kind: 'work',
      duration: { kind: 'distance_m', value: range.distanceM },
      target: { kind: 'pace_s_km', low: slow, high: fast },
      note: range.note,
      hr_cap_bpm: null,
    });
    distanceM += range.distanceM;
    durationS += range.distanceM / 1000 * (fast + slow) / 2;
  }

  const name = `配速计划跑 ${saveToken.slice(-8).toUpperCase()}`;
  return {
    card: {
      save_token: saveToken,
      date,
      kind: 'run',
      name,
      summary: `${ranges.length} 段配速跑`,
      total_distance_m: Number(distanceM.toFixed(3)),
      total_duration_s: Math.round(durationS),
      estimated_dose: null,
      spec: { schema: 'run-workout/v1', name, date, note: null, blocks: [{ repeat: 1, steps }] },
    },
  };
}
