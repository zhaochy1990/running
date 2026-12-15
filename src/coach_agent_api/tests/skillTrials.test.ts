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
  let completions = 0;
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
        assert.deepEqual(body.tools.map(({ function: tool }) => tool.name), ["get_daily_recovery", "read_skill_reference"]);
        assert.doesNotMatch(JSON.stringify(body.messages), /未声明资料|tool_token/);
        const results = body.messages.filter((msg) => msg.role === "tool");
        if (results.length > 0) assert.match(results[0]?.content ?? "", /reference_unavailable/);
        if (results.length > 1) assert.match(results[1]?.content ?? "", /覆盖口径/);
        const next = [
          { name: "read_skill_reference", args: { path: "references/private.md" } },
          { name: "read_skill_reference", args: { path: "references/coverage.md" } },
          { name: "get_daily_recovery", args: {} },
        ][results.length];
        const message = next ? {
          role: "assistant",
          content: null,
          tool_calls: [{ id: `call-${results.length}`, type: "function", function: { name: next.name, arguments: JSON.stringify(next.args) } }],
        } : { role: "assistant", content: "该测试日没有恢复数据。" };
        completions += 1;
        return Response.json({
          id: `completion-${completions}`, object: "chat.completion", created: 1, model: "trial-test",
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
      assert.deepEqual(JSON.parse(String(init?.body)), { skill_id: "recovery", skill_version: 0, tool_id: "get_daily_recovery", tool_version: 2, input: {} });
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
  assert.deepEqual(success.packs, [
    { skill_id: "recovery", draft_revision: 1, evidence: [{ tool_id: "get_daily_recovery", version: 2, status: "satisfied", call_id: "call-1" }] },
  ]);

  outcome = "upstream_error";
  const failed = await (await request()).json() as SkillTrialReply;
  assert.equal(failed.outcome, "evidence_incomplete");
  assert.notEqual(failed.reply, success.reply);
  assert.equal(failed.packs[0]?.evidence[0]?.status, "failed");
  assert.equal(failed.trace[0]?.call_id, "call-2");
  assert.equal(failed.trace[0]?.skill_id, "recovery");
  assert.equal(failed.trace[0]?.skill_version, 0);
  assert.equal(calls, 2);
});

