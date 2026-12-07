import { masterPlanToContent } from "@stride/coach-agent";
import { type MasterPlanGraphRequest, masterPlanAvailabilityDetail } from "@stride/contract";
import type { MasterKernelResult } from "./kernel.js";

export type MasterPlanStoredSource = Pick<
  MasterKernelResult,
  "plan" | "policy" | "skeleton" | "anchor" | "audit" | "goalAssessment" | "warnings" | "weeklyDocs"
>;

export function assembleMasterPlanContent(
  source: MasterPlanStoredSource,
  goalId: string,
  requestAvailability: MasterPlanGraphRequest["availability"],
  ids: { master_plan_id: string; candidate_job_id?: string; candidate_user_id?: string },
): Record<string, unknown> {
  const content = masterPlanToContent(source.plan, goalId, {
    weekly_run_days_max: requestAvailability.weekly_run_days_max,
    strength_sessions_per_week: requestAvailability.strength_sessions_per_week,
    strength_available_days: requestAvailability.strength_available_days,
    ...masterPlanAvailabilityDetail(requestAvailability),
  });
  content.master_plan_id = ids.master_plan_id;
  if (ids.candidate_job_id !== undefined) content.candidate_job_id = ids.candidate_job_id;
  if (ids.candidate_user_id !== undefined) content.candidate_user_id = ids.candidate_user_id;
  content.policy = source.policy;
  content.skeleton = source.skeleton;
  content.anchor = source.anchor;
  content.audit = source.audit;
  content.goal_assessment = source.goalAssessment;
  content.warnings = source.warnings;
  content.weekly_docs = source.weeklyDocs;
  return content;
}
