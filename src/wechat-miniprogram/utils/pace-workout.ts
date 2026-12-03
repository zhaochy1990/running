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
  rangeLabel: string;
  note: string | null;
  legacySavedRange?: string;
  legacyDraftAdjusted?: boolean;
}

type WorkoutPaceMargin = Pick<WorkoutPaceRange, 'marginSeconds' | 'legacySavedRange' | 'legacyDraftAdjusted'>;
export type WorkoutPaceDraftRange = WorkoutPaceMargin | { fast: string; slow: string };

function paceWorkoutBounds(targetPace: string, marginSeconds: string): { fast: number; slow: number } | null {
  const pace = parsePaceSPerKm(targetPace, MAX_PACE_MINUTE_DIGITS) ?? 0;
  const margin = Number(marginSeconds);
  if (!/^\d+$/.test(marginSeconds) || !Number.isSafeInteger(pace + margin)) return null;
  return { fast: Math.max(1, pace - margin), slow: Math.max(1, pace + margin) };
}

function formatPaceBounds(fast: number, slow: number): string {
  return `${formatPace(fast).replace('/km', '')}–${formatPace(slow)}`;
}

export function paceWorkoutRangeLabel(targetPace: string, marginSeconds: string): string {
  const bounds = paceWorkoutBounds(targetPace, marginSeconds);
  return bounds ? formatPaceBounds(bounds.fast, bounds.slow) : '';
}

function restorePaceMargin(
  pace: number, draft: WorkoutPaceDraftRange | undefined, saved: boolean,
): WorkoutPaceMargin {
  if (!draft) return { marginSeconds: String(PACE_MARGIN_SECONDS) };
  if ('marginSeconds' in draft) {
    const { marginSeconds, legacySavedRange, legacyDraftAdjusted } = draft;
    return saved ? { marginSeconds, ...(legacySavedRange && { legacySavedRange }) }
      : { marginSeconds, ...(legacyDraftAdjusted && { legacyDraftAdjusted }) };
  }

  const fast = parsePaceSPerKm(draft.fast, MAX_PACE_MINUTE_DIGITS);
  const slow = parsePaceSPerKm(draft.slow, MAX_PACE_MINUTE_DIGITS);
  if (fast === null || slow === null || fast > slow) {
    return { marginSeconds: String(PACE_MARGIN_SECONDS), legacyDraftAdjusted: true };
  }

  const margin = Math.max(Math.abs(pace - fast), Math.abs(slow - pace));
  const marginSeconds = String(margin);
  if (fast !== Math.max(1, pace - margin) || slow !== Math.max(1, pace + margin)) {
    return saved ? { marginSeconds, legacySavedRange: formatPaceBounds(fast, slow) }
      : { marginSeconds, legacyDraftAdjusted: true };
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
    const margin = restorePaceMargin(pace, draftRanges[index], saved);
    return {
      label: row.label,
      distanceM: Number(((row.end - startKm) * 1000).toFixed(3)),
      targetPace: row.pace,
      ...margin,
      rangeLabel: margin.legacySavedRange ?? paceWorkoutRangeLabel(row.pace, margin.marginSeconds),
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
    const bounds = paceWorkoutBounds(range.targetPace, range.marginSeconds);
    if (!bounds) return { error: `第 ${index + 1} 段的分段配速偏差须为非负整数秒` };
    const { fast, slow } = bounds;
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
