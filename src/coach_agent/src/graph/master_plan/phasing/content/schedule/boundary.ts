import { addDays, type WeeklyPlan } from "@stride/contract";
import { isRunLikeActivity, normalizeSessionClass, QUALITY_SESSION_CLASSES } from "../../../../../data/activityClassification.js";
import type { PhasingActivityInput } from "../../evidence.js";
import { hasQualitySegment, type PaceZones } from "../derive.js";
import { type DayFact, unknownDay } from "./distribution.js";
import { courseMinutes } from "./dose.js";

/**
 * 批次首周之前的已知相邻日历（devops#1043）：首周之前 7 天逐日取事实——已发生
 * 的日期用实绩（活动按 Provider 的 shanghaiDay 归日），其后的日期用仍生效的
 * 存量周安排；两者都没有=未知日。生成当天只认已发生的实绩（没跑≠休息）。
 * 首次生成只带实绩（无存量安排）；滚动续排带实绩 + 上一批末周的生效课表。
 */

/** 跑步日活动线（km）：与 habitual 周序列同口径（buildWeeklySeries）。 */
const RUN_DAY_MIN_KM = 0.5;
/** 实绩里的关键课：质量课族 + 长距离有氧/质量课。 */
const KEY_CLASSES = new Set([...QUALITY_SESSION_CLASSES, "long_easy"]);

const classOf = (activity: PhasingActivityInput): string | null => normalizeSessionClass(activity.strideSessionClass);
const hasClass = (activity: PhasingActivityInput, classes: Set<string>): boolean => {
  const sessionClass = classOf(activity);
  return sessionClass != null && classes.has(sessionClass);
};
/** 全部已知才求和；任一未知=null。 */
const sumOf = (values: ReadonlyArray<number | null | undefined>): number | null =>
  values.every((value) => value != null) ? (values as number[]).reduce((total, value) => total + value, 0) : null;
const restFact = (date: string): DayFact => ({ date, run: false, runMinutes: 0, loadPt: 0, key: false, quality: false });

/** 实绩日：≥0.5km 的跑步活动算跑步，同日多条合计。 */
export function actualFact(date: string, activities: readonly PhasingActivityInput[]): DayFact {
  const runs = activities.filter((activity) => isRunLikeActivity(activity) && ((activity.distanceM ?? 0) / 1000 >= RUN_DAY_MIN_KM || "labelId" in activity));
  if (runs.length === 0) return restFact(date);
  return {
    date,
    run: true,
    runMinutes: sumOf(runs.map((activity) => (activity.durationS == null ? null : activity.durationS / 60))),
    loadPt: sumOf(runs.map((activity) => activity.strideDose)),
    key: runs.some((activity) => hasClass(activity, KEY_CLASSES)),
    quality: runs.some((activity) => hasClass(activity, QUALITY_SESSION_CLASSES))
      ? true
      : runs.some((a) => !["easy", "strides", "recovery", "long_easy"].includes(classOf(a) ?? ""))
        ? null
        : false,
  };
}

/**
 * 生效安排日：存量周文档的跑步会话（无跑步会话=按安排休息）。会话没有 spec
 * （只有时长/剂量汇总）时关键课属性未知。
 */
function plannedFact(date: string, sessions: WeeklyPlan["sessions"], zones: PaceZones | null): DayFact {
  const runs = sessions.filter((session) => session.kind === "run");
  if (runs.length === 0) return restFact(date);
  const specs = runs.flatMap((session) => (session.spec != null ? [session.spec] : []));
  const quality = specs.length === runs.length && zones != null ? specs.some((spec) => hasQualitySegment(spec, zones)) : null;
  return {
    date,
    run: true,
    runMinutes: sumOf(
      runs.map((session) => (session.spec != null ? courseMinutes(session.spec) : session.total_duration_s == null ? null : session.total_duration_s / 60)),
    ),
    loadPt: sumOf(runs.map((session) => session.estimated_dose)),
    key: quality == null ? null : quality || specs.some((spec) => spec.type === "LR"),
    quality,
  };
}

/** 活动按 Provider 的 shanghaiDay 归组（同日多条合计）。 */
const activitiesByDayOf = (activities: readonly PhasingActivityInput[]): Map<string, PhasingActivityInput[]> => {
  const byDay = new Map<string, PhasingActivityInput[]>();
  for (const activity of activities) byDay.set(activity.shanghaiDay, [...(byDay.get(activity.shanghaiDay) ?? []), activity]);
  return byDay;
};

/**
 * 已发生日期的事实：生成当天之前按实绩（活动没覆盖=未知）；生成当天还没有跑步活动
 * ≠休息（上午生成、下午的长跑还没发生）——按生效安排，没有安排=未知（返回 null）。
 */
function elapsedFact(date: string, asOfDay: string | null | undefined, activities: Map<string, PhasingActivityInput[]> | null): DayFact | null {
  if (asOfDay == null || date > asOfDay) return null;
  if (activities == null) return unknownDay(date);
  const actual = actualFact(date, activities.get(date) ?? []);
  return date < asOfDay || actual.run === true ? actual : null;
}

export function boundaryBefore(args: {
  /** 批次首周周一。 */
  startMonday: string;
  /** 生成时点（上海日历日）；其后的日期算未来。 */
  asOfDay: string | null;
  /** 截至 asOfDay 的活动（Provider 已按 shanghaiDay 归日）；缺省=实绩未知。 */
  activities?: readonly PhasingActivityInput[];
  /** 首周之前一周的存量周文档；无=null（未来日=未知）。 */
  existingDoc?: Pick<WeeklyPlan, "sessions"> | null;
  /** 存量周所处周的训练带（质量课判定用）；缺省=质量课属性未知。 */
  zones?: PaceZones | null;
}): DayFact[] {
  const activities = args.activities == null ? null : activitiesByDayOf(args.activities);
  return Array.from({ length: 7 }, (_, offset): DayFact => {
    const date = addDays(args.startMonday, offset - 7);
    return (
      elapsedFact(date, args.asOfDay, activities) ??
      (args.existingDoc == null
        ? unknownDay(date)
        : plannedFact(
            date,
            args.existingDoc.sessions.filter((session) => session.date === date),
            args.zones ?? null,
          ))
    );
  });
}

/**
 * 一个发布周的最终日事实（devops#1054：追赶/调整之后按最终可发布日历审计与聚合）：
 * 文档里有安排的日期按安排（含调整保留下来的已过安排）；文档里没有行的已过日期
 * ——首次追赶冻结掉的课——是否按计划执行无从而知：有实绩按实绩，活动没覆盖=未知。
 */
export function publishedWeekFacts(args: {
  weekMonday: string;
  asOfDay: string | null;
  activities?: readonly PhasingActivityInput[];
  doc: WeeklyPlan | null;
  zones?: PaceZones | null;
}): DayFact[] {
  const activities = args.activities == null ? null : activitiesByDayOf(args.activities);
  const sessions = args.doc?.sessions ?? [];
  return Array.from({ length: 7 }, (_, offset): DayFact => {
    const date = addDays(args.weekMonday, offset);
    const onDate = sessions.filter((session) => session.date === date);
    return elapsedFact(date, args.asOfDay, activities) ?? (onDate.length > 0 ? plannedFact(date, onDate, args.zones ?? null) : unknownDay(date));
  });
}
