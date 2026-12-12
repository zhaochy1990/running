import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import test from "node:test";
import { AIMessage, type BaseMessage, HumanMessage, isToolMessage, ToolMessage } from "@langchain/core/messages";
import { END, type GraphNode } from "@langchain/langgraph";
import type { ModelConfig } from "../config/config.js";
import type { Activity, DataProvider } from "../data/dataProvider.js";
import { ActiveSkillPack, currentSkillPack, runWithSkillPack, type SkillPackCall, type SkillPackCallOutcome } from "../skills-runtime/activePack.js";
import type { SkillSnapshot } from "../skills-runtime/trial.js";
import type { ActivityFeelWriter } from "../tools/feel.js";
import { projectQaReply } from "./agents.js";
import { getOrchestratorNode } from "./orchestrator.js";
import { QA_SUBAGENT_PROMPT } from "./qa/agent.js";
import { getSkillPackAgent, makeSkillPackQaNode } from "./qa/skillPackAgent.js";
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
  assert.deepEqual(pack.failedTools(), []);
  pack.record({ tool_id: "get_activity_details", tool_version: 1, outcome: "failed" });
  assert.deepEqual(pack.failedTools(), ["get_activity_details"]);

  pack.record({ tool_id: "get_activity_details", tool_version: 1, call_id: "call-2", outcome: "empty" });
  assert.deepEqual(pack.missingEvidence(), []);
  assert.deepEqual(pack.failedTools(), []);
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
  assert.deepEqual(pack.failedTools(), []);
  pack.record({ tool_id: "get_vendor_hrv_baseline", tool_version: 1, outcome: "failed" });
  assert.deepEqual(pack.failedTools(), ["get_vendor_hrv_baseline"]);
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

test("only published read-only packs whose required evidence a Coach tool can obtain are usable", () => {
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
  assert.equal(usableSkillPack(skillSnapshot({ required_evidence: ["get_master_plan"] })), false);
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
const binding = { version: "b".repeat(64), skills: [{ id: "run-review", version: 1 }] };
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
  calls: SkillPackCall[];
}

function fakeGatewayStore(behaviour: { activity?: Activity | null | "fail"; summaryCount?: number; baseline?: "fail" } = {}): FakeGatewayStore {
  const calls: SkillPackCall[] = [];
  const record = (tool_id: string, outcome: SkillPackCallOutcome, call_id?: string) => {
    const call = { tool_id, tool_version: 1, outcome, ...(call_id ? { call_id } : {}) };
    calls.push(call);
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
  options: { feelWriter?: ActivityFeelWriter } = {},
) {
  const plainQa: GraphNode<typeof AgentsState> = async () => ({ messages: [new AIMessage("普通问答")] });
  const node = makeSkillPackQaNode({
    packAgent: getSkillPackAgent(gateway.store, spy.modelConfig, options.feelWriter),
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

test("the QA prompt keeps its exact wording after its rules became shared blocks", () => {
  assert.equal(createHash("sha256").update(QA_SUBAGENT_PROMPT).digest("hex"), "03b91cf396664bc05bc1e84636dd9659e8602d79ae78ec8b10f6b210138a47ac");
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
      "read_skill_reference",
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
      "read_skill_reference",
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
      packAgent: getSkillPackAgent(gateway.store, spy.modelConfig),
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
