/**
 * Plan Job domain model — the durable record of one async training-plan task.
 *
 * Mirrors the Go async-job worker's domain (`src/go/internal/job/job.go`): the
 * broker carries only a pointer message; the full state lives in Go's `jobs`
 * table, read and written through the internal API (ADR 0033).
 */

export const PLAN_JOB_STATUSES = ["queued", "running", "done", "failed"] as const;
export type PlanJobStatus = (typeof PLAN_JOB_STATUSES)[number];

/**
 * The job types (生成/结构调整 × 赛季训练计划/本周课表) share one state machine
 * (ADR 0030); the generate types are wired to kernels, the restructure variants
 * still need their kernels. The enum is intentionally
 * narrow to match what the worker can actually run: add a type here (plus a
 * per-type request-schema check in the coach route) when its kernel lands. The
 * enqueue endpoint re-validates the request against the per-type schema, so a
 * type that needs a different input is gated until its own validation is wired.
 * #858 R3: the legacy five-stage LLM weekly graph (`generate_weekly_plan`) is
 * retired — weekly content is produced by the master first-batch materialization
 * and the rolling projection (`generate_rolling_block`).
 */
export const PLAN_JOB_TYPES = ["generate_master_plan", "generate_rolling_block", "generate_adjustment", "generate_maintenance"] as const;
export type PlanJobType = (typeof PLAN_JOB_TYPES)[number];

/**
 * Estimated duration surfaced by the enqueue endpoint so the client can show
 * "预计 X 分钟". Single source shared with the coach chat service.
 * #858 PR-D: generate_maintenance（伤病维持课）零 LLM 确定性构造，估时 2 分钟。
 */
export const PLAN_JOB_ESTIMATED_DURATIONS_SECONDS: Record<PlanJobType, number> = {
  generate_master_plan: 300,
  generate_rolling_block: 300,
  generate_adjustment: 300,
  generate_maintenance: 120,
};

export interface PlanJob {
  jobId: string;
  /** JWT sub of the athlete this job belongs to; also the plan-draft owner. */
  userId: string;
  jobType: PlanJobType;
  status: PlanJobStatus;
  attempts: number;
  stage: string;
  progressPct: number;
  inputJson: string;
  resultJson: string | null;
  errorCode: string | null;
  errorMessage: string | null;
  /** Deduplicates client-driven enqueue: at most one job per (user, key). */
  idempotencyKey: string | null;
  /** Last time the handler reported progress; the stale-running reconcile key. */
  heartbeatAt: Date | null;
  createdAt: Date;
  updatedAt: Date;
  completedAt: Date | null;
}

export function isTerminal(status: PlanJobStatus): boolean {
  return status === "done" || status === "failed";
}

/**
 * A compare-and-set state change — the shared contract with Go's
 * `job.JobTransition` (ADR 0033). Every field is optional and only the ones
 * present are written, so a caller sends just the delta it owns.
 *
 * `attemptsDelta` rather than an absolute `attempts` because claim/reclaim are
 * counter CAS operations; `attemptsLt` is the redelivery budget guard checked
 * against the *current* row; `clearError` is explicit rather than implied by
 * `to`, so the contract never hides behaviour behind a status value.
 */
export interface JobTransition {
  /** Expected current status; a mismatch fails with JobStateChangedError. */
  from?: PlanJobStatus;
  to: PlanJobStatus;
  attemptsDelta?: number;
  attemptsLt?: number;
  expectedStage?: string;
  expectedUpdatedAt?: Date;
  stage?: string;
  progressPct?: number;
  errorCode?: string;
  errorMessage?: string;
  clearError?: boolean;
  resultJson?: string;
  heartbeatAt?: Date;
  completedAt?: Date;
}

/** Pointer message published to the broker (mirrors Go `job.Message`). */
export interface PlanJobMessage {
  jobId: string;
  /** Rides along only for log context — auth/ownership lives on the job row. */
  userId: string;
}
