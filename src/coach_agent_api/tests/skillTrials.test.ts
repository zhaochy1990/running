import assert from "node:assert/strict";
import test from "node:test";
import { ChatOpenAI } from "@langchain/openai";
import { createSkillTrialRunner, type SkillTrialReply } from "@stride/coach-agent";
import { Hono } from "hono";
import type { AuthEnv } from "../src/auth.js";
import { registerSkillTrialRoutes } from "../src/routes/skillTrials.js";

test("authenticated skill trial isolates references and gates a reply on validated evidence", async () => {
  const pinned = { tool_id: "get_daily_recovery", version: 2, description: "恢复日序列", input_schema: { type: "object", properties: {} } };
  const trial = {
    trial_id: "fa887cbc-173b-495c-877b-bbf60916c756",
    tool_token: "a".repeat(64),
    question: "恢复怎么样？",
    context: { user_id: "ddda710b-51b0-4d93-bc91-3090bf59c99f", as_of: "2026-12-10" },
    snapshot: {
      skill_id: "recovery", draft_revision: 1, digest: "b".repeat(64), name: "恢复分析", summary: "恢复指导",
      files: { "SKILL.md": "# 恢复", "references/coverage.md": "覆盖口径", "references/private.md": "未声明资料" },
      references: ["references/coverage.md"],
      required_evidence: ["get_daily_recovery"],
      dependencies: [{ tool_id: "get_daily_recovery", version: 2, required: true, available: true, access: "read" }],
    },
    tools: [pinned],
  };
  let outcome = "empty";
  let calls = 0;
  const model = new ChatOpenAI({
    model: "trial-test",
    apiKey: "fixture",
    maxRetries: 0,
    configuration: {
      fetch: async (_url, init) => {
        const body = JSON.parse(String(init?.body)) as {
          messages: { role: string; content: string }[];
          tools: { function: { name: string } }[];
        };
        assert.deepEqual(body.tools.map(({ function: tool }) => tool.name), ["get_daily_recovery", "read_reference"]);
        assert.doesNotMatch(JSON.stringify(body.messages), /未声明资料|tool_token/);
        const results = body.messages.filter((msg) => msg.role === "tool");
        if (results.length > 0) assert.match(results[0]?.content ?? "", /reference_unavailable/);
        if (results.length > 1) assert.match(results[1]?.content ?? "", /覆盖口径/);
        const next = [
          { name: "read_reference", args: { path: "references/private.md" } },
          { name: "read_reference", args: { path: "references/coverage.md" } },
          { name: "get_daily_recovery", args: {} },
        ][results.length];
        const message = next ? {
          role: "assistant",
          content: null,
          tool_calls: [{ id: `call-${results.length}`, type: "function", function: { name: next.name, arguments: JSON.stringify(next.args) } }],
        } : { role: "assistant", content: "该测试日没有恢复数据。" };
        return Response.json({
          id: "completion", object: "chat.completion", created: 1, model: "trial-test",
          choices: [{ index: 0, message, finish_reason: next ? "tool_calls" : "stop" }],
        });
      },
    },
  });
  const app = new Hono<AuthEnv>();
  registerSkillTrialRoutes(app, {
    token: "trial-secret",
    gatewayUrl: "http://stride-gateway:8080",
    run: createSkillTrialRunner(model),
    fetchImpl: async (url, init) => {
      calls += 1;
      assert.equal(url, `http://stride-gateway:8080/internal/coach/skill-trials/${trial.trial_id}/tool-calls`);
      assert.equal(new Headers(init?.headers).get("x-skill-trial-token"), trial.tool_token);
      assert.deepEqual(JSON.parse(String(init?.body)), { tool_id: "get_daily_recovery", tool_version: 2, input: {} });
      return Response.json({
        call_id: `call-${calls}`, tool_id: "get_daily_recovery", tool_version: 2,
        outcome, output_validation: outcome === "empty" ? "valid" : "not_checked", output: [],
      }, { status: outcome === "empty" ? 200 : 502 });
    },
  });
  const request = (body = trial, token = "trial-secret") =>
    app.request("/api/internal/coach/skill-trials", {
      method: "POST", headers: { "content-type": "application/json", "x-internal-token": token }, body: JSON.stringify(body),
    });
  assert.equal((await request(trial, "wrong-token")).status, 401);
  assert.equal((await request({ ...trial, tools: [{ ...pinned, version: 1 }] })).status, 400);
  assert.equal(calls, 0);
  const response = await request();
  assert.equal(response.status, 200);
  const success = await response.json() as SkillTrialReply;
  assert.equal(success.outcome, "ok");
  assert.equal(success.reply, "该测试日没有恢复数据。");
  assert.deepEqual(success.evidence, [{ tool_id: "get_daily_recovery", version: 2, status: "satisfied", call_id: "call-1" }]);

  outcome = "upstream_error";
  const failed = await (await request()).json() as SkillTrialReply;
  assert.equal(failed.outcome, "evidence_incomplete");
  assert.notEqual(failed.reply, success.reply);
  assert.equal(failed.evidence[0]?.status, "failed");
  assert.equal(failed.trace[0]?.call_id, "call-2");
  assert.equal(calls, 2);
});
