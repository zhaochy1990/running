/**
 * Athlete activity tools — read watch-synced training data through DataProvider.
 *
 * Layered on purpose:
 *   - `ActivitiesToolImpl` = domain logic (pure and LangChain-agnostic).
 *   - `createActivitiesTools(store)` = adapter that binds the store and turns each
 *     domain method into a LangChain tool via the generic {@link defineCoachTools}
 *     factory — no hand-written `tool(...)` boilerplate.
 *
 * `userId` is read from `runtime.context`, never a tool argument (see
 * src/coach_agent/AGENTS.md).
 *
 */

import type { StructuredTool } from "@langchain/core/tools";
import * as z from "zod";
import type { CoachToolRuntime } from "../agents/coachAgent.js";
import { isRunningActivity } from "../data/activityClassification.js";
import type { Activity, DataProvider } from "../data/dataProvider.js";
import { defineCoachTools } from "./common.js";
import { strengthReviewActivityScope } from "./strengthReview.js";

const getActivitiesByDateRangeSchema = z.object({
  startDay: z
    .string()
    .regex(/^\d{4}-\d{2}-\d{2}$/, "expected YYYY-MM-DD")
    .describe("查询起始日期（含），格式 YYYY-MM-DD（Asia/Shanghai 日历日）"),
  endDay: z
    .string()
    .regex(/^\d{4}-\d{2}-\d{2}$/, "expected YYYY-MM-DD")
    .optional()
    .describe("查询结束日期（含），格式 YYYY-MM-DD，缺省为 runtime context 的 asof"),
  limit: z
    .number()
    .int()
    .min(1)
    .max(200)
    .optional()
    .describe("最多返回最近多少条运动（按 date 升序取末尾）。缺省 30。区间内运动数超过该值会截断并置 truncated=true。"),
});

type GetActivitiesByDateRangeInput = z.infer<typeof getActivitiesByDateRangeSchema>;

const getActivityDetailSchema = z.object({
  labelId: z.string().min(1).describe("运动记录的唯一 ID（labelId），取自 get_activities_by_date_range 或 get_race_history 的返回。"),
});

type GetActivityDetailInput = z.infer<typeof getActivityDetailSchema>;

/** 未显式传 `limit` 时的默认值：足以覆盖一次训练问答，又不会撑爆上下文/触发落盘。 */
const DEFAULT_ACTIVITIES_LIMIT = 30;
const DETAIL_READ_CONCURRENCY = 4;
const ACTIVITY_PROVENANCE = { source: "stride", vendor_derived: false } as const;
const STRENGTH_REVIEW_ONLY = { reviewTool: "get_strength_training_review", provenance: ACTIVITY_PROVENANCE } as const;

class ActivitiesToolImpl {
  constructor(
    private readonly store: DataProvider,
    private readonly useStrengthReview: boolean,
  ) {}

  async getActivitiesByDateRange(input: GetActivitiesByDateRangeInput, runtime: CoachToolRuntime) {
    const userId = runtime.context?.userId;
    if (!userId) {
      throw new Error("get_activities_by_date_range: missing userId in runtime context");
    }
    const asof = runtime.context?.asof;
    if (!asof) {
      throw new Error("get_activities_by_date_range: missing asof in runtime context");
    }
    const scope = this.useStrengthReview ? strengthReviewActivityScope(runtime.state) : "all";
    if (scope === "none") {
      return { activities: [], truncated: false, ...STRENGTH_REVIEW_ONLY };
    }
    const endDay = input.endDay ?? asof;
    const limit = input.limit ?? DEFAULT_ACTIVITIES_LIMIT;
    const all = await (scope === "non-strength"
      ? this.store.getActivitySummariesByDateRange(userId, input.startDay, endDay, { excludeStrength: true })
      : this.store.getActivitySummariesByDateRange(userId, input.startDay, endDay));
    const truncated = all.length > limit;
    // date 升序，取末尾若干条 = 区间内最近的运动。
    const selected = truncated ? all.slice(-limit) : all;
    const activities: Activity[] = [];
    for (let start = 0; start < selected.length; start += DETAIL_READ_CONCURRENCY) {
      const batch = selected.slice(start, start + DETAIL_READ_CONCURRENCY);
      const details = await Promise.all(batch.map((row) => this.getActivityDetail({ labelId: row.labelId }, runtime)));
      for (const { activity } of details) {
        if (activity !== null) activities.push(activity);
      }
    }
    return {
      activities,
      provenance: ACTIVITY_PROVENANCE,
      truncated,
    };
  }

