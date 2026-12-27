import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { readFileSync, writeFileSync } from "node:fs";
import test from "node:test";
import { type fromStoredContent, type RunnerSnapshot, RunnerSnapshotSchema, runRollingProjection } from "@stride/coach-agent";
import { createTestCompletedOutcomeV3, createTestRequest } from "@stride/coach-agent/test-fixtures";
import { addDays, type MasterPlan, MasterPlanGraphRequest, masterPlanAvailabilityDetail, shanghaiDay, type WeeklyPlan, weekFolder } from "@stride/contract";
import { generateArtifact } from "../../src/eval/generate.js";
import {
  buildRollingInput,
  deriveRollingSnapshot,
  EVAL_SNAPSHOT_SCOPE,
  ROLLING_INPUT_SCHEMA_ID,
  type RollingInput,
  RollingInputError,
} from "../../src/eval/rollingInput.js";
import { createMasterPlanJobHandler } from "../../src/kernel/master/handler.js";
import type { MasterPlanGraphShim } from "../../src/kernel/master/kernel.js";
import { FakePlanJobStore } from "../job/fakes.js";
import { createSnapshot } from "./fixtures.js";
import { buildGoPlanEvalFixtures, GO_TESTDATA_DIR } from "./goFixtures.js";

const SOURCE_AS_OF = "2026-10-23T23:59:59+08:00";
const REQUEST_ID = "plan-eval-3f2a9c14-0b7d-4c1e-9a52-6d8e1f0b2c34";
const DERIVED_AS_OF = "2026-11-15T23:59:59+08:00";
const DERIVED_EXPORTED_AT = "2026-11-16T00:00:00.000Z";
const SEASON_START = "2026-11-02";
const TOTAL_WEEKS = 10;
const FIRST_BATCH = 2;
const PLAN_SHIFT_DAYS = 84;
const GOAL_ID = "11111111-2222-3333-4444-555555555555";
const ALL_DAYS = ["monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"] as const;
const TRAINED_DISTANCE_M = 14000;
const WRITE_GO_FIXTURES = "WRITE_GO_PLAN_EVAL_FIXTURES=1";

const sha256 = (content: string) => createHash("sha256").update(content).digest("hex");

const models = {
  goalAssessmentModel: {
    invoke: async () => {
      throw new Error("not used by the test graph");
    },
  },
  phasingModel: {
    invoke: async () => {
      throw new Error("the test must not call the phasing model");
    },
  },
  contentModel: {
    invoke: async () => {
      throw new Error("the test must not call the content model");
    },
  },
};

function shiftedOutcome(totalWeeks = TOTAL_WEEKS, weeklyDocs = FIRST_BATCH) {
  const outcome = createTestCompletedOutcomeV3({ totalWeeks, weeklyDocs });
  const shifted = JSON.parse(JSON.stringify(outcome).replace(/\d{4}-\d{2}-\d{2}/g, (day) => addDays(day, PLAN_SHIFT_DAYS)));
  for (const doc of shifted.artifact.weekly_docs ?? []) doc.week_name = weekFolder(doc.week_name.slice(0, 10));
  return shifted;
}

const TARGET_TIME = { FM: "2:55:00", HM: "1:20:00" } as const;

function frozenRequest(event: "FM" | "HM", overrides: Record<string, unknown> = {}) {
  const request = MasterPlanGraphRequest.parse({ ...createTestRequest(), request_id: REQUEST_ID, requested_as_of: SOURCE_AS_OF });
  const goals = request.goals.map((goal) => ({ ...goal, distance: event, target_time: TARGET_TIME[event] }));
  const availability = {
    ...request.availability,
    available_training_windows: ALL_DAYS.map((day) => ({ day, start_time: "00:00", end_time: "23:59" })),
    unavailable_days: [],
  };
  return { ...request, goals, availability, ...overrides };
}

function sourceSnapshot(event: "FM" | "HM"): RunnerSnapshot {
  const snapshot = createSnapshot();
  const raceTarget = snapshot.records.race_target;
  assert.ok(raceTarget);
  snapshot.event = event;
  snapshot.target_time = TARGET_TIME[event];
  snapshot.records.race_target = { ...raceTarget, race_distance: event };
  return snapshot;
}

