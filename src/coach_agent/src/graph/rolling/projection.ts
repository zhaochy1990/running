/**
 * 滚动投影主入口（#858 PR-A Round 1）：用户练到存量课表最后生成周时，基于
 * 实际完成数据生成下一块（block=3+1 训练块）课表。
 *
 * 数据流严格对齐 master 图节点（initialize/l1_evidence/load/content/audit 的
 * 取数与构造方式），但**不重跑 L2**——阶段政策（policy）是赛季意图，存量沿用；
 * L3 用新鲜 habitual 基线 + 近 4 实际完成周重展开（rollingSeed，devops#793）；
 * L4 配速全部用新鲜 VDOT（evidence.current_capability.vdot）重算投影带，绝不
 * 沿用存量 anchor 的 vdot。
 *
 * #858 PR-C：批窗之后的生成链路（L1→L3→批行→L4→审计→周课文档）提取为共享
 * 内核 runProjectionCore（可选 adjust 覆写：指定窗口 + 配方参数）——滚动入口
 * 不传 adjust，行为与已验收版本完全一致；调整投影（rolling/adjust/adjust.ts）
 * 传 evaluateAdjustWindow 的窗口 + recipeFor 的配方复用同一条链。
 */
import {
  type AvailabilityDetail,
  addDays,
  type DanielsAudit,
  type LoadPlan,
  type MasterPlanGraphOutcome,
  planningStartDate,
  RACE_DISTANCES_M,
  type RollingMasterInput,
  shanghaiDay,
  type WeeklyPlan,
} from "@stride/contract";
import type { MasterPlanContextProvider } from "../master_plan/context.js";
import type { MasterPlanLlmModels } from "../master_plan/llm/models.js";
import { logger } from "../master_plan/nodes/shared.js";
import { danielsAudit } from "../master_plan/phasing/content/danielsAudit.js";
import { buildProvenSessions, type ContentGeneratorInput, type ContentWeekRow, QUALITY_FAMILY_OF } from "../master_plan/phasing/content/doctrine.js";
import { generateWeekContent, type ScheduledOutcome } from "../master_plan/phasing/content/generate.js";
import { projectZones } from "../master_plan/phasing/content/project.js";
import { schedulingAvailabilityOf } from "../master_plan/phasing/content/schedule/availability.js";
import { boundaryBefore, publishedWeekFacts } from "../master_plan/phasing/content/schedule/boundary.js";
import { contextMetrics, type DayFact } from "../master_plan/phasing/content/schedule/distribution.js";
import { buildPhaseEvidence, type PhaseEvidence, type PhasingActivityInput } from "../master_plan/phasing/evidence.js";
import { buildWeeklySeries, habitualBaseline, type WeeklySeries } from "../master_plan/phasing/load/baseline.js";
import { buildLoadPlan } from "../master_plan/phasing/load/expand.js";
import { halfMarathonTrainingPace, runwayWeeks as raceRunwayWeeks } from "../master_plan/phasing/racePolicy.js";
import { longRunMaxKmOfZone } from "../master_plan/phasing/sessionCaps.js";
import type { AdjustRecipe } from "./adjust/recipes.js";
import { type ExistingWeekRef, evaluateAdjustWindow } from "./adjust/window.js";
import { type RollingProjectionScope, scopedPublishableDocs, scopedRollingWindow } from "./scope.js";
import { buildWeeklyDocs, freezePastSessions, mergeAdjustedWeekDocs } from "./weeklyDocs.js";
import { currentWeekOf, evaluateRollingWindow, type RollingWindow } from "./window.js";

/** 全马拉松标准距离（与 master content 节点同源）。 */

/** 内容层外层重试上限（fallback 后整段再生成，同 master content 节点）。 */
const MAX_OUTER_CONTENT_TRIES = 3;
/** L1 活动回看窗（master initialize 同款：月度焦点 6 个月 + 余量）。 */
const ACTIVITY_LOOKBACK_DAYS = 210;

const r1 = (x: number) => Math.round(x * 10) / 10;

/**
 * 计划前 throughWeek 周的实际完成序列（#858 滚动自适应的 L3 historyKm 来源）：
 * series 周按周一对上计划周（planStartMonday+(w-1)×7）取实际 km；对不上（没跑
 * 的 gap 周 / 超出 28 周回看窗）取 0——没跑就是没跑，不猜。只含**完整周**（调用
 * 方传 currentWeek−1；进行中的当前周半程数据会过度压低 rollMean，不入列）。
 */
