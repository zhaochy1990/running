import { z } from "zod/v4";
import { addDays, mondayOnOrBefore } from "../date.js";
import type { Weekday } from "../master_plan/card.js";
import type { AvailabilityDetail, LoadPlan, MasterPlanAnchor, PhaseDivisionIntent } from "../master_plan/policy.js";
import type { WeeklyPlan } from "./schema.js";

export const ROLLING_SCOPE_PROTOCOL_VERSION = 1;
export const ROLLING_SCOPE_DAY_PATTERN = /^\d{4}-\d{2}-\d{2}$/;
export const ROLLING_SCOPE_VERSION = "rolling-scope/1";

const scopeDay = z.string().regex(ROLLING_SCOPE_DAY_PATTERN);

function sameMondayWeek(day: string, monday: string): boolean {
  try {
    return mondayOnOrBefore(day) === monday;
  } catch {
    return false;
  }
}

function isAscendingUniqueMondays(days: string[]): boolean {
  return days.every((day, index) => {
    const previous = days[index - 1];
    if (previous === undefined) return sameMondayWeek(day, day);
    return sameMondayWeek(day, day) && sameMondayWeek(addDays(previous, 7), day);
  });
}

function isCalendarDay(day: string): boolean {
  try {
    addDays(day, 0);
    return ROLLING_SCOPE_DAY_PATTERN.test(day);
  } catch {
    return false;
  }
}

function subsetOf(part: string[], whole: string[]): boolean {
  return new Set(part).size === part.length && part.every((day) => whole.includes(day));
}

export const RollingScopeSchema = z
  .object({
    protocol: z.literal(ROLLING_SCOPE_PROTOCOL_VERSION),
    kind: z.enum(["block", "target_only"]),
    origin: z.enum(["chat", "scan"]),
    day: scopeDay,
    master_row_id: z.string().min(1),
    master_revision: z.number().int().nonnegative(),
    start_week: z.number().int().positive(),
    end_week: z.number().int().positive(),
    earliest_date: scopeDay,
    week_starts: z.array(scopeDay).min(1),
    targets: z.array(scopeDay).min(1),
    omittable: z.array(scopeDay),
  })
  .strict()
  .superRefine((scope, ctx) => {
    const weeks = scope.week_starts;
    const reject = (message: string) => ctx.addIssue({ code: "custom", message });
    if (weeks.length === 0 || !isAscendingUniqueMondays(weeks)) {
      reject("week_starts 必须是升序、连续、无重复的周一");
      return;
    }
    if (scope.end_week - scope.start_week + 1 !== weeks.length) reject("周数与起止周不一致");
    if (!subsetOf(scope.targets, weeks)) reject("targets 必须是 week_starts 的无重复子集");
    if (!subsetOf(scope.omittable, scope.targets)) reject("omittable 必须是 targets 的无重复子集");
    const firstWeek = weeks[0];
    const lastWeek = weeks[weeks.length - 1];
    if (firstWeek === undefined || lastWeek === undefined || !isCalendarDay(scope.day) || !isCalendarDay(scope.earliest_date)) {
      reject("服务日与最早可排日必须是有效的 YYYY-MM-DD");
      return;
    }
    const lastSunday = addDays(lastWeek, 6);
    if (scope.earliest_date < scope.day || scope.earliest_date > lastSunday) reject("earliest_date 必须不早于服务日且不晚于批内最后一个周日");
    if (scope.kind === "block" && (scope.day < addDays(firstWeek, -7) || scope.day > lastSunday)) {
      reject("块范围的服务日必须落在批内某一周或批首周的前一周");
    }
    if (scope.kind === "target_only") {
      if (weeks.length !== 1) reject("target_only 只能包含一个目标周");
      if (scope.targets.length !== 1 || scope.targets[0] !== weeks[0]) reject("target_only 的 targets 必须恰为目标周");
      if (scope.omittable.length > 0) reject("target_only 不允许省略");
      if (scope.origin !== "chat") reject("target_only 只能由明确请求发起");
      if (scope.earliest_date !== weeks[0]) reject("target_only 的最早可排日必须是目标周一");
      if (!sameMondayWeek(scope.day, addDays(firstWeek, -7))) reject("target_only 的服务日必须落在目标周的前一周");
    }
  });