const frozenAt = (snapshot: object, asOf: string) => ({ ...snapshot, as_of_day: shanghaiDay(asOf), as_of: asOf });
const atDerived = (snapshot: object) => frozenAt(snapshot, DERIVED_AS_OF);

function completedGraph(outcome: unknown): MasterPlanGraphShim {
  return {
    stream: async () =>
      (async function* () {
        yield { finalize: { outcome } };
      })(),
  } as unknown as MasterPlanGraphShim;
}

interface Artifact {
  type: "master_plan";
  plan: MasterPlan;
  weekly_docs: WeeklyPlan[];
  rolling_input: RollingInput;
}

interface ArtifactRef {
  id: string;
  content: string;
  sha256: string;
}

function refOf(doc: unknown): ArtifactRef {
  const content = JSON.stringify(doc);
  return { id: "artifact-1", content, sha256: sha256(content) };
}

function rehash(artifact: ArtifactRef, mutate: (doc: Artifact) => void): ArtifactRef {
  const doc = JSON.parse(artifact.content) as Artifact;
  mutate(doc);
  return refOf(doc);
}

function kernelOutcome(event: "FM" | "HM") {
  const outcome = shiftedOutcome();
  outcome.artifact.plan.goal = { ...outcome.artifact.plan.goal, distance: event, target_time: TARGET_TIME[event] };
  return outcome;
}

async function generate(event: "FM" | "HM", overrides: Record<string, unknown> = {}) {
  const outcome = kernelOutcome(event);
  const request = frozenRequest(event, overrides);
  const snapshot = sourceSnapshot(event);
  const result = await generateArtifact(
    { artifact_type: "master_plan", request, snapshot, as_of: SOURCE_AS_OF },
    { buildModels: () => models, buildGraph: () => completedGraph(outcome) },
    async () => {},
  );
  assert.ok(result.kind === "artifact", JSON.stringify(result));
  if (result.kind !== "artifact") throw new Error("unreachable");
  return { artifact: refOf(JSON.parse(result.content)), outcome, request, snapshot };
}

type DeriveArgs = Parameters<typeof deriveRollingSnapshot>[0];

async function derive(args: Partial<DeriveArgs> = {}) {
  const { artifact, request, snapshot } = await generate("FM");
  const asOf = args.asOf ?? DERIVED_AS_OF;
  return deriveRollingSnapshot({ artifact, request, asOf, exportedAt: DERIVED_EXPORTED_AT, ...args, snapshot: args.snapshot ?? frozenAt(snapshot, asOf) });
}

async function rollingError(args: Partial<DeriveArgs> = {}) {
  try {
    await derive(args);
  } catch (error) {
    assert.ok(error instanceof RollingInputError, String(error));
    return error;
  }
  throw new Error("derivation must fail");
}

test("a new-season artifact keeps rolling input from the same kernel outcome and the frozen request", async () => {
  const { artifact, outcome, request } = await generate("FM");
  const doc = JSON.parse(artifact.content) as Artifact;
  assert.deepEqual(doc.plan, outcome.artifact.plan);
  assert.deepEqual(doc.weekly_docs, outcome.artifact.weekly_docs);
  assert.equal(doc.rolling_input.schema, ROLLING_INPUT_SCHEMA_ID);
  assert.match(doc.rolling_input.master_plan_id, /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);
  assert.deepEqual(doc.rolling_input.source, { request_id: REQUEST_ID, as_of: SOURCE_AS_OF });
  assert.deepEqual(doc.rolling_input.availability, request.availability);
  for (const segment of ["policy", "skeleton", "anchor", "audit", "goal_assessment"] as const)
    assert.deepEqual(doc.rolling_input[segment], outcome.artifact[segment]);
  assert.deepEqual(doc.rolling_input.warnings, outcome.artifact.warnings);
});

