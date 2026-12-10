import type { StructuredTool } from "@langchain/core/tools";
import { z } from "zod/v4";

const object = z.looseObject({});
const rows = z.array(object);
const nullableObject = object.nullable();
const provenance = z.object({ source: z.literal("stride"), vendor_derived: z.literal(false) });
export const outputSchemas: Record<string, z.ZodType> = {
  get_master_plan: nullableObject,
  get_weekly_plan: nullableObject,
  get_day_plan_sessions: z.looseObject({
    window: z.object({ from: z.iso.date(), to: z.iso.date() }),
    count: z.number().int().nonnegative(),
    sessions: rows,
  }),
  get_activities_by_date_range: z.looseObject({ activities: rows, truncated: z.boolean(), provenance }),
  get_activity_details: z.looseObject({ activity: nullableObject, provenance }),
  get_strength_training_review: z.discriminatedUnion("status", [
    z.looseObject({ status: z.literal("found"), source: z.literal("manual") }),
    z.looseObject({ status: z.literal("missing"), source: z.literal("manual") }),
    z.looseObject({ status: z.literal("ambiguous"), source: z.literal("manual") }),
    z.object({ status: z.literal("scope_mismatch"), expectedDay: z.iso.date().optional() }),
    z.object({ status: z.literal("invalid_range") }),
  ]),
  set_activity_feel: z.string().min(1),
  get_daily_training_load: z.looseObject({
    available: z.boolean(),
    stride_training_load: rows,
    truncated: z.boolean(),
    missing_reason: z.literal("stride_load_not_computed").optional(),
    provenance,
  }),
  get_race_history: rows,
  get_personal_bests: rows,
  search_race_calendar: rows,
  get_race_calendar_detail: z.looseObject({ found: z.boolean() }),
  get_race_calendar_context: z.union([z.looseObject({ bound: z.literal(false) }), z.looseObject({ found: z.boolean() })]),
  search_race_targets: z.object({ candidates: rows }),
  bind_race_target: z.object({ bound: z.literal(true), race_event_id: z.number().int(), item_type: z.string() }),
  offer_race_strategy: z.string().min(1),
  handoff_race_strategy: z.string().min(1),
  get_recovery_status: z.discriminatedUnion("available", [
    z.object({
      available: z.literal(true),
      asOf: z.iso.date(),
      days: z.number().int(),
      daily: rows,
      hrvBaseline: nullableObject,
      lastNight: object,
      rhrTrend: object,
      coverage: z.object({ windowDays: z.number().int(), daysWithHrv: z.number().int(), daysWithRhr: z.number().int(), provider: z.string().nullable() }),
      provenance,
    }),
    z.object({ available: z.literal(false), reason: z.literal("no_recovery_data"), provenance }),
  ]),
  get_running_calibration: nullableObject,
  get_sync_coverage: z.discriminatedUnion("hasSession", [
    z.object({ hasSession: z.literal(false), note: z.string(), provenance }),
    z.object({ hasSession: z.literal(true), session: object, readiness: object, stages: rows, explanation: object, provenance }),
  ]),
};

export interface RegisteredCoachTool {
  tool: StructuredTool;
  outputSchema: z.ZodType;
  source: "mcp";
  version: string;
  owner?: string;
}

export function validToolMessage(name: string, content: unknown, text: string, extraTools: RegisteredCoachTool[]): boolean {
  const schema = outputSchemas[name] ?? extraTools.find(({ tool }) => tool.name === name)?.outputSchema;
  if (!schema) return name === "read_coach_skill_reference";
  if (schema.safeParse(content).success) return true;
  try {
    return schema.safeParse(JSON.parse(text)).success;
  } catch {
    return false;
  }
}
