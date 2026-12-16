import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import test from "node:test";
import { AIMessage, type BaseMessage, HumanMessage, isToolMessage, ToolMessage } from "@langchain/core/messages";
import { END, type GraphNode } from "@langchain/langgraph";
import { SkillPackResultsSchema } from "@stride/contract";
import type { ModelConfig } from "../config/config.js";
import type { Activity, DataProvider } from "../data/dataProvider.js";
import { ActiveSkillPack, currentSkillPack, runWithSkillPack, type SkillPackCall, type SkillPackCallOutcome } from "../skills-runtime/activePack.js";
import type { SkillSnapshot } from "../skills-runtime/trial.js";
import type { ActivityFeelWriter } from "../tools/feel.js";
import { projectQaReply } from "./agents.js";
import { getOrchestratorNode } from "./orchestrator.js";
import { QA_SUBAGENT_PROMPT } from "./qa/agent.js";
import { getSkillPackAgent, makeSkillPackQaNode, type PackToolGateway } from "./qa/skillPackAgent.js";
import { usableSkillPack } from "./qa/skillPackTools.js";
import { createSkillSelector } from "./qa/skillSelector.js";
import { RACE_STRATEGY_REQUEST } from "./race_strategy/handoff.js";
import type { AgentsState } from "./state.js";

export function skillSnapshot(overrides: Partial<SkillSnapshot> = {}): SkillSnapshot {
  return {
    skill_id: "run-review",
    version: 1,
    digest: "a".repeat(64),
    name: "跑步复盘",
    summary: "复盘一次跑步",
    files: { "SKILL.md": "先定位活动，再读详情。" },
    references: [],
    required_evidence: ["get_activity_details"],
    dependencies: [
      { tool_id: "get_activity_details", version: 1, required: true, available: true, access: "read" },
      { tool_id: "get_activities_by_date_range", version: 1, required: false, available: true, access: "read" },
      { tool_id: "get_sync_coverage", version: 1, required: false, available: true, access: "read" },
    ],
    ...overrides,
  };
}

test("an active skill pack reports required evidence from this turn's pinned tool calls", () => {
  const pack = new ActiveSkillPack(skillSnapshot(), "b".repeat(64));
  assert.equal(pack.dependency("get_activity_details")?.version, 1);
  assert.equal(pack.dependency("get_race_history"), undefined);
  assert.deepEqual(pack.missingEvidence(), ["get_activity_details"]);
  assert.deepEqual(pack.failedTools(), []);

  pack.record({ tool_id: "get_activity_details", tool_version: 1, call_id: "call-1", outcome: "failed" });
  assert.deepEqual(pack.failedTools(), ["get_activity_details"]);
  assert.deepEqual(pack.exhaustedTools(), []);
  pack.record({ tool_id: "get_activity_details", tool_version: 1, outcome: "failed" });
  assert.deepEqual(pack.exhaustedTools(), ["get_activity_details"]);

  pack.record({ tool_id: "get_activity_details", tool_version: 1, call_id: "call-2", outcome: "empty" });
  assert.deepEqual(pack.missingEvidence(), []);
  assert.deepEqual(pack.exhaustedTools(), []);
  assert.deepEqual(pack.calls, [
    { tool_id: "get_activity_details", tool_version: 1, call_id: "call-1", outcome: "failed" },
    { tool_id: "get_activity_details", tool_version: 1, outcome: "failed" },
    { tool_id: "get_activity_details", tool_version: 1, call_id: "call-2", outcome: "empty" },
  ]);
});

test("a required tool outside the required evidence still reports when it keeps failing; optional tools never block", () => {
  const pack = new ActiveSkillPack(
    skillSnapshot({
      skill_id: "training-status",
      required_evidence: ["get_daily_training_load"],
      dependencies: [
        { tool_id: "get_daily_training_load", version: 1, required: true, available: true, access: "read" },
        { tool_id: "get_daily_recovery", version: 1, required: true, available: true, access: "read" },
        { tool_id: "get_vendor_hrv_baseline", version: 1, required: true, available: true, access: "read" },
        { tool_id: "get_sync_coverage", version: 1, required: false, available: true, access: "read" },
      ],
    }),
    "b".repeat(64),
  );
  pack.record({ tool_id: "get_daily_training_load", tool_version: 1, outcome: "ok" });
  assert.deepEqual(pack.missingEvidence(), []);
  pack.record({ tool_id: "get_daily_recovery", tool_version: 1, outcome: "ok" });
  pack.record({ tool_id: "get_vendor_hrv_baseline", tool_version: 1, outcome: "failed" });
  assert.deepEqual(pack.failedTools(), ["get_vendor_hrv_baseline"]);
  assert.deepEqual(pack.exhaustedTools(), []);
  pack.record({ tool_id: "get_vendor_hrv_baseline", tool_version: 1, outcome: "failed" });
  assert.deepEqual(pack.exhaustedTools(), ["get_vendor_hrv_baseline"]);
  pack.record({ tool_id: "get_sync_coverage", tool_version: 1, outcome: "failed" });
  pack.record({ tool_id: "get_sync_coverage", tool_version: 1, outcome: "failed" });
  assert.deepEqual(pack.failedTools(), ["get_vendor_hrv_baseline"]);
});

test("evidence only counts at the version the pack pinned", () => {
  const pack = new ActiveSkillPack(skillSnapshot(), "b".repeat(64));
  pack.record({ tool_id: "get_activity_details", tool_version: 2, outcome: "ok" });
  assert.deepEqual(pack.missingEvidence(), ["get_activity_details"]);
});

