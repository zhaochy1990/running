import type { BaseChatModel } from "@langchain/core/language_models/chat_models";
import { HumanMessage } from "@langchain/core/messages";
import { z } from "zod";
import type { ActiveSkillPack } from "./activePack.js";
import type { SkillPackCardEnvelope } from "./artifacts.js";
import { createSkillChainRuntime, gatewayContractTool, packKey, SKILL_CHAIN_LIMITS } from "./chain.js";
import { type SkillTrialEvidence, type SkillTrialTool, type SkillTrialToolResult, skillSnapshotSchema } from "./snapshot.js";

export { type SkillSnapshot, type SkillTrialEvidence, type SkillTrialTool, type SkillTrialToolResult, skillSnapshotSchema } from "./snapshot.js";

const trialToolSchema = z.object({
  tool_id: z
    .string()
    .regex(/^[a-z][a-z0-9_-]{0,63}$/)
    .refine((value) => value !== "read_skill_reference"),
  version: z.number().int().positive().safe(),
  description: z.string(),
  input_schema: z.looseObject({ type: z.literal("object") }),
});

const subSkillSchema = z.object({
  snapshot: skillSnapshotSchema.refine((snapshot) => snapshot.version !== undefined),
  tools: z.array(trialToolSchema).max(32),
});

export const skillTrialEnvelopeSchema = z
  .object({
    trial_id: z.uuid(),
    tool_token: z.string().regex(/^[a-f0-9]{64}$/),
    snapshot: skillSnapshotSchema,
    question: z.string().min(1).max(8000),
    context: z.object({ user_id: z.uuid(), as_of: z.iso.date() }),
    tools: z.array(trialToolSchema).max(32),
    sub_skills: z.array(subSkillSchema).max(16).default([]),
  })
  .superRefine((trial, validation) => {
    const subKeys = new Set(trial.sub_skills.map((entry) => packKey(entry.snapshot)));
    for (const pack of [{ snapshot: trial.snapshot, tools: trial.tools }, ...trial.sub_skills]) {
      const pins = new Map(
        pack.snapshot.dependencies.filter((entry) => entry.available && entry.access !== undefined).map((entry) => [entry.tool_id, entry.version]),
      );
      if (
        new Set(pack.tools.map((entry) => entry.tool_id)).size !== pack.tools.length ||
        pack.tools.some((entry) => pins.get(entry.tool_id) !== entry.version)
      ) {
        validation.addIssue({
          code: "custom",
          path: pack.snapshot === trial.snapshot ? ["tools"] : ["sub_skills"],
          message: "tools must be pinned by the skill snapshot",
        });
      }
      if (pack.snapshot.required_evidence.some((id) => !pack.tools.some((entry) => entry.tool_id === id))) {
        validation.addIssue({ code: "custom", path: ["snapshot", "required_evidence"], message: "required evidence must have a bound tool" });
      }
      if (pack.snapshot.skill_dependencies?.some((ref) => !subKeys.has(packKey(ref)))) {
        validation.addIssue({ code: "custom", path: ["skill_dependencies"], message: "skill dependencies must resolve to sub skills" });
      }
      const toolNames = new Set(pack.tools.map((entry) => entry.tool_id));
      if (pack.snapshot.skill_dependencies?.some((ref) => ref.skill_id === "read_skill_reference" || toolNames.has(ref.skill_id))) {
        validation.addIssue({ code: "custom", path: ["skill_dependencies"], message: "skill dependencies must not collide with tool names" });
      }
    }
  });

export type SkillTrialEnvelope = z.infer<typeof skillTrialEnvelopeSchema>;

export interface SkillTrialReply {
  trial_id: string;
  reply: string;
  outcome: "ok" | "evidence_incomplete";
  packs: SkillPackExecution[];
  trace: SkillTrace[];
  card?: SkillPackCardEnvelope;
}

export interface SkillPackExecution {
  skill_id: string;
  version?: number;
  draft_revision?: number;
  evidence: SkillTrialEvidence[];
}

export interface SkillTrace {
  tool_id: string;
  tool_version: number;
  skill_id: string;
  skill_version: number;
  call_id?: string;
  outcome: string;
  output_validation?: string;
}

type InvokeSkillTool = (
  skillId: string,
  skillVersion: number,
  toolId: string,
  toolVersion: number,
  input: Record<string, unknown>,
) => Promise<SkillTrialToolResult>;

const missingEvidenceReply = "本轮缺少必需证据，无法完成此回答。请查看证据状态和工具调用记录。";

