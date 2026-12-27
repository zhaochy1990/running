import { type MasterPlan, MasterPlanGraphOutcome, type MasterPlanGraphRequest } from "@stride/contract";
import { newPermanentError } from "../../job/errors.js";
import type { Heartbeat } from "../../job/ports.js";
import { MonotonicProgress, type StageProgress } from "../progress.js";

/** Master-plan kernel nodes → stage/progress anchors (in graph execution order). */
export const MASTER_PLAN_NODES: Record<string, StageProgress> = {
  initialize: { stage: "reading_history", progressPct: 8 },
  assess_goal: { stage: "evaluating", progressPct: 18 },
  l1_evidence: { stage: "evaluating", progressPct: 26 },
  l2_phasing: { stage: "planning_phases", progressPct: 38 },
  l3_load: { stage: "planning_phases", progressPct: 48 },
  l4_content: { stage: "planning_phases", progressPct: 70 },
  daniels_audit: { stage: "rule_filter", progressPct: 92 },
  snapshot_plan: { stage: "outputting", progressPct: 96 },
  finalize: { stage: "outputting", progressPct: 99 },
};

/**
 * Shape of the compiled master-plan graph the runner depends on. A real graph
 * is `ReturnType<typeof createMasterPlanGraph>` (from `@stride/coach-agent`);
 * tests inject a fake with the same stream contract.
 */
export interface MasterPlanGraphShim {
  stream(
    input: unknown,
    options: { context: { userId: string; generationId: string }; streamMode: readonly string[] },
  ): Promise<AsyncIterable<Record<string, unknown>>>;
}

/**
 * Structural cast from the compiled kernel: it satisfies this runtime shape,
 * but its generic `stream` signature is not assignable to the non-generic shim.
 */
export function toMasterPlanGraphShim(graph: unknown): MasterPlanGraphShim {
  return graph as MasterPlanGraphShim;
}

/**
 * Run the master kernel with per-node streaming updates and return the
 * completed plan. Non-completed terminal decisions (goal conflict, quality
 * gate, needs-baseline, …) throw a permanent `KernelDecisionError` with a
 * stable code; the kernel's own `infrastructure_failure` decision throws a
 * plain (retryable) error so the dispatcher's retry policy applies.
 */
/** kernel 完整产物（#859）：plan 之外，政策数据一起返回落库；#858 附首批周课文档。 */
export interface MasterKernelResult {
  plan: MasterPlan;
  revision: number;
  warnings: string[];
  policy: import("@stride/contract").PhaseDivisionIntent;
  skeleton: import("@stride/contract").LoadPlan;
  anchor: import("@stride/contract").MasterPlanAnchor;
  audit: import("@stride/contract").DanielsAudit;
  /** 目标评估（#1024 详情页评估卡；finalize 产物本就携带，此前落库被丢）。 */
  goalAssessment: import("@stride/contract").GoalAssessment;
  /** 首批周课文档（#858 PR-A；老 kernel 产物缺省为空数组）。 */
  weeklyDocs: import("@stride/contract").WeeklyPlan[];
}

export async function runMasterKernel(
  graph: MasterPlanGraphShim,
  request: MasterPlanGraphRequest,
  runtime: { userId: string; generationId: string },
  hb: Heartbeat,
): Promise<MasterKernelResult> {
  const stream = await graph.stream({ request }, { context: runtime, streamMode: ["updates"] });
  const progress = new MonotonicProgress(MASTER_PLAN_NODES);
  let outcomeRaw: unknown = null;

  for await (const rawChunk of stream) {
    // With an array streamMode langgraph yields ["updates", {node: update}]
    // tuples; with a single mode it yields the update map directly.
    const chunk = Array.isArray(rawChunk) ? (rawChunk[rawChunk.length - 1] as Record<string, unknown>) : (rawChunk as Record<string, unknown>);
    for (const [nodeKey, update] of Object.entries(chunk)) {
      const mapped = progress.observe(nodeKey);
      if (mapped !== null) {
        await hb(mapped.stage, mapped.progressPct);
      }
      if (isRecord(update) && "outcome" in update) {
        outcomeRaw = update.outcome;
      }
    }
  }

  if (outcomeRaw === null) {
    throw newPermanentError("kernel_no_outcome", new Error("kernel stream ended without a terminal outcome"));
  }
  const outcome = MasterPlanGraphOutcome.parse(outcomeRaw);
  if (outcome.decision === "infrastructure_failure") {
    // Retryable transient infra (e.g. context snapshot DB blip) — the dispatcher's
    // retry queue decides (ADR 0030: retry ≤2, business failures never retried).
    throw new Error(`master kernel infrastructure failure: ${outcome.code}`);
  }
  if (outcome.decision === "multi_cycle_required" && outcome.artifact.reason === "season_too_long") {
    throw newPermanentError("kernel_season_too_long", new Error(outcome.artifact.cycles.join(" ")));
  }
  if (outcome.decision !== "completed") {
    throw kernelDecisionError(outcome);
  }
  return {
    plan: outcome.artifact.plan,
    revision: outcome.artifact.artifact_revision,
    warnings: outcome.artifact.warnings,
    policy: outcome.artifact.policy,
    skeleton: outcome.artifact.skeleton,
    anchor: outcome.artifact.anchor,
    audit: outcome.artifact.audit,
    goalAssessment: outcome.artifact.goal_assessment,
    weeklyDocs: outcome.artifact.weekly_docs ?? [],
  };
}

function kernelDecisionError(outcome: { decision: string }): Error {
  const code = DECISION_CODES[outcome.decision] ?? "kernel_not_completed";
  return newPermanentError(code, new Error(`kernel returned ${outcome.decision}`));
}

/** Stable error codes per kernel non-completed decision (never retried). */
const DECISION_CODES: Record<string, string> = {
  review_completed: "kernel_review_not_plan",
  preview_completed: "kernel_preview_not_plan",
  needs_clarification: "kernel_needs_clarification",
  needs_baseline: "kernel_needs_baseline",
  goal_conflict: "kernel_goal_conflict",
  multi_cycle_required: "kernel_multi_cycle_required",
  blocked_for_safety: "kernel_blocked_for_safety",
  unsupported: "kernel_unsupported_mode",
  failed_quality_gate: "kernel_quality_gate_failed",
};

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}