async function startLlmSpy(responder: (body: Record<string, unknown>) => Record<string, unknown>) {
  process.env.STRIDE_TEST_SKILL_KEY = "test-key";
  const bodies: Record<string, unknown>[] = [];
  const server = createServer((request, response) => {
    let raw = "";
    request.on("data", (chunk: Uint8Array) => {
      raw += Buffer.from(chunk).toString("utf8");
    });
    request.on("end", () => {
      const body = JSON.parse(raw) as Record<string, unknown>;
      bodies.push(body);
      response.writeHead(200, { "content-type": "application/json" });
      response.end(
        JSON.stringify({
          id: `chatcmpl-${bodies.length}`,
          object: "chat.completion",
          created: 0,
          model: "deepseek-test",
          choices: [{ index: 0, message: { role: "assistant", content: "" }, finish_reason: "stop" }],
          ...responder(body),
        }),
      );
    });
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const modelConfig: ModelConfig = {
    name: "skill-wire-test",
    model: "deepseek-test",
    endpoint: `http://127.0.0.1:${(server.address() as AddressInfo).port}`,
    api_key_env: "STRIDE_TEST_SKILL_KEY",
    api_kind: "chat-completions",
    max_tokens: 4096,
    timeout_s: 20,
  };
  return {
    bodies,
    modelConfig,
    close: async () => {
      delete process.env.STRIDE_TEST_SKILL_KEY;
      await new Promise<void>((resolve) => server.close(() => resolve()));
    },
  };
}

const choice = (content: string) => ({ choices: [{ index: 0, message: { role: "assistant", content }, finish_reason: "stop" }] });

const catalog = [
  { skill_id: "run-review", name: "跑步复盘", summary: "复盘一次跑步的分段", scenarios: ["单次跑步复盘"] },
  { skill_id: "training-status", name: "训练状态与恢复分析", summary: "结合负荷与恢复指标", scenarios: ["恢复情况"] },
];

test("the skill selector sends the catalog, the question and completed turns, then returns the chosen skill", async () => {
  const spy = await startLlmSpy(() => choice('{"skill_id":"training-status"}'));
  try {
    const select = createSkillSelector(spy.modelConfig);
    const selected = await select({
      catalog,
      question: "结合刚才那次跑，我恢复得怎么样？",
      recent: [{ question: "复盘上周日那跑", reply: "上周日那趟 5km 配速稳定。" }],
    });
    assert.equal(selected, "training-status");
    assert.equal(spy.bodies.length, 1);
    const body = spy.bodies[0] ?? {};
    assert.equal(body.tools, undefined);
    assert.deepEqual(body.response_format, { type: "json_object" });
    const messages = body.messages as Array<{ role: string; content: string }>;
    assert.equal(messages[0]?.role, "system");
    const payload = JSON.parse(messages[1]?.content ?? "{}");
    assert.deepEqual(payload.catalog, catalog);
    assert.equal(payload.question, "结合刚才那次跑，我恢复得怎么样？");
    assert.deepEqual(payload.recent, [{ question: "复盘上周日那跑", reply: "上周日那趟 5km 配速稳定。" }]);
  } finally {
    await spy.close();
  }
});

test("the skill selector falls back to no skill for unknown ids and malformed answers", async () => {
  const answers = ['{"skill_id":"race-strategy"}', "不是 JSON", '{"skill_id":null}'];
  const spy = await startLlmSpy(() => choice(answers.shift() ?? '{"skill_id":null}'));
  try {
    const select = createSkillSelector(spy.modelConfig);
    assert.equal(await select({ catalog, question: "今天的步频", recent: [] }), null);
    assert.equal(await select({ catalog, question: "今天的步频", recent: [] }), null);
    assert.equal(await select({ catalog, question: "今天的步频", recent: [] }), null);
  } finally {
    await spy.close();
  }
});

test("only published read-only packs are usable", () => {
  assert.equal(usableSkillPack(skillSnapshot()), true);
  assert.equal(usableSkillPack(skillSnapshot({ version: undefined, draft_revision: 1 })), false);
  assert.equal(
    usableSkillPack(
      skillSnapshot({
        dependencies: [
          { tool_id: "get_activity_details", version: 1, required: true, available: true, access: "read" },
          { tool_id: "set_activity_feel", version: 1, required: false, available: true, access: "write" },
        ],
      }),
    ),
    false,
  );
  assert.equal(usableSkillPack(skillSnapshot({ required_evidence: ["get_master_plan"] })), true, "any read tool is reachable through its Gateway contract");
  assert.equal(
    usableSkillPack(
      skillSnapshot({
        skill_id: "training-status",
        required_evidence: ["get_daily_training_load", "get_daily_recovery"],
        dependencies: [
          { tool_id: "get_daily_training_load", version: 1, required: true, available: true, access: "read" },
          { tool_id: "get_daily_recovery", version: 1, required: true, available: true, access: "read" },
          { tool_id: "get_vendor_hrv_baseline", version: 1, required: true, available: true, access: "read" },
          { tool_id: "get_sync_coverage", version: 1, required: false, available: true, access: "read" },
        ],
      }),
    ),
    true,
  );
});

const question = (message: string) => JSON.stringify({ timestamp: "2026-12-12T08:30:00+08:00", message });
const bindingOf = (skills: Array<{ id: string; version: number }>) => ({
  version: createHash("sha256").update(JSON.stringify(skills)).digest("hex"),
  skills,
});
const binding = bindingOf([{ id: "run-review", version: 1 }]);
const readRunReview = async (id: string, version: number) => skillSnapshot({ skill_id: id, version });

function dualSpy(intent: string, skillId: string | null) {
  return (body: Record<string, unknown>) => {
    const system = (body.messages as Array<{ content: string }>)[0]?.content ?? "";
    return system.includes("技能包") ? choice(JSON.stringify({ skill_id: skillId })) : choice(JSON.stringify({ intent }));
  };
}

async function runOrchestrator(
  spy: Awaited<ReturnType<typeof startLlmSpy>>,
  state: { messages: BaseMessage[]; activeSkill?: unknown },
  config: Record<string, unknown>,
  read = readRunReview,
) {
  const node = getOrchestratorNode(spy.modelConfig, { training_question: "qa", master_plan: "training", race_strategy: "race_strategy" }, { read });
  return (await node(state as never, config as never)) as unknown as { update: Record<string, unknown>; goto: string };
}

test("the orchestrator selects a configured published skill for training questions and records it in state", async () => {
  const spy = await startLlmSpy(dualSpy("training_question", "run-review"));
  try {
    const result = await runOrchestrator(
      spy,
      { messages: [new HumanMessage(question("复盘上周日那跑"))] },
      { metadata: { skill_binding: binding }, context: { userId: "athlete-1", asof: "2026-12-12" } },
    );
    assert.deepEqual(result.goto, ["qa"]);
    assert.deepEqual(result.update.activeSkill, { skill_id: "run-review", version: 1, digest: "a".repeat(64) });
    assert.equal(result.update.llmCalls, 2);
    assert.equal(spy.bodies.length, 2);
    const selection = spy.bodies.find((body) => JSON.stringify(body.messages).includes("技能包")) ?? {};
    const payload = JSON.parse((selection.messages as Array<{ content: string }>)[1]?.content ?? "{}");
    assert.deepEqual(payload.catalog, [{ skill_id: "run-review", name: "跑步复盘", summary: "复盘一次跑步" }]);
    assert.equal(payload.question, "复盘上周日那跑");
  } finally {
    await spy.close();
  }
});

test("the orchestrator keeps plain QA when the turn carries no skill binding", async () => {
  const spy = await startLlmSpy(dualSpy("training_question", "run-review"));
  try {
    const result = await runOrchestrator(
      spy,
      { messages: [new HumanMessage(question("今天跑得怎么样"))] },
      { context: { userId: "athlete-1", asof: "2026-12-12" } },
    );
    assert.equal(spy.bodies.length, 1);
    assert.equal(result.update.activeSkill, null);
    assert.equal(result.update.llmCalls, 1);
  } finally {
    await spy.close();
  }
});

test("a selected skill only applies to training questions", async () => {
  const spy = await startLlmSpy(dualSpy("master_plan", "run-review"));
  try {
    const result = await runOrchestrator(
      spy,
      { messages: [new HumanMessage(question("帮我制定赛季计划"))] },
      { metadata: { skill_binding: binding }, context: { userId: "athlete-1", asof: "2026-12-12" } },
    );
    assert.deepEqual(result.goto, ["training"]);
    assert.equal(result.update.activeSkill, null);
  } finally {
    await spy.close();
  }
});

test("unreadable or non read-only packs leave the turn on plain QA without asking the selector", async () => {
  const spy = await startLlmSpy(dualSpy("training_question", "run-review"));
  try {
    const unreadable = await runOrchestrator(
      spy,
      { messages: [new HumanMessage(question("今天跑得怎么样"))] },
      { metadata: { skill_binding: binding } },
      async () => {
        throw new Error("gateway unavailable");
      },
    );
    assert.equal(unreadable.update.activeSkill, null);
    assert.deepEqual(unreadable.update.intent, { intent: "training_question" });
    const writable = await runOrchestrator(
      spy,
      { messages: [new HumanMessage(question("今天跑得怎么样"))] },
      { metadata: { skill_binding: binding } },
      async (id, version) =>
        skillSnapshot({
          skill_id: id,
          version,
          dependencies: [{ tool_id: "get_activity_details", version: 1, required: true, available: true, access: "write" }],
        }),
    );
    assert.equal(writable.update.activeSkill, null);
    assert.equal(spy.bodies.length, 2, "classification only, twice");
  } finally {
    await spy.close();
  }
});

test("a parent pack that references a writable or unreadable sub pack is never offered to the selector", async () => {
  const spy = await startLlmSpy(dualSpy("training_question", "bad-recap"));
  try {
    const writable = skillSnapshot({
      skill_id: "writable-sub",
      dependencies: [{ tool_id: "set_activity_feel", version: 1, required: true, available: true, access: "write" }],
    });
    const missing = skillSnapshot({ skill_id: "missing-sub" });
    const snapshots: Record<string, SkillSnapshot> = {
      "bad-recap": skillSnapshot({
        skill_id: "bad-recap",
        name: "坏链",
        summary: "引用了不可用的子包",
        scenarios: ["训练总结"],
        required_evidence: [],
        dependencies: [],
        skill_dependencies: [
          { skill_id: "writable-sub", version: 1, digest: "a".repeat(64) },
          { skill_id: "missing-sub", version: 1, digest: "a".repeat(64) },
        ],
      }),
      "writable-sub": writable,
      "missing-sub": { ...missing, digest: "c".repeat(64) },
    };
    const result = await runOrchestrator(
      spy,
      { messages: [new HumanMessage(question("给我一份训练总结"))] },
      { metadata: { skill_binding: bindingOf([{ id: "bad-recap", version: 1 }]) }, context: { userId: athlete, asof: "2026-12-12" } },
      async (id) => snapshots[id] ?? readRunReview(id, 1),
    );
    assert.equal(spy.bodies.length, 1, "only the intent classification runs; the selector never sees the broken parent");
    assert.equal(result.update.activeSkill, null);
  } finally {
    await spy.close();
  }
});

test("a turn scoped to a plan or race target skips skill selection", async () => {
  const spy = await startLlmSpy(dualSpy("training_question", "run-review"));
  try {
    const result = await runOrchestrator(
      spy,
      { messages: [new HumanMessage(question("这周计划里周二的课怎么样"))] },
      { metadata: { skill_binding: binding }, context: { userId: "athlete-1", asof: "2026-12-12", target: { kind: "week", folder: "W1" } } },
    );
    assert.equal(spy.bodies.length, 1);
    assert.equal(result.update.activeSkill, null);
  } finally {
    await spy.close();
  }
});

test("the race strategy button bypasses skill selection and clears the active skill", async () => {
  const spy = await startLlmSpy(dualSpy("training_question", "run-review"));
  try {
    const result = await runOrchestrator(
      spy,
      { messages: [new HumanMessage(question(RACE_STRATEGY_REQUEST))], activeSkill: { skill_id: "run-review", version: 1, digest: "a".repeat(64) } },
      {
        metadata: { skill_binding: binding },
      },
    );
    assert.equal(spy.bodies.length, 0);
    assert.deepEqual(result.goto, ["race_strategy"]);
    assert.equal(result.update.activeSkill, null);
  } finally {
    await spy.close();
  }
});

test("the active skill pack is scoped to the turn that loaded it", async () => {
  const pack = new ActiveSkillPack(skillSnapshot(), "b".repeat(64));
  assert.equal(currentSkillPack(), undefined);
  const seen = await runWithSkillPack(pack, async () => {
    await Promise.resolve();
    return currentSkillPack();
  });
  assert.equal(seen, pack);
  assert.equal(currentSkillPack(), undefined);
});

const toolCall = (name: string, args: unknown, id = "call-1") => ({
  choices: [
    {
      index: 0,
      message: { role: "assistant", content: "", tool_calls: [{ id, type: "function", function: { name, arguments: JSON.stringify(args) } }] },
      finish_reason: "tool_calls",
    },
  ],
});

function scripted(...responses: Array<(body: Record<string, unknown>) => Record<string, unknown>>) {
  return (body: Record<string, unknown>) => (responses.shift() ?? (() => choice("没有更多脚本")))(body);
}

const athlete = "b94ccbc1-f3bd-4135-a9b4-5657674622ed";

function activityFixture(labelId: string): Activity {
  return {
    userId: athlete,
    labelId,
    name: "马配 5km",
    sportName: "跑步",
    date: new Date("2026-12-05T23:10:00Z"),
    shanghaiDay: "2026-12-06",
    distanceM: 5120,
    durationS: 1500,
    avgPaceSKm: 293,
    bestKmPace: 288,
    maxPace: 270,
    avgHr: 158,
    maxHr: 172,
    avgCadence: 176,
    maxCadence: 181,
    avgPower: null,
    maxPower: null,
    avgStepLenCm: null,
    ascentM: 0,
    descentM: 0,
    strideDose: 120,
    strideSessionClass: "quality",
    temperature: null,
    humidity: null,
    feelsLike: null,
    windSpeed: null,
    sportNote: null,
    sport: "run_outdoor",
    feel: null,
    feelNote: null,
    verticalOscillationMm: null,
    groundContactTimeMs: null,
    verticalRatioPct: null,
    pauses: null,
    provider: "coros",
    laps: [],
    kilometerSplits: [],
  };
}

interface FakeGatewayStore {
  store: DataProvider;
  calls: Array<SkillPackCall & { owner: string | undefined }>;
}

function fakeGatewayStore(behaviour: { activity?: Activity | null | "fail"; summaryCount?: number; baseline?: "fail" } = {}): FakeGatewayStore {
  const calls: FakeGatewayStore["calls"] = [];
  const record = (tool_id: string, outcome: SkillPackCallOutcome, call_id?: string) => {
    const call = { tool_id, tool_version: 1, outcome, ...(call_id ? { call_id } : {}) };
    calls.push({ ...call, owner: currentSkillPack()?.snapshot.skill_id });
    currentSkillPack()?.record(call);
  };
  const store = {
    async getActivityDetail(_user: string, labelId: string) {
      if (behaviour.activity === "fail") {
        record("get_activity_details", "failed");
        throw new Error("Gateway tool get_activity_details failed (502, upstream_error)");
      }
      record("get_activity_details", behaviour.activity === null ? "empty" : "ok", `detail-${labelId}`);
      return behaviour.activity === null ? null : activityFixture(labelId);
    },
    async getActivitySummariesByDateRange(_user: string, _from: string, _to: string) {
      record("get_activities_by_date_range", "ok", "list");
      return Array.from({ length: behaviour.summaryCount ?? 0 }, (_, index) => activityFixture(`A${index + 1}`));
    },
    async getDailyTrainingLoadByDateRange() {
      record("get_daily_training_load", "ok", "load");
      return [];
    },
    async getDailyRecoveryByDateRange() {
      record("get_daily_recovery", "ok", "recovery");
      return [{ date: "2026-12-11", rhr: 48, hrv: 42 }];
    },
    async getVendorHrvBaseline() {
      if (behaviour.baseline === "fail") {
        record("get_vendor_hrv_baseline", "failed");
        throw new Error("Gateway tool get_vendor_hrv_baseline failed (502, upstream_error)");
      }
      record("get_vendor_hrv_baseline", "ok", "baseline");
      return { date: "2026-12-11", low: 26, high: 32, provider: "coros" };
    },
    async getSyncCoverage() {
      record("get_sync_coverage", "empty", "coverage");
      return null;
    },
  } as unknown as DataProvider;
  return { store, calls };
}

const activeRunReview = { skill_id: "run-review", version: 1, digest: "a".repeat(64) };
const turnConfig = {
  context: { userId: athlete, asof: "2026-12-12", threadId: `${athlete}:coach:s1` },
  configurable: { thread_id: `${athlete}:coach:s1`, client_turn_id: "turn-2" },
  metadata: { client_turn_id: "turn-2", skill_binding: binding },
};

function packNode(
  spy: Awaited<ReturnType<typeof startLlmSpy>>,
  gateway: FakeGatewayStore,
  reader = readRunReview,
  options: { feelWriter?: ActivityFeelWriter; packGateway?: PackToolGateway } = {},
) {
  const plainQa: GraphNode<typeof AgentsState> = async () => ({ messages: [new AIMessage("普通问答")] });
  const node = makeSkillPackQaNode({
    runtime: getSkillPackAgent(gateway.store, spy.modelConfig, options),
    plainQa,
    project: projectQaReply,
    reader: { read: reader },
  });
  return async (messages: BaseMessage[], activeSkill: unknown = activeRunReview) => {
    const result = (await node({ messages, activeSkill } as never, turnConfig as never)) as unknown as
      | { update: { messages: BaseMessage[] }; goto: unknown }
      | { messages: BaseMessage[] };
    const delta = "update" in result ? result.update.messages : result.messages;
    return { goto: "update" in result ? result.goto : undefined, messages: [...messages, ...delta] };
  };
}

const priorTurn = [
  new HumanMessage(question("上周跑得怎么样")),
  new AIMessage({ content: "", tool_calls: [{ id: "old-call", name: "get_activity_details", args: { labelId: "OLD" }, type: "tool_call" }] }),
  new ToolMessage({ tool_call_id: "old-call", name: "get_activity_details", content: '{"activity":{"labelId":"OLD","avgHr":99}}' }),
  new AIMessage("上周整体节奏平稳。"),
];

function offeredTools(body: Record<string, unknown>): string[] {
  return (body.tools as Array<{ function: { name: string } }>).map((entry) => entry.function.name).sort();
}

function wireMessages(body: Record<string, unknown>): Array<{ role: string; content: unknown }> {
  return body.messages as Array<{ role: string; content: unknown }>;
}

function systemText(body: Record<string, unknown>): string {
  const content = wireMessages(body)[0]?.content;
  if (typeof content === "string") return content;
  return (content as Array<{ text: string }>).map((block) => block.text).join("\n");
}

test("the QA prompt gives explicit commands for this week and next week", () => {
  assert.match(QA_SUBAGENT_PROMPT, /帮我生成本周的课表/);
  assert.match(QA_SUBAGENT_PROMPT, /帮我生成下周的课表/);
  assert.equal(createHash("sha256").update(QA_SUBAGENT_PROMPT).digest("hex"), "8914ba00910bd8f462abbb21dc2093669ca64a36df5b6c2e48ae08474030fcd0");
});

test("a skill pack turn offers only the pack's read tools, sees completed turns and re-reads evidence this turn", async () => {
  const spy = await startLlmSpy(
    scripted(
      () => toolCall("get_activity_details", { labelId: "A1" }),
      () => choice("这堂马配课完成质量不错。"),
    ),
  );
  const gateway = fakeGatewayStore();
  try {
    const run = packNode(spy, gateway);
    const { messages, goto } = await run([...priorTurn, new HumanMessage(question("复盘上周日那跑"))]);
    assert.deepEqual(goto, [END]);
    assert.deepEqual(
      messages.slice(priorTurn.length + 1).map((message) => message.getType()),
      ["ai", "tool", "ai"],
    );

    assert.equal(spy.bodies.length, 2);
    assert.deepEqual(offeredTools(spy.bodies[0] ?? {}), [
      "ask_athlete",
      "get_activities_by_date_range",
      "get_activity_details",
      "get_sync_coverage",
      "handoff_race_strategy",
    ]);
    const system = systemText(spy.bodies[0] ?? {});
    assert.ok(system.includes("先定位活动，再读详情。"), "the pack guidance is loaded");
    assert.ok(system.includes("【必需证据】作答前必须用本轮工具取得：get_activity_details"));
    assert.ok(system.includes("今天是 2026-12-12"));
    assert.ok(!system.includes("analyze-activity"), "built-in skills stay out of a pack turn");

    const visible = wireMessages(spy.bodies[0] ?? {}).slice(1);
    assert.deepEqual(
      visible.map((message) => [message.role, typeof message.content === "string" ? message.content.slice(0, 12) : message.content]),
      [
        ["user", '{"timestamp"'],
        ["assistant", "上周整体节奏平稳。"],
        ["user", '{"timestamp"'],
      ],
      "earlier tool traffic never reaches the pack turn",
    );
    assert.equal(JSON.stringify(spy.bodies).includes('"OLD"'), false, "stale evidence is not offered as this turn's evidence");
  } finally {
    await spy.close();
  }
});

test("answering before the required evidence is fetched is corrected once, then refused", async () => {
  const spy = await startLlmSpy(
    scripted(
      () => choice("凭印象看跑得不错。"),
      () => choice("还是凭印象。"),
    ),
  );
  const gateway = fakeGatewayStore();
  try {
    const { messages } = await packNode(spy, gateway)([new HumanMessage(question("今天跑得怎么样"))]);
    assert.equal(spy.bodies.length, 2);
    assert.ok(systemText(spy.bodies[1] ?? {}).includes("【系统提醒】必需证据（get_activity_details）"));
    assert.equal(messages.at(-1)?.text, "这次没有取到活动详情，暂时无法据此判断，可以稍后再试。");
    assert.equal(messages.slice(1, -1).length, 0, "the refused drafts are not written to the conversation");
  } finally {
    await spy.close();
  }
});

test("a corrected model fetches the evidence and its answer is kept", async () => {
  const spy = await startLlmSpy(
    scripted(
      () => choice("先给结论。"),
      () => toolCall("get_activity_details", { labelId: "A1" }),
      () => choice("有证据的结论。"),
    ),
  );
  const gateway = fakeGatewayStore();
  try {
    const { messages } = await packNode(spy, gateway)([new HumanMessage(question("今天跑得怎么样"))]);
    assert.equal(messages.at(-1)?.text, "有证据的结论。");
    assert.deepEqual(
      gateway.calls.map((call) => call.outcome),
      ["ok"],
    );
  } finally {
    await spy.close();
  }
});

test("required evidence that keeps failing ends the turn with an unavailable notice", async () => {
  const spy = await startLlmSpy(
    scripted(
      () => toolCall("get_activity_details", { labelId: "A1" }, "c1"),
      () => toolCall("get_activity_details", { labelId: "A1" }, "c2"),
    ),
  );
  const gateway = fakeGatewayStore({ activity: "fail" });
  try {
    const { messages } = await packNode(spy, gateway)([new HumanMessage(question("今天跑得怎么样"))]);
    assert.equal(spy.bodies.length, 2, "no third model call once the evidence is unavailable");
    assert.equal(messages.at(-1)?.text, "这次没有取到活动详情，暂时无法据此判断，可以稍后再试。");
    assert.match(
      JSON.stringify(wireMessages(spy.bodies[1] ?? {}).filter((message) => message.role === "tool")),
      /get_activity_details failed \(502, upstream_error\)/,
      "the model sees which read failed and why",
    );
    assert.equal(
      messages.some((message) => message.text.includes("99")),
      false,
    );
  } finally {
    await spy.close();
  }
});

test("a model that gives up on a failed lookup is refused instead of answering", async () => {
  const spy = await startLlmSpy(
    scripted(
      () => toolCall("get_activity_details", { labelId: "A1" }),
      () => choice("暂时查不到，不过应该恢复得不错。"),
    ),
  );
  const gateway = fakeGatewayStore({ activity: "fail" });
  try {
    const { messages } = await packNode(spy, gateway)([new HumanMessage(question("今天跑得怎么样"))]);
    assert.equal(messages.at(-1)?.text, "这次没有取到活动详情，暂时无法据此判断，可以稍后再试。");
    assert.equal(spy.bodies.length, 2);
  } finally {
    await spy.close();
  }
});

test("a successful empty result is valid evidence", async () => {
  const spy = await startLlmSpy(
    scripted(
      () => toolCall("get_activity_details", { labelId: "missing" }),
      () => choice("没有找到这条活动。"),
    ),
  );
  const gateway = fakeGatewayStore({ activity: null });
  try {
    const { messages } = await packNode(spy, gateway)([new HumanMessage(question("复盘活动 missing"))]);
    assert.equal(messages.at(-1)?.text, "没有找到这条活动。");
    assert.deepEqual(
      gateway.calls.map((call) => call.outcome),
      ["empty"],
    );
  } finally {
    await spy.close();
  }
});

test("the turn asks the athlete when several candidates cannot be told apart", async () => {
  const spy = await startLlmSpy(
    scripted(
      () => toolCall("get_activities_by_date_range", { startDay: "2026-12-06", endDay: "2026-12-06" }),
      () => toolCall("ask_athlete", { message: "12月6日有两次跑步，你想复盘早上还是傍晚那次？" }, "ask"),
    ),
  );
  const gateway = fakeGatewayStore({ summaryCount: 2 });
  try {
    const { messages } = await packNode(spy, gateway)([new HumanMessage(question("复盘12月6日那跑"))]);
    assert.equal(messages.at(-1)?.text, "12月6日有两次跑步，你想复盘早上还是傍晚那次？");
    assert.equal(messages.filter(isToolMessage).length, 1, "asking the athlete leaves no tool result behind");
    const locatorResult = messages.find((message) => message.getType() === "tool");
    const payload = JSON.parse(String(locatorResult?.content));
    assert.deepEqual(
      payload.activities.map((row: { labelId: string; isRunning: boolean; distanceKm: number }) => [row.labelId, row.isRunning, row.distanceKm]),
      [
        ["A1", true, 5.1],
        ["A2", true, 5.1],
      ],
    );
    assert.equal(JSON.stringify(payload).includes("laps"), false);
  } finally {
    await spy.close();
  }
});

const trainingStatusSnapshot = skillSnapshot({
  skill_id: "training-status",
  name: "训练状态与恢复分析",
  required_evidence: ["get_daily_training_load"],
  dependencies: [
    { tool_id: "get_daily_training_load", version: 1, required: true, available: true, access: "read" },
    { tool_id: "get_daily_recovery", version: 1, required: true, available: true, access: "read" },
    { tool_id: "get_vendor_hrv_baseline", version: 1, required: true, available: true, access: "read" },
    { tool_id: "get_sync_coverage", version: 1, required: false, available: true, access: "read" },
  ],
});
const readTrainingStatus = async (id: string, version: number) => (id === "training-status" ? trainingStatusSnapshot : readRunReview(id, version));
const activeTrainingStatus = { skill_id: "training-status", version: 1, digest: "a".repeat(64) };

test("a question about training load only is answered from the load evidence alone", async () => {
  const spy = await startLlmSpy(
    scripted(
      () => toolCall("get_daily_training_load", { startDay: "2026-11-14" }),
      () => choice("最近四周负荷平稳。"),
    ),
  );
  const gateway = fakeGatewayStore();
  try {
    const { messages } = await packNode(spy, gateway, readTrainingStatus)([new HumanMessage(question("最近训练负荷怎么样？"))], activeTrainingStatus);
    assert.equal(messages.at(-1)?.text, "最近四周负荷平稳。");
    assert.deepEqual(
      gateway.calls.map((call) => call.tool_id),
      ["get_daily_training_load"],
    );
  } finally {
    await spy.close();
  }
});

test("a recovery question whose HRV baseline keeps failing ends by naming that evidence", async () => {
  const spy = await startLlmSpy(
    scripted(
      () => toolCall("get_daily_training_load", { startDay: "2026-11-28" }),
      () => toolCall("get_recovery_status", {}),
      () => toolCall("get_recovery_status", {}),
    ),
  );
  const gateway = fakeGatewayStore({ baseline: "fail" });
  try {
    const { messages } = await packNode(spy, gateway, readTrainingStatus)([new HumanMessage(question("最近恢复怎么样？"))], activeTrainingStatus);
    assert.equal(spy.bodies.length, 3);
    assert.equal(messages.at(-1)?.text, "这次没有取到厂商 HRV 基线，暂时无法据此判断，可以稍后再试。");
    assert.deepEqual(
      gateway.calls.map((call) => `${call.tool_id}:${call.outcome}`),
      ["get_daily_training_load:ok", "get_daily_recovery:ok", "get_vendor_hrv_baseline:failed", "get_daily_recovery:ok", "get_vendor_hrv_baseline:failed"],
    );
  } finally {
    await spy.close();
  }
});

test("the recovery pack re-reads recovery and load through the pack's composite tool", async () => {
  const spy = await startLlmSpy(
    scripted(
      () => toolCall("get_daily_training_load", { startDay: "2026-11-28" }),
      () => toolCall("get_recovery_status", {}),
      () => choice("负荷不高，昨夜 HRV 在基线内。"),
    ),
  );
  const gateway = fakeGatewayStore();
  try {
    const { messages } = await packNode(
      spy,
      gateway,
      readTrainingStatus,
    )([...priorTurn, new HumanMessage(question("结合刚才那次跑，我恢复得怎么样？"))], activeTrainingStatus);
    assert.equal(messages.at(-1)?.text, "负荷不高，昨夜 HRV 在基线内。");
    assert.deepEqual(offeredTools(spy.bodies[0] ?? {}), [
      "ask_athlete",
      "get_daily_training_load",
      "get_recovery_status",
      "get_sync_coverage",
      "handoff_race_strategy",
    ]);
    assert.deepEqual(
      gateway.calls.map((call) => call.tool_id),
      ["get_daily_training_load", "get_daily_recovery", "get_vendor_hrv_baseline"],
    );
  } finally {
    await spy.close();
  }
});

test("a race strategy handoff raised inside a pack turn routes to the strategy node without demanding evidence", async () => {
  const spy = await startLlmSpy(scripted(() => toolCall("handoff_race_strategy", { action: "generate" }, "handoff")));
  const gateway = fakeGatewayStore();
  try {
    const node = makeSkillPackQaNode({
      runtime: getSkillPackAgent(gateway.store, spy.modelConfig),
      plainQa: async () => ({ messages: [new AIMessage("普通问答")] }),
      project: projectQaReply,
      reader: { read: readRunReview },
    });
    const history = [new HumanMessage(question("把刚才那趟的分段做成比赛策略"))];
    const result = (await node({ messages: history, activeSkill: activeRunReview } as never, turnConfig as never)) as unknown as {
      goto: unknown;
      update: Record<string, unknown>;
    };
    assert.deepEqual(result.goto, ["race_strategy"]);
    assert.deepEqual(result.update.intent, { intent: "race_strategy" });
    assert.equal(gateway.calls.length, 0, "a handoff needs no pack evidence");
    assert.equal(spy.bodies.length, 1);
  } finally {
    await spy.close();
  }
});

const recapSnapshot = skillSnapshot({
  skill_id: "training-recap",
  name: "训练小结",
  summary: "汇总一次跑步复盘和恢复分析",
  files: { "SKILL.md": "PARENT_GUIDE：先调用 run-review，再调用 training-status，最后汇总。" },
  references: [],
  required_evidence: [],
  dependencies: [],
  skill_dependencies: [
    { skill_id: "run-review", version: 1, digest: "a".repeat(64) },
    { skill_id: "training-status", version: 1, digest: "a".repeat(64) },
  ],
});
const reviewSnapshot = skillSnapshot({ files: { "SKILL.md": "REVIEW_GUIDE：定位并复盘一次跑步。" } });
const statusSnapshot = skillSnapshot({
  skill_id: "training-status",
  name: "训练状态与恢复分析",
  files: { "SKILL.md": "STATUS_GUIDE：读取负荷和恢复。" },
  required_evidence: ["get_daily_training_load", "get_daily_recovery"],
  dependencies: [
    { tool_id: "get_daily_training_load", version: 1, required: true, available: true, access: "read" },
    { tool_id: "get_daily_recovery", version: 1, required: true, available: true, access: "read" },
    { tool_id: "get_vendor_hrv_baseline", version: 1, required: true, available: true, access: "read" },
  ],
});
const readRecapChain = async (id: string) =>
  (({ "training-recap": recapSnapshot, "run-review": reviewSnapshot, "training-status": statusSnapshot }) as Record<string, SkillSnapshot>)[id] ??
  readRunReview(id, 1);
const activeRecap = { skill_id: "training-recap", version: 1, digest: "a".repeat(64) };

type PackStep = (body: Record<string, unknown>) => Record<string, unknown>;

function packScript(rules: Record<string, PackStep[]>): (body: Record<string, unknown>) => Record<string, unknown> {
  return (body) => {
    const marker = Object.keys(rules).find((key) => systemText(body).includes(key)) ?? "";
    const step = wireMessages(body).filter((message) => message.role === "tool").length;
    return (rules[marker]?.[step] ?? (() => choice(`没有更多脚本：${marker}`)))(body);
  };
}

const recapScript = packScript({
  PARENT_GUIDE: [
    () => toolCall("run-review", { question: "复盘最近一次跑步" }, "c-review"),
    () => toolCall("training-status", { question: "最近恢复怎么样" }, "c-status"),
    () => choice("小结：跑步完成质量好，恢复平稳。"),
  ],
  REVIEW_GUIDE: [
    () => toolCall("get_activities_by_date_range", { startDay: "2026-12-06" }, "r-list"),
    () => toolCall("get_activity_details", { labelId: "A1" }, "r-detail"),
    () => choice("跑步复盘：完成质量良好。"),
  ],
  STATUS_GUIDE: [
    () => toolCall("get_daily_training_load", { startDay: "2026-11-28" }, "s-load"),
    () => toolCall("get_recovery_status", {}, "s-recovery"),
    () => choice("训练状态：负荷平稳，恢复正常。"),
  ],
});

const packRequests = (spy: Awaited<ReturnType<typeof startLlmSpy>>, marker: string) => spy.bodies.filter((body) => systemText(body).includes(marker));

function toolResultFor(messages: BaseMessage[], id: string): Record<string, unknown> {
  const result = messages.find((message) => isToolMessage(message) && message.tool_call_id === id);
  assert.ok(result, `tool result ${id} exists`);
  return JSON.parse(String(result.content)) as Record<string, unknown>;
}

test("a parent pack turn runs its sub packs on demand, pins their versions and aggregates one reply with a structured result", async () => {
  const spy = await startLlmSpy(recapScript);
  const gateway = fakeGatewayStore({ summaryCount: 1 });
  try {
    const run = packNode(spy, gateway, readRecapChain);
    const { messages, goto } = await run([...priorTurn, new HumanMessage(question("复盘最近一次跑步，再说说恢复"))], activeRecap);
    assert.deepEqual(goto, [END]);
    assert.equal(messages.at(-1)?.text, "小结：跑步完成质量好，恢复平稳。");
    assert.deepEqual(
      messages.slice(priorTurn.length + 1).map((message) => message.getType()),
      ["ai", "tool", "ai", "tool", "ai"],
      "sub pack conversations stay inside tool results",
    );
    assert.deepEqual(toolResultFor(messages, "c-review"), {
      skill_id: "run-review",
      version: 1,
      digest: "a".repeat(64),
      outcome: "ok",
      reply: "跑步复盘：完成质量良好。",
      evidence: [{ tool_id: "get_activity_details", version: 1, status: "satisfied", call_id: "detail-A1" }],
    });
    assert.deepEqual(toolResultFor(messages, "c-status"), {
      skill_id: "training-status",
      version: 1,
      digest: "a".repeat(64),
      outcome: "ok",
      reply: "训练状态：负荷平稳，恢复正常。",
      evidence: [
        { tool_id: "get_daily_training_load", version: 1, status: "satisfied", call_id: "load" },
        { tool_id: "get_daily_recovery", version: 1, status: "satisfied", call_id: "recovery" },
      ],
    });

    assert.deepEqual(
      gateway.calls.map((call) => `${call.owner}:${call.tool_id}`),
      [
        "run-review:get_activities_by_date_range",
        "run-review:get_activity_details",
        "training-status:get_daily_training_load",
        "training-status:get_daily_recovery",
        "training-status:get_vendor_hrv_baseline",
      ],
      "each read is attributed to the pack that made it",
    );

    assert.deepEqual(offeredTools(packRequests(spy, "PARENT_GUIDE")[0] ?? {}), ["ask_athlete", "handoff_race_strategy", "run-review", "training-status"]);
    assert.deepEqual(offeredTools(packRequests(spy, "REVIEW_GUIDE")[0] ?? {}), [
      "ask_athlete",
      "get_activities_by_date_range",
      "get_activity_details",
      "get_sync_coverage",
    ]);
    assert.deepEqual(
      packRequests(spy, "REVIEW_GUIDE")[0] === undefined ? [] : wireMessages(packRequests(spy, "REVIEW_GUIDE")[0] ?? {}).map((message) => message.role),
      ["system", "user"],
      "a sub pack only sees the question its parent passed",
    );
    assert.ok(String(wireMessages(packRequests(spy, "REVIEW_GUIDE")[0] ?? {})[1]?.content).startsWith("复盘最近一次跑步"));

    const card = messages.at(-1)?.additional_kwargs.card as { $type: string; data: { packs: unknown[] } };
    assert.equal(card.$type, "skill-pack-results");
    assert.deepEqual(
      card.data.packs.map((pack) => (pack as { path: string[]; outcome: string }).path.join(" > ")),
      ["training-recap", "training-recap > run-review", "training-recap > training-status"],
    );
    SkillPackResultsSchema.parse(card.data);
  } finally {
    await spy.close();
  }
});

test("a failed child contract lookup stops the parent and suppresses cards", async () => {
  const spy = await startLlmSpy(packScript({ PARENT_GUIDE: [() => toolCall("run-review", { question: "复盘" }, "c-review"), () => choice("错误成功")] }));
  const reader = async (id: string): Promise<SkillSnapshot> =>
    id === "run-review"
      ? {
          ...reviewSnapshot,
          required_evidence: ["get_daily_recovery"],
          dependencies: [{ tool_id: "get_daily_recovery", version: 1, required: true, available: true, access: "read" }],
        }
      : readRecapChain(id);
  const packGateway: PackToolGateway = {
    contracts: async () => {
      throw new Error("contract lookup failed");
    },
    call: async () => [],
  };
  try {
    const { messages } = await packNode(spy, fakeGatewayStore(), reader, { packGateway })([new HumanMessage(question("复盘最近一次跑步"))], activeRecap);
    assert.equal(packRequests(spy, "PARENT_GUIDE").length, 1);
    assert.equal(toolResultFor(messages, "c-review").outcome, "evidence_incomplete");
    assert.equal(messages.at(-1)?.additional_kwargs.card, undefined);
  } finally {
    await spy.close();
  }
});

test("a sub pack that cannot get its required evidence ends the turn naming it, without another parent answer", async () => {
  const failing = fakeGatewayStore({ activity: "fail" });
  const spy = await startLlmSpy(
    packScript({
      PARENT_GUIDE: [() => toolCall("run-review", { question: "复盘最近一次跑步" }, "c-review")],
      REVIEW_GUIDE: [() => toolCall("get_activity_details", { labelId: "A1" }, "r-1"), () => toolCall("get_activity_details", { labelId: "A1" }, "r-2")],
    }),
  );
  try {
    const { messages } = await packNode(spy, failing, readRecapChain)([new HumanMessage(question("复盘最近一次跑步"))], activeRecap);
    assert.equal(messages.at(-1)?.text, "这次没有取到活动详情，暂时无法据此判断，可以稍后再试。");
    assert.equal(packRequests(spy, "PARENT_GUIDE").length, 1, "the parent is not asked to answer on top of a failed sub pack");
    assert.equal(toolResultFor(messages, "c-review").outcome, "evidence_incomplete");
    assert.equal(messages.at(-1)?.additional_kwargs.card, undefined);
  } finally {
    await spy.close();
  }
});

test("a question raised inside a sub pack becomes the turn's reply", async () => {
  const spy = await startLlmSpy(
    packScript({
      PARENT_GUIDE: [() => toolCall("run-review", { question: "复盘 12 月 6 日那次跑步" }, "c-review")],
      REVIEW_GUIDE: [() => toolCall("ask_athlete", { message: "12 月 6 日有两次跑步，你想复盘哪一次？" }, "ask")],
    }),
  );
  try {
    const { messages } = await packNode(
      spy,
      fakeGatewayStore({ summaryCount: 2 }),
      readRecapChain,
    )([new HumanMessage(question("复盘 12 月 6 日那次跑步"))], activeRecap);
    assert.equal(messages.at(-1)?.text, "12 月 6 日有两次跑步，你想复盘哪一次？");
    assert.equal(packRequests(spy, "PARENT_GUIDE").length, 1);
  } finally {
    await spy.close();
  }
});

test("a parent whose pinned sub pack no longer matches its digest stays on the regular QA agent", async () => {
  const spy = await startLlmSpy(recapScript);
  const gateway = fakeGatewayStore();
  try {
    const changed = async (id: string) => (id === "run-review" ? skillSnapshot({ digest: "c".repeat(64) }) : readRecapChain(id));
    const { messages } = await packNode(spy, gateway, changed)([new HumanMessage(question("复盘最近一次跑步"))], activeRecap);
    assert.equal(messages.at(-1)?.text, "普通问答");
    assert.equal(spy.bodies.length, 0);
  } finally {
    await spy.close();
  }
});

test("pack tools without a Coach adapter are offered straight from their published Gateway contract", async () => {
  const rawSnapshot = skillSnapshot({
    skill_id: "raw-recovery",
    name: "原始恢复",
    summary: "直接读取恢复日序列",
    files: { "SKILL.md": "RAW_GUIDE：查询最近 14 天的恢复日序列。" },
    references: [],
    required_evidence: ["get_daily_recovery"],
    dependencies: [{ tool_id: "get_daily_recovery", version: 1, required: true, available: true, access: "read" }],
  });
  const spy = await startLlmSpy(
    packScript({
      RAW_GUIDE: [() => toolCall("get_daily_recovery", { dateFrom: "2026-11-29", dateTo: "2026-12-12" }, "raw-1"), () => choice("最近 14 天有 6 天恢复数据。")],
    }),
  );
  const calls: Array<{ tool: string; input: unknown; owner: string | undefined }> = [];
  const packGateway: PackToolGateway = {
    contracts: async (pins) =>
      pins.map((pin) => ({
        tool_id: pin.tool_id,
        version: pin.version,
        description: "恢复日序列",
        input_schema: { type: "object", properties: { dateFrom: { type: "string" }, dateTo: { type: "string" } }, required: ["dateFrom", "dateTo"] },
      })),
    call: async (tool, input) => {
      calls.push({ tool, input, owner: currentSkillPack()?.snapshot.skill_id });
      currentSkillPack()?.record({ tool_id: tool, tool_version: 1, call_id: "raw-call", outcome: "ok" });
      return [{ date: "2026-12-11", rhr: 48, hrv: 42 }];
    },
  };
  try {
    const { messages } = await packNode(spy, fakeGatewayStore(), async () => rawSnapshot, { packGateway })([new HumanMessage(question("最近恢复怎么样"))], {
      skill_id: "raw-recovery",
      version: 1,
      digest: "a".repeat(64),
    });
    assert.equal(messages.at(-1)?.text, "最近 14 天有 6 天恢复数据。");
    assert.deepEqual(calls, [{ tool: "get_daily_recovery", input: { dateFrom: "2026-11-29", dateTo: "2026-12-12" }, owner: "raw-recovery" }]);
    const rawRequest = packRequests(spy, "RAW_GUIDE")[0] ?? {};
    const offered = (rawRequest.tools as Array<{ function: { name: string; description: string; parameters: unknown } }>).find(
      (entry) => entry.function.name === "get_daily_recovery",
    );
    assert.equal(offered?.function.description, "恢复日序列");
    assert.deepEqual(offered?.function.parameters, {
      type: "object",
      properties: { dateFrom: { type: "string" }, dateTo: { type: "string" } },
      required: ["dateFrom", "dateTo"],
    });
    assert.equal(offeredTools(packRequests(spy, "RAW_GUIDE")[0] ?? {}).includes("get_recovery_status"), false);
  } finally {
    await spy.close();
  }
});

test("a pack that keeps calling tools past the round limit ends with a notice instead of looping", async () => {
  const spy = await startLlmSpy(scripted(...Array.from({ length: 40 }, (_, index) => () => toolCall("get_sync_coverage", {}, `loop-${index}`))));
  try {
    const { messages } = await packNode(spy, fakeGatewayStore())([new HumanMessage(question("今天跑得怎么样"))], activeRunReview);
    assert.equal(messages.at(-1)?.text, "这次查询次数过多，还没有完成分析，可以稍后再试。");
    assert.ok(spy.bodies.length <= 14);
  } finally {
    await spy.close();
  }
});

test("a turn without an active skill, or with a changed pack, stays on the regular QA agent", async () => {
  const spy = await startLlmSpy(scripted());
  const gateway = fakeGatewayStore();
  try {
    const run = packNode(spy, gateway, async (id, version) => skillSnapshot({ skill_id: id, version, digest: "c".repeat(64) }));
    assert.equal((await run([...priorTurn, new HumanMessage(question("什么是乳酸阈值跑"))], null)).messages.at(-1)?.text, "普通问答");
    assert.equal((await run([new HumanMessage(question("今天跑得怎么样"))])).messages.at(-1)?.text, "普通问答");
    assert.equal(spy.bodies.length, 0);
  } finally {
    await spy.close();
  }
});

test("feel capture and the race strategy handoff stay available in a skill pack turn", async () => {
  const spy = await startLlmSpy(
    scripted(
      () => toolCall("get_activity_details", { labelId: "A1" }),
      () => toolCall("set_activity_feel", { labelId: "A1", feelNote: "后半程有点顶" }, "feel"),
      () => choice("体感和数据对得上。"),
    ),
  );
  const gateway = fakeGatewayStore();
  const feels: unknown[] = [];
  try {
    const run = packNode(spy, gateway, readRunReview, {
      feelWriter: {
        async setActivityFeelNote(...args: unknown[]) {
          feels.push(args);
        },
      } as unknown as ActivityFeelWriter,
    });
    const { messages } = await run([new HumanMessage(question("复盘那趟，体感是后半程有点顶"))]);
    assert.equal(messages.at(-1)?.text, "体感和数据对得上。");
    assert.ok(offeredTools(spy.bodies[0] ?? {}).includes("set_activity_feel"));
    assert.deepEqual(feels, [[athlete, "A1", "后半程有点顶"]]);
    assert.equal(
      gateway.calls.some((call) => call.tool_id === "set_activity_feel"),
      false,
      "feel capture is a Coach session write, not pack evidence",
    );
  } finally {
    await spy.close();
  }
});

test("repeating the same sub pack in one parent turn reuses its result and keeps the composed card valid", async () => {
  const spy = await startLlmSpy(
    packScript({
      PARENT_GUIDE: [
        () => toolCall("run-review", { question: "复盘最近一次跑步" }, "c-review-1"),
        () => toolCall("run-review", { question: "再看一次最近一次跑步" }, "c-review-2"),
        () => choice("小结：完成质量良好。"),
      ],
      REVIEW_GUIDE: [() => toolCall("get_activity_details", { labelId: "A1" }, "r-detail"), () => choice("跑步复盘：完成质量良好。")],
    }),
  );
  const gateway = fakeGatewayStore();
  try {
    const { messages } = await packNode(spy, gateway, readRecapChain)([new HumanMessage(question("给我一份训练小结"))], activeRecap);
    assert.equal(messages.at(-1)?.text, "小结：完成质量良好。");
    assert.equal(packRequests(spy, "REVIEW_GUIDE").length, 2, "the sub pack runs only once");
    assert.deepEqual(
      gateway.calls.map((call) => `${call.owner}:${call.tool_id}`),
      ["run-review:get_activity_details"],
    );
    const card = messages.at(-1)?.additional_kwargs.card as { $type: string; data: { packs: Array<{ path: string[] }> } };
    assert.equal(card.$type, "skill-pack-results");
    assert.deepEqual(
      card.data.packs.map((pack) => pack.path.join(" > ")),
      ["training-recap", "training-recap > run-review"],
    );
    SkillPackResultsSchema.parse(card.data);
  } finally {
    await spy.close();
  }
});

test("a sub pack failing a required tool outside required_evidence preserves that tool's name in the final notice", async () => {
  const failing = fakeGatewayStore();
  const listOnlySub = skillSnapshot({
    skill_id: "run-review",
    name: "跑步复盘",
    files: { "SKILL.md": "REVIEW_GUIDE：先查活动清单。" },
    required_evidence: [],
    dependencies: [{ tool_id: "get_activities_by_date_range", version: 1, required: true, available: true, access: "read" }],
  });
  failing.store.getActivitySummariesByDateRange = async () => {
    currentSkillPack()?.record({ tool_id: "get_activities_by_date_range", tool_version: 1, outcome: "failed" });
    throw new Error("Gateway tool get_activities_by_date_range failed (502, upstream_error)");
  };
  const spy = await startLlmSpy(
    packScript({
      PARENT_GUIDE: [() => toolCall("run-review", { question: "复盘最近一次跑步" }, "c-review")],
      REVIEW_GUIDE: [
        () => toolCall("get_activities_by_date_range", { startDay: "2026-12-06", endDay: "2026-12-06" }, "r-1"),
        () => toolCall("get_activities_by_date_range", { startDay: "2026-12-06", endDay: "2026-12-06" }, "r-2"),
      ],
    }),
  );
  try {
    const readCustom = async (id: string) => (id === "run-review" ? listOnlySub : readRecapChain(id));
    const { messages } = await packNode(spy, failing, readCustom)([new HumanMessage(question("复盘最近一次跑步"))], activeRecap);
    assert.equal(messages.at(-1)?.text, "这次没有取到活动清单，暂时无法据此判断，可以稍后再试。");
    assert.equal(messages.at(-1)?.additional_kwargs.card, undefined);
  } finally {
    await spy.close();
  }
});

test("a single run-review pack declaring output_cards assembles a verified run-review card from tool output", async () => {
  const gateway = fakeGatewayStore();
  gateway.store.getActivityDetail = async () => {
    currentSkillPack()?.record(
      {
        tool_id: "get_activity_details",
        tool_version: 1,
        call_id: "call-act-42",
        outcome: "ok",
      },
      {
        coach: {
          userId: athlete,
          labelId: "A42",
          name: "周三间歇课",
          sportName: "running",
          date: "2026-12-10T01:00:00Z",
          distanceM: 10200,
          durationS: 3060,
          avgPaceSKm: 300,
          avgHr: 162,
          maxHr: 178,
          avgCadence: 184,
          ascentM: 18,
          strideDose: 92,
          laps: [
            { lapIndex: 1, lapType: "work", distanceM: 1000, durationS: 245, avgPace: 245, avgHr: 172 },
            { lapIndex: 2, lapType: "recovery", distanceM: 400, durationS: 150, avgPace: 375, avgHr: 146 },
            { lapIndex: 3, lapType: "work", distanceM: 1000, durationS: 242, avgPace: 242, avgHr: 175 },
          ],
          kilometerSplits: [],
        },
      },
    );
    return {
      userId: athlete,
      labelId: "A42",
      name: "周三间歇课",
      sportName: "running",
      sport: "running",
      date: new Date("2026-12-10T01:00:00Z"),
      shanghaiDay: "2026-12-10",
      distanceM: 10200,
      durationS: 3060,
      avgPaceSKm: 300,
      bestKmPace: 242,
      maxPace: 242,
      avgHr: 162,
      maxHr: 178,
      avgCadence: 184,
      maxCadence: 192,
      avgPower: null,
      maxPower: null,
      avgStepLenCm: null,
      ascentM: 18,
      descentM: 18,
      strideDose: 92,
      strideSessionClass: null,
      temperature: null,
      humidity: null,
      feelsLike: null,
      windSpeed: null,
      sportNote: null,
      feel: null,
      feelNote: null,
      verticalOscillationMm: null,
      groundContactTimeMs: null,
      verticalRatioPct: null,
      pauses: null,
      provider: "coros",
      laps: [],
      kilometerSplits: [],
    };
  };
  const spy = await startLlmSpy(
    scripted(
      () => toolCall("get_activity_details", { labelId: "A42" }, "c1"),
      () => choice("间歇完成稳定，两段主课配速控制在 4:05 以内。"),
    ),
  );
  const reviewWithCard = skillSnapshot({ output_cards: ["run-review"] });
  try {
    const { messages } = await packNode(spy, gateway, async () => reviewWithCard)([new HumanMessage(question("复盘 A42"))], activeRunReview);
    const card = messages.at(-1)?.additional_kwargs.card as {
      $type: string;
      data: {
        schema_version: number;
        activity: { label_id: string; distance_km: number; avg_hr: number };
        segments: Array<{ kind: string; pace_s_km: number }>;
        evidence: Array<{ tool_id: string; call_id: string }>;
      };
    };
    assert.equal(card.$type, "run-review");
    assert.equal(card.data.schema_version, 1);
    assert.equal(card.data.activity.label_id, "A42");
    assert.equal(card.data.activity.distance_km, 10.2);
    assert.equal(card.data.activity.avg_hr, 162);
    assert.deepEqual(
      card.data.segments.map((s) => s.kind),
      ["work", "recovery", "work"],
    );
    assert.equal(card.data.evidence[0]?.call_id, "call-act-42");
  } finally {
    await spy.close();
  }
});

test("a training-status pack declaring output_cards includes only queried sections and preserves null gaps", async () => {
  const gateway = fakeGatewayStore();
  gateway.store.getDailyTrainingLoadByDateRange = async () => {
    const rows = [
      { date: "2026-12-09", trainingDose: 80, acuteLoad: 64, chronicLoad: 58, form: -6, loadRatio: 1.1, coverageStatus: "complete" },
      { date: "2026-12-10", trainingDose: 0, acuteLoad: null, chronicLoad: null, form: null, loadRatio: null, coverageStatus: "unknown" },
      { date: "2026-12-11", trainingDose: 45, acuteLoad: 62, chronicLoad: 58, form: -4, loadRatio: 1.07, coverageStatus: "complete" },
    ];
    currentSkillPack()?.record({ tool_id: "get_daily_training_load", tool_version: 1, call_id: "call-load-9", outcome: "ok" }, rows);
    return rows;
  };
  const spy = await startLlmSpy(
    scripted(
      () => toolCall("get_daily_training_load", { startDay: "2026-12-09", endDay: "2026-12-11" }, "c1"),
      () => choice("近期训练负荷整体可控，12 月 10 日存在一天缺测。"),
    ),
  );
  const statusPack = skillSnapshot({
    skill_id: "training-status",
    name: "训练状态",
    files: { "SKILL.md": "读取负荷并分析。" },
    required_evidence: ["get_daily_training_load"],
    output_cards: ["training-status"],
    dependencies: [
      { tool_id: "get_daily_training_load", version: 1, required: true, available: true, access: "read" },
      { tool_id: "get_daily_recovery", version: 1, required: true, available: true, access: "read" },
      { tool_id: "get_vendor_hrv_baseline", version: 1, required: true, available: true, access: "read" },
    ],
  });
  try {
    const { messages } = await packNode(
      spy,
      gateway,
      async () => statusPack,
    )([new HumanMessage(question("最近负荷怎么样"))], {
      skill_id: "training-status",
      version: 1,
      digest: "a".repeat(64),
    });
    const card = messages.at(-1)?.additional_kwargs.card as {
      $type: string;
      data: {
        load?: { available: boolean; data_through: string; series: Array<{ date: string; acute_load: number | null }> };
        recovery?: unknown;
        missing_notes: string[];
        evidence: Array<{ tool_id: string; call_id: string }>;
      };
    };
    assert.equal(card.$type, "training-status");
    assert.equal(card.data.recovery, undefined, "recovery was not queried this turn");
    assert.equal(card.data.load?.available, true);
    assert.equal(card.data.load?.data_through, "2026-12-11");
    assert.equal(card.data.load?.series[1]?.acute_load, null, "unknown coverage stays null");
    assert.ok(card.data.missing_notes.some((note) => note.includes("1 天缺测")));
    assert.equal(card.data.evidence[0]?.call_id, "call-load-9");
  } finally {
    await spy.close();
  }
});
