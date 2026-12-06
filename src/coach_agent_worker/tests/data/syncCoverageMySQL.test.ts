import assert from "node:assert/strict";
import test from "node:test";
import mysql from "mysql2/promise";
import { MySqlDataProvider } from "../../src/data/mysqlDataProvider.js";

function fakePool(resultByTable: Record<string, unknown[]>, calls: Array<{ sql: string; values: unknown[] }>) {
  return {
    async query(sql: string, values: unknown[]) {
      calls.push({ sql, values });
      for (const table of Object.keys(resultByTable)) {
        if (sql.includes(`FROM ${table}`)) return [resultByTable[table] ?? []];
      }
      return [[]];
    },
  } as never;
}

test("getSyncCoverage returns null without an initial pipeline for the current binding", async () => {
  const calls: Array<{ sql: string; values: unknown[] }> = [];
  const provider = new MySqlDataProvider(fakePool({ pipeline_runs: [] }, calls));
  assert.equal(await provider.getSyncCoverage("athlete-1"), null);
  assert.equal(calls.length, 1);
  assert.match(calls[0]?.sql ?? "", /COALESCE\(i.outcome, ''\) <> 'superseded'/);
  assert.match(calls[0]?.sql ?? "", /JOIN watch_binding_state w ON w.user_id = i.user_id/);
  assert.match(calls[0]?.sql ?? "", /CONCAT\('onboarding_initial_sync:', w.revision\)/);
  assert.deepEqual(calls[0]?.values, ["athlete-1"]);
});

test("getSyncCoverage reads Go-written rows and derives the API-view semantics", async () => {
  const calls: Array<{ sql: string; values: unknown[] }> = [];
  const provider = new MySqlDataProvider(
    fakePool(
      {
        pipeline_runs: [
          {
            initial_run_id: "run-go-1",
            provider: "coros",
            binding_revision: 4,
            anchor_day: "2026-11-10",
            state: "running",
            backfill_running: 1,
            last_error: null,
            updated_at: new Date("2026-11-17T08:00:00Z"),
            initial_steps: JSON.stringify([{ name: "recent_raw", status: "done" }]),
            backfill_steps: JSON.stringify([
              { name: "recent_analysis", status: "done" },
              { name: "historical_raw", status: "running" },
            ]),
          },
        ],
        onboarding_sync_stage_coverage: [
          {
            stage: "recent_analysis",
            status: "completed_with_gaps",
            target_from: "2026-08-12",
            target_to: "2026-11-10",
            scanned_from: null,
            scanned_to: null,
            observed_from: null,
            observed_to: null,
            gaps_json: null,
            last_error: null,
          },
          {
            stage: "recent_raw",
            status: "completed",
            target_from: "2026-08-12",
            target_to: "2026-11-10",
            scanned_from: "2026-08-12",
            scanned_to: "2026-11-10",
            observed_from: "2026-08-12",
            observed_to: "2026-11-10",
            gaps_json: null,
            last_error: null,
          },
          {
            stage: "historical_raw",
            status: "running",
            target_from: "2000-01-01",
            target_to: "2026-08-11",
            scanned_from: null,
            scanned_to: null,
            observed_from: "2026-07-01",
            observed_to: "2026-08-11",
            gaps_json: '[{"from":"2026-05-01","to":"2026-05-02","reason":"vendor deleted"}]',
            last_error: null,
          },
        ],
        onboarding_recent_analysis: [
          {
            as_of_day: "2026-11-16",
            status: "partial",
            stale: 1,
            domains_json: '{"calibration":{"status":"ready"},"load":{"status":"unavailable","reason":"missing historical calibration"}}',
            coverage_from: "2026-08-12",
            coverage_to: "2026-11-10",
            input_fingerprint: "digest-9",
            computed_at: new Date("2026-11-16T23:00:00Z"),
          },
        ],
      },
      calls,
    ),
  );

  const coverage = await provider.getSyncCoverage("athlete-1");
  assert.ok(coverage);
  assert.equal(coverage.sessionId, "run-go-1");
  assert.equal(coverage.provider, "coros");
  assert.equal(coverage.bindingRevision, 4);
  assert.equal(coverage.readiness.recentData, "ready");
  assert.equal(coverage.readiness.historicalData, "running");
  assert.equal(coverage.readiness.recentAnalysis, "partial");
  assert.equal(coverage.recentAnalysisDetail?.refreshing, true);
  assert.equal(coverage.recentAnalysisDetail?.asOfDay, "2026-11-16");
  assert.equal(coverage.recentAnalysisDetail?.inputFingerprint, "digest-9");
  assert.deepEqual(coverage.stages.find((stage) => stage.stage === "historical_raw")?.gaps, [
    { from: "2026-05-01", to: "2026-05-02", reason: "vendor deleted" },
  ]);
  const runFiltered = calls.filter((call) => call.values[0] === "run-go-1");
  assert.equal(runFiltered.length, 2);
});

