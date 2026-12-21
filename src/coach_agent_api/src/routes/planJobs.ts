import { AdjustJobRequest, MaintenanceJobRequest, PLAN_JOB_TYPES, type PlanJob, type PlanJobType, RollingJobRequest } from "@stride/coach-agent-worker";
import { MASTER_PLAN_TARGET_TIME_REQUIRED, MasterPlanGenerationRequest, shanghaiDay } from "@stride/contract";
import type { Context, Hono, MiddlewareHandler } from "hono";
import { type AuthEnv, createAdminMiddleware } from "../auth.js";
import { type RollingAttributionDeps, resolveRollingWeek, resultJsonForClients } from "../coach/rollingAttribution.js";

/**
 * Deterministic plan-job surface (ADR 0030): enqueue a directly-submitted
 * kernel request (server-side zod re-validation — the client payload is never
 * trusted) and poll the job. Idempotent by (user, idempotency_key).
 */
export interface PlanJobKeyLookup {
  findByKey(userId: string, idempotencyKey: string): Promise<PlanJob | null>;
}

export interface PlanJobsService {
  enqueue(input: {
    userId: string;
    jobType: PlanJobType;
    inputJson: string;
    idempotencyKey?: string;
  }): Promise<{ jobId: string; estimatedDurationSeconds: number }>;
  get(userId: string, jobId: string): Promise<PlanJob | null>;
}

const ID_RE = /^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$/;
const USER_INITIABLE_JOB_TYPES: readonly PlanJobType[] = ["generate_master_plan", "generate_adjustment"];
const RESERVED_IDEMPOTENCY_PREFIXES = ["pipeline:", "pipeline-child:", "rolling:", "adjust:", "maintenance:"];

function squatsReservedIdempotencyPrefix(key: string): boolean {
  const normalized = key
    .normalize("NFKD")
    .replace(/[\p{M}\p{Cf}]/gu, "")
    .toLowerCase();
  return RESERVED_IDEMPOTENCY_PREFIXES.some((prefix) => normalized.startsWith(prefix));
}

interface PlanJobRouteDependencies {
  planJobs: PlanJobsService;
  auth: MiddlewareHandler<AuthEnv>;
  rolling?: RollingAttributionDeps;
}

export function registerPlanJobRoutes(app: Hono<AuthEnv>, dependencies: PlanJobRouteDependencies): void {
  app.post("/api/users/me/coach/plan-jobs", dependencies.auth, async (context) => {
    const userId = context.get("userId");
    return enqueueFor(context, dependencies.planJobs, userId);
  });

  app.get("/api/users/me/coach/plan-jobs/:job_id", dependencies.auth, async (context) => {
    return pollFor(context, dependencies, context.get("userId"));
  });

  // Admin Dashboard surface: start / poll a plan job on behalf of any athlete.
  // Cross-user by construction, so it requires a verified admin-audience token
  // (the `rejectAdminCaller` inverse of Go's default-deny groups).
  const admin = createAdminMiddleware();
  app.post("/api/admin/users/:user_id/coach/plan-jobs", dependencies.auth, admin, async (context) => {
    return enqueueFor(context, dependencies.planJobs, context.req.param("user_id"));
  });
  app.get("/api/admin/users/:user_id/coach/plan-jobs/:job_id", dependencies.auth, admin, async (context) => {
    return pollFor(context, dependencies, context.req.param("user_id"));
  });
}

async function enqueueFor(context: Context<AuthEnv>, planJobs: PlanJobsService, userId: string): Promise<Response> {
  const body = await readEnqueueRequest(context.req.raw);
  if (!body.ok) return context.json({ error: body.error }, 400);
  const { jobType, inputJson, idempotencyKey } = body.value;
  const { jobId, estimatedDurationSeconds } = await planJobs.enqueue({
    userId,
    jobType,
    inputJson,
    ...(idempotencyKey !== undefined ? { idempotencyKey } : {}),
  });
  return context.json({ job_id: jobId, job_type: jobType, estimated_duration_seconds: estimatedDurationSeconds }, 201);
}

const WEEK_START_RE = /^\d{4}-\d{2}-\d{2}$/;

