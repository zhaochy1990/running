import { mondayOfWeek, weekIndexAt, weekRange } from "@stride/coach-agent";
import { addDays, ROLLING_SCOPE_PROTOCOL_VERSION, type RollingScope } from "@stride/contract";

export interface ScopePlanFacts {
  planStartMonday: string;
  masterPlanId: string;
  revision: number;
  masterRowId: string;
}

export interface RollingWindowRef {
  startWeek: number;
  endWeek: number;
  mode: string;
}

export function compactDay(day: string): string {
  return day.replaceAll("-", "");
}

export function mondayOf(planStartMonday: string, week: number): string {
  return mondayOfWeek(planStartMonday, week);
}

export function blockScopeOf(args: { facts: ScopePlanFacts; origin: "chat" | "scan"; day: string; window: RollingWindowRef }): RollingScope {
  const weeks = weekRange(args.window.startWeek, args.window.endWeek);
  const weekStarts = weeks.map((week) => mondayOf(args.facts.planStartMonday, week));
  const omittable: string[] = [];
  weeks.forEach((week, index) => {
    const monday = weekStarts[index];
    if (monday !== undefined && index === 0 && weeks.length > 1 && args.day >= monday && args.day <= addDays(monday, 6)) omittable.push(monday);
  });
  return {
    protocol: ROLLING_SCOPE_PROTOCOL_VERSION,
    kind: "block",
    origin: args.origin,
    day: args.day,
    master_row_id: args.facts.masterRowId,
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
    master_row_id: args.facts.masterRowId,
    master_revision: args.facts.revision,
    start_week: args.targetWeek,
    end_week: args.targetWeek,
    earliest_date: target,
    week_starts: [target],
    targets: [target],
    omittable: [],
  };
}

export function hasPublicationHole(
  rows: readonly { week_start: string; broken_predecessor?: boolean; catch_up_start?: boolean; omitted_previous?: boolean; materialized?: boolean }[],
  planStartMonday: string,
  beforeWeek: number,
): boolean {
  const published = rows
    .map((row) => ({
      week: weekIndexAt(planStartMonday, row.week_start) ?? 0,
      broken: row.broken_predecessor === true,
      resumed: row.catch_up_start === true && row.materialized === true,
      skip: row.omitted_previous === true && row.materialized === true,
    }))
    .filter((r) => r.week >= 1 && r.week < beforeWeek)
    .sort((a, b) => a.week - b.week);
  return published.some(({ week, skip, resumed, broken }, i) => {
    if (broken) return true;
    if (!i) return false;
    const gap = week - published[i - 1]!.week;
    return gap < 1 || (gap > 1 && !resumed && !(skip && gap === 2));
  });
}

export function blockKeyOf(userId: string, masterPlanId: string, startWeek: number, day: string): string {
  return `rolling:${userId}:${masterPlanId}:${startWeek}:${compactDay(day)}`;
}

export function targetKeyOf(userId: string, masterPlanId: string, revision: number, targetMonday: string, day: string): string {
  return `rolling:target:${userId}:${masterPlanId}:${revision}:${compactDay(targetMonday)}:${compactDay(day)}`;
}
