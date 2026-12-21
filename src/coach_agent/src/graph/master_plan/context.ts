import { z } from "zod/v4";
import { CalibrationMetadataShape } from "../../data/calibrationMetadata.js";
import { SYNC_READINESS_VALUES } from "../../data/dataProvider.js";
import type { RollingFacts } from "../rolling/facts.js";
import type { PhasingActivityInput } from "./phasing/evidence.js";

const day = z.string().regex(/^\d{4}-\d{2}-\d{2}$/);
const nullableNumber = z.number().nullable();

/** 就绪级别词汇（Go onboardingsync.Readiness 镜像，devops#1013；值唯一事实源在 dataProvider）。 */
const SyncReadinessSchema = z.enum(SYNC_READINESS_VALUES);

const ProfileSchema = z
  .object({
    display_name: z.string().nullable(),
    dob: day.nullable(),
    sex: z.string().nullable(),
    height_cm: nullableNumber,
    weight_kg: nullableNumber,
    running_age_range: z.string().nullable(),
  })
  .strict();
const WeeklyMetricsSchema = z
  .object({
    week_start: day,
    distance_km: z.number().nonnegative(),
    hours: z.number().nonnegative(),
    avg_pace_s_km: nullableNumber,
    avg_hr: nullableNumber,
    run_count: z.number().int().nonnegative(),
    run_day_count: z.number().int().min(0).max(7).optional(),
    long_run_km: nullableNumber,
    speed_session_count: z.number().int().nonnegative(),
    race_count: z.number().int().nonnegative(),
    training_dose: z.number().nonnegative(),
    ctl: nullableNumber,
    atl: nullableNumber,
    form: nullableNumber,
    rhr: nullableNumber,
    hrv: nullableNumber,
  })
  .strict()
  .transform((week) => ({
    ...week,
    run_day_count: week.run_day_count ?? Math.min(7, week.run_count),
  }));

/** Complete, invocation-scoped and deeply immutable input to the planning Kernel. */
export const ContextSnapshotSchema = z
  .object({
    user: z.object({ id: z.string().min(1), profile: ProfileSchema }).strict(),
    race_target: z
      .object({
        goal_id: z.string().min(1),
        user_id: z.string().min(1),
        status: z.string().min(1),
        race_date: day,
        race_distance: z.string().min(1),
        race_name: z.string().min(1),
        target_finish_time: z.string().min(1),
        weekly_training_days: z.number().int().min(1).max(7),
      })
      .strict()
      .nullable()
      .optional(),
    injuries: z.array(
      z
        .object({
          body_area: z.string(),
          status: z.string(),
          occurred_on: day.nullable(),
          source: z.string(),
        })
        .strict(),
    ),
    personal_bests: z.array(
      z
        .object({
          distance: z.string(),
          time_sec: z.number().positive(),
          achieved_at: day.nullable(),
          activity_label_id: z.string().min(1),
        })
        .strict(),
    ),
    running_calibration: z
      .object({
        ...CalibrationMetadataShape,
        as_of_date: day,
        threshold_hr: nullableNumber,
        threshold_speed_mps: nullableNumber,
        rhr_baseline: nullableNumber,
        threshold_hr_confidence: z.string(),
        threshold_speed_confidence: z.string(),
        heart_rate_zones: z.array(z.unknown()),
        pace_zones: z.array(z.unknown()),
      })
      .strict()
      .nullable(),
    race_history: z.array(
      z
        .object({
          date: day,
          distance_km: nullableNumber,
          duration_min: nullableNumber,
          avg_pace_s_km: nullableNumber,
          avg_hr: nullableNumber,
          max_hr: nullableNumber,
          feel: nullableNumber,
        })
        .strict(),
    ),
    macro_history: z
      .object({
        start_date: day,
        end_date: day,
        months: z.array(
          z
            .object({
              month: z.string().regex(/^\d{4}-\d{2}$/),
              distance_km: z.number().nonnegative(),
              hours: z.number().nonnegative(),
              avg_pace_s_km: nullableNumber.optional(),
              avg_hr: nullableNumber.optional(),
              run_count: z.number().int().nonnegative(),
            })
            .strict()
            .transform((month) => ({
              ...month,
              avg_pace_s_km: month.avg_pace_s_km ?? null,
              avg_hr: month.avg_hr ?? null,
            })),
        ),
        peak_weekly_distance_km: nullableNumber,
        longest_run_km: nullableNumber,
        longest_road_run_km: nullableNumber.optional(),
        gap_periods: z.array(
          z
            .object({
              start_date: day,
              end_date: day,
              days: z.number().int().nonnegative(),
            })
            .strict(),
        ),
        consistency_pct: nullableNumber,
      })
      .strict()
      .transform((history) => ({
        ...history,
        longest_road_run_km: history.longest_road_run_km === undefined ? history.longest_run_km : history.longest_road_run_km,
      })),
    recent_history: z
      .object({
        start_date: day,
        end_date: day,
        weeks: z.array(WeeklyMetricsSchema),
      })
      .strict(),
    fitness_state: z
      .object({
        as_of_date: day,
        ctl: nullableNumber,
        atl: nullableNumber,
        form: nullableNumber,
      })
      .strict(),
    body_composition: z
      .object({
        weight_kg: nullableNumber,
        body_fat_pct: nullableNumber,
        skeletal_muscle_kg: nullableNumber,
      })
      .strict(),
    active_plan: z
      .object({
        plan_id: z.string(),
        revision: z.number().int().positive(),
        status: z.string(),
        start_date: day.nullable(),
        end_date: day.nullable(),
      })
      .strict()
      .nullable(),
    current_phase: z
      .object({
        name: z.string(),
        start_date: day.nullable(),
        end_date: day.nullable(),
        source: z.enum(["active_plan", "inferred"]),
      })
      .strict()
      .nullable(),
    continuity: z
      .object({
        active_plan_continuation: z.boolean(),
        last_activity_date: day.nullable(),
        days_since_last_run: z.number().int().nonnegative().nullable(),
      })
      .strict(),
    coverage: z.array(
      z
        .object({
          domain: z.string(),
          status: z.enum(["complete", "partial", "missing"]),
          detail: z.string().nullable(),
        })
        .strict(),
    ),
    /**
     * 首次同步覆盖（devops#1013）：有 session 的用户才带。计划生成/调整必须
     * 读取当时的覆盖并声明限制——历史补齐未完成或历史指标待显式重算时，
     * 长期依据（多年负荷链、历史 PB、训练画像）明确受限，不得声称完整。
     * null/缺省 = 无 session（老用户或分阶段同步未开），按数据存在性口径。
     */
    sync_coverage: z
      .object({
        session_state: z.string(),
        provider: z.string(),
        anchor_day: day,
        binding_revision: z.number().int(),
        recent_data: SyncReadinessSchema,
        recent_analysis: z
          .object({
            as_of_day: day,
            status: z.string(),
            stale: z.boolean(),
            refreshing: z.boolean(),
            coverage_from: day.nullable(),
            coverage_to: day.nullable(),
            input_fingerprint: z.string(),
            unavailable_domains: z.array(z.object({ domain: z.string(), reason: z.string().nullable() }).strict()),
          })
          .strict()
          .nullable(),
        historical_data: SyncReadinessSchema,
        /** 历史指标状态；not_started 映射为 pending_explicit_recompute（显式重算未交付/未启用）。 */
        historical_analysis: z.enum(["pending_explicit_recompute", "pending", "running", "partial", "ready", "ready_with_gaps", "unavailable", "failed"]),
        gaps: z.array(z.object({ stage: z.string(), from: day, to: day, reason: z.string().optional() }).strict()),
        /** 长期结论是否成立（历史补齐 + 历史指标均已就绪）。 */
        long_term_complete: z.boolean(),
        notes: z.array(z.string()),
      })
      .strict()
      .nullable()
      .optional(),
    plan_start: day,
    as_of: z.string().datetime({ offset: true }),
  })
  .strict()
  .transform(deepFreeze);