export type RollingScope = z.infer<typeof RollingScopeSchema>;

/**
 * `generate_rolling_block` job 的请求契约（#858 PR-A Round 2）：滚动 job 不带
 * 业务输入——存量 master 计划从 DB 读（policy/skeleton/anchor/availability），
 * 已落库 weekly 行从 Go 内部 list 端点拉。`master_plan_id` 仅作一致性校验
 * （与读到的 active 行不一致 = permanent error），`as_of` 缺省=现在。
 */
export const RollingJobRequest = z
  .object({
    request_id: z.string().min(1),
    /** 期望的 active master plan id（校验用，不驱动取数）。 */
    master_plan_id: z.string().min(1).optional(),
    /** 生成时点（ISO instant；缺省=现在，内部归一上海日历日）。 */
    as_of: z.string().datetime({ offset: true }).optional(),
    scope: RollingScopeSchema.optional(),
  })
  .strict();
export type RollingJobRequest = z.infer<typeof RollingJobRequest>;

// ── #858 PR-C：调整提案（plan_adjustment / generate_adjustment）──────────────

/**
 * 追问原因六选一（票面 #858 定稿，与 coach_agent detect/detector 的 AskReason
 * 同枚举——契约包不依赖 agent，此处单源声明、两侧注释互指）。
 * injured 在本引擎 unsupported（PR-D 伤病模式接管），枚举含它仅为传输完整。
 */
export const ADJUST_REASONS = ["pace_unmet", "volume_unmet", "no_time", "injured", "ran_other", "over_delivered"] as const;
export type AdjustReason = (typeof ADJUST_REASONS)[number];

/**
 * `generate_adjustment` job 的请求契约（#858 PR-C）：换因重生成通道。夜检/
 * mp 先经 Go 内部端点建（或刷新）pending 提案行；用户在弹窗改选原因时，
 * mp 调 coach_api enqueue 本 job（携带最终原因），worker 重跑调整投影并经
 * 内部端点回填 pending 行 payload。`event_week_start`=触发本次调整的偏差周
 * （周一 YYYY-MM-DD，与 plan_adjustment 行对齐）；`master_plan_id` 仅一致性
 * 校验（同 rolling job 语义）。
 */
export const AdjustJobRequest = z
  .object({
    request_id: z.string().min(1),
    /** 期望的 active master plan id（校验用，不驱动取数）。 */
    master_plan_id: z.string().min(1).optional(),
    /** 偏差事件周周一（YYYY-MM-DD；plan_adjustment.event_week_start 同值）。 */
    event_week_start: z.string().regex(/^\d{4}-\d{2}-\d{2}$/, "event_week_start 须为 YYYY-MM-DD"),
    /** 调用方已解析的最终原因（预判或用户改选；injured 由 handler 拦截为 permanent error）。 */
    reason: z.enum(ADJUST_REASONS),
    /**
     * #858 PR-C 夜检通道：true=无匹配 pending 行时**建行**而不是 no-op——
     * worker 先跑检测+投影，经内部 upsert 端点落 pending 行（payload=
     * 投影产物、question=检测证据润色的问句）。Go 侧事件已关闭（409）= no-op
     * 成功（用户已答过，不重复追问）。mp 换因链路不带此标志。
     */
    create_pending: z.boolean().optional(),
    /** 生成时点（ISO instant；缺省=现在，内部归一上海日历日）。 */
    as_of: z.string().datetime({ offset: true }).optional(),
  })
  .strict();
export type AdjustJobRequest = z.infer<typeof AdjustJobRequest>;

// ── #858 PR-D：伤病维持课（plan_injury / generate_maintenance）───────────────

/**
 * `generate_maintenance` job 的请求契约（#858 PR-D）：伤病减量模式（mode=reduced）
 * 的维持周出课通道，零 LLM（buildMaintenanceWeek 确定性构造）。夜检（rolling-scan）
 * 在伤病态下 enqueue；worker 读 active injury state（Go 内部端点）判定是否出课。
 * `master_plan_id` 仅作一致性校验（同 rolling job 语义），`as_of` 缺省=现在。
 */