export function historyKmOf(series: WeeklySeries, planStartMonday: string, throughWeek: number): number[] {
  const kmOfWeekStart = new Map(series.weeks.map((week) => [week.weekStart, week.km]));
  return Array.from({ length: Math.max(0, throughWeek) }, (_, index) => kmOfWeekStart.get(addDays(planStartMonday, index * 7)) ?? 0);
}

/** "2:50:00" → 秒（master nodes.ts 同款私有助手，两处语义必须一致）。 */
function parseHms(value: string): number | null {
  const match = /^(\d{1,2}):([0-5]\d):([0-5]\d)$/.exec(value);
  return match ? Number(match[1]) * 3600 + Number(match[2]) * 60 + Number(match[3]) : null;
}

export type RollingOutcome =
  | {
      decision: "completed";
      window: RollingWindow;
      /** 重投后的全跑道新骨架（周号与存量 policy 对齐）。 */
      skeletonNew: LoadPlan;
      deviation: Array<{ week: number; newKm: number; baseKm: number; pct: number }>;
      scheduled: ScheduledOutcome;
      weeklyDocs: WeeklyPlan[];
      omittedWeeks?: string[];
      /** 丹尼尔斯符合性审计原样返回（fail>0 不改 decision——由调用方判定，PR-C 再接偏差通知）。 */
      audit: DanielsAudit;
      evidence: PhaseEvidence;
    }
  | { decision: "no_op"; reason: string; omittedWeeks?: string[] }
  | { decision: "infeasible"; reason: string; failedChecks: Array<{ id: string; detail: string }> };

/** 共享内核的 completed 产物（rolling completed + 调整投影的 diff 扩展）。 */
export interface CoreCompleted {
  decision: "completed";
  window: RollingWindow;
  skeletonNew: LoadPlan;
  deviation: Array<{ week: number; newKm: number; baseKm: number; pct: number }>;
  /** 调整投影才有：新周文档 target km vs 现 weekly 行的对照（rolling 为 undefined）。 */
  diff?: Array<{ week: number; oldKm: number; newKm: number }>;
  scheduled: ScheduledOutcome;
  weeklyDocs: WeeklyPlan[];
  audit: DanielsAudit;
  evidence: PhaseEvidence;
}

export type CoreOutcome =
  | CoreCompleted
  | { decision: "no_op"; reason: string; omittedWeeks?: string[] }
  | { decision: "infeasible"; reason: string; failedChecks: Array<{ id: string; detail: string }> };

/**
 * 调整投影对共享内核的覆写（#858 PR-C）：配方参数（recipeFor 产物）+ 事件周
 * + diff 基准（现有 weekly 行）。批窗在内核 L3 重展开后按 evaluateAdjustWindow
 * 推导（窗口需要新鲜骨架的块界——与滚动 evaluateRollingWindow 同一挂点）。
 * 滚动入口不传——内核对无覆写路径逐行为等价改写（rolling 已验收行为不动）。
 */
export interface ProjectionAdjustOverrides {
  /** 偏差事件周周一（WeekDeviation.weekStart）。 */
  eventWeekStart: string;
  recipe: AdjustRecipe;
  existingWeeks: ExistingWeekRef[];
  /** 已落库周文档（窗口内周合并基准：旧文档截至今天 + 新文档明天起）。 */
  existingDocs: WeeklyPlan[];
}

export interface RollingDeps {
  /** 复用 master 的 provider（DataProviderMasterPlanContextProvider / Frozen 测试桩皆可）。 */
  contextProvider: MasterPlanContextProvider;
  /**
   * 对齐 createMasterPlanLlmModels 返回类型（Pick 出滚动用到的两件）——
   * rolling 不重跑 L2，phasingModel 仅为装配兼容保留（当前不调用）。
   */
  models: Pick<MasterPlanLlmModels, "phasingModel" | "contentModel">;
  /**
   * devops#1043：读批首周之前一周的存量周文档（滚动入口的边界日历来源）。
   * 缺省=未来日边界未知（调整投影改用 overrides.existingDocs）。
   */
  existingWeeklyDoc?: (weekStart: string) => Promise<WeeklyPlan | null>;
}