for (const event of ["FM", "HM"] as const) {
  test(`${event} derived snapshot continues the same season through the real rolling kernel`, async () => {
    const { artifact, request, snapshot } = await generate(event);
    const derived = await derive({ artifact, request, snapshot: atDerived(snapshot) });
    const seasonId = derived.records.active_master_plan?.planId;
    const template = derived.records.activities[0];
    assert.ok(seasonId && template);
    const trained = RunnerSnapshotSchema.parse({
      ...derived,
      records: {
        ...derived.records,
        activities: Array.from({ length: 210 }, (_, offset) => {
          const day = addDays(derived.as_of_day, offset - 209);
          return {
            ...template,
            labelId: `trained-${day}`,
            date: `${day}T07:00:00+08:00`,
            shanghaiDay: day,
            distanceM: TRAINED_DISTANCE_M,
            durationS: TRAINED_DISTANCE_M / 3,
          };
        }),
      },
    });
    let observed: unknown;
    let projected: unknown;
    const result = await generateArtifact(
      { artifact_type: "weekly_plan_batch", request: { request_id: "eval-rolling", master_plan_id: seasonId }, snapshot: trained, as_of: DERIVED_AS_OF },
      {
        buildGraph: () => {
          throw new Error("rolling must not build a master graph");
        },
        buildModels: () => models,
        rollingProjection: async (projectionDeps, input) => {
          observed = input.master;
          projected = await runRollingProjection(projectionDeps, input);
          return projected as Awaited<ReturnType<typeof runRollingProjection>>;
        },
      },
      async () => {},
    );
    const outcome = projected as Awaited<ReturnType<typeof runRollingProjection>>;
    assert.equal(outcome.decision, "completed", JSON.stringify(outcome));
    if (outcome.decision !== "completed") throw new Error("unreachable");
    assert.equal(outcome.window.startWeek, FIRST_BATCH + 1);
    assert.ok(outcome.weeklyDocs.length > 0);
    assert.ok(outcome.weeklyDocs.every((doc) => (doc.week_index ?? 0) > FIRST_BATCH));
    assert.ok(outcome.weeklyDocs.every((doc) => doc.week_name.slice(0, 10) >= addDays(SEASON_START, FIRST_BATCH * 7)));
    const master = observed as ReturnType<typeof fromStoredContent>;
    assert.equal(master.masterPlanId, seasonId);
    assert.equal(master.planStartMonday, SEASON_START);
    assert.equal(master.totalWeeks, TOTAL_WEEKS);
    assert.equal(master.lastGeneratedWeek, FIRST_BATCH);
    assert.equal(master.race.distance, event);
    assert.equal(master.race.targetTime, TARGET_TIME[event]);
    assert.equal(master.availability.weeklyRunDaysMax, request.availability.weekly_run_days_max);
    assert.deepEqual(master.availability.strength, {
      sessionsPerWeek: request.availability.strength_sessions_per_week,
      availableDays: request.availability.strength_available_days,
      allowsDoubleSessions: request.availability.allows_double_sessions,
      unavailableDays: request.availability.unavailable_days,
    });
    assert.deepEqual(master.availability.detail, masterPlanAvailabilityDetail(request.availability));
    assert.deepEqual(master.policy, (JSON.parse(artifact.content) as Artifact).rolling_input.policy);
    assert.ok(result.kind === "failed" && result.error.code === "model_generation_failed", JSON.stringify(result));
  });
}

test("derived season content equals the production plan-job candidate for the same kernel outcome", async () => {
  const { artifact, outcome, request, snapshot } = await generate("FM");
  const handler = createMasterPlanJobHandler({ graph: completedGraph(outcome), resolveGoalId: async () => GOAL_ID });
  const job = FakePlanJobStore.fixture({ inputJson: JSON.stringify(request) });
  const production = (JSON.parse((await handler(job, async () => {})).result) as { content: Record<string, unknown> }).content;
  const derived = await derive({ artifact, request, snapshot: atDerived(snapshot) });
  const candidate = derived.records.active_master_plan?.content;
  assert.ok(candidate);
  assert.equal(candidate.effective_scope, EVAL_SNAPSHOT_SCOPE);
  assert.equal(production.effective_scope, undefined);
  for (const content of [production, candidate]) {
    for (const key of ["master_plan_id", "candidate_job_id", "candidate_user_id", "effective_scope"]) delete content[key];
    delete (content.goal as Record<string, unknown>).goal_id;
  }
  assert.deepEqual(candidate, production);
});

