import { AsyncLocalStorage } from "node:async_hooks";
import { z } from "zod";
import { gatewayIdSchema, type SkillSnapshot } from "./snapshot.js";

export type { SkillSnapshot };
export { gatewayIdSchema };

export const skillBindingSchema = z.object({
  version: z.string().regex(/^[a-f0-9]{64}$/),
  skills: z
    .array(z.object({ id: gatewayIdSchema, version: z.number().int().positive().safe() }))
    .max(16)
    .refine((skills) => new Set(skills.map((skill) => skill.id)).size === skills.length),
});

export const activeSkillSchema = z.object({
  skill_id: gatewayIdSchema,
  version: z.number().int().positive().safe(),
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
  output_validation?: string;
}

export type SkillEvidenceStatus = "missing" | "satisfied" | "failed";

const failuresBeforeUnavailable = 2;
const scope = new AsyncLocalStorage<ActiveSkillPack>();

export interface SkillPackScope {
  path?: string[] | undefined;
  onCall?: ((call: SkillPackCall) => void) | undefined;
}

export class ActiveSkillPack {
  readonly calls: SkillPackCall[] = [];
  private readonly outputs = new WeakMap<SkillPackCall, unknown>();
  private readonly requiredTools: Set<string>;

  constructor(
    readonly snapshot: SkillSnapshot,
    readonly bindingVersion: string,
    private readonly packScope: SkillPackScope = {},
  ) {
    this.requiredTools = new Set(
      snapshot.dependencies.filter((dependency) => dependency.required && dependency.available).map((dependency) => dependency.tool_id),
    );
  }

  get path(): string[] {
    return this.packScope.path ?? [this.snapshot.skill_id];
  }

  dependency(toolId: string) {
    return this.snapshot.dependencies.find((dependency) => dependency.tool_id === toolId);
  }

  evidenceStatus(toolId: string): SkillEvidenceStatus {
    const pinned = this.dependency(toolId)?.version;
    const attempts = this.calls.filter((call) => call.tool_id === toolId && call.tool_version === pinned);
    if (attempts.some((call) => call.outcome !== "failed")) return "satisfied";
    return attempts.length === 0 ? "missing" : "failed";
  }

  missingEvidence(): string[] {
    return this.snapshot.required_evidence.filter((toolId) => this.evidenceStatus(toolId) !== "satisfied");
  }

  failedTools(): string[] {
    return [...this.requiredTools].filter((toolId) => this.evidenceStatus(toolId) === "failed");
  }

  exhaustedTools(): string[] {
    const exhausted = (toolId: string) => {
      const pinned = this.dependency(toolId)?.version;
      const failures = this.calls.filter((call) => call.tool_id === toolId && call.tool_version === pinned && call.outcome === "failed").length;
      return this.evidenceStatus(toolId) === "failed" && failures >= failuresBeforeUnavailable;
    };
    return [...this.requiredTools].filter(exhausted);
  }

  record(call: SkillPackCall, output?: unknown): void {
    this.calls.push(call);
    if (output !== undefined) this.outputs.set(call, output);
    this.packScope.onCall?.(call);
  }

  outputOf(call: SkillPackCall): unknown {
    return this.outputs.get(call);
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
