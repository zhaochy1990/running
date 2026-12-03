import type { CustomWorkoutCard, WorkoutStep } from '../types/plan';
import type { PaceResult } from './paceCalculator';
import { formatPace, parsePaceSPerKm } from './raceStrategyRows';

const PACE_MARGIN_SECONDS = 3;
const MAX_PACE_MINUTE_DIGITS = 7;

export interface WorkoutPaceRange {
  label: string;
  distanceM: number;
  targetPace: string;
  marginSeconds: string;
  note: string | null;
  legacySavedRange?: string;
}

type WorkoutPaceMargin = Pick<WorkoutPaceRange, 'marginSeconds' | 'legacySavedRange'>;
export type WorkoutPaceDraftRange = WorkoutPaceMargin | { fast: string; slow: string };

function restorePaceMargin(
  pace: number, draft: WorkoutPaceDraftRange | undefined, saved: boolean,
): WorkoutPaceMargin {
  if (!draft) return { marginSeconds: String(PACE_MARGIN_SECONDS) };
  if ('marginSeconds' in draft) {
    const { marginSeconds, legacySavedRange } = draft;
    return saved && legacySavedRange ? { marginSeconds, legacySavedRange } : { marginSeconds };
  }

  const fast = parsePaceSPerKm(draft.fast, MAX_PACE_MINUTE_DIGITS);
  const slow = parsePaceSPerKm(draft.slow, MAX_PACE_MINUTE_DIGITS);
  if (fast === null || slow === null || fast > slow) return { marginSeconds: String(PACE_MARGIN_SECONDS) };

  const margin = Math.max(Math.abs(pace - fast), Math.abs(slow - pace));
  const marginSeconds = String(margin);
  if (saved && (fast !== Math.max(1, pace - margin) || slow !== Math.max(1, pace + margin))) {
    return { marginSeconds, legacySavedRange: `${formatPace(fast).replace('/km', '')}–${formatPace(slow)}` };
  }
  return { marginSeconds };
}

export function workoutPaceRanges(
  result: PaceResult, draftRanges: readonly WorkoutPaceDraftRange[] = [], saved = false,
): WorkoutPaceRange[] {
  const finish = result.checkpoints[result.checkpoints.length - 1];
  const rows = result.rows.length ? result.rows : [{ ...finish, label: result.distance, pace: result.pace }];
  return rows.map((row, index) => {
    const pace = parsePaceSPerKm(row.pace, MAX_PACE_MINUTE_DIGITS) ?? 0;
    const startKm = rows[index - 1]?.end ?? 0;
    return {
      label: row.label,
      distanceM: Number(((row.end - startKm) * 1000).toFixed(3)),
      targetPace: row.pace,
      ...restorePaceMargin(pace, draftRanges[index], saved),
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
    const pace = parsePaceSPerKm(range.targetPace, MAX_PACE_MINUTE_DIGITS) ?? 0;
    const margin = Number(range.marginSeconds);
    if (!/^\d+$/.test(range.marginSeconds) || !Number.isSafeInteger(pace + margin)) {
      return { error: `第 ${index + 1} 段的分段配速偏差须为非负整数秒` };
    }
    const fast = Math.max(1, pace - margin);
    const slow = Math.max(1, pace + margin);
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
