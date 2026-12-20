import assert from "node:assert/strict";
import test from "node:test";
import { GoWeeklyPlanClient, RollingPublishRejectedError } from "../../src/goClient/weeklyPlanClient.js";
import { asPermanent } from "../../src/job/errors.js";

const INPUT = {
  masterPlanId: "master-1",
  jobId: "job-1",
  claimAttempt: 1,
  expectedDay: "2030-01-12",
  expectedMasterRevision: 3,
  boundary: [{ week_start: "2030-01-07", plan_id: "", revision: 0 }],
  weeks: [{ week_name: "2030-01-14_01-20" }, { week_name: "2030-01-21_01-27" }],
};

const RECEIPT = {
  results: [
    { week_start: "2030-01-14", plan_id: "plan-14", revision: 1, replaced: false },
    { week_start: "2030-01-21", plan_id: "plan-21", revision: 1, replaced: false },
  ],
  mode: "insert_only",
  protocol: 1,
  week_starts: ["2030-01-14", "2030-01-21"],
};

function client(responder: (request: Request) => Response | Promise<Response>, captured: { body: Record<string, unknown> } = { body: {} }) {
  const fetchImpl = (async (input: string | URL | Request, init?: RequestInit) => {
    const request = new Request(input as URL, init);
    captured.body = init?.body === undefined ? {} : (JSON.parse(String(init.body)) as Record<string, unknown>);
    return responder(request);
  }) as typeof fetch;
  return { go: new GoWeeklyPlanClient("http://go.test", "secret-token", fetchImpl), captured };
}

test("insert-only support is learned from the list handshake and never assumed", async () => {
  const go = client(() => new Response("{}", { status: 200 })).go;
  assert.equal(await go.insertOnlySupported(), false, "nothing was listed yet");
  const legacyStore = client(() => new Response(JSON.stringify({ weeks: [] }), { status: 200 })).go;
  await legacyStore.listWeeklyPlanWeeks("u-1", "m-1");
  assert.equal(await legacyStore.insertOnlySupported(), false, "a plan store without the handshake fields");

  const modern = client(
    () =>
      new Response(
        JSON.stringify({
          weeks: [{ week_start: "2030-01-07", master_plan_id: "m-1", revision: 2, plan_id: "plan-7" }],
          protocol: 1,
          insert_only_supported: true,
        }),
        { status: 200 },
      ),
  ).go;
  const rows = await modern.listWeeklyPlanWeeks("u-1", "m-1");
  assert.deepEqual(rows, [{ week_start: "2030-01-07", master_plan_id: "m-1", revision: 2, plan_id: "plan-7" }]);
  assert.equal(await modern.insertOnlySupported(), true);

  const advertisedOnly = client(() => new Response(JSON.stringify({ weeks: [], protocol: 1, insert_only_supported: "yes" }), { status: 200 })).go;
  await advertisedOnly.listWeeklyPlanWeeks("u-1", "m-1");
  assert.equal(await advertisedOnly.insertOnlySupported(), false, "only a boolean true advertises support");
});

test("publishRollingWeeks sends the frozen guard and returns the verified receipt", async () => {
  const { go, captured } = client(() => new Response(JSON.stringify(RECEIPT), { status: 201 }));
  const outcome = await go.publishRollingWeeks("u-1", INPUT);
  assert.equal(outcome.kind, "applied");
  assert.deepEqual(captured.body, {
    master_plan_id: "master-1",
    weeks: INPUT.weeks,
    mode: "insert_only",
    protocol: 1,
    job_id: "job-1",
    claim_attempt: 1,
    expected_day: "2030-01-12",
    expected_master_revision: 3,
    boundary: INPUT.boundary,
  });
  if (outcome.kind === "applied") assert.deepEqual(outcome.weeks, RECEIPT.results);
});

test("a 201 whose echo is missing or different is reported as unverified", async () => {
  for (const body of [
    { results: RECEIPT.results },
    { ...RECEIPT, protocol: 2 },
    { ...RECEIPT, week_starts: ["2030-01-14"] },
    { ...RECEIPT, week_starts: ["2030-01-21", "2030-01-14"] },
    { ...RECEIPT, results: RECEIPT.results.slice(0, 1) },
    { mode: "replace", protocol: 1, week_starts: RECEIPT.week_starts, results: [] },
  ]) {
    const { go } = client(() => new Response(JSON.stringify(body), { status: 201 }));
    const outcome = await go.publishRollingWeeks("u-1", INPUT);
    assert.equal(outcome.kind, "unverified", JSON.stringify(body));
  }
});

test("a concurrent week surfaces as exists and rolling rejections keep their code", async () => {
  const exists = client(
    () =>
      new Response(JSON.stringify({ error: "weekly_plan_exists", mode: "insert_only", week_start: "2030-01-14", plan_id: "plan-rival", revision: 1 }), {
        status: 409,
      }),
  ).go;
  assert.deepEqual(await exists.publishRollingWeeks("u-1", INPUT), { kind: "exists", weekStart: "2030-01-14", planId: "plan-rival", revision: 1 });

  for (const code of ["rolling_job_mismatch", "rolling_scope_violation", "rolling_guard_unsupported", "rolling_day_changed", "rolling_state_changed"]) {
    const { go } = client(() => new Response(JSON.stringify({ error: code }), { status: 409 }));
    await assert.rejects(go.publishRollingWeeks("u-1", INPUT), (error: unknown) => error instanceof RollingPublishRejectedError && error.code === code, code);
  }
  const moved = client(() => new Response(JSON.stringify({ error: "weekly_plan_changed" }), { status: 409 })).go;
  await assert.rejects(
    moved.publishRollingWeeks("u-1", INPUT),
    (error: unknown) => error instanceof RollingPublishRejectedError && error.code === "rolling_state_changed",
  );
});

test("other rejections stay classified like the replacing batch apply", async () => {
  const invalid = client(() => new Response(JSON.stringify({ error: "invalid_content" }), { status: 422 })).go;
  await assert.rejects(invalid.publishRollingWeeks("u-1", INPUT), (error: unknown) => asPermanent(error)?.code === "weekly_plan_apply_rejected");
  const crossPlan = client(() => new Response(JSON.stringify({ error: "weekly_plan_master_plan_conflict" }), { status: 409 })).go;
  await assert.rejects(crossPlan.publishRollingWeeks("u-1", INPUT), (error: unknown) => asPermanent(error)?.code === "weekly_plan_apply_rejected");
  for (const status of [401, 500, 503]) {
    const flaky = client(() => new Response("boom", { status })).go;
    await assert.rejects(flaky.publishRollingWeeks("u-1", INPUT), (error: unknown) => {
      assert.equal(asPermanent(error), null, `status ${status} must stay retryable`);
      assert.equal(error instanceof RollingPublishRejectedError, false);
      return true;
    });
  }
});