export interface RollingProjectionInput {
  /** 取数主体（provider.loadSnapshot/loadActivities 需要）。 */
  userId: string;
  master: RollingMasterInput;
  /** 生成时点（ISO instant 或上海日历日，内部归一）。 */
  asOf: string;
  /** 测试钩子：series 周里程缩放（默认 1）——adaptive 验证用，不进生产。 */
  actualKmScale?: number;
  scope?: RollingProjectionScope;
}

export function prePlanSeedKm(series: WeeklySeries, planStartMonday: string): number[] | null {
  const kmOfMonday = new Map(series.weeks.map((week) => [week.weekStart, week.km]));
  const seed: number[] = [];
  for (let offset = -4; offset < 0; offset += 1) {
    const km = kmOfMonday.get(addDays(planStartMonday, offset * 7));
    if (km === undefined) return null;
    seed.push(km);
  }
  return seed;
}

function raceWeekOf(skeleton: LoadPlan): number {
  return skeleton.weeks.find((week) => week.role === "race")?.week ?? skeleton.weeks.at(-1)?.week ?? 0;
}

function nextBlockOf(skeleton: LoadPlan, week: number, raceWeek: number): { startWeek: number; endWeek: number } | null {
  const row = skeleton.weeks.find((candidate) => candidate.week === week);
  if (row === undefined) return null;
  const block = skeleton.blocks.find((candidate) => week >= candidate.start_week && week <= candidate.end_week);
  const endWeek = row.canonical === "final_quality" ? raceWeek : Math.min(block?.end_week ?? week, raceWeek);
  return { startWeek: week, endWeek };
}

function scopedInfeasible(id: string, detail: string): CoreOutcome {
  return { decision: "infeasible", reason: `${id}：${detail}`, failedChecks: [{ id, detail }] };
}

/**
 * 滚动投影主入口（纯函数形态，无存储）：新鲜 L1 → L3 重展开 → 批窗 → L4 批
 * 生成 → 审计 → 周课文档。L3 门挂 = infeasible（不模板兜底、不静默）；audit
 * 原样进 outcome（completed 不变，调用方判定 fail 项）。
 */
export async function runRollingProjection(deps: RollingDeps, input: RollingProjectionInput): Promise<RollingOutcome> {
  return runProjectionCore(deps, input);
}

/**
 * 共享投影内核（滚动与调整投影同一条链）：调整覆写只作用于四处——①批窗
 * （L3 后按 evaluateAdjustWindow 推导，滚动走 evaluateRollingWindow）；②投影带
 * （vdotShift 偏移）；③批行构造（qualityCap 夹质量课配额、kmDerateFirstWeek
 * 降载窗口首周骨架 km、guidance 进行）；④diff（现有 weekly 行对照）。其余与
 * 滚动逐行同构。
 */
