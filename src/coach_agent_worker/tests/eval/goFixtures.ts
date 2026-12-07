import { createHash } from "node:crypto";
import { createTestCompletedOutcomeV3, createTestRequest } from "@stride/coach-agent/test-fixtures";
import { addDays, MasterPlanGraphRequest, weekFolder } from "@stride/contract";
import { buildRollingInput, deriveRollingSnapshot } from "../../src/eval/rollingInput.js";
import { createSnapshot } from "./fixtures.js";

export const GO_TESTDATA_DIR = new URL("../../../../go/internal/planeval/testdata/", import.meta.url);

export const GO_DERIVED_AS_OF = "2026-11-08T23:59:59+08:00";

const SOURCE_AS_OF = "2026-10-23T23:59:59+08:00";
const LEGACY_AS_OF = "2026-08-09T23:59:59+08:00";
const LEGACY_SEASON_ID = "5b1f7c2a-9e3d-4b8a-a614-2c7d9e0f4a15";
const SEASON_ID = "9c4a7e1d-6f2b-4d83-b507-8e3a91c2d6b8";
const ARTIFACT_ID = "2f8d5b30-7c46-4e19-9a7f-3b1d0c8e5a24";
const SNAPSHOT_ID = "0d7b3e92-5a41-4f86-8c3d-1e9f6a2b7c58";
const REQUEST_ID = "plan-eval-4a1c6e92-8d3f-4b70-9c25-6f8e0d1a3b47";

const request = () => MasterPlanGraphRequest.parse({ ...createTestRequest(), request_id: REQUEST_ID, requested_as_of: SOURCE_AS_OF });

function kernelOutcome(totalWeeks: number, weeklyDocs: number, days: number) {
  const outcome = JSON.parse(
    JSON.stringify(createTestCompletedOutcomeV3({ totalWeeks, weeklyDocs }).artifact).replace(/\d{4}-\d{2}-\d{2}/g, (day) => addDays(day, days)),
  );
  for (const doc of outcome.weekly_docs) doc.week_name = weekFolder(doc.week_name.slice(0, 10));
  return { ...outcome, goalAssessment: outcome.goal_assessment, weeklyDocs: outcome.weekly_docs };
}

export function buildGoPlanEvalFixtures(): Record<string, unknown> {
  const season = kernelOutcome(3, 1, 84);
  const goal = { ...season.plan.goal, race_date: season.plan.end_date };
  season.plan.goal = goal;
  const { records, ...snapshot } = createSnapshot();
  const raceTarget = records.race_target;
  const source = {
    ...snapshot,
    target_time: goal.target_time,
    records: {
      ...records,
      race_target: raceTarget && { ...raceTarget, race_date: goal.race_date, race_name: goal.race_name, target_finish_time: goal.target_time },
      personal_bests: [],
      race_history: [],
      activities: [],
      daily_training_load: [],
      daily_recovery: [],
    },
  };
  const content = JSON.stringify({
    type: "master_plan",
    plan: season.plan,
    weekly_docs: season.weeklyDocs,
    rolling_input: buildRollingInput(season, request(), SOURCE_AS_OF, SEASON_ID),
  });
  const derived = deriveRollingSnapshot({
    artifact: { id: ARTIFACT_ID, content, sha256: createHash("sha256").update(content).digest("hex") },
    request: request(),
    snapshot: { ...source, as_of_day: "2026-11-08", as_of: GO_DERIVED_AS_OF },
    asOf: GO_DERIVED_AS_OF,
    exportedAt: "2026-11-24T00:00:00.000Z",
    expectedStartWeek: 2,
  });
  return {
    "master_plan_rolling_input.json": buildRollingInput(kernelOutcome(3, 3, 0), request(), LEGACY_AS_OF, LEGACY_SEASON_ID),
    "derived_rolling_snapshot.json": { ...derived, snapshot_id: SNAPSHOT_ID },
  };
}