export function createSkillTrialRunner(model: BaseChatModel) {
  return async function runSkillTrial(trial: SkillTrialEnvelope, invokeTool: InvokeSkillTool, signal?: AbortSignal): Promise<SkillTrialReply> {
    const contractOf = new Map<string, SkillTrialTool>();
    for (const pack of [{ snapshot: trial.snapshot, tools: trial.tools }, ...trial.sub_skills]) {
      for (const contract of pack.tools) contractOf.set(`${packKey(pack.snapshot)}:${contract.tool_id}`, contract);
    }
    const runtime = createSkillChainRuntime({
      model,
      basePrompt: "",
      limits: SKILL_CHAIN_LIMITS,
      replies: { unavailable: () => missingEvidenceReply, stepLimit: missingEvidenceReply, reminder: () => missingEvidenceReply },
      tools: (pack: ActiveSkillPack) =>
        (pack.snapshot.dependencies ?? [])
          .filter((dependency) => dependency.available)
          .map((dependency) => contractOf.get(`${packKey(pack.snapshot)}:${dependency.tool_id}`))
          .filter((contract): contract is SkillTrialTool => contract !== undefined)
          .map((contract) =>
            gatewayContractTool(contract, async (input) => {
              let outcome: SkillTrialToolResult;
              try {
                outcome = await invokeTool(pack.snapshot.skill_id, pack.snapshot.version ?? 0, contract.tool_id, contract.version, input);
              } catch {
                outcome = { outcome: "tool_unavailable", error: "tool_unavailable" };
              }
              const successful = outcome.output_validation === "valid" && (outcome.outcome === "ok" || outcome.outcome === "empty");
              pack.record(
                {
                  tool_id: contract.tool_id,
                  tool_version: contract.version,
                  outcome: successful ? (outcome.outcome === "empty" ? "empty" : "ok") : "failed",
                  ...(outcome.call_id === undefined ? {} : { call_id: outcome.call_id }),
                  ...(outcome.output_validation === undefined ? {} : { output_validation: outcome.output_validation }),
                },
                successful ? outcome.output : undefined,
              );
              return successful ? { outcome: outcome.outcome, output: outcome.output } : { error: outcome.error ?? outcome.outcome };
            }),
          ),
    });
    const run = await runtime.run({
      root: trial.snapshot,
      chain: [trial.snapshot, ...trial.sub_skills.map((entry) => entry.snapshot)],
      messages: [new HumanMessage(trial.question)],
      asOf: trial.context.as_of,
      config: signal ? { signal } : undefined,
    });
    if (run.outcome === "step_limit" || run.outcome === "needs_input") throw new Error("skill trial model returned no final answer");
    return {
      trial_id: trial.trial_id,
      reply: run.outcome === "ok" ? run.reply : missingEvidenceReply,
      outcome: run.outcome,
      packs: uniquePackExecutions(run.packs),
      trace: run.trace.map(({ tool_id, tool_version, skill_id, skill_version, call_id, outcome, output_validation }) => ({
        tool_id,
        tool_version,
        skill_id,
        skill_version,
        ...(call_id === undefined ? {} : { call_id }),
        outcome,
        ...(output_validation === undefined ? {} : { output_validation }),
      })),
      ...(run.outcome === "ok" && run.card ? { card: run.card } : {}),
    };
  };
}

function uniquePackExecutions(
  packs: Array<{ skill_id: string; version?: number; draft_revision?: number; evidence: SkillTrialEvidence[] }>,
): SkillPackExecution[] {
  const rank = { missing: 0, failed: 1, satisfied: 2 } as const;
  const byKey = new Map<string, SkillPackExecution>();
  for (const pack of packs) {
    const key = packKey(pack);
    const existing = byKey.get(key);
    if (!existing) {
      byKey.set(key, {
        skill_id: pack.skill_id,
        ...(pack.version === undefined ? { draft_revision: pack.draft_revision ?? 0 } : { version: pack.version }),
        evidence: pack.evidence.map((item) => ({ ...item })),
      });
      continue;
    }
    for (const item of pack.evidence) {
      const target = existing.evidence.find((entry) => entry.tool_id === item.tool_id && entry.version === item.version);
      if (!target) {
        existing.evidence.push({ ...item });
      } else if (rank[item.status] > rank[target.status]) {
        target.status = item.status;
        if (item.call_id !== undefined) target.call_id = item.call_id;
      }
    }
  }
  return [...byKey.values()];
}

export type SkillTrialRunner = ReturnType<typeof createSkillTrialRunner>;