test("nested skill trial executes sub packs on demand and aggregates their evidence", async () => {
  const recoveryTool = {
    tool_id: "get_daily_recovery", version: 2, description: "恢复日序列", input_schema: { type: "object", properties: {} },
  };
  const activityTool = {
    tool_id: "get_activity_details", version: 1, description: "活动详情", input_schema: { type: "object", properties: {} },
  };
  const digestOf = (skillId: string) => String(skillId.length % 10).repeat(64);
  const snapshotOf = (skillId: string, name: string, markdown: string, extra: Record<string, unknown> = {}) => ({
    skill_id: skillId, version: 1, digest: digestOf(skillId), name, summary: `${name}摘要`,
    files: { "SKILL.md": markdown }, references: [], required_evidence: [], dependencies: [], ...extra,
  });
  const parent = snapshotOf("training-week", "训练周复盘", "# 训练周复盘", {
    skill_dependencies: [{ skill_id: "run-review", version: 1, digest: digestOf("run-review") }],
  });
  const runReview = snapshotOf("run-review", "跑步复盘", "# 跑步复盘", {
    required_evidence: ["get_activity_details"],
    dependencies: [{ tool_id: "get_activity_details", version: 1, required: true, available: true, access: "read" }],
    skill_dependencies: [{ skill_id: "recovery", version: 1, digest: digestOf("recovery") }],
  });
  const recovery = snapshotOf("recovery", "恢复分析", "# 恢复分析", {
    required_evidence: ["get_daily_recovery"],
    dependencies: [{ tool_id: "get_daily_recovery", version: 2, required: true, available: true, access: "read" }],
  });
  const trial = {
    trial_id: "ea887cbc-173b-495c-877b-bbf60916c756",
    tool_token: "c".repeat(64),
    question: "这周训练和恢复怎么样？",
    context: { user_id: "ddda710b-51b0-4d93-bc91-3090bf59c99f", as_of: "2026-12-10" },
    snapshot: parent,
    tools: [],
    sub_skills: [
      { snapshot: runReview, tools: [activityTool] },
      { snapshot: recovery, tools: [recoveryTool] },
    ],
  };

  const script: Record<string, { name: string; args: Record<string, unknown> }[]> = {
    "训练周复盘": [
      { name: "run-review", args: { question: "复盘最近的跑步" } },
    ],
    "跑步复盘": [
      { name: "recovery", args: { question: "恢复情况如何" } },
      { name: "get_activity_details", args: { labelId: "run-1" } },
    ],
    "恢复分析": [
      { name: "get_daily_recovery", args: {} },
    ],
  };
  let completions = 0;
  const replies: Record<string, string> = {
    "训练周复盘": "本周训练质量稳定，恢复情况正常。",
    "跑步复盘": "最近一次跑步完成质量良好。",
    "恢复分析": "恢复数据正常。",
  };
  const model = new ChatOpenAI({
    model: "trial-test", apiKey: "fixture", maxRetries: 0,
    configuration: {
      fetch: async (_url, init) => {
        const body = JSON.parse(String(init?.body)) as {
          messages: { role: string; content: string }[];
          tools: { function: { name: string } }[];
        };
        const system = body.messages.find((message) => message.role === "system")?.content ?? "";
        const pack = Object.keys(script).find((name) => system.includes(`# ${name}`)) ?? "";
        const toolMessages = body.messages.filter((message) => message.role === "tool");
        if (pack === "跑步复盘") {
          assert.deepEqual(body.tools.map(({ function: tool }) => tool.name), ["get_activity_details", "recovery"]);
        } else if (pack === "训练周复盘") {
          assert.deepEqual(body.tools.map(({ function: tool }) => tool.name), ["run-review"]);
        }
        const next = script[pack]?.[toolMessages.length];
        const message = next
          ? {
              role: "assistant", content: null,
              tool_calls: [{ id: `${pack}-${toolMessages.length}`, type: "function", function: { name: next.name, arguments: JSON.stringify(next.args) } }],
            }
          : { role: "assistant", content: replies[pack] };
        completions += 1;
        return Response.json({
          id: `completion-${completions}`, object: "chat.completion", created: 1, model: "trial-test",
          choices: [{ index: 0, message, finish_reason: next ? "tool_calls" : "stop" }],
        });
      },
    },
  });

  const toolCalls: { skillId: string; skillVersion: number; toolId: string; toolVersion: number }[] = [];
  let activityOutcome = "ok";
  const app = new Hono<AuthEnv>();
  registerSkillTrialRoutes(app, {
    token: "trial-secret",
    gatewayUrl: "http://stride-gateway:8080",
    run: createSkillTrialRunner(model),
    fetchImpl: async (url, init) => {
      const body = JSON.parse(String(init?.body)) as Record<string, unknown>;
      toolCalls.push({ skillId: String(body.skill_id), skillVersion: Number(body.skill_version), toolId: String(body.tool_id), toolVersion: Number(body.tool_version) });
      assert.equal(url, "http://stride-gateway:8080/internal/coach/skill-trials/ea887cbc-173b-495c-877b-bbf60916c756/tool-calls");
      assert.equal(new Headers(init?.headers).get("x-skill-trial-token"), trial.tool_token);
      if (body.tool_id === "get_activity_details" && activityOutcome !== "ok") {
        return Response.json({ error: "upstream_error" }, { status: 502 });
      }
      return Response.json({
        call_id: `call-${toolCalls.length}`, tool_id: body.tool_id, tool_version: body.tool_version,
        outcome: "ok", output_validation: "valid", output: { labelId: "run-1" },
      });
    },
  });
  const request = () =>
    app.request("/api/internal/coach/skill-trials", {
      method: "POST", headers: { "content-type": "application/json", "x-internal-token": "trial-secret" }, body: JSON.stringify(trial),
    });

  const response = await request();
  assert.equal(response.status, 200);
  const success = await response.json() as SkillTrialReply;
  assert.equal(success.outcome, "ok");
  assert.equal(success.reply, "本周训练质量稳定，恢复情况正常。");
  assert.deepEqual(toolCalls, [
    { skillId: "recovery", skillVersion: 1, toolId: "get_daily_recovery", toolVersion: 2 },
    { skillId: "run-review", skillVersion: 1, toolId: "get_activity_details", toolVersion: 1 },
  ]);
  assert.deepEqual(success.packs, [
    { skill_id: "training-week", version: 1, evidence: [] },
    { skill_id: "run-review", version: 1, evidence: [{ tool_id: "get_activity_details", version: 1, status: "satisfied", call_id: "call-2" }] },
    { skill_id: "recovery", version: 1, evidence: [{ tool_id: "get_daily_recovery", version: 2, status: "satisfied", call_id: "call-1" }] },
  ]);
  assert.deepEqual(success.trace.map((entry) => [entry.skill_id, entry.skill_version, entry.tool_id]), [
    ["recovery", 1, "get_daily_recovery"],
    ["run-review", 1, "get_activity_details"],
  ]);

  activityOutcome = "upstream_error";
  const failed = await (await request()).json() as SkillTrialReply;
  assert.equal(failed.outcome, "evidence_incomplete");
  assert.equal(failed.reply, "本轮缺少必需证据，无法完成此回答。请查看证据状态和工具调用记录。");
  assert.equal(failed.packs.find((pack) => pack.skill_id === "run-review")?.evidence[0]?.status, "failed");
});

