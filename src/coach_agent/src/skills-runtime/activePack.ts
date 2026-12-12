import { AsyncLocalStorage } from "node:async_hooks";
import { z } from "zod";
import type { SkillSnapshot } from "./trial.js";

export const gatewayIdSchema = z.string().regex(/^[a-z][a-z0-9_-]{0,63}$/);
const toolId = gatewayIdSchema;
const version = z.number().int().positive().safe();

export const skillBindingSchema = z.object({
  version: z.string().regex(/^[a-f0-9]{64}$/),
  skills: z
    .array(z.object({ id: toolId, version }))
    .max(16)
    .refine((skills) => new Set(skills.map((skill) => skill.id)).size === skills.length),
});

export const activeSkillSchema = z.object({
  skill_id: toolId,
  version,
  digest: z.string().regex(/^[a-f0-9]{64}$/),
});

export type SkillBinding = z.infer<typeof skillBindingSchema>;
export type ActiveSkill = z.infer<typeof activeSkillSchema>;

export type SkillPackCallOutcome = "ok" | "empty" | "failed";

export interface SkillPackCall {
  tool_id: string;
  tool_version: number;
  outcome: SkillPackCallOutcome;
  call_id?: string;
  data_source_id?: string;
  data_source_version?: number;
}

export type SkillEvidenceStatus = "missing" | "satisfied" | "failed";

const failuresBeforeUnavailable = 2;
const scope = new AsyncLocalStorage<ActiveSkillPack>();

export class ActiveSkillPack {
  readonly calls: SkillPackCall[] = [];
  private readonly requiredTools: Set<string>;

  constructor(
    readonly snapshot: SkillSnapshot,
    readonly bindingVersion: string,
  ) {
    this.requiredTools = new Set(
      snapshot.dependencies
        .filter((dependency) => dependency.required && dependency.available && dependency.access === "read")
        .map((dependency) => dependency.tool_id),
    );
  }

  dependency(toolId: string) {
    return this.snapshot.dependencies.find((dependency) => dependency.tool_id === toolId);
  }

  evidenceStatus(toolId: string): SkillEvidenceStatus {
    const pinned = this.dependency(toolId)?.version;
    const attempts = this.calls.filter((call) => call.tool_id === toolId && call.tool_version === pinned);
    if (attempts.some((call) => call.outcome !== "failed")) return "satisfied";
    return attempts.length >= failuresBeforeUnavailable ? "failed" : "missing";
  }

  missingEvidence(): string[] {
    return this.snapshot.required_evidence.filter((toolId) => this.evidenceStatus(toolId) === "missing");
  }

  failedTools(): string[] {
    return [...this.requiredTools].filter((toolId) => this.evidenceStatus(toolId) === "failed");
  }

  hasFailedAttempt(toolId: string): boolean {
    const pinned = this.dependency(toolId)?.version;
    return this.calls.some((call) => call.tool_id === toolId && call.tool_version === pinned && call.outcome === "failed");
  }

  record(call: SkillPackCall): void {
    this.calls.push(call);
  }
}

export function runWithSkillPack<T>(pack: ActiveSkillPack, run: () => T): T {
  return scope.run(pack, run);
}

export function currentSkillPack(): ActiveSkillPack | undefined {
  return scope.getStore();
}

export interface SkillPackReader {
  read(id: string, version: number): Promise<SkillSnapshot>;
}