test("derived snapshot fills the embedded weeks, the scheduled index and the weekly documents with one first batch under one season id", async () => {
  const { artifact, request, snapshot } = await generate("FM");
  const derived = await derive({ artifact, request, snapshot: atDerived(snapshot), expectedStartWeek: FIRST_BATCH + 1 });
  const parsed = JSON.parse(artifact.content) as Artifact;
  const seasonId = parsed.rolling_input.master_plan_id;
  assert.notEqual(derived.snapshot_id, snapshot.snapshot_id);
  assert.equal(derived.generation_kind, "rolling_continue");
  assert.equal(derived.as_of_day, "2026-11-15");
  assert.equal(derived.as_of, DERIVED_AS_OF);
  assert.equal(derived.expected_start_week, FIRST_BATCH + 1);
  assert.equal(derived.event, snapshot.event);
  assert.equal(derived.target_time, snapshot.target_time);
  assert.deepEqual(derived.constraints, snapshot.constraints);
  assert.deepEqual(derived.records.activities, snapshot.records.activities);
  const active = derived.records.active_master_plan;
  assert.ok(active);
  assert.equal(active.planId, seasonId);
  assert.equal(active.revision, 1);
  assert.equal(active.status, "active");
  assert.equal(active.content.master_plan_id, seasonId);
  assert.equal(active.content.effective_scope, EVAL_SNAPSHOT_SCOPE);
  assert.equal(active.content.start_date, SEASON_START);
  assert.deepEqual(active.content.weekly_docs, parsed.weekly_docs);
  assert.deepEqual(
    derived.records.weekly_plan_weeks,
    parsed.weekly_docs.map((doc) => ({ week_start: doc.week_name.slice(0, 10), master_plan_id: seasonId, revision: 1 })),
  );
  assert.deepEqual(
    derived.records.weekly_plans,
    parsed.weekly_docs.map((doc) => ({ week_start: doc.week_name.slice(0, 10), content: doc })),
  );
  assert.equal(
    derived.provenance.source,
    `${snapshot.provenance.source}; rolling season derived from plan-eval artifact artifact-1 (sha256 ${artifact.sha256})`,
  );
  assert.equal(derived.provenance.exported_at, DERIVED_EXPORTED_AT);
});

test("rolling input left by an older worker, a rewritten copy or an unknown version is reported with the fields to regenerate", async () => {
  const { artifact, request, snapshot } = await generate("FM");
  const { rolling_input: _dropped, ...legacyDoc } = JSON.parse(artifact.content) as Artifact;
  const missing = await rollingError({ artifact: refOf(legacyDoc), request, snapshot: atDerived(snapshot) });
  assert.equal(missing.code, "rolling_input_missing");
  assert.match(missing.message, /缺少 rolling_input.*重跑/);
  assert.deepEqual(missing.fields, [
    "rolling_input.policy",
    "rolling_input.skeleton",
    "rolling_input.anchor",
    "rolling_input.availability",
    "rolling_input.master_plan_id",
  ]);

  const rewritten = await rollingError({ artifact: { ...artifact, content: `${artifact.content} ` }, request, snapshot: atDerived(snapshot) });
  assert.equal(rewritten.code, "artifact_sha256_mismatch");
  assert.deepEqual(rewritten.fields, ["sha256"]);
  assert.match(rewritten.message, new RegExp(`与登记值 "${artifact.sha256}" 不一致`));
  const upperCase = await derive({ artifact: { ...artifact, sha256: artifact.sha256.toUpperCase() }, request, snapshot: atDerived(snapshot) });
  assert.equal(upperCase.records.active_master_plan?.planId, (JSON.parse(artifact.content) as Artifact).rolling_input.master_plan_id);

  const future = await rollingError({
    artifact: rehash(artifact, (doc) => Object.assign(doc.rolling_input, { schema: "plan-eval-rolling-input/v2" })),
    request,
    snapshot: atDerived(snapshot),
  });
  assert.equal(future.code, "rolling_input_version_unsupported");
  assert.match(future.message, /plan-eval-rolling-input\/v2/);
});

test("illegal intermediate products name the failing rolling input fields", async () => {
  const { artifact, request, snapshot } = await generate("FM");
  const noPhases = await rollingError({
    artifact: rehash(artifact, (doc) => {
      doc.rolling_input.policy.phases = [];
    }),
    request,
    snapshot: atDerived(snapshot),
  });
  assert.equal(noPhases.code, "rolling_input_invalid");
  assert.ok(noPhases.fields.includes("rolling_input.policy.phases"));
  assert.match(noPhases.message, /rolling_input\.policy\.phases/);
  const badSeed = await rollingError({
    artifact: rehash(artifact, (doc) => Object.assign(doc.rolling_input.anchor.seed, { ctl: "57" })),
    request,
    snapshot: atDerived(snapshot),
  });
  assert.equal(badSeed.code, "rolling_input_invalid");
  assert.ok(badSeed.fields.includes("rolling_input.anchor.seed.ctl"));
});

