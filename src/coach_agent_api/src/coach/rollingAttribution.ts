import { rollingMasterForDay, storedWeeklyDocOf } from "@stride/coach-agent";
import { type PlanJob, type RollingWeeklyChannel, rollingMasterIdOf } from "@stride/coach-agent-worker";
import { ROLLING_SCOPE_VERSION, RollingJobRequest, type RollingScope, shanghaiDay, weekFolder } from "@stride/contract";
import type { CoachToolGateway } from "./toolGateway.js";

export type RollingWeekState = "pending" | "delivered" | "available" | "stale" | "unverified" | "failed";

export interface RollingWeekBinding {
  master_plan_id: string;
  master_revision: number;
  week_start: string;
  state: RollingWeekState;
  scope_version: string;
  plan_id?: string;
  revision?: number;
  missing_day?: string;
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
  master_revision?: unknown;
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
    const parsed = RollingJobRequest.parse(JSON.parse(job.inputJson));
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
  const request = scopedRequestOf(job);
  if (
    !request ||
    result?.decision !== "completed" ||
    result.publish_verified !== true ||
    result.master_plan_id !== request.master_plan_id ||
    result.master_revision !== request.scope.master_revision
  )
    return [];
  return weekReceiptsOf(result);
}

export function resultJsonForClients(job: PlanJob, delivered = false): string | null {
  if (job.status !== "done" || job.resultJson === null) return null;
  const result = resultOf(job);
  if (job.jobType !== "generate_rolling_block" || delivered) return job.resultJson;
  if (result === null) return null;
  if (!("master_plan_id" in result)) return job.resultJson;
  const projected = { ...result, delivery_unverified: true };
  delete projected.master_plan_id;
  return JSON.stringify(projected);
}

export function hasUsableRun(raw: unknown, weekStart: string, index: number): boolean {
  if (raw === null) return false;
  try {
    const doc = storedWeeklyDocOf(raw, weekStart);
    return (
      doc.week_name === weekFolder(weekStart) &&
      doc.week_index === index &&
      doc.sessions.some((session) => session.kind === "run" && session.spec != null && session.spec.date === session.date && session.spec.blocks.length > 0)
    );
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
  const missingDay =
    job.errorCode === "rolling_evidence_missing" || job.errorCode === "rolling_fixed_session_conflict"
      ? job.errorMessage?.match(/^rolling_(?:evidence_missing|fixed_session_conflict)：(\d{4}-\d{2}-\d{2}) /)?.[1]
      : undefined;
  const binding = (state: RollingWeekState, identity?: { plan_id: string; revision: number }): RollingWeekResolution => ({
    kind: "binding",
    binding: {
      master_plan_id: request.master_plan_id ?? "",
      master_revision: scope.master_revision,
      week_start: weekStart,
      state,
      scope_version: ROLLING_SCOPE_VERSION,
      ...identity,
      ...(missingDay ? { missing_day: missingDay } : {}),
    },
  });
  const masterPlanId = request.master_plan_id;
  const active =
    masterPlanId === undefined ? null : await rollingMasterForDay(deps.gateway, userId, today, scope.start_week === 1 ? scope.week_starts[0] : undefined);
  if (active === null || active.status !== "active") return binding("stale");
  if (active.planId !== scope.master_row_id || rollingMasterIdOf(active.content, active.planId) !== masterPlanId || active.revision !== scope.master_revision)
    return binding("stale");
  if (job.status === "queued" || job.status === "running") return binding(today > scope.day ? "stale" : "pending");
  const missing = job.status === "failed" ? "failed" : "unverified";
  const rows = await deps.weeklyPlans.listWeeklyPlanWeeks(userId, masterPlanId);
  const row = rows.find((candidate) => candidate.week_start === weekStart);
  if (row === undefined || !row.materialized || !row.plan_id || row.master_plan_id !== masterPlanId) return binding(missing);
  if (!hasUsableRun(await deps.gateway.getWeeklyPlan(userId, weekFolder(weekStart)), weekStart, scope.start_week + scope.week_starts.indexOf(weekStart)))
    return binding(missing);
  const [updated, latest] = await Promise.all([
    rollingMasterForDay(deps.gateway, userId, today, scope.start_week === 1 ? scope.week_starts[0] : undefined),
    deps.weeklyPlans.listWeeklyPlanWeeks(userId, masterPlanId),
  ]);
  if (
    updated?.status !== "active" ||
    updated.planId !== active.planId ||
    updated.revision !== active.revision ||
    rollingMasterIdOf(updated.content, updated.planId) !== masterPlanId
  )
    return binding("stale");
  if (
    !latest.some(
      (w) => w.materialized && w.week_start === weekStart && w.plan_id === row.plan_id && w.revision === row.revision && w.master_plan_id === masterPlanId,
    )
  )
    return binding("unverified");
  const delivered = verifiedWeeksOf(job, resultOf(job)).some(
    (week) => week.week_start === weekStart && week.plan_id === row.plan_id && week.revision === row.revision,
  );
  return binding(delivered ? "delivered" : "available", { plan_id: row.plan_id, revision: row.revision });
}
