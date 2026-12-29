import type { RaceTarget } from "@stride/coach-agent";

const TEXT_FIELDS = ["goal_id", "user_id", "status", "race_date", "race_distance", "race_name", "target_finish_time"] as const;

export function isCompleteRaceTarget(value: RaceTarget | null): value is RaceTarget {
  if (!value) return false;
  const fields: Partial<Record<keyof RaceTarget, unknown>> = value;
  const textsPresent = TEXT_FIELDS.every((field) => {
    const text = fields[field];
    return typeof text === "string" && text.trim().length > 0;
  });
  return textsPresent && Number.isInteger(value.weekly_training_days) && value.weekly_training_days > 0;
}
