import { z } from "zod";

export const gatewayIdSchema = z.string().regex(/^[a-z][a-z0-9_-]{0,63}$/);
const skillId = gatewayIdSchema;
const version = z.number().int().positive().safe();
const digest = z.string().regex(/^[a-f0-9]{64}$/);

export const skillPackRefSchema = z.object({
  skill_id: skillId,
  version,
  digest,
});

export const skillSnapshotSchema = z
  .object({
    skill_id: skillId,
    version: version.optional(),
    draft_revision: version.optional(),
    digest,
    name: z.string().min(1),
    summary: z.string().min(1),
    scenarios: z.array(z.string()).max(16).optional(),
    files: z.record(z.string(), z.string()),
    references: z.array(z.string()),
    required_evidence: z.array(gatewayIdSchema),
    dependencies: z.array(
      z.object({
        tool_id: gatewayIdSchema,
        version,
        required: z.boolean(),
        available: z.boolean(),
        access: z.enum(["read", "write"]).optional(),
      }),
    ),
    skill_dependencies: z.array(skillPackRefSchema).max(16).optional(),
    output_cards: z
      .array(z.enum(["run-review", "training-status", "skill-pack-results"]))
      .max(8)
      .optional(),
  })
  .refine((snapshot) => Boolean(snapshot.version) !== Boolean(snapshot.draft_revision));

export type SkillSnapshot = z.infer<typeof skillSnapshotSchema>;

const trialToolSchema = z.object({
  tool_id: gatewayIdSchema.refine((value) => value !== "read_skill_reference"),
  version,
  description: z.string(),
  input_schema: z.looseObject({ type: z.literal("object") }),
});

export type SkillTrialTool = z.infer<typeof trialToolSchema>;

export interface SkillTrialToolResult {
  call_id?: string | undefined;
  outcome: string;
  output_validation?: string | undefined;
  output?: unknown;
  error?: string | undefined;
}

export interface SkillTrialEvidence {
  tool_id: string;
  version: number;
  status: "missing" | "failed" | "satisfied";
  call_id?: string;
}

export { digest, trialToolSchema };
