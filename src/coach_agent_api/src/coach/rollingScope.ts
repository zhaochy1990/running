import { mondayOfWeek, weekIndexAt, weekRange } from "@stride/coach-agent";
import { addDays, ROLLING_SCOPE_PROTOCOL_VERSION, type RollingScope } from "@stride/contract";

const WEEKDAYS = ["sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday"] as const;

export interface ScopePlanFacts {
  planStartMonday: string;
  masterPlanId: string;
  revision: number;
  unavailableDays: readonly string[] | undefined;
}

export interface RollingWindowRef {
  startWeek: number;
  endWeek: number;
  mode: string;
}

export function weekdayOf(date: string): string {
  return WEEKDAYS[new Date(`${date}T00:00:00Z`).getUTCDay()] ?? "";
}

export function compactDay(day: string): string {
  return day.replaceAll("-", "");
}

export function mondayOf(planStartMonday: string, week: number): string {
  return mondayOfWeek(planStartMonday, week);
}

export function blockScopeOf(args: {
  facts: ScopePlanFacts;
  origin: "chat" | "scan";
  day: string;
  window: RollingWindowRef;
  omittableWeeks: readonly number[];
}): RollingScope {
  const weeks = weekRange(args.window.startWeek, args.window.endWeek);
  const weekStarts = weeks.map((week) => mondayOf(args.facts.planStartMonday, week));
  const omittable: string[] = [];
  weeks.forEach((week, index) => {
    const monday = weekStarts[index];
    if (
      monday !== undefined &&
      (args.omittableWeeks.includes(week) || (index === 0 && weeks.length > 1 && args.day >= monday && args.day <= addDays(monday, 6)))
    )
      omittable.push(monday);
  });
  return {
    protocol: ROLLING_SCOPE_PROTOCOL_VERSION,
    kind: "block",
    origin: args.origin,
    day: args.day,
    master_revision: args.facts.revision,
    start_week: args.window.startWeek,
    end_week: args.window.endWeek,
    earliest_date: addDays(args.day, 1),
    week_starts: weekStarts,
    targets: weekStarts,
    omittable,
  };
}

export function targetScopeOf(args: { facts: ScopePlanFacts; day: string; targetWeek: number }): RollingScope {
  const target = mondayOf(args.facts.planStartMonday, args.targetWeek);
  return {
    protocol: ROLLING_SCOPE_PROTOCOL_VERSION,
    kind: "target_only",
    origin: "chat",
    day: args.day,
    master_revision: args.facts.revision,
    start_week: args.targetWeek,
    end_week: args.targetWeek,
    earliest_date: target,
    week_starts: [target],
    targets: [target],
    omittable: [],
  };
}

export function residualWeekOmittable(args: { day: string; weekMonday: string; unavailableDays: readonly string[] | undefined }): boolean {
  const weekEnd = addDays(args.weekMonday, 6);
  const remaining: string[] = [];
  for (let date = addDays(args.day, 1); date <= weekEnd; date = addDays(date, 1)) remaining.push(date);
  if (remaining.length === 0) return true;
  const unavailableDays = args.unavailableDays;
  if (unavailableDays === undefined) return false;
  return remaining.every((date) => unavailableDays.includes(weekdayOf(date)));
}

export function hasPublicationHole(weekStarts: readonly string[], planStartMonday: string, beforeWeek: number): boolean {
  const published = weekStarts
    .map((monday) => weekIndexAt(planStartMonday, monday))
    .filter((week): week is number => week !== null && week >= 1 && week < beforeWeek)
    .sort((left, right) => left - right);
  return published.some((week, index) => index > 0 && week !== published[index - 1]! + 1);
}

export function blockKeyOf(userId: string, masterPlanId: string, startWeek: number, day: string): string {
  return `rolling:${userId}:${masterPlanId}:${startWeek}:${compactDay(day)}`;
}

export function targetKeyOf(userId: string, masterPlanId: string, revision: number, targetMonday: string, day: string): string {
  return `rolling:target:${userId}:${masterPlanId}:${revision}:${compactDay(targetMonday)}:${compactDay(day)}`;
}
