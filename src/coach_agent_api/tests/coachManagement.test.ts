import assert from "node:assert/strict";
import test from "node:test";
import { createCoachCatalog, type CoachAgentConfig, type DataProvider } from "@stride/coach-agent";
import { Hono } from "hono";
import type { AuthEnv } from "../src/auth.js";
import { registerCoachManagementRoutes } from "../src/routes/coachManagement.js";

test("administrative tools require service auth, generation match, and an isolated allowed runner", async () => {
  const readUsers: string[] = [];
  const provider = {
    getDailyRecoveryByDateRange: async (userId: string) => {
      readUsers.push(userId);
      return [];
    },
    getVendorHrvBaseline: async () => null,
  } as unknown as DataProvider;
  const app = new Hono<AuthEnv>();
  registerCoachManagementRoutes(app, {
    catalog: createCoachCatalog(provider),
    store: provider,
    config: {} as CoachAgentConfig,
    generation: "isolation-test",
    internalToken: "secret",
    trialUsers: new Set(["allowed"]),
  });
  const headers = { "x-internal-token": "secret", "x-coach-skills-generation": "isolation-test", "content-type": "application/json" };
  const trial = (userId: string, tool = "get_recovery_status", requestHeaders: Record<string, string> = headers) =>
    app.request("/api/internal/coach/tool-trials", {
      method: "POST", headers: requestHeaders,
      body: JSON.stringify({ actor_id: "operator", context: { user_id: userId, as_of: "2026-12-10" }, tool_id: tool, tool_version: "v1", input: {} }),
    });
  assert.equal((await trial("allowed", "get_recovery_status", {})).status, 401);
  assert.equal((await trial("allowed", "get_recovery_status", { ...headers, "x-coach-skills-generation": "other" })).status, 409);
  assert.equal((await trial("other")).status, 403);
  assert.equal((await trial("allowed", "set_activity_feel")).status, 403);
  assert.deepEqual(readUsers, []);
  const result = await trial("allowed");
  assert.equal(result.status, 200);
  const body = await result.json() as { status: string; trace_id: string; output: Record<string, unknown> };
  assert.equal(body.status, "success");
  assert.ok(body.trace_id);
  assert.equal(body.output.available, false);
  assert.deepEqual(readUsers, ["allowed"]);
});
