import { randomUUID } from "node:crypto";
import { getLogger } from "@stride/common";
import { RollingJobRequest, shanghaiDay } from "@stride/contract";
import type { PlanJob, PlanJobType } from "./model.js";
import { JobStateChangedError, type PlanJobStore, PublishRejectedError, type QueuePublisher } from "./ports.js";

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
    let owner: PlanJob | undefined;
    if (!created.created) {
      const receipt = { jobId: created.jobId, estimatedDurationSeconds, published: false };
      if (spec.jobType !== "generate_rolling_block") return receipt;
      const prior = await this.store.get(created.jobId);
      if (
        !prior ||
        prior.userId !== spec.userId ||
        prior.jobType !== spec.jobType ||
        prior.status !== "queued" ||
        prior.attempts !== 0 ||
        prior.stage !== "publishing" ||
        now.getTime() - Math.max(prior.updatedAt.getTime(), prior.heartbeatAt?.getTime() ?? 0) < 900000
      )
        return receipt;
      const original = RollingJobRequest.parse(JSON.parse(prior.inputJson));
      const next = RollingJobRequest.parse(JSON.parse(spec.inputJson));
      if (
        !original.scope ||
        original.scope.day !== shanghaiDay(now.toISOString()) ||
        original.master_plan_id !== next.master_plan_id ||
        !next.scope ||
        (next.scope.origin !== original.scope.origin && !(original.scope.origin === "scan" && next.scope.origin === "chat")) ||
        JSON.stringify({ ...original.scope, origin: next.scope.origin, earliest_date: next.scope.earliest_date }) !== JSON.stringify(next.scope)
      )
        return receipt;
      try {
        await this.store.transition(prior.jobId, {
          from: "queued",
          to: "queued",
          attemptsLt: 1,
          expectedStage: "publishing",
          expectedUpdatedAt: prior.updatedAt,
          heartbeatAt: now,
          stage: "publishing",
        });
      } catch (error) {
        if (error instanceof JobStateChangedError) return receipt;
        throw error;
      }
    } else if (spec.jobType === "generate_rolling_block") {
      owner = await this.store.transition(created.jobId, { from: "queued", to: "queued", attemptsLt: 1, expectedStage: "", stage: "publishing" });
    }
    try {
      await this.publisher.publishWork({ jobId: created.jobId, userId: spec.userId });
    } catch (error) {
      if (spec.jobType !== "generate_rolling_block" || (created.created && error instanceof PublishRejectedError))
        await this.failClosed(created.jobId, error, owner);
      return { jobId: created.jobId, estimatedDurationSeconds, published: false };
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
  private async failClosed(jobId: string, publishError: unknown, owner?: PlanJob): Promise<void> {
    const reason = publishError instanceof Error ? publishError.message : String(publishError);
    try {
      await this.store.transition(jobId, {
        from: "queued",
        to: "failed",
        attemptsLt: 1,
        ...(owner ? { expectedStage: "publishing", expectedUpdatedAt: owner.updatedAt } : {}),
        errorCode: "publish_failed",
        errorMessage: reason,
      });
    } catch (closeError) {
      if (owner && closeError instanceof JobStateChangedError) {
        const current = await this.store.get(jobId);
        if (current && current.userId === owner.userId && current.idempotencyKey === owner.idempotencyKey && current.inputJson === owner.inputJson) return;
      }
      throw new Error(`job publish failure could not be durably closed: ${reason}; ${closeError instanceof Error ? closeError.message : String(closeError)}`);
    }
    throw new Error(`plan-job publish failed: ${jobId}`);
  }
}
