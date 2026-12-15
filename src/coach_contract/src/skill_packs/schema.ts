import { z } from "zod/v4";

const skillId = z.string().regex(/^[a-z][a-z0-9_-]{0,63}$/);
const gatewayToolId = z.string().regex(/^[a-z][a-z0-9_-]{0,63}$/);
const digest = z.string().regex(/^[a-f0-9]{64}$/);
const ymd = z.string().regex(/^\d{4}-\d{2}-\d{2}$/);

export const SkillPackEvidenceSchema = z.object({
  tool_id: gatewayToolId,
  version: z.int().positive(),
  status: z.enum(["satisfied", "failed", "missing"]),
  call_id: z.string().min(1).max(191).optional(),
});
export type SkillPackEvidence = z.infer<typeof SkillPackEvidenceSchema>;

function checkEvidenceCalls(evidence: readonly SkillPackEvidence[], context: z.RefinementCtx, basePath: (string | number)[]) {
  evidence.forEach((entry, position) => {
    if ((entry.status === "satisfied") !== (entry.call_id !== undefined)) {
      context.addIssue({
        code: "custom",
        path: [...basePath, position],
        message: "only satisfied evidence carries the call that produced it",
      });
    }
  });
}

export const RunReviewSegmentSchema = z.object({
  index: z.int().positive(),
  label: z.string().min(1).max(40),
  distance_m: z.number().nonnegative().nullable(),
  duration_s: z.number().nonnegative().nullable(),
  pace_s_km: z.number().positive().nullable(),
  avg_hr: z.number().positive().nullable(),
  kind: z.enum(["work", "recovery", "split"]),
});
export type RunReviewSegment = z.infer<typeof RunReviewSegmentSchema>;

export const RunReviewCardSchema = z
  .object({
    schema_version: z.literal(1),
    activity: z.object({
      label_id: z.string().min(1).max(191),
      name: z.string().min(1).max(160),
      date: ymd,
      sport: z.string().min(1).max(80),
      distance_km: z.number().nonnegative().nullable(),
      duration_s: z.number().nonnegative().nullable(),
      avg_pace_s_km: z.number().positive().nullable(),
      avg_hr: z.number().positive().nullable(),
      max_hr: z.number().positive().nullable(),
      avg_cadence: z.number().positive().nullable(),
      ascent_m: z.number().nonnegative().nullable(),
      stride_dose: z.number().nonnegative().nullable(),
    }),
    segments: z.array(RunReviewSegmentSchema).max(64),
    segment_source: z.enum(["laps", "kilometer_splits", "none"]),
    data_as_of: ymd,
    missing_notes: z.array(z.string().min(1).max(200)).max(8),
    evidence: z.array(SkillPackEvidenceSchema).min(1).max(32),
  })
  .superRefine((card, context) => {
    checkEvidenceCalls(card.evidence, context, ["evidence"]);
  });
export type RunReviewCard = z.infer<typeof RunReviewCardSchema>;

export const TrainingStatusLoadPointSchema = z.object({
  date: ymd,
  training_dose: z.number().nullable(),
  acute_load: z.number().nullable(),
  chronic_load: z.number().nullable(),
  form: z.number().nullable(),
});
export type TrainingStatusLoadPoint = z.infer<typeof TrainingStatusLoadPointSchema>;

export const TrainingStatusLoadSectionSchema = z.object({
  available: z.boolean(),
  data_through: ymd.nullable(),
  unit: z.string().min(1).max(16),
  latest: z
    .object({
      date: ymd,
      acute_load: z.number().nullable(),
      chronic_load: z.number().nullable(),
      form: z.number().nullable(),
      load_ratio: z.number().nullable(),
      training_dose: z.number().nullable(),
    })
    .nullable(),
  series: z.array(TrainingStatusLoadPointSchema).max(90),
});
export type TrainingStatusLoadSection = z.infer<typeof TrainingStatusLoadSectionSchema>;