test("rolling input or a plan goal that does not belong to the execution's frozen input is refused", async () => {
  const { request, snapshot } = await generate("FM");
  const otherExecution = await rollingError({ request: { ...request, request_id: "plan-eval-other" } });
  assert.equal(otherExecution.code, "rolling_input_source_mismatch");
  assert.match(otherExecution.message, /request_id=plan-eval-other/);
  const otherClock = await rollingError({ request: { ...request, requested_as_of: "2026-10-23T23:59:58+08:00" } });
  assert.equal(otherClock.code, "rolling_input_source_mismatch");

  const raceTarget = snapshot.records.race_target;
  assert.ok(raceTarget);
  const otherDistance = await rollingError({
    snapshot: atDerived({ ...snapshot, records: { ...snapshot.records, race_target: { ...raceTarget, race_distance: "HM" } } }),
  });
  assert.equal(otherDistance.code, "rolling_input_source_mismatch");
  assert.match(otherDistance.message, /比赛目标为 FM.*race_target 为 HM/);
});

test("weekly documents that do not follow the season from its first week name the mismatching week", async () => {
  const { artifact, request, snapshot } = await generate("FM");
  const dropped = await rollingError({
    artifact: rehash(artifact, (doc) => {
      doc.weekly_docs.shift();
    }),
    request,
    snapshot: atDerived(snapshot),
  });
  assert.equal(dropped.code, "weekly_docs_mismatch_season");
  assert.match(dropped.message, /weekly_docs\[0\].*week_index=2.*赛季第 1 周（2026-11-02 起）/);
  const repeated = await rollingError({
    artifact: rehash(artifact, (doc) => {
      const first = doc.weekly_docs.shift();
      if (first) doc.weekly_docs.unshift(first, first);
    }),
    request,
    snapshot: atDerived(snapshot),
  });
  assert.equal(repeated.code, "weekly_docs_mismatch_season");
  assert.match(repeated.message, /weekly_docs\[1\].*赛季第 2 周（2026-11-09 起）/);
});

test("the derivation only starts a rolling season whose first batch and dates can be continued", async () => {
  const { artifact } = await generate("FM");
  const plan = (JSON.parse(artifact.content) as Artifact).plan;
  const afterSeason = await rollingError({ asOf: "2027-02-01T00:00:00+08:00" });
  assert.equal(afterSeason.code, "derived_cutoff_outside_season");
  assert.match(afterSeason.message, /派生时点 2027-02-01 须在赛季 2026-11-02 至 2027-01-10 内且早于比赛日/);
  const raceDay = await rollingError({ asOf: `${plan.goal.race_date}T00:00:00+08:00` });
  assert.equal(raceDay.code, "derived_cutoff_outside_season");
  const unparseable = await rollingError({
    artifact: rehash(artifact, (doc) => {
      doc.plan.goal = { ...doc.plan.goal, target_time: "finish_only" };
    }),
  });
  assert.equal(unparseable.code, "derived_content_invalid");
  assert.match(unparseable.message, /target_time/);
  const notMonday = await rollingError({
    artifact: rehash(artifact, (doc) => {
      doc.plan.start_date = addDays(plan.start_date, 1);
    }),
  });
  assert.equal(notMonday.code, "artifact_invalid");
  assert.match(notMonday.message, /须为周一/);
  const noFirstBatch = await rollingError({
    artifact: rehash(artifact, (doc) => {
      doc.weekly_docs = [];
    }),
  });
  assert.equal(noFirstBatch.code, "artifact_invalid");
  assert.deepEqual(noFirstBatch.fields, ["weekly_docs"]);
});