export const MaintenanceJobRequest = z
  .object({
    request_id: z.string().min(1),
    /** 期望的 active master plan id（校验用，不驱动取数）。 */
    master_plan_id: z.string().min(1).optional(),
    /** 生成时点（ISO instant；缺省=现在，内部归一上海日历日）。 */
    as_of: z.string().datetime({ offset: true }).optional(),
  })
  .strict();
export type MaintenanceJobRequest = z.infer<typeof MaintenanceJobRequest>;

/**
 * plan_adjustment.payload 的结构（#858 PR-C，TS 侧单源）：Go 存 LONGTEXT 原样
 * JSON、API 透传，mp 直接消费。weekly_docs 为完整 weekly-plan/v1 文档数组
 * （含 week_name），accept 时 Go 逐周 batch-apply 覆盖对应周行；#952 起 accept
 * 按**实际写入日**把截至当天的旧安排并回（生成后隔天同意也不抹掉已成过去的课）。
 */
export interface AdjustProposalPayload {
  reason: AdjustReason;
  window: { start_week: number; end_week: number };
  weekly_docs: WeeklyPlan[];
  /** 新周文档 target km vs 现 weekly 行的对照（弹窗展示「怎么改」）。 */
  diff: Array<{ week: number; old_km: number; new_km: number }>;
  /** detector 一句话证据（弹窗直接展示）。 */
  evidence: string;
  audit_summary: { pass: number; warn: number; fail: number };
}

/**
 * 力量排课偏好（#222）：首批来自表单 request.availability，滚动/调整从 master
 * content.availability 读回。null/缺省 = 旧计划未设置——继续只出跑课并提示补选。
 */
export interface RollingStrengthAvailability {
  /** 每周力量课数（用户选择；0=显式关闭）。 */
  sessionsPerWeek: number;
  /** 用户选择的力量可用日（周一..周日；顺序不保证，消费侧按周内日期归一）。 */
  availableDays: Weekday[];
  /** 是否允许同日跑+力量双练（false=力量优先独立日，必要时合法换日挪 E 跑）。 */
  allowsDoubleSessions: boolean;
  /** 每周不可训练日（适用于所有训练；力量选日与 E 换日均避开）。 */
  unavailableDays: Weekday[];
}

/**
 * 滚动投影的 master 侧存量输入（#858 PR-A Round 1）：赛季开始时 master 图落库
 * 的政策包 + 首批课表末周号。滚动内核据此 + 新鲜 L1 证据重投 L3/L4（**不重跑
 * L2**——阶段政策是赛季意图，块界滚动只重排周量与课表）。
 *
 * - skeleton 是**存量**骨架：滚动偏差（km_deviation_pct）的基准，不参与新投影。
 * - anchor 仅上下文用：配速不沿用存量 vdot——滚动一律用新鲜 VDOT
 *   （evidence.current_capability.vdot）重算投影带。
 * - lastGeneratedWeek = 快照周 ∪ 已落库 weekly 行的最大周号（首批门控后 =
 *   min(首阶段末周, 6)；首批内重生成不变）。
 */
export interface RollingMasterInput {
  masterPlanId: string;
  /** 第 1 周周一（YYYY-MM-DD，master v2 快照 start_date 同值）。 */
  planStartMonday: string;
  /** 全跑道周数（政策末阶段 end_week）。 */
  totalWeeks: number;
  race: {
    name: string;
    date: string;
    targetTime: string;
    /** 目标距离（master goal 同枚举；缺省 FM——判断层教义目前只验证过 FM）。 */
    distance?: "FM" | "HM";
  };
  availability: {
    weeklyRunDaysMax: number;
    /** #222：力量排课偏好；null/缺省=旧计划未设置。 */
    strength?: RollingStrengthAvailability | null;
    /** #1043：约束跑课排位的可用度明细；存量行只有天数上限时缺省（具体日期未知）。 */
    detail?: AvailabilityDetail;
  };
  policy: PhaseDivisionIntent;
  /** 存量骨架（偏差基准）。 */
  skeleton: LoadPlan;
  /** 仅上下文用（配速不沿用，见文件头）。 */
  anchor: MasterPlanAnchor;
  /** 快照周 ∪ 已落库 weekly 行的最大周号。 */
  lastGeneratedWeek: number;
}
