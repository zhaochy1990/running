import type { PlanJob } from "./model.js";
import type { Heartbeat } from "./ports.js";

/**
 * Error classification for a plan-job failure.
 *
 * - `PermanentError` (via `NewPermanentError`) → terminal `failed` with a
 *   stable error code, never retried: contract violations and the kernel's
 *   non-completed decisions belong here (ADR 0030).
 * - any other error → retryable (transient infra), bounded by the retry policy.
 */
export class PermanentError extends Error {
  readonly code: string;
  constructor(code: string, err: unknown) {
    super(err instanceof Error ? err.message : String(err));
    this.name = "PermanentError";
    this.code = code;
  }
}

export function newPermanentError(code: string, err: unknown): PermanentError {
  return new PermanentError(code, err);
}

/** Reports whether `err` (or anything it wraps) is a PermanentError. */
export function asPermanent(err: unknown): PermanentError | null {
  if (err instanceof PermanentError) return err;
  if (err instanceof Error) {
    let cursor: unknown = err;
    while (cursor instanceof Error && cursor.cause !== undefined && cursor.cause !== null) {
      cursor = cursor.cause;
      if (cursor instanceof PermanentError) return cursor;
    }
  }
  return null;
}

/** A kernel run reported a terminal outcome that is not a completed plan draft. */
export class KernelDecisionError extends PermanentError {}

/**
 * Stable error codes. `error_code` must be stable so the frontend can map a
 * known failure to actionable Chinese copy without parsing prose.
 */
export const ERROR_CODES = {
  /** Job type has no registered handler. */
  NO_HANDLER: "no_handler",
  /** The enqueued kernel request failed server-side zod revalidation. */
  CONTRACT_VIOLATION: "contract_violation",
  /** Kernel did not reach a completed plan (goal conflict / quality gate / ...). */
  KERNEL_NOT_COMPLETED: "kernel_not_completed",
  /** Athlete has no active race goal to attach the generated plan to. */
  NO_ACTIVE_RACE_GOAL: "no_active_race_goal",
  /** Weekly kernel produced a week other than the current/next Shanghai week. */
  WEEK_NOT_SUPPORTED: "week_not_supported",
  /** Go job state API rejected a transition as malformed/forbidden. */
  JOB_STATE_REJECTED: "job_state_rejected",
  /** Go job state API no longer has the row (retired or never created). */
  JOB_NOT_FOUND: "job_not_found",
  /** Stale-running reconcile: no heartbeat for too long. */
  HEARTBEAT_TIMEOUT: "heartbeat_timeout",
  ROLLING_QUEUE_UNCLAIMED: "rolling_queue_unclaimed",
  ROLLING_STATE_CHANGED: "rolling_state_changed",
  ROLLING_SCHEDULE_CONFLICT: "rolling_schedule_conflict",
  ROLLING_FIXED_SESSION_CONFLICT: "rolling_fixed_session_conflict",
  ROLLING_EVIDENCE_MISSING: "rolling_evidence_missing",
  ROLLING_DEPENDENCY_PENDING: "rolling_dependency_pending",
  ROLLING_PUBLISH_UNSUPPORTED: "rolling_publish_unsupported",
} as const;

export type HandlerResult = {
  /** Serialized as `result_json` when the job finishes done (e.g. plan content). */
  result: string;
  abandoned?: boolean;
};
export type Handler = (job: PlanJob, hb: Heartbeat) => Promise<HandlerResult>;