test("the snapshot must already be frozen at the rolling instant, which cannot precede the season generation", async () => {
  const { request, snapshot } = await generate("FM");
  const beforeGeneration = await rollingError({ request, snapshot, asOf: "2026-10-23T08:00:00+08:00" });
  assert.equal(beforeGeneration.code, "execution_input_invalid");
  assert.match(beforeGeneration.message, /派生时点 2026-10-23T08:00:00\+08:00 早于赛季生成时点 2026-10-23T23:59:59\+08:00/);
  const sourceCutoff = await rollingError({ request, snapshot });
  assert.equal(sourceCutoff.code, "execution_input_invalid");
  assert.match(sourceCutoff.message, /派生时点 2026-11-15T23:59:59\+08:00 与快照截止日 2026-10-23 不一致/);
  assert.deepEqual(sourceCutoff.fields, ["asOf", "snapshot.as_of_day"]);
  const staleSnapshot = await rollingError({ request, snapshot: { ...snapshot, as_of_day: "2026-11-14" } });
  assert.equal(staleSnapshot.code, "execution_input_invalid");
  assert.match(staleSnapshot.message, /与快照截止日 2026-11-14 不一致/);
  const otherInstant = await rollingError({ request, snapshot: { ...atDerived(snapshot), as_of: "2026-11-15T00:00:00+08:00" } });
  assert.equal(otherInstant.code, "execution_input_invalid");
  assert.match(otherInstant.message, /与快照截止日 2026-11-15 不一致/);
  const badClock = await rollingError({ request, snapshot, asOf: "2026-11-15" });
  assert.equal(badClock.code, "execution_input_invalid");
  assert.deepEqual(badClock.fields, ["asOf"]);
  const badExport = await rollingError({ request, snapshot, exportedAt: "yesterday" });
  assert.equal(badExport.code, "execution_input_invalid");
  assert.deepEqual(badExport.fields, ["exportedAt"]);
});

test("derivation refuses inputs that cannot start a rolling execution", async () => {
  const { artifact, request, snapshot } = await generate("FM");
  const rollingSource = await rollingError({
    snapshot: atDerived({ ...snapshot, generation_kind: "rolling_continue" }),
  });
  assert.equal(rollingSource.code, "execution_input_invalid");
  assert.match(rollingSource.message, /generation_kind 应为 new_season/);
  const noGoal = await rollingError({
    snapshot: atDerived({ ...snapshot, records: { ...snapshot.records, race_target: null } }),
  });
  assert.equal(noGoal.code, "execution_input_invalid");
  assert.match(noGoal.message, /records\.race_target/);
  const brokenPlan = await rollingError({
    artifact: rehash(artifact, (doc) => {
      doc.plan.total_weeks = TOTAL_WEEKS - 1;
    }),
    request,
  });
  assert.equal(brokenPlan.code, "artifact_invalid");
  assert.ok(brokenPlan.fields.includes("Artifact.plan.total_weeks"));
  const notJson = await rollingError({ artifact: { ...artifact, content: "{", sha256: sha256("{") } });
  assert.equal(notJson.code, "artifact_invalid");
  assert.match(notJson.message, /不是合法 JSON/);
  const rollingBatch = await rollingError({
    artifact: rehash(artifact, (doc) => {
      Object.assign(doc, { type: "weekly_plan_batch" });
    }),
  });
  assert.equal(rollingBatch.code, "artifact_invalid");
  assert.match(rollingBatch.message, /产物类型应为 master_plan，实际为 "weekly_plan_batch"/);
});

test("the builder refuses rolling input that fails its own contract", () => {
  const { artifact } = createTestCompletedOutcomeV3({ totalWeeks: 2 });
  const kernel = { ...artifact, policy: { ...artifact.policy, phases: [] } } as unknown as Parameters<typeof buildRollingInput>[0];
  assert.throws(
    () => buildRollingInput(kernel, MasterPlanGraphRequest.parse(createTestRequest()), SOURCE_AS_OF, "11111111-2222-4333-8333-333333333333"),
    /phases/,
  );
});

test("the Go plan-eval fixtures are the real builder and derivation output", () => {
  for (const [name, expected] of Object.entries(buildGoPlanEvalFixtures())) {
    const target = new URL(name, GO_TESTDATA_DIR);
    const serialized = JSON.stringify(expected, null, 2);
    if (process.env.WRITE_GO_PLAN_EVAL_FIXTURES === "1") {
      writeFileSync(target, `${serialized}\n`);
      continue;
    }
    const committed = readFileSync(target, "utf8").replaceAll("\r\n", "\n");
    assert.equal(committed, `${serialized}\n`, `${name} differs from what the Worker produces today; regenerate with ${WRITE_GO_FIXTURES}`);
  }
});