export async function runProjectionCore(deps: RollingDeps, input: RollingProjectionInput, adjust?: ProjectionAdjustOverrides): Promise<CoreOutcome> {
  const { master, userId } = input;
  const asOfDay = shanghaiDay(input.asOf);
  const scope = input.scope;
  if (scope !== undefined && scope.day !== asOfDay) return scopedInfeasible("rolling_day_changed", `任务冻结于 ${scope.day}，当前服务日为 ${asOfDay}`);
  const targetSec = parseHms(master.race.targetTime);
  if (targetSec === null)
    return {
      decision: "infeasible",
      reason: "目标完赛时间不可解析（滚动只支持带时间目标）",
      failedChecks: [{ id: "invalid_target_time", detail: master.race.targetTime }],
    };

  // ① 新鲜 L1（对齐 master initialize/l1_evidence 的取数）：快照 + 逐条活动并行。
  let snapshot: Awaited<ReturnType<MasterPlanContextProvider["loadSnapshot"]>>;
  let activities: PhasingActivityInput[];
  try {
    const windowStart = addDays(planningStartDate(asOfDay), -ACTIVITY_LOOKBACK_DAYS);
    [snapshot, activities] = await Promise.all([
      deps.contextProvider.loadSnapshot(userId, asOfDay),
      deps.contextProvider.loadActivities(userId, windowStart, asOfDay),
    ]);
  } catch (error) {
    return {
      decision: "infeasible",
      reason: "新鲜证据取数失败（snapshot/activities）",
      failedChecks: [{ id: "context_unavailable", detail: error instanceof Error ? error.message : String(error) }],
    };
  }

  let evidence: PhaseEvidence;
  try {
    evidence = buildPhaseEvidence(
      snapshot,
      activities,
      {
        raceName: master.race.name,
        distance: master.race.distance ?? "FM",
        targetTime: master.race.targetTime,
        weeklyRunDaysMax: master.availability.weeklyRunDaysMax,
      },
      asOfDay,
    );
  } catch (error) {
    return {
      decision: "infeasible",
      reason: "阶段证据构造失败（phase_evidence_invalid）",
      failedChecks: [{ id: "phase_evidence_invalid", detail: error instanceof Error ? error.message : String(error) }],
    };
  }
  const vdot = evidence.current_capability.vdot;
  if (vdot === null)
    return {
      decision: "infeasible",
      reason: "新鲜证据无当前能力 VDOT（换算阶梯全档不可用）",
      failedChecks: [{ id: "no_current_capability_vdot", detail: `as_of=${asOfDay}` }],
    };

  // ② L3 滚动种子：近 4 实际完成周 + habitual 基线（actualKmScale 仅测试钩子）。
  const scale = input.actualKmScale ?? 1;
  const series = buildWeeklySeries(activities, asOfDay);
  const baselineRaw = habitualBaseline(series);
  const baseline =
    scale === 1
      ? baselineRaw
      : {
          ...baselineRaw,
          week_km: r1(baselineRaw.week_km * scale),
          avg4_km: r1(baselineRaw.avg4_km * scale),
          pre_peak_km: r1(baselineRaw.pre_peak_km * scale),
        };
  const prePlanSeed = scope === undefined ? null : prePlanSeedKm(series, master.planStartMonday);
  const recentWeeksKm = prePlanSeed ?? series.weeks.slice(-4).map((week) => r1(week.km * scale));

  // ②b 历史实际周（#858 自适应链路）：已完成整周（1..currentWeek−1，不含进行中
  // 的当前周）的实际 km 喂给展开器——否则 W1..Wn 的 km 是展开器自建的重建计划
  // 值，到第 5 周 prev4 已被重建值占据、actual4 被完全稀释，批窗周量不随实际
  // 完成度变化。gap 周=0；actualKmScale 同步作用（测试钩子一致性）。
  const currentWeek = currentWeekOf(master.planStartMonday, asOfDay);
  const historyRaw = historyKmOf(series, master.planStartMonday, Math.min(currentWeek - 1, master.totalWeeks));
  const historyKm = historyRaw.length > 0 ? historyRaw.map((km) => r1(km * scale)) : undefined;

  // ③ L3 重展开（存量 policy + 新鲜基线 + 历史实际周）→ 全跑道新骨架；六门挂 = infeasible。
  const raceEasyBand = projectZones(vdot, targetSec, RACE_DISTANCES_M[master.race.distance ?? "FM"], master.totalWeeks).weeks.at(-1)!.zones.easy!;
  const raceEasyPaceSKm = (raceEasyBand[0]! + raceEasyBand[1]!) / 2;
  // 能力投影带（批行与长跑上限同源）：调整投影按 recipe.vdotShift 偏移——配速放缓一档
  // =VDOT −1；长跑上限取投影第 1 周（计划起点能力）的 E 带（devops#1054）
  const vdotShift = adjust?.recipe.vdotShift ?? 0;
  const anchorWeek = scope === undefined ? 1 : Math.max(1, currentWeek);
  const projection = projectZones(vdot + vdotShift, targetSec, RACE_DISTANCES_M[master.race.distance ?? "FM"], master.totalWeeks - anchorWeek + 1);
  const projectedZones = (week: number) => (week >= anchorWeek ? projection.weeks[week - anchorWeek] : undefined);
  const skeletonNew = buildLoadPlan({
    intent: master.policy,
    distance: master.race.distance ?? "FM",
    raceDate: master.race.date,
    raceEasyPaceSKm,
    longRunMaxKm: longRunMaxKmOfZone(projection.weeks[0]!.zones.easy),
    weeklyRunDaysMax: master.availability.weeklyRunDaysMax,
    runwayWeeks: master.totalWeeks,
    baseline,
    recentWeeksKm,
    ...(historyKm != null ? { historyKm } : {}),
  });
  const failed = skeletonNew.checks.filter((check) => !check.pass);
  if (failed.length > 0)
    return {
      decision: "infeasible",
      reason: `L3 六门 ${failed.length} 项未过（滚动不模板兜底、不静默）`,
      failedChecks: failed.map((check) => ({ id: check.id, detail: check.detail })),
    };

  // ④ 批窗：调整投影在 L3 后按 evaluateAdjustWindow 推导（偏差事件周 + 现有
  // weekly 行，只改已可见剩余周）；滚动走 evaluateRollingWindow。无事可做 → no_op。
  let window: RollingWindow;
  if (adjust !== undefined) {
    const adjustDecision = evaluateAdjustWindow({
      skeleton: skeletonNew,
      planStartMonday: master.planStartMonday,
      asOf: asOfDay,
      lastGeneratedWeek: master.lastGeneratedWeek,
      eventWeekStart: adjust.eventWeekStart,
      existingWeeks: adjust.existingWeeks,
    });
    if (adjustDecision.kind === "no_op") return { decision: "no_op", reason: adjustDecision.reason };
    window = adjustDecision.window;
  } else if (scope !== undefined) {
    const scoped = scopedRollingWindow({
      scope,
      planStartMonday: master.planStartMonday,
      totalWeeks: master.totalWeeks,
      raceWeek: raceWeekOf(skeletonNew),
      currentWeek,
      nextBlockOf: (week) => nextBlockOf(skeletonNew, week, raceWeekOf(skeletonNew)),
    });
    if (scoped.kind === "invalid") return scopedInfeasible(scoped.id, scoped.reason);
    if (scoped.kind === "no_op") return { decision: "no_op", reason: scoped.reason };
    window = scoped.window;
  } else {
    const windowDecision = evaluateRollingWindow({
      skeleton: skeletonNew,
      planStartMonday: master.planStartMonday,
      asOf: asOfDay,
      lastGeneratedWeek: master.lastGeneratedWeek,
    });
    if (windowDecision.kind === "no_op") return { decision: "no_op", reason: windowDecision.reason };
    window = windowDecision.window;
  }

  try {
    // ⑤ 批行构造（master content 节点同款）：kmDerateFirstWeek 在骨架源头上降载
    // 窗口首周（行、偏差、周文档 target km 三处同源生效）。
    const derate = adjust?.recipe.kmDerateFirstWeek;
    const skeletonForBatch: LoadPlan =
      derate != null
        ? {
            ...skeletonNew,
            weeks: skeletonNew.weeks.map((week) => (week.week === window.startWeek ? { ...week, km: r1(week.km * derate) } : week)),
          }
        : skeletonNew;
    const qualityCap = adjust?.recipe.qualityCap;
    const batchWeeks = skeletonForBatch.weeks.filter((week) => week.week >= window.startWeek && week.week <= window.endWeek);
    const rows: ContentWeekRow[] = batchWeeks.map((week) => {
      const projected = projectedZones(week.week);
      if (projected === undefined) throw new Error(`projectZones 缺第 ${week.week} 周带`);
      return {
        week: week.week,
        phase: week.canonical,
        role: week.role,
        totalKm: week.km,
        longRunKm: week.lr,
        qualitySessions: qualityCap != null ? Math.min(week.q, qualityCap) : week.q,
        qualityFamily: master.race.distance === "HM" && week.canonical === "final_quality" ? "T 巡航与半马配速分段" : (QUALITY_FAMILY_OF[week.canonical] ?? ""),
        zones: projected.zones,
        ...(master.race.distance === "HM"
          ? { distance: "HM" as const, specificPaceSKm: halfMarathonTrainingPace(projected.vdot, targetSec / (RACE_DISTANCES_M.HM / 1000)) }
          : {}),
        ...(adjust != null ? { guidance: adjust.recipe.guidance } : {}),
      };
    });

    // ⑥ 批输入：运动员/比赛/起点/已证课（#857）同款；PMC 种子=实际当前体能
    // （快照直读），不是首批批链的末端种子。devops#1043：确认请求的可用度
    // （从存量还原）与批首周的已知相邻日历一并带到排位段。
    const batchStartMonday = addDays(master.planStartMonday, (window.startWeek - 1) * 7);
    const previousMonday = addDays(batchStartMonday, -7);
    const existingDoc =
      adjust?.existingDocs.find((doc) => doc.week_name.slice(0, 10) === previousMonday) ?? (await deps.existingWeeklyDoc?.(previousMonday)) ?? null;
    const boundary = boundaryBefore({
      startMonday: batchStartMonday,
      asOfDay,
      activities,
      existingDoc,
      zones: projectedZones(window.startWeek - 1)?.zones ?? null,
    });
    const batchInput: ContentGeneratorInput = {
      rows,
      athlete: {
        weeklyRunDaysMax: master.availability.weeklyRunDaysMax,
        weekKm: evidence.habitual.week_km,
        fitness: { ctl: evidence.fitness.ctl, atl: evidence.fitness.atl, form: evidence.fitness.form },
      },
      race: {
        distance: master.race.distance ?? "FM",
        name: master.race.name,
        date: master.race.date,
        targetTime: master.race.targetTime,
        goalPaceSKm: targetSec / (RACE_DISTANCES_M[master.race.distance ?? "FM"] / 1000),
      },
      planStartMonday: master.planStartMonday,
      provenSessions: buildProvenSessions(activities, asOfDay),
      availability: schedulingAvailabilityOf(master.availability.detail),
      boundary,
    };

    // ⑦ L4 批生成：外层重试 ≤3 同 master（fallback 时 warn 日志保留批产物）。
    const pmcSeed = { acute: evidence.fitness.atl, chronic: evidence.fitness.ctl };
    let scheduled = await generateWeekContent(batchInput, deps.models.contentModel, { pmcSeed });
    for (let outer = 2; outer <= MAX_OUTER_CONTENT_TRIES && scheduled.source === "fallback"; outer++) {
      logger.warn(
        {
          batch: `${window.startWeek}-${window.endWeek}`,
          weeks: rows.map((row) => row.week),
          outer,
          attempts: scheduled.attempts,
          attemptsDetail: scheduled.attemptsDetail,
        },
        `rolling content template fallback — outer regeneration ${outer}/${MAX_OUTER_CONTENT_TRIES}`,
      );
      scheduled = await generateWeekContent(batchInput, deps.models.contentModel, { pmcSeed });
    }
    if (scheduled.source === "fallback")
      logger.warn(
        { batch: `${window.startWeek}-${window.endWeek}`, weeks: rows.map((row) => row.week), attempts: scheduled.attempts },
        `rolling content fell back to the template after ${MAX_OUTER_CONTENT_TRIES} outer tries`,
      );

    // ⑧ 偏差 + 周课文档；⑨ 过去日期处理区分两条路径：调整已有课表=按日合并
    // （旧文档截至今天逐字段保留、明天起才替换）；首次追赶出课=删除明天前的
    // 排课（该周尚无存量课表，没有可保留的旧安排）。
    const deviation = batchWeeks.map((week) => {
      const baseKm = master.skeleton.weeks.find((stored) => stored.week === week.week)?.km ?? 0;
      return { week: week.week, newKm: week.km, baseKm, pct: baseKm > 0 ? r1(((week.km - baseKm) / baseKm) * 100) : 0 };
    });
    let weeklyDocs = buildWeeklyDocs({
      scheduled,
      batchRows: rows,
      policy: master.policy,
      skeletonNew: skeletonForBatch,
      skeletonStored: master.skeleton,
      planStartMonday: master.planStartMonday,
      raceDate: master.race.date,
      athlete: { weeklyRunDaysMax: master.availability.weeklyRunDaysMax },
      // #222：滚动/调整共用——从落库 availability 读回（旧计划 null=未设置，
      // 只出跑课并在批内首周提示补选）。
      strength: master.availability.strength ?? null,
    });
    let omittedWeeks: string[] | undefined;
    if (scope !== undefined) {
      weeklyDocs = freezePastSessions(weeklyDocs, addDays(scope.earliestDate, -1));
      const publishable = scopedPublishableDocs(weeklyDocs, scope, master.planStartMonday);
      if (publishable.kind === "conflict") {
        return scopedInfeasible(
          "rolling_schedule_conflict",
          `必须交付的周没有可安全发布的课程：${publishable.missingWeeks.map((missing) => `第 ${missing.week} 周（${missing.monday}）`).join("、")}`,
        );
      }
      weeklyDocs = publishable.docs;
      if (publishable.omittedWeeks.length > 0) omittedWeeks = publishable.omittedWeeks;
    } else if (adjust !== undefined) {
      weeklyDocs = mergeAdjustedWeekDocs(weeklyDocs, adjust.existingDocs, asOfDay);
    } else if (window.mode === "catch_up" && window.startWeek === currentWeek) {
      weeklyDocs = freezePastSessions(weeklyDocs, asOfDay);
    }
    // 无可安全发布的周（未来无 run / 周日 / 跨周）→ 显式 no-op，绝不回退成
    // 未冻结的新文档重写过去安排。
    if (weeklyDocs.length === 0)
      return { decision: "no_op", reason: "批窗内没有可安全发布的未来课程（已过日期不重写）", ...(omittedWeeks !== undefined ? { omittedWeeks } : {}) };

    // ⑩ 审计基于最终可发布日历（devops#1054）：追赶冻结、调整合并之后再审——已过日期
    // 的课不审、不聚合，周文档与审计描述的是同一份课表。fail>0 照录 warn、decision
    // 仍 completed，调用方判定。
    const publishedWeeks = new Set(weeklyDocs.map((doc) => doc.week_index ?? 0));
    const auditScope = scopedAuditScope(scheduled, rows, publishedWeeks, scope);
    const items = danielsAudit(
      publishedAuditInputOf(auditScope.scheduled, weeklyDocs, { rows: auditScope.rows, planStartMonday: master.planStartMonday, asOfDay, activities }),
      { ...batchInput, rows: auditScope.rows },
    );
    const audit: DanielsAudit = {
      items,
      summary: {
        pass: items.filter((item) => item.verdict === "pass").length,
        warn: items.filter((item) => item.verdict === "warn").length,
        fail: items.filter((item) => item.verdict === "fail").length,
      },
    };
    const auditFailures = items.filter((item) => item.verdict === "fail");
    if (scope !== undefined && audit.summary.fail > 0) {
      return scopedInfeasible("rolling_schedule_conflict", `课表硬校验失败：${auditFailures.map((item) => `${item.item}（${item.actual}）`).join("；")}`);
    }
    if (master.race.distance === "HM" && audit.summary.fail > 0) {
      return {
        decision: "infeasible",
        reason: "半马课表硬校验失败",
        failedChecks: auditFailures.map((item) => ({ id: item.item, detail: item.actual })),
      };
    }
    if (audit.summary.fail > 0)
      logger.warn(
        { fail: audit.summary.fail, items: items.filter((item) => item.verdict === "fail").map((item) => item.item) },
        "rolling daniels audit has hard failures (returned as-is, caller decides)",
      );

    return {
      decision: "completed",
      window,
      skeletonNew: skeletonForBatch,
      deviation,
      ...(adjust !== undefined ? { diff: diffOfWeeks(weeklyDocs, adjust.existingWeeks) } : {}),
      scheduled,
      weeklyDocs,
      ...(omittedWeeks !== undefined ? { omittedWeeks } : {}),
      audit,
      evidence,
    };
  } catch (error) {
    return {
      decision: "infeasible",
      reason: "滚动批生成失败（content/snapshot 构造异常）",
      failedChecks: [{ id: "rolling_generation_failed", detail: error instanceof Error ? error.message : String(error) }],
    };
  }
}

