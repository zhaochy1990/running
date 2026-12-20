import { storedWeeklyDocOf } from "@stride/coach-agent";
import { type PlanJob, type RollingWeeklyChannel, rollingMasterIdOf } from "@stride/coach-agent-worker";
import { ROLLING_SCOPE_VERSION, type RollingJobRequest, type RollingScope, shanghaiDay, weekFolder } from "@stride/contract";
import type { CoachToolGateway } from "./toolGateway.js";

export type RollingWeekState = "pending" | "delivered" | "available" | "stale" | "unverified" | "failed";

export interface RollingWeekBinding {
  master_plan_id: string;
  master_revision: number;
  week_start: string;
  state: RollingWeekState;
  scope_version: string;
}

export type RollingWeekResolution = { kind: "binding"; binding: RollingWeekBinding } | { kind: "outside_scope" } | { kind: "unscoped" };

export interface RollingAttributionDeps {
  gateway: Pick<CoachToolGateway, "getMasterPlanMetadataForDate" | "getWeeklyPlan">;
  weeklyPlans: Pick<RollingWeeklyChannel, "listWeeklyPlanWeeks">;
}

export type ScopedRollingJob = PlanJob & { request: RollingJobRequest & { scope: RollingScope } };

interface JobResult {
  decision?: unknown;
  master_plan_id?: unknown;
  publish_verified?: unknown;
  weekly_weeks?: unknown;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null;
}

function weekReceiptsOf(result: JobResult): Array<Record<string, unknown>> {
  return Array.isArray(result.weekly_weeks) ? result.weekly_weeks.filter(isRecord) : [];
}

export function scopedRequestOf(job: PlanJob): ScopedRollingJob["request"] | null {
  if (job.jobType !== "generate_rolling_block") return null;
  try {
    const parsed: unknown = JSON.parse(job.inputJson);
    if (!isRecord(parsed) || !isRecord(parsed.scope)) return null;
    return parsed as ScopedRollingJob["request"];
  } catch {
    return null;
  }
}

function resultOf(job: PlanJob): JobResult | null {
  if (job.status !== "done" || job.resultJson === null) return null;
  try {
    const parsed: unknown = JSON.parse(job.resultJson);
    return isRecord(parsed) ? parsed : null;
  } catch {
    return null;
  }
}

function verifiedWeeksOf(job: PlanJob, result: JobResult | null): Array<Record<string, unknown>> {
  if (result === null || result.decision !== "completed" || result.publish_verified === false) return [];
  return weekReceiptsOf(result);
}

export function resultJsonForClients(job: PlanJob): string | null {
  if (job.status !== "done" || job.resultJson === null) return null;
  const result = resultOf(job);
  if (result === null || scopedRequestOf(job) === null || verifiedWeeksOf(job, result).length > 0) return job.resultJson;
  const projected = { ...result, delivery_unverified: true };
  delete projected.master_plan_id;
  return JSON.stringify(projected);
}

async function hasUsableRun(deps: RollingAttributionDeps, userId: string, weekStart: string): Promise<boolean> {
  const raw = await deps.gateway.getWeeklyPlan(userId, weekFolder(weekStart));
  if (raw === null) return false;
  try {
    return storedWeeklyDocOf(raw, weekStart).sessions.some((session) => session.kind === "run" && session.spec !== null);
  } catch {
    return false;
  }
}

export async function resolveRollingWeek(
  deps: RollingAttributionDeps,
  userId: string,
  job: PlanJob,
  weekStart: string,
  today = shanghaiDay(new Date().toISOString()),
): Promise<RollingWeekResolution> {
  const request = scopedRequestOf(job);
  if (request === null) return { kind: "unscoped" };
  const { scope } = request;
  if (!scope.targets.includes(weekStart)) return { kind: "outside_scope" };
  const binding = (state: RollingWeekState): RollingWeekResolution => ({
    kind: "binding",
    binding: {
      master_plan_id: request.master_plan_id ?? "",
      master_revision: scope.master_revision,
      week_start: weekStart,
      state,
      scope_version: ROLLING_SCOPE_VERSION,
    },
  });
  const masterPlanId = request.master_plan_id;
  const active = masterPlanId === undefined ? null : await deps.gateway.getMasterPlanMetadataForDate(userId, today);
  if (active === null || active.status !== "active") return binding("stale");
  if (rollingMasterIdOf(active.content, active.planId) !== masterPlanId || active.revision !== scope.master_revision) return binding("stale");
  if (job.status === "queued" || job.status === "running") return binding("pending");
  if (job.status === "failed") return binding("failed");
  const rows = await deps.weeklyPlans.listWeeklyPlanWeeks(userId, masterPlanId);
  const row = rows.find((candidate) => candidate.week_start === weekStart);
  if (row === undefined || row.plan_id == null) return binding("unverified");
  if (!(await hasUsableRun(deps, userId, weekStart))) return binding("unverified");
  const delivered = verifiedWeeksOf(job, resultOf(job)).some(
    (week) => week.week_start === weekStart && week.plan_id === row.plan_id && week.revision === row.revision,
  );
  return binding(delivered ? "delivered" : "available");
}
