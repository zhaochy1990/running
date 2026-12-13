import assert from "node:assert/strict";
import test from "node:test";
import { RunReviewCardSchema, SkillPackResultsSchema, TrainingStatusCardSchema } from "./schema.js";

const digest = "a".repeat(64);
const root = { skill_id: "training-recap", name: "训练小结", version: 1, digest, path: ["training-recap"], outcome: "ok", evidence: [] };
const review = {
  skill_id: "run-review",
  name: "跑步复盘",
  version: 1,
  digest,
  path: ["training-recap", "run-review"],
  outcome: "ok",
  summary: "跑步复盘：完成质量良好。",
  evidence: [{ tool_id: "get_activity_details", version: 1, status: "satisfied", call_id: "call-1" }],
};
const recovery = {
  skill_id: "recovery",
  name: "恢复分析",
  version: 2,
  digest,
  path: ["training-recap", "run-review", "recovery"],
  outcome: "evidence_incomplete",
  evidence: [{ tool_id: "get_daily_recovery", version: 1, status: "failed" }],
};

test("a composed skill result lists the root first and every deeper pack under a listed parent", () => {
  const parsed = SkillPackResultsSchema.parse({ packs: [root, review, recovery] });
  assert.equal(parsed.packs[2]?.path.join(" > "), "training-recap > run-review > recovery");
  assert.equal(parsed.packs[0]?.summary, undefined);
});

test("satisfied evidence must point at the call that produced it", () => {
  const missingCall = { ...review, evidence: [{ tool_id: "get_activity_details", version: 1, status: "satisfied" }] };
  assert.equal(SkillPackResultsSchema.safeParse({ packs: [root, missingCall] }).success, false);
  const strayCall = { ...recovery, outcome: "ok", evidence: [{ tool_id: "get_daily_recovery", version: 1, status: "missing", call_id: "call-9" }] };
  assert.equal(SkillPackResultsSchema.safeParse({ packs: [root, review, strayCall] }).success, false);
});

test("a pack whose parent is not listed before it, a duplicate path and a deep first pack are rejected", () => {
  assert.equal(SkillPackResultsSchema.safeParse({ packs: [root, recovery] }).success, false);
  assert.equal(SkillPackResultsSchema.safeParse({ packs: [root, review, review] }).success, false);
  assert.equal(SkillPackResultsSchema.safeParse({ packs: [review] }).success, false);
  assert.equal(SkillPackResultsSchema.safeParse({ packs: [] }).success, false);
});

test("an unpublished draft result has no version and an incomplete pack stays reviewable", () => {
  const draft = { ...review, version: null };
  assert.equal(SkillPackResultsSchema.safeParse({ packs: [root, draft] }).success, true);
  const unknownOutcome = { ...review, outcome: "needs_input" };
  assert.equal(SkillPackResultsSchema.safeParse({ packs: [root, unknownOutcome] }).success, false);
});

test("RunReviewCardSchema validates activity summary, segments and evidence call provenance", () => {
  const valid = {
    schema_version: 1,
    activity: {
      label_id: "481762315784454443",
      name: "户外跑步",
      date: "2026-11-15",
      sport: "running",
      distance_km: 21.46,
      duration_s: 6910,
      avg_pace_s_km: 321,
      avg_hr: 164,
      max_hr: 171,
      avg_cadence: 181,
      ascent_m: 23,
      stride_dose: 142,
    },
    segments: [
      { index: 1, label: "第1公里", distance_m: 1000, duration_s: 320, pace_s_km: 320, avg_hr: 155, kind: "split" },
      { index: 2, label: "第2公里", distance_m: 1000, duration_s: 318, pace_s_km: 318, avg_hr: 160, kind: "split" },
    ],
    segment_source: "kilometer_splits",
    data_as_of: "2026-12-12",
    missing_notes: [],
    evidence: [{ tool_id: "get_activity_details", version: 1, status: "satisfied", call_id: "call-act-1" }],
  };
  assert.equal(RunReviewCardSchema.parse(valid).activity.label_id, "481762315784454443");
  assert.equal(RunReviewCardSchema.safeParse({ ...valid, schema_version: 2 }).success, false);
  assert.equal(RunReviewCardSchema.safeParse({ ...valid, evidence: [{ tool_id: "get_activity_details", version: 1, status: "satisfied" }] }).success, false);
});

test("TrainingStatusCardSchema requires at least one trend section and preserves null missing days", () => {
  const valid = {
    schema_version: 1,
    as_of: "2026-12-12",
    date_range: { from: "2026-11-04", to: "2026-11-17" },
    load: {
      available: true,
      data_through: "2026-11-16",
      unit: "分",
      latest: { date: "2026-11-16", acute_load: 68, chronic_load: 59, form: -9, load_ratio: 1.15, training_dose: 95 },
      series: [
        { date: "2026-11-15", training_dose: 142, acute_load: 72, chronic_load: 60, form: -12 },
        { date: "2026-11-16", training_dose: null, acute_load: null, chronic_load: null, form: null },
      ],
    },
    recovery: {
      available: true,
      data_through: "2026-11-17",
      hrv_unit: "ms",
      rhr_unit: "bpm",
      hrv_baseline: { low: 45, high: 65, provider: "coros", date: "2026-11-17" },
      latest: { date: "2026-11-17", hrv: 54, rhr: 48 },
      series: [
        { date: "2026-11-16", hrv: null, rhr: 49 },
        { date: "2026-11-17", hrv: 54, rhr: 48 },
      ],
    },
    coverage_note: "负荷数据截止 2026-11-16",
    missing_notes: ["11-16 缺少 HRV 测量"],
    evidence: [{ tool_id: "get_daily_training_load", version: 1, status: "satisfied", call_id: "call-load-1" }],
  };
  assert.equal(TrainingStatusCardSchema.parse(valid).recovery?.series[0]?.hrv, null);
  assert.equal(TrainingStatusCardSchema.safeParse({ ...valid, load: undefined, recovery: undefined }).success, false);
  assert.equal(TrainingStatusCardSchema.safeParse({ ...valid, date_range: { from: "2026-11-18", to: "2026-11-17" } }).success, false);
});
