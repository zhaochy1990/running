import { type AvailabilityDetail, addDays, mondayOnOrBefore, shanghaiIso } from "@stride/contract";

export interface RollingProjectionScope {
  kind: "block" | "target_only";
  day: string;
  earliestDate: string;
  scan?: boolean;
  currentPublished?: boolean;
  activeSince?: number;
  historicalWeeks?: { monday: string; since: number }[];
  weekStarts: string[];
  targets: string[];
  omittable: string[];
  fixedWeeks: string[];
}

export type ScopedScopeFailure = "rolling_day_changed" | "rolling_scope_violation";

export type ScopedWindowDecision =
  | { kind: "window"; window: ScopedWindow; contextWeeks: number[]; openTargets: number[] }
  | { kind: "no_op"; reason: string }
  | { kind: "invalid"; id: ScopedScopeFailure; reason: string };

export interface ScopedWindow {
  startWeek: number;
  endWeek: number;
  mode: "boundary" | "catch_up";
  reason: string;
}

const WEEK_MS = 7 * 86_400_000;

export function weekIndexAt(planStartMonday: string, monday: string): number | null {
  const offset = Date.parse(`${monday}T00:00:00Z`) - Date.parse(`${planStartMonday}T00:00:00Z`);
  if (!Number.isFinite(offset) || offset % WEEK_MS !== 0) return null;
  return offset / WEEK_MS + 1;
}

export function mondayOfWeek(planStartMonday: string, week: number): string {
  return addDays(planStartMonday, (week - 1) * 7);
}

export function weekRange(startWeek: number, endWeek: number): number[] {
  return Array.from({ length: Math.max(0, endWeek - startWeek + 1) }, (_, index) => startWeek + index);
}

export function scopedRollingWindow(args: {
  scope: RollingProjectionScope;
  planStartMonday: string;
  totalWeeks: number;
  raceWeek: number;
  currentWeek: number;
  nextBlockOf: (week: number) => { startWeek: number; endWeek: number } | null;
}): ScopedWindowDecision {
  const { scope, planStartMonday, totalWeeks, raceWeek, currentWeek, nextBlockOf } = args;
  const inPlan = (monday: string): number | null => {
    const week = weekIndexAt(planStartMonday, monday);
    return week !== null && week >= 1 && week <= totalWeeks ? week : null;
  };
  const violation = (reason: string): ScopedWindowDecision => ({ kind: "invalid", id: "rolling_scope_violation", reason });
  const scopedWeeks: number[] = [];
  for (const monday of scope.weekStarts) {
    const week = inPlan(monday);
    if (week === null) return violation(`冻结周 ${monday} 不在计划周内`);
    scopedWeeks.push(week);
  }
  const targetWeeks: number[] = [];
  for (const monday of scope.targets) {
    const week = inPlan(monday);
    if (week === null || !scopedWeeks.includes(week)) return violation(`目标周 ${monday} 不在冻结周集合内`);
    targetWeeks.push(week);
  }
  for (const monday of scope.omittable) {
    if (!scope.targets.includes(monday)) return violation(`可省略周 ${monday} 不是目标周`);
  }
  const fixedWeeks: number[] = [];
  for (const monday of scope.fixedWeeks) {
    const week = inPlan(monday);
    if (week === null || !scope.targets.includes(monday)) return violation(`已生效周 ${monday} 不是目标周`);
    fixedWeeks.push(week);
  }
  const openTargets = targetWeeks.filter((week) => !fixedWeeks.includes(week));

  if (scope.kind === "target_only") {
    const [target] = targetWeeks;
    if (target === undefined || scopedWeeks.length !== 1 || scope.omittable.length > 0) return violation("单周目标必须恰好包含一个不可省略的目标周");
    if (target > raceWeek) return violation(`目标周第 ${target} 周已越过比赛周`);
    if (target !== currentWeek + 1) return violation(`目标周第 ${target} 周不是当前周第 ${currentWeek} 周的下一周`);
    if (openTargets.length === 0) return { kind: "no_op", reason: `目标周第 ${target} 周已生效，没有需要发布的周` };
    const block = nextBlockOf(target);
    const endWeek = block !== null && block.startWeek === target ? Math.min(block.endWeek, raceWeek) : target;
    return {
      kind: "window",
      window: {
        startWeek: target,
        endWeek,
        mode: "boundary",
        reason: `明确请求下周：按第 ${target}-${endWeek} 周核验，只发布第 ${target} 周`,
      },
      contextWeeks: weekRange(target, endWeek),
      openTargets,
    };
  }

  const firstWeek = scopedWeeks[0];
  const lastWeek = scopedWeeks.at(-1);
  if (firstWeek === undefined || lastWeek === undefined || lastWeek > raceWeek) return violation("冻结周集合越过比赛周");
  const openWeeks = scopedWeeks.filter((week) => !fixedWeeks.includes(week));
  if (openWeeks.length === 0) return { kind: "no_op", reason: "冻结周集合均已生效，没有需要发布的周" };
  const startWeek = openWeeks[0];
  const endWeek = openWeeks.at(-1);
  if (startWeek === undefined || endWeek === undefined) return violation("冻结周集合无效");
  return {
    kind: "window",
    window: {
      startWeek,
      endWeek,
      mode: startWeek <= currentWeek ? "catch_up" : "boundary",
      reason: `冻结范围第 ${firstWeek}-${lastWeek} 周`,
    },
    contextWeeks: weekRange(startWeek, endWeek),
    openTargets,
  };
}

export type ScopedPublishDecision<Doc> =
  | { kind: "publish"; docs: Doc[]; omittedWeeks: string[] }
  | { kind: "conflict"; missingWeeks: Array<{ week: number; monday: string }> };

export function scopedPublishableDocs<Doc extends { week_index?: number | undefined }>(
  docs: readonly Doc[],
  scope: RollingProjectionScope,
  planStartMonday: string,
): ScopedPublishDecision<Doc> {
  const docOfWeek = new Map(docs.map((doc) => [doc.week_index, doc]));
  const publish: Doc[] = [];
  const omittedWeeks: string[] = [];
  const missingWeeks: Array<{ week: number; monday: string }> = [];
  for (const monday of scope.targets) {
    if (scope.fixedWeeks.includes(monday)) continue;
    const week = weekIndexAt(planStartMonday, monday) ?? 0;
    const doc = docOfWeek.get(week);
    if (doc !== undefined) {
      publish.push(doc);
      continue;
    }
    if (scope.omittable.includes(monday)) omittedWeeks.push(monday);
    else missingWeeks.push({ week, monday });
  }
  return missingWeeks.length > 0 ? { kind: "conflict", missingWeeks } : { kind: "publish", docs: publish, omittedWeeks };
}

export function mondaySlotOpen(detail: AvailabilityDetail | undefined, asOf: string) {
  const local = shanghaiIso(asOf);
  const day = local.slice(0, 10);
  if (day !== mondayOnOrBefore(day) || detail?.unavailable_days?.includes("monday")) return false;
  const start = detail?.available_training_windows
    ?.filter((w) => w.day === "monday")
    .map((w) => w.start_time)
    .sort()[0];
  return start != null && local.slice(11, 16) < start;
}

export function residualDays(monday: string, through: string, available: readonly number[] | null) {
  return (available ?? [0, 1, 2, 3, 4, 5, 6]).filter((d) => addDays(monday, d) > through);
}