async function pollFor(context: Context<AuthEnv>, dependencies: PlanJobRouteDependencies, userId: string): Promise<Response> {
  const jobId = context.req.param("job_id") ?? "";
  if (!ID_RE.test(jobId)) return context.json({ error: "invalid_job_id" }, 400);
  const weekStart = context.req.query("week_start");
  if (weekStart !== undefined && !WEEK_START_RE.test(weekStart)) return context.json({ error: "invalid_week_start" }, 400);
  const job = await dependencies.planJobs.get(userId, jobId);
  if (job === null || job.userId !== userId || job.jobId !== jobId) return context.json({ error: "plan_job_not_found" }, 404);
  const body = toPollResponse(job);
  if (weekStart !== undefined && dependencies.rolling !== undefined && job.jobType === "generate_rolling_block") {
    const resolution = await resolveRollingWeek(dependencies.rolling, userId, job, weekStart, shanghaiDay(new Date().toISOString()));
    if (resolution.kind === "outside_scope") return context.json({ error: "week_not_in_scope" }, 400);
    if (resolution.kind === "binding") {
      body.rolling = resolution.binding;
      if (resolution.binding.state === "delivered") body.result_json = resultJsonForClients(job, true);
    }
  }
  return context.json(body);
}

function toPollResponse(job: PlanJob): Record<string, unknown> {
  return {
    job_id: job.jobId,
    job_type: job.jobType,
    status: job.status,
    stage: job.stage,
    progress_pct: job.progressPct,
    error_code: job.errorCode,
    result_draft_id: draftIdOf(job),
    result_json: resultJsonForClients(job),
  };
}

function draftIdOf(job: PlanJob): string | null {
  if (job.status !== "done" || job.resultJson === null) return null;
  try {
    const result = JSON.parse(job.resultJson) as { draft_id?: unknown };
    return typeof result.draft_id === "string" ? result.draft_id : null;
  } catch {
    return null;
  }
}

async function readEnqueueRequest(
  request: Request,
): Promise<{ ok: true; value: { jobType: PlanJobType; inputJson: string; idempotencyKey?: string } } | { ok: false; error: string }> {
  let value: unknown;
  try {
    value = await request.json();
  } catch {
    return { ok: false, error: "invalid_json" };
  }
  if (!isRecord(value)) return { ok: false, error: "invalid_request" };

  const jobType = value.job_type;
  if (typeof jobType !== "string" || !(PLAN_JOB_TYPES as readonly string[]).includes(jobType) || !USER_INITIABLE_JOB_TYPES.includes(jobType as PlanJobType)) {
    return { ok: false, error: "invalid_job_type" };
  }
  const idempotencyKey = value.idempotency_key;
  if (
    idempotencyKey !== undefined &&
    (typeof idempotencyKey !== "string" || idempotencyKey.length === 0 || idempotencyKey.length > 128 || squatsReservedIdempotencyPrefix(idempotencyKey))
  ) {
    return { ok: false, error: "invalid_idempotency_key" };
  }
  if (isRecord(value.request) && "scope" in value.request) {
    return { ok: false, error: "invalid_request" };
  }
  // Server-side re-validation: never trust the client's kernel request. The
  // request schema depends on the job type (per-type gate — a `generate_master_plan`
  // job is re-validated against `MasterPlanGenerationRequest`, a `generate_rolling_block`
  // job against `RollingJobRequest` #858, a `generate_maintenance` job against
  // `MaintenanceJobRequest` #858 PR-D; the legacy `generate_weekly_plan` job type
  // is retired with its five-stage graph).
  const schema =
    jobType === "generate_master_plan"
      ? MasterPlanGenerationRequest
      : jobType === "generate_adjustment"
        ? AdjustJobRequest
        : jobType === "generate_maintenance"
          ? MaintenanceJobRequest
          : RollingJobRequest;
  const parsed = schema.safeParse(value.request);
  if (!parsed.success) {
    const issues = parsed.error.issues;
    const missingTarget = issues.length === 1 && issues[0]?.message === MASTER_PLAN_TARGET_TIME_REQUIRED;
    return { ok: false, error: missingTarget ? MASTER_PLAN_TARGET_TIME_REQUIRED : "invalid_request" };
  }
  return {
    ok: true,
    value: {
      jobType: jobType as PlanJobType,
      inputJson: JSON.stringify(parsed.data),
      ...(typeof idempotencyKey === "string" ? { idempotencyKey } : {}),
    },
  };
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}