type DeepReadonly<T> = T extends (...args: never[]) => unknown
  ? T
  : T extends readonly (infer Item)[]
    ? readonly DeepReadonly<Item>[]
    : T extends object
      ? { readonly [Key in keyof T]: DeepReadonly<T[Key]> }
      : T;

export type ContextSnapshot = DeepReadonly<z.infer<typeof ContextSnapshotSchema>>;

export interface MasterPlanContextProvider {
  loadRollingFacts?(userId: string, startDay: string, endDay: string, fixedThrough?: string): Promise<RollingFacts>;
  loadSnapshot(userId: string, asOf?: string): Promise<ContextSnapshot>;
  /**
   * 区间内跑步活动（L1 证据层的 6 个月月度焦点与质量课计数要逐条活动，
   * snapshot 只带周汇总）。`startDay`/`endDay` 是上海日历日。
   */
  loadActivities(userId: string, startDay: string, endDay: string): Promise<PhasingActivityInput[]>;
}

export class FrozenMasterPlanContextProvider implements MasterPlanContextProvider {
  readonly #snapshot: ContextSnapshot;
  readonly #activities: PhasingActivityInput[];
  readonly loadRollingFacts?: (userId: string, startDay: string, endDay: string, fixedThrough?: string) => Promise<RollingFacts>;
  constructor(snapshot: z.input<typeof ContextSnapshotSchema>, activities: PhasingActivityInput[] = [], facts?: RollingFacts) {
    if (facts) this.loadRollingFacts = async () => facts;
    this.#snapshot = ContextSnapshotSchema.parse(snapshot);
    this.#activities = activities;
  }
  async loadSnapshot(): Promise<ContextSnapshot> {
    return this.#snapshot;
  }
  async loadActivities(userId: string, startDay: string, endDay: string): Promise<PhasingActivityInput[]> {
    void userId;
    return this.#activities.filter((activity) => activity.shanghaiDay >= startDay && activity.shanghaiDay <= endDay);
  }
}

function deepFreeze<T>(value: T): T {
  if (value !== null && typeof value === "object" && !Object.isFrozen(value)) {
    Object.freeze(value);
    for (const child of Object.values(value)) deepFreeze(child);
  }
  return value;
}