test("getSyncCoverage against real Go-seeded MySQL when the shared fixture is provided", {
  skip: !process.env.STRIDE_1013_ISOLATED_MYSQL_URL || !process.env.STRIDE_1013_FIXTURE,
}, async () => {
  const url = process.env.STRIDE_1013_ISOLATED_MYSQL_URL;
  const fixturePath = process.env.STRIDE_1013_FIXTURE;
  if (!url || !fixturePath) throw new Error("missing isolated fixture");
  const { readFile } = await import("node:fs/promises");
  const expected = JSON.parse(await readFile(fixturePath, "utf8")) as Record<string, unknown>;
  const parsed = new URL(url);
  if (!["127.0.0.1", "localhost"].includes(parsed.hostname) || !/^\/[\w-]+_test$/.test(parsed.pathname)) {
    throw new Error("STRIDE_1013_ISOLATED_MYSQL_URL must point to an isolated local test database");
  }
  const pool = mysql.createPool({ uri: url, timezone: "Z", connectionLimit: 2 });
  try {
    const provider = new MySqlDataProvider(pool);
    const coverage = await provider.getSyncCoverage(String(expected.user_id));
    assert.ok(coverage, "initial pipeline seeded by the Go fixture must be readable");
    assert.equal(coverage.sessionId, expected.session_id);
    assert.equal(coverage.readiness.recentData, String(expected.recent_data));
    assert.deepEqual(coverage.stages.find((stage) => stage.stage === "recent_raw")?.gaps, expected.recent_gaps);
    assert.equal(coverage.readiness.recentAnalysis, String(expected.recent_analysis));
    assert.equal(coverage.readiness.historicalData, String(expected.historical_data));
    assert.equal(coverage.recentAnalysisDetail?.asOfDay ?? null, expected.as_of_day ?? null);
    assert.equal(coverage.recentAnalysisDetail?.stale, expected.analysis_stale === true);
    assert.equal(coverage.recentAnalysisDetail?.status ?? null, (expected.analysis_status as string) ?? null);
    const byStage: Record<string, string> = Object.fromEntries(coverage.stages.map((stage) => [stage.stage, stage.readiness]));
    assert.deepEqual(byStage, expected.stage_readiness);
  } finally {
    await pool.end();
  }
});

test("getSyncCoverage uses backfill steps to report auxiliary work and historical analysis", async () => {
  const calls: Array<{ sql: string; values: unknown[] }> = [];
  const provider = new MySqlDataProvider(
    fakePool(
      {
        pipeline_runs: [
          {
            initial_run_id: "run",
            binding_revision: 1,
            provider: "coros",
            anchor_day: "2026-11-21",
            state: "running",
            backfill_running: true,
            last_error: null,
            created_at: new Date("2026-11-21T10:00:00Z"),
            updated_at: new Date("2026-11-21T10:00:00Z"),
            initial_steps: JSON.stringify([{ name: "recent_raw", status: "done" }]),
            backfill_steps: JSON.stringify([
              { name: "historical_raw", status: "done", outcome: "completed_with_gaps" },
              { name: "race_detection", status: "done" },
              { name: "route_shapes", status: "done" },
              { name: "historical_calibration", status: "done" },
              { name: "historical_metrics", status: "running" },
            ]),
          },
        ],
      },
      calls,
    ),
  );
  const view = await provider.getSyncCoverage("fixture-athlete");
  assert.equal(view?.readiness.auxiliary, "ready");
  assert.equal(view?.readiness.historicalAnalysis, "running");
  assert.equal(calls.length, 3);
});

test("getSyncCoverage reads the optional retry generation and omits intentional skip reasons", async () => {
  const calls: Array<{ sql: string; values: unknown[] }> = [];
  const provider = new MySqlDataProvider(
    fakePool(
      {
        pipeline_runs: [
          {
            initial_run_id: "run",
            binding_revision: 1,
            provider: "coros",
            anchor_day: "2026-11-21",
            state: "completed_with_gaps",
            backfill_running: false,
            last_error: null,
            created_at: new Date("2026-11-21T10:00:00Z"),
            updated_at: new Date("2026-11-21T10:00:00Z"),
            initial_steps: JSON.stringify([{ name: "recent_raw", status: "done" }]),
            backfill_steps: JSON.stringify([
              { name: "route_shapes", status: "queued", retry_generation: 1 },
              { name: "historical_calibration", status: "done", outcome: "skipped", reason: "automatic_historical_recompute_disabled" },
              { name: "historical_metrics", status: "done", outcome: "skipped", reason: "automatic_historical_recompute_disabled" },
            ]),
          },
        ],
      },
      calls,
    ),
  );
  const view = await provider.getSyncCoverage("fixture-athlete");
  assert.equal(view?.state, "running");
  assert.equal(view?.readiness.historicalAnalysis, "not_started");
  assert.equal(view?.historicalAnalysisReason, undefined);
  assert.equal(calls.length, 3);
});
