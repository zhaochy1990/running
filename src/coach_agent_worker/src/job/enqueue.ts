import { randomUUID } from "node:crypto";
import { getLogger } from "@stride/common";
import type { PlanJob, PlanJobType } from "./model.js";
import { JobStateChangedError, type PlanJobStore, type QueuePublisher } from "./ports.js";

const logger = getLogger("plan-job/enqueue");
const publishMarkAttempts = 3;
const publishMarkRetryDelaysMs = [200, 500];

export interface EnqueueSpec {
  jobType: PlanJobType;
  /** JWT sub of the athlete the job belongs to. */
  userId: string;
  /** Serialized kernel request (already server-revalidated by the caller). */
  inputJson: string;
  /** Dedupes client-driven enqueue: at most one job per (userId, key). */
  idempotencyKey?: string;
}

export interface EnqueueResult {
  jobId: string;
  estimatedDurationSeconds: number;
  published: boolean;
}

/**
 * Store-first enqueuer: the job row is durably `queued` before the pointer is
 * published (mirrors Go `store.Enqueuer`). A failed publish fail-closes the
 * row to `failed` so an ambiguous broker delivery can never execute it later.
 */
export class PlanJobEnqueuer {
  constructor(
    private readonly store: PlanJobStore,
    private readonly publisher: QueuePublisher,
    private readonly now: () => Date = () => new Date(),
    private readonly sleep: (ms: number) => Promise<void> = (ms) => new Promise((resolve) => setTimeout(resolve, ms)),
  ) {}

  async enqueue(spec: EnqueueSpec, estimatedDurationSeconds: number): Promise<EnqueueResult> {
    const now = this.now();
    const jobId = randomUUID();
    const job: PlanJob = {
      jobId,
      userId: spec.userId,
      jobType: spec.jobType,
      status: "queued",
      attempts: 0,
      stage: "",
      progressPct: 0,
      inputJson: spec.inputJson,
      resultJson: null,
      errorCode: null,
      errorMessage: null,
      idempotencyKey: spec.idempotencyKey ?? null,
      heartbeatAt: null,
      createdAt: now,
      updatedAt: now,
      completedAt: null,
    };
    const created = await this.store.create(job);
    if (!created.created) {
      // A repeated idempotency key already has a row and, in the normal case, a
      // pointer in flight or done: publishing again would double-run the kernel.
      return { jobId: created.jobId, estimatedDurationSeconds, published: false };
    }
    if (spec.jobType === "generate_rolling_block") {
      await this.store.transition(created.jobId, { from: "queued", to: "queued", attemptsLt: 1, stage: "publishing" });
    }
    try {
      await this.publisher.publishWork({ jobId: created.jobId, userId: spec.userId });
    } catch (error) {
      await this.failClosed(created.jobId, error);
    }
    await this.markPublished(created.jobId);
    return { jobId: created.jobId, estimatedDurationSeconds, published: true };
  }

  private async markPublished(jobId: string): Promise<void> {
    for (let attempt = 1; attempt <= publishMarkAttempts; attempt += 1) {
      try {
        await this.store.markPublished(jobId);
        return;
      } catch (error) {
        if (error instanceof JobStateChangedError) return;
        const delay = publishMarkRetryDelaysMs[attempt - 1];
        if (delay === undefined) {
          logger.error({ jobId, error: error instanceof Error ? error.message : String(error) }, "plan-job publish marker could not be written");
          return;
        }
        await this.sleep(delay);
      }
    }
  }

  /** Publish failure: durably mark the row failed so the pointer cannot execute. */
  private async failClosed(jobId: string, publishError: unknown): Promise<void> {
    const reason = publishError instanceof Error ? publishError.message : String(publishError);
    try {
      await this.store.transition(jobId, { from: "queued", to: "failed", errorCode: "publish_failed", errorMessage: reason });
    } catch (closeError) {
      throw new Error(`job publish failure could not be durably closed: ${reason}; ${closeError instanceof Error ? closeError.message : String(closeError)}`);
    }
    throw new Error(`plan-job publish failed: ${jobId}`);
  }
}