  async locateActivities(input: GetActivitiesByDateRangeInput, runtime: CoachToolRuntime) {
    const userId = runtime.context?.userId;
    if (!userId) {
      throw new Error("get_activities_by_date_range: missing userId in runtime context");
    }
    const asof = runtime.context?.asof;
    if (!asof) {
      throw new Error("get_activities_by_date_range: missing asof in runtime context");
    }
    const endDay = input.endDay ?? asof;
    const limit = input.limit ?? DEFAULT_ACTIVITIES_LIMIT;
    const all = await this.store.getActivitySummariesByDateRange(userId, input.startDay, endDay);
    const truncated = all.length > limit;
    return {
      activities: (truncated ? all.slice(-limit) : all).map((row) => ({
        labelId: row.labelId,
        date: row.shanghaiDay,
        name: row.name,
        sport: row.sport,
        isRunning: isRunningActivity(row),
        ...(row.isStrength ? { isStrength: true } : {}),
        distanceKm: row.distanceM === null ? null : Math.round(row.distanceM / 100) / 10,
        durationMin: row.durationS === null ? null : Math.round(row.durationS / 60),
        avgPaceSKm: row.avgPaceSKm,
        avgHr: row.avgHr,
        maxHr: row.maxHr,
        feel: row.feel,
        feelNote: row.feelNote,
      })),
      truncated,
      provenance: ACTIVITY_PROVENANCE,
    };
  }

  async getActivityDetail(
    input: GetActivityDetailInput,
    runtime: CoachToolRuntime,
  ): Promise<{
    activity: Activity | null;
    reviewTool?: "get_strength_training_review";
    provenance: { source: "stride"; vendor_derived: false };
  }> {
    const userId = runtime.context?.userId;
    if (!userId) {
      throw new Error("get_activity_details: missing userId in runtime context");
    }
    const scope = this.useStrengthReview ? strengthReviewActivityScope(runtime.state) : "all";
    if (scope === "none") {
      return { activity: null, ...STRENGTH_REVIEW_ONLY };
    }
    const activity = await (scope === "non-strength"
      ? this.store.getActivityDetail(userId, input.labelId, { excludeStrength: true })
      : this.store.getActivityDetail(userId, input.labelId));
    return {
      activity,
      provenance: ACTIVITY_PROVENANCE,
    };
  }
}

/**
 * Build the athlete-activity tools with the data store injected.
 *
 * @example
 * ```ts
 * tools: [...createActivitiesTools(store)]
 * ```
 */
export function createActivitiesTools(store: DataProvider, options: { useStrengthReview?: boolean } = {}): StructuredTool[] {
  const specs = activityToolSpecs(store, options.useStrengthReview === true);
  return defineCoachTools([specs.list, specs.detail]);
}

export function createActivityLocatorTool(store: DataProvider): StructuredTool {
  const impl = new ActivitiesToolImpl(store, false);
  return defineCoachTools([
    {
      name: "get_activities_by_date_range",
      description:
        "获取运动员在某个日期区间（Asia/Shanghai 日历日，含起止两端）的运动清单，只用于确认是哪一次运动：每条给出上海日期、名称、运动类型、是否跑步、距离、时长、配速、心率和体感，不含分段。要分析某次运动的分段，用返回的 labelId 调 get_activity_details。" +
        "按 date 升序返回。默认最多返回最近 30 条（按 date 升序取末尾），超出则截断并置 truncated=true。startDay 必填；endDay 缺省为 runtime context 的 asof。",
      schema: getActivitiesByDateRangeSchema,
      handler: (input, runtime) => impl.locateActivities(input, runtime),
    },
  ])[0] as StructuredTool;
}

export function createActivityDetailTool(store: DataProvider): StructuredTool {
  return defineCoachTools([activityToolSpecs(store, false).detail])[0] as StructuredTool;
}

function activityToolSpecs(store: DataProvider, useStrengthReview: boolean) {
  const impl = new ActivitiesToolImpl(store, useStrengthReview);
  const strengthHint = useStrengthReview ? " 复盘已完成的力量训练请使用 get_strength_training_review。" : "";
  return {
    list: {
      name: "get_activities_by_date_range",
      description:
        "获取运动员在某个日期区间（Asia/Shanghai 日历日，含起止两端）的运动清单，按 date 升序返回。每条运动包含详情、手表分段 laps 和可用的逐公里数据 kilometerSplits。按 ID 查看单条记录可用 get_activity_details。" +
        "默认最多返回最近 30 条（按 date 升序取末尾），超出则截断并置 truncated=true。startDay 必填；endDay 缺省为 runtime context 的 asof。" +
        strengthHint,
      schema: getActivitiesByDateRangeSchema,
      handler: (input: GetActivitiesByDateRangeInput, runtime: CoachToolRuntime) => impl.getActivitiesByDateRange(input, runtime),
    },
    detail: {
      name: "get_activity_details",
      description:
        "获取单条运动明细。`laps` 是手表圈或训练组，`kilometerSplits` 是整场活动的每公里数据（末段可能不足 1 公里）。逐公里分析使用 `kilometerSplits`，lapType=timeseriesKm 表示从采样估算，空数组表示没有可用数据。" +
        strengthHint,
      schema: getActivityDetailSchema,
      handler: (input: GetActivityDetailInput, runtime: CoachToolRuntime) => impl.getActivityDetail(input, runtime),
    },
  };
}