function scopedAuditScope(
  scheduled: ScheduledOutcome,
  rows: ContentWeekRow[],
  publishedWeeks: Set<number>,
  scope: RollingProjectionScope | undefined,
): { scheduled: ScheduledOutcome; rows: ContentWeekRow[] } {
  if (scope?.kind !== "target_only") return { scheduled, rows };
  const indexes = scheduled.weeks.flatMap((week, index) => (publishedWeeks.has(week.week) ? [index] : []));
  const at =
    <T>(entries: T[][]) =>
    (index: number): T[] =>
      entries[index] ?? [];
  return {
    scheduled: {
      ...scheduled,
      weeks: indexes.flatMap((index) => {
        const week = scheduled.weeks[index];
        return week === undefined ? [] : [week];
      }),
      checks: indexes.map(at(scheduled.checks)),
      scheduleChecks: indexes.map(at(scheduled.scheduleChecks)),
      distribution: scheduled.distribution.filter((entry) => publishedWeeks.has(entry.week)),
    },
    rows: rows.filter((row) => publishedWeeks.has(row.week)),
  };
}

/**
 * 最终可发布日历的审计输入（devops#1054）：各周会话换成发布文档里真正会发布的课
 * （追赶冻结、调整合并之后）；有周被裁短时，分布留痕的边界与指标按最终日历重算
 * ——已过日期先看实绩（活动覆盖时），没有覆盖=未知。整批照发的批与排位产物一致。
 */