test("nested skill trial rejects envelopes whose skill dependencies do not resolve", async () => {
  const parent = {
    skill_id: "training-week", version: 1, digest: "d".repeat(64), name: "训练周复盘", summary: "汇总",
    files: { "SKILL.md": "# 训练周" }, references: [], required_evidence: [], dependencies: [],
    skill_dependencies: [{ skill_id: "ghost", version: 1, digest: "e".repeat(64) }],
  };
  const trial = {
    trial_id: "ea887cbc-173b-495c-877b-bbf60916c756", tool_token: "c".repeat(64),
    question: "这周怎么样？", context: { user_id: "ddda710b-51b0-4d93-bc91-3090bf59c99f", as_of: "2026-12-10" },
    snapshot: parent, tools: [], sub_skills: [],
  };
  const model = new ChatOpenAI({ model: "trial-test", apiKey: "fixture", maxRetries: 0 });
  const app = new Hono<AuthEnv>();
  registerSkillTrialRoutes(app, {
    token: "trial-secret", gatewayUrl: "http://stride-gateway:8080", run: createSkillTrialRunner(model),
  });
  const response = await app.request("/api/internal/coach/skill-trials", {
    method: "POST", headers: { "content-type": "application/json", "x-internal-token": "trial-secret" }, body: JSON.stringify(trial),
  });
  assert.equal(response.status, 400);
});

test("a trial pack may use a declared write tool and reports a rejected write as failed evidence", async () => {
  let completions = 0;
  const trial = {
    trial_id: "ea887cbc-173b-495c-877b-bbf60916c756",
    tool_token: "d".repeat(64),
    question: "请按技能说明写入体感。",
    context: { user_id: "ddda710b-51b0-4d93-bc91-3090bf59c99f", as_of: "2026-12-10" },
    snapshot: {
      skill_id: "feel-note", version: 1, digest: "e".repeat(64), name: "体感写入", summary: "写入体感",
      files: { "SKILL.md": "# 体感写入" }, references: [], required_evidence: ["set_activity_feel"],
      dependencies: [{ tool_id: "set_activity_feel", version: 1, required: true, available: true, access: "write" }],
    },
    tools: [{ tool_id: "set_activity_feel", version: 1, description: "写入体感", input_schema: { type: "object", properties: { labelId: { type: "string" }, feelNote: { type: "string" } } } }],
  };
  const model = new ChatOpenAI({
    model: "trial-test", apiKey: "fixture", maxRetries: 0,
    configuration: {
      fetch: async (_url, init) => {
        const body = JSON.parse(String(init?.body)) as { messages: { role: string }[]; tools: { function: { name: string } }[] };
        assert.deepEqual(body.tools.map(({ function: entry }) => entry.name), ["set_activity_feel"]);
        completions += 1;
        const writing = body.messages.filter((message) => message.role === "tool").length === 0;
        const message = writing
          ? { role: "assistant", content: null, tool_calls: [{ id: "write-1", type: "function", function: { name: "set_activity_feel", arguments: JSON.stringify({ labelId: "missing", feelNote: "本轮测试" }) } }] }
          : { role: "assistant", content: "写入没有成功。" };
        return Response.json({
          id: `completion-${completions}`, object: "chat.completion", created: 1, model: "trial-test",
          choices: [{ index: 0, message, finish_reason: writing ? "tool_calls" : "stop" }],
        });
      },
    },
  });
  const app = new Hono<AuthEnv>();
  registerSkillTrialRoutes(app, {
    token: "trial-secret",
    gatewayUrl: "http://stride-gateway:8080",
    run: createSkillTrialRunner(model),
    fetchImpl: async (_url, init) => {
      const body = JSON.parse(String(init?.body)) as Record<string, unknown>;
      assert.deepEqual([body.skill_id, body.skill_version, body.tool_id, body.tool_version], ["feel-note", 1, "set_activity_feel", 1]);
      return Response.json({ error: "record_not_found", call_id: "call-9", outcome: "record_not_found", output_validation: "not_checked" }, { status: 404 });
    },
  });
  const response = await app.request("/api/internal/coach/skill-trials", {
    method: "POST", headers: { "content-type": "application/json", "x-internal-token": "trial-secret" }, body: JSON.stringify(trial),
  });
  assert.equal(response.status, 200);
  const result = (await response.json()) as SkillTrialReply;
  assert.equal(result.outcome, "evidence_incomplete");
  assert.deepEqual(result.packs, [{ skill_id: "feel-note", version: 1, evidence: [{ tool_id: "set_activity_feel", version: 1, status: "failed" }] }]);
  assert.deepEqual(result.trace.map(({ skill_id, tool_id, call_id, outcome }) => [skill_id, tool_id, call_id, outcome]), [["feel-note", "set_activity_feel", "call-9", "failed"]]);
});
