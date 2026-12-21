import assert from "node:assert/strict";
import test from "node:test";
import { GoJobClient } from "../../src/goClient/jobClient.js";
import { asPermanent } from "../../src/job/errors.js";

function client(status: number, body: unknown, captured: { url: string; init: RequestInit } = { url: "", init: {} }) {
  const fetchImpl = (async (url: string | URL | Request, init?: RequestInit) => {
    captured.url = String(url);
    captured.init = init ?? {};
    return new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });
  }) as typeof fetch;
  return { go: new GoJobClient("http://go-api:8080", "secret-token", fetchImpl), captured };
}

test("markPublished posts a queued-to-queued transition carrying the published stage", async () => {
  const { go, captured } = client(200, { job_id: "job-1", status: "queued", stage: "published" });
  await go.markPublished("job/1");
  assert.equal(captured.url, "http://go-api:8080/api/internal/jobs/job%2F1/transition");
  assert.equal(captured.init.method, "POST");
  assert.equal((captured.init.headers as Record<string, string>)["x-internal-token"], "secret-token");
  assert.deepEqual(JSON.parse(String(captured.init.body)), { from: "queued", to: "queued", attempts_lt: 1, stage: "published" });
});

test("markPublished accepts a lost race and a missing row, and classifies real failures", async () => {
  for (const status of [409, 404]) {
    await client(status, { error: "job_state_changed" }).go.markPublished("job-1");
  }
  await assert.rejects(client(500, "boom").go.markPublished("job-1"), (error: unknown) => {
    assert.equal(asPermanent(error), null, "a server fault must stay retryable");
    return true;
  });
  await assert.rejects(client(400, { error: "invalid" }).go.markPublished("job-1"), (error: unknown) => asPermanent(error) !== null);
});

test("closeUnclaimed posts the window and returns the closed count", async () => {
  const { go, captured } = client(200, { failed: 2 });
  const closed = await go.closeUnclaimed(new Date("2026-09-01T00:05:00.000Z"));
  assert.equal(closed, 2);
  assert.equal(captured.url, "http://go-api:8080/api/internal/jobs/unclaimed");
  assert.equal(captured.init.method, "POST");
  assert.deepEqual(JSON.parse(String(captured.init.body)), { older_than: "2026-09-01T00:05:00.000Z" });
  assert.equal(await client(200, {}).go.closeUnclaimed(new Date()), 0);
  await assert.rejects(client(503, "unavailable").go.closeUnclaimed(new Date()), /503/);
});