function publishedAuditInputOf(
  scheduled: ScheduledOutcome,
  docs: WeeklyPlan[],
  context: { rows: ContentWeekRow[]; planStartMonday: string; asOfDay: string; activities: readonly PhasingActivityInput[] },
): ScheduledOutcome {
  const { rows, planStartMonday, asOfDay, activities } = context;
  const docOf = new Map(docs.map((doc) => [doc.week_index, doc]));
  // 真正会发布的课=发布文档里带结构的跑步课：调整合并时已过日期发布的是锁定的旧课，
  // 力量换日后轻松课的日期也以文档为准——不能拿排位产物按日期去对
  const published = scheduled.weeks.map(({ week }) => ({
    week,
    sessions: (docOf.get(week)?.sessions ?? []).flatMap((session) => (session.kind === "run" && session.spec != null ? [session.spec] : [])),
  }));
  // 没有周被裁短（冻结/合并只换掉了同日的课）：分布留痕照旧
  if (published.every(({ sessions }, index) => sessions.length === scheduled.weeks[index]!.sessions.length)) return { ...scheduled, weeks: published };
  const factsOf = (index: number): DayFact[] => {
    const { week } = scheduled.weeks[index]!;
    const row = rows.find((candidate) => candidate.week === week)!;
    return publishedWeekFacts({
      weekMonday: addDays(planStartMonday, (week - 1) * 7),
      asOfDay,
      activities,
      doc: docOf.get(week) ?? null,
      zones: row.zones,
    });
  };
  const weekIndex = new Map(scheduled.weeks.map(({ week }, index) => [week, index]));
  return {
    ...scheduled,
    weeks: published,
    distribution: scheduled.distribution.map((audit) => {
      const index = weekIndex.get(audit.week)!;
      const prefix = index > 0 ? factsOf(index - 1) : audit.prefix;
      const suffix = scheduled.weeks[index + 1] == null ? null : factsOf(index + 1);
      return { ...audit, prefix, suffix, finalMetrics: contextMetrics(prefix, factsOf(index), suffix) };
    }),
  };
}