export const TrainingStatusRecoveryPointSchema = z.object({
  date: ymd,
  hrv: z.number().nullable(),
  rhr: z.number().nullable(),
});
export type TrainingStatusRecoveryPoint = z.infer<typeof TrainingStatusRecoveryPointSchema>;

export const TrainingStatusRecoverySectionSchema = z.object({
  available: z.boolean(),
  data_through: ymd.nullable(),
  hrv_unit: z.string().min(1).max(16),
  rhr_unit: z.string().min(1).max(16),
  hrv_baseline: z
    .object({
      low: z.number(),
      high: z.number(),
      provider: z.string().min(1).max(40),
      date: ymd,
    })
    .nullable(),
  latest: z
    .object({
      date: ymd,
      hrv: z.number().nullable(),
      rhr: z.number().nullable(),
    })
    .nullable(),
  series: z.array(TrainingStatusRecoveryPointSchema).max(90),
});
export type TrainingStatusRecoverySection = z.infer<typeof TrainingStatusRecoverySectionSchema>;

export const TrainingStatusCardSchema = z
  .object({
    schema_version: z.literal(1),
    as_of: ymd,
    date_range: z.object({ from: ymd, to: ymd }),
    load: TrainingStatusLoadSectionSchema.optional(),
    recovery: TrainingStatusRecoverySectionSchema.optional(),
    coverage_note: z.string().min(1).max(240).nullable(),
    missing_notes: z.array(z.string().min(1).max(200)).max(8),
    evidence: z.array(SkillPackEvidenceSchema).min(1).max(32),
  })
  .superRefine((card, context) => {
    if (!card.load && !card.recovery) {
      context.addIssue({ code: "custom", path: ["load"], message: "at least one of load or recovery must be present" });
    }
    if (card.date_range.from > card.date_range.to) {
      context.addIssue({ code: "custom", path: ["date_range"], message: "date_range.from must not be after date_range.to" });
    }
    checkEvidenceCalls(card.evidence, context, ["evidence"]);
  });
export type TrainingStatusCard = z.infer<typeof TrainingStatusCardSchema>;

export const SkillPackChildCardSchema = z.discriminatedUnion("$type", [
  z.object({ $type: z.literal("run-review"), data: RunReviewCardSchema }),
  z.object({ $type: z.literal("training-status"), data: TrainingStatusCardSchema }),
]);
export type SkillPackChildCard = z.infer<typeof SkillPackChildCardSchema>;

export const SkillPackResultSchema = z.object({
  skill_id: skillId,
  name: z.string().min(1).max(160),
  version: z.int().positive().nullable(),
  digest,
  path: z.array(skillId).min(1).max(4),
  outcome: z.enum(["ok", "evidence_incomplete"]),
  summary: z.string().max(8000).optional(),
  card: SkillPackChildCardSchema.optional(),
  evidence: z.array(SkillPackEvidenceSchema).max(32),
});
export type SkillPackResult = z.infer<typeof SkillPackResultSchema>;

export const SkillPackResultsSchema = z.object({ packs: z.array(SkillPackResultSchema).min(1).max(17) }).superRefine((results, context) => {
  const listed = new Set<string>();
  results.packs.forEach((pack, index) => {
    const key = pack.path.join("/");
    if (listed.has(key)) context.addIssue({ code: "custom", path: ["packs", index, "path"], message: "a pack appears twice" });
    if (index === 0 ? pack.path.length !== 1 : !listed.has(pack.path.slice(0, -1).join("/"))) {
      context.addIssue({ code: "custom", path: ["packs", index, "path"], message: "the root comes first and every deeper pack follows its parent" });
    }
    listed.add(key);
    checkEvidenceCalls(pack.evidence, context, ["packs", index, "evidence"]);
  });
});
export type SkillPackResults = z.infer<typeof SkillPackResultsSchema>;