/** diff：新周文档 target km vs 现 weekly 行（或快照周缺行=0）的对照（r1）。 */
export function diffOfWeeks(weeklyDocs: WeeklyPlan[], existingWeeks: ExistingWeekRef[]): Array<{ week: number; oldKm: number; newKm: number }> {
  const oldKmOfWeek = new Map(existingWeeks.map((row) => [row.week, row.km]));
  return weeklyDocs.map((doc) => {
    const week = doc.week_index ?? 0;
    return { week, oldKm: r1(oldKmOfWeek.get(week) ?? 0), newKm: r1(doc.target_weekly_km_low ?? 0) };
  });
}

/** master completed 产物里的政策包段（fromMasterArtifact 的入参形状）。 */
export type MasterPlanArtifact = Extract<MasterPlanGraphOutcome, { decision: "completed" }>["artifact"];

/**
 * master 图 completed 产物 → RollingMasterInput 适配器：planStartMonday 取 v2
 * 快照 start_date（=第 1 周周一），lastGeneratedWeek 缺省取「有重点课的最大周号」
 * （首批门控 = min(首阶段末周, 6)；纯 E 周也有 LR 重点课，赛周只有比赛课）——
 * 调用方已落库 weekly 行时可显式覆盖。
 */
export function fromMasterArtifact(args: {
  artifact: MasterPlanArtifact;
  /** devops#1043：确认请求的可用度（明细可缺——仅天数上限）。 */
  availability: { weeklyRunDaysMax: number; detail?: AvailabilityDetail };
  masterPlanId: string;
  /** 快照周 ∪ 已落库 weekly 行的最大周号（缺省按快照重点课推）。 */
  lastGeneratedWeek?: number;
}): RollingMasterInput {
  const { artifact } = args;
  const generated = artifact.plan.weeks.filter((week) => week.key_sessions.length > 0).map((week) => week.week_index);
  return {
    masterPlanId: args.masterPlanId,
    planStartMonday: artifact.plan.start_date,
    totalWeeks: artifact.plan.total_weeks,
    race: {
      name: artifact.plan.goal.race_name,
      date: artifact.plan.goal.race_date,
      targetTime: artifact.plan.goal.target_time,
      distance: artifact.plan.goal.distance,
    },
    availability: {
      weeklyRunDaysMax: args.availability.weeklyRunDaysMax,
      ...(args.availability.detail != null ? { detail: args.availability.detail } : {}),
    },
    policy: artifact.policy,
    skeleton: artifact.skeleton,
    anchor: artifact.anchor,
    lastGeneratedWeek: args.lastGeneratedWeek ?? (generated.length > 0 ? Math.max(...generated) : Math.min(6, artifact.plan.total_weeks)),
  };
}
