import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import test from "node:test";
import { AIMessage, HumanMessage, ToolMessage } from "@langchain/core/messages";
import { END, START, StateGraph } from "@langchain/langgraph";
import type { CoachAgentConfig } from "../config/config.js";
import type { DataProvider } from "../data/dataProvider.js";
import { getAgentNode } from "./agents.js";
import { createCoachAgent } from "./coachAgent.js";
import { createCoachCatalog, ToolTrialError } from "./coachCatalog.js";
import { bindManagedSkills, coachEntries } from "./managedSkills.js";
import { skillConversation } from "./messages.js";
import { ACTIVITY_FEEL_QUESTION, ACTIVITY_FEEL_REQUEST, canRecordActivityFeel, markActivityFeelQuestion, pendingActivityFeel } from "./qa/activityFeel.js";
import { AgentsState } from "./state.js";
import { outputSchemas } from "./toolContracts.js";

test("catalog validates its seeds and ties each published package to its existing entry", () => {
  const catalog = createCoachCatalog({} as DataProvider);
  const seeds = catalog.seeds();
  const bindings = Object.fromEntries(
    coachEntries.map(({ id }) => [
      id,
      seeds.filter((candidate) => catalog.skill(candidate).config.entry === id).map(({ id, version }) => ({ skill_id: id, version })),
    ]),
  );
  const release = { id: "initial", generation: "one", bindings, skills: seeds };
  const resolved = catalog.resolve(release);
  assert.deepEqual(
    resolved.qa?.map((skill) => skill.id),
    ["qa", "run-review", "recovery"],
  );
  assert.ok(resolved.qa?.[0]?.references["analyze-race.md"]);
  for (const { id } of coachEntries) assert.ok(resolved[id]?.length);
  assert.throws(() => catalog.resolve({ ...release, bindings: { ...bindings, race_strategy: [{ skill_id: "qa", version: "v1" }] } }), /入口/);
  const first = seeds[0];
  assert.ok(first);
  assert.throws(() => catalog.skill({ ...first, files: { ...first.files, "scripts/../wrong.py": "pass" } }), /文件路径/);
  assert.throws(() => catalog.skill({ ...first, files: { ...first.files, "config.yaml": "entry: qa\ntools: [unknown]" } }), /不可用/);
  assert.throws(
    () =>
      catalog.skill({ ...first, files: { ...first.files, "config.yaml": "entry: qa\ntools: [set_activity_feel]\nrequired_evidence: [set_activity_feel]" } }),
    /不能作为必需取证/,
  );
});

test("direct tools use existing provider for the allowed runner and validate both ends of the contract", async () => {
  const reads: string[] = [];
  const catalog = createCoachCatalog({
    getDailyRecoveryByDateRange: async (user: string) => {
      reads.push(user);
      return [];
    },
    getVendorHrvBaseline: async () => null,
    searchRaceCalendar: async () => ({ unexpected: "not an array" }),
  } as unknown as DataProvider);
  const context = { user_id: "athlete-1", as_of: "2026-12-10" };
  const run = (id: string, args = {}) => catalog.trial(id, "v1", args, context);
  assert.deepEqual(await run("get_recovery_status"), { available: false, reason: "no_recovery_data", provenance: { source: "stride", vendor_derived: false } });
  assert.deepEqual(reads, ["athlete-1"]);
  await assert.rejects(run("get_recovery_status", { days: 99 }), (error) => error instanceof ToolTrialError && error.code === "invalid_input");
  await assert.rejects(run("search_race_calendar"), (error) => error instanceof ToolTrialError && error.code === "invalid_output");
  await assert.rejects(run("set_activity_feel"), (error) => error instanceof ToolTrialError && error.code === "not_trialable");
});

test("managed run review obtains the exact current activity and generates text with tools disabled", async (t) => {
  const key = "COACH_MANAGED_TEST_KEY";
  t.mock.method(globalThis, "fetch", async (_: unknown, options?: RequestInit) => {
    const request = JSON.parse(String(options?.body)) as { tools?: { function: { name: string } }[] };
    const names = request.tools?.map((tool) => tool.function.name) ?? [];
    const findsActivities = names.includes("get_activities_by_date_range");
    const ready = names.length > 0 ? "就绪" : "按本轮分段复盘";
    const message = findsActivities
      ? {
          role: "assistant",
          content: "",
          tool_calls: [{ id: "list", type: "function", function: { name: "get_activities_by_date_range", arguments: '{"startDay":"2026-12-09"}' } }],
        }
      : { role: "assistant", content: ready };
    return Response.json({
      id: randomUUID(),
      object: "chat.completion",
      created: 1,
      model: "test",
      choices: [{ index: 0, finish_reason: findsActivities ? "tool_calls" : "stop", message }],
    });
  });
  process.env[key] = "test";
  t.after(() => {
    delete process.env[key];
  });
  const config = {
    agents: [{ name: "qa", model: "test" }],
    models: [{ name: "test", model: "test", endpoint: "http://127.0.0.1:2", api_key_env: key, api_kind: "chat-completions", max_tokens: 100, timeout_s: 5 }],
  } as CoachAgentConfig;
  const calls: string[] = [];
  const store = {
    getSyncCoverage: async () => null,
    getActivitySummariesByDateRange: async () => ["one", "two", "bike"].map((labelId) => ({ labelId, sport: labelId === "bike" ? "cycling" : "running" })),
    getActivityDetail: async (_: string, labelId: string) => {
      calls.push(labelId);
      return { labelId, sport: labelId === "bike" ? "cycling" : "running" };
    },
  } as unknown as DataProvider;
  const catalog = createCoachCatalog(store);
  const seed = catalog.seeds().find((pkg) => pkg.id === "run-review");
  assert.ok(seed);
  const skill = catalog.skill(seed);
  const graph = new StateGraph(AgentsState)
    .addNode("qa", getAgentNode("qa", config, store, undefined, undefined, skill), { ends: ["race_strategy", END] })
    .addNode("race_strategy", () => ({}))
    .addEdge(START, "qa")
    .addEdge("race_strategy", END)
    .compile();
  const invoke = (message: string) =>
    graph.invoke(
      { userId: "a", messages: [new HumanMessage(JSON.stringify({ message, timestamp: "2026-12-10T08:00:00+08:00" }))] },
      { context: { userId: "a", asof: "2026-12-10" } },
    );
  const answered = await invoke("活动编号 two");
  assert.deepEqual(calls, ["one", "two", "bike", "two"]);
  assert.equal(answered.messages.at(-1)?.text, "按本轮分段复盘");
  const ambiguous = await invoke("昨天的间歇跑");
  assert.match(ambiguous.messages.at(-1)?.text ?? "", /查到多条活动/);
  assert.deepEqual(calls, ["one", "two", "bike", "two", "one", "two", "bike"]);
});

test("managed routing and later skills only receive dialogue while preserving stored replies and race card behavior", async (t) => {
  const key = "COACH_MANAGED_HISTORY_TEST_KEY";
  const previousKey = process.env[key];
  process.env[key] = "test";
  t.after(() => {
    if (previousKey === undefined) delete process.env[key];
    else process.env[key] = previousKey;
  });
  const wire: string[] = [];
  const toolReply = (name: string, args: Record<string, unknown>) => ({
    content: "",
    tool_calls: [{ id: randomUUID(), type: "function", function: { name, arguments: JSON.stringify(args) } }],
  });
  const replies = [
    { content: '{"intent":"master_plan"}' },
    { content: '{"disposition":"clarify","message":"报名的是哪场比赛？"}' },
    { content: '{"intent":"training_question"}' },
    toolReply("handoff_race_strategy", { action: "offer", refersToPreviousReply: true }),
    { content: '{"intent":"training_question"}' },
    toolReply("handoff_race_strategy", { action: "generate" }),
    toolReply("offer_race_strategy", { refersToPreviousReply: true }),
  ];
  t.mock.method(globalThis, "fetch", async (_: unknown, options?: RequestInit) => {
    wire.push(String(options?.body));
    const message = replies[wire.length - 1];
    assert.ok(message);
    return Response.json({
      id: randomUUID(), object: "chat.completion", created: 1, model: "test",
      choices: [{ index: 0, finish_reason: "tool_calls" in message ? "tool_calls" : "stop", message: { role: "assistant", ...message } }],
    });
  });
  const config = {
    agents: ["orchestrator", "qa", "master_plan", "race_strategy", "custom_workout", "workout_manage"].map((name) => ({ name, model: "test" })),
    models: [{ name: "test", model: "test", endpoint: "http://127.0.0.1:2", api_key_env: key, api_kind: "chat-completions", max_tokens: 500, timeout_s: 5 }],
  } as CoachAgentConfig;
  const store = {} as DataProvider;
  const catalog = createCoachCatalog(store);
  const seeds = catalog.seeds();
  const training = seeds.find((pkg) => pkg.id === "training");
  const qa = seeds.find((pkg) => pkg.id === "qa");
  assert.ok(training);
  const strategy = seeds.find((pkg) => pkg.id === "race-strategy");
  assert.ok(qa);
  assert.ok(strategy);
  const coach = await createCoachAgent(store, config, {
    managedSkills: { qa: [catalog.skill(qa)], training: [catalog.skill(training)], race_strategy: [catalog.skill(strategy)] },
  });
  const history = [
    new HumanMessage("请分析上周"),
    new AIMessage({ content: "", tool_calls: [{ id: "previous-tool", name: "read_coach_skill_reference", args: { path: "PRIVATE_REFERENCE_PATH" }, type: "tool_call" }] }),
    new ToolMessage({ content: "PRIVATE_TOOL_OUTPUT", name: "read_coach_skill_reference", tool_call_id: "previous-tool" }),
    new AIMessage({
      content: "这是上次公开的比赛策略。",
      additional_kwargs: { card: { $type: "race-strategy", data: { private: "PRIVATE_CARD_PAYLOAD" } }, private: "PRIVATE_ASSISTANT_META" },
    }),
  ];

  const invoke = (threadId: string, question: string) =>
    coach.invoke(
      { userId: "athlete", messages: [...history, new HumanMessage(question)] },
      { configurable: { thread_id: threadId }, context: { userId: "athlete", asof: "2026-12-10" } },
    );
  const planned = await invoke("private-history-training", "为我的下个赛季制定计划");
  assert.equal(planned.messages.at(-1)?.text, "报名的是哪场比赛？");
  assert.equal(planned.messages.filter((message) => message.text === "这是上次公开的比赛策略。").length, 1);
  assert.ok(planned.messages.some((message) => message.text === "PRIVATE_TOOL_OUTPUT"));
  const handoff = await invoke("private-history-race-card", "上一条策略在哪看？");
  assert.equal(handoff.messages.at(-1)?.text, "刚才的策略在上方，可以直接查看策略卡。");
  const continued = await invoke("private-history-race-handoff", "想了解这场比赛的策略");
  assert.equal(continued.messages.at(-1)?.text, "刚才的策略在上方，可以直接查看策略卡。");
  assert.equal(wire.length, 7);
  for (const request of wire) {
    assert.match(request, /这是上次公开的比赛策略。/);
    assert.doesNotMatch(request, /PRIVATE_/);
  }
});

test("feel writes require complete positive input tied to fresh evidence for the same run", () => {
  const athlete = (message: string) => new HumanMessage(JSON.stringify({ message }));
  const first = athlete("看看昨天那次跑步");
  const detail = (labelId: string, feelNote: string | null = null) => new ToolMessage({
    name: "get_activity_details", tool_call_id: labelId,
    content: JSON.stringify({ activity: { labelId, sport: "running", feel: null, feelNote } }),
  });
  const question = new AIMessage(ACTIVITY_FEEL_QUESTION);
  const marked = markActivityFeelQuestion([detail("run-1"), question], [first]).at(-1);
  assert.deepEqual(marked?.additional_kwargs[ACTIVITY_FEEL_REQUEST], { labelId: "run-1", acceptsReply: true });
  const base = [first, ...(marked ? [marked] : [])];
  const denied = [...base, athlete("前四组体感 6，但别给我记"), detail("run-1")];
  assert.equal(pendingActivityFeel(denied), undefined);
  assert.equal(canRecordActivityFeel(denied, { labelId: "run-1", feelNote: "前四组体感 6" }), false);
  const positive = "前四组体感 6，最后两组到了 8";
  const next = [...base, athlete(positive), detail("run-1")];
  const capture = pendingActivityFeel(next);
  assert.deepEqual(capture, { labelId: "run-1", note: positive });
  assert.equal(canRecordActivityFeel(next, { labelId: "run-1", feelNote: positive }, capture), true);
  assert.equal(canRecordActivityFeel(next, { labelId: "run-1", feelNote: "最后两组到了 8" }, capture), false);
  assert.equal(canRecordActivityFeel([...base, athlete(positive), detail("run-2")], { labelId: "run-2", feelNote: positive }, capture), false);
  assert.equal(canRecordActivityFeel([...base, athlete(positive), detail("run-1", "已记录")], { labelId: "run-1", feelNote: positive }, capture), false);
  assert.equal(pendingActivityFeel([first, athlete("7")]), undefined);
  assert.deepEqual(pendingActivityFeel([...base, athlete("7")]), { labelId: "run-1", note: "7" });
  const requested = "记录体感：最后两组有些累";
  assert.deepEqual(pendingActivityFeel([athlete(requested)]), { note: requested });
  const refusedOrUnsure = "不确定";
  assert.equal(pendingActivityFeel([...base, athlete(refusedOrUnsure)]), undefined);
  const honestDescription = "忘了喝水，后半段很累";
  assert.deepEqual(pendingActivityFeel([...base, athlete(honestDescription)]), { labelId: "run-1", note: honestDescription });
  const publicDialogue = skillConversation([...base, athlete("7")]);
  assert.equal(pendingActivityFeel(publicDialogue), undefined);
  const afterFailedRefusal = skillConversation([...base, athlete("不用记"), detail("run-1"), athlete("7")], { keepActivityFeelRequest: true });
  assert.equal(pendingActivityFeel(afterFailedRefusal), undefined);
  assert.deepEqual(pendingActivityFeel(skillConversation([...base, athlete("7")], { keepActivityFeelRequest: true })), { labelId: "run-1", note: "7" });
});

test("strength review output schema accepts recoverable scope responses without requiring data", () => {
  const schema = outputSchemas.get_strength_training_review;
  assert.ok(schema);
  assert.ok(schema.safeParse({ status: "scope_mismatch", expectedDay: "2026-12-10" }).success);
  assert.ok(schema.safeParse({ status: "scope_mismatch" }).success);
  assert.ok(schema.safeParse({ status: "invalid_range" }).success);
  assert.equal(schema.safeParse({ status: "found" }).success, false);
});

test("a lone specialty does not handle unmatched QA questions unless explicitly selected for preview", async (t) => {
  const key = "COACH_QA_SELECTION_TEST_KEY";
  const priorKey = process.env[key];
  process.env[key] = "test";
  t.after(() => {
    if (priorKey === undefined) delete process.env[key];
    else process.env[key] = priorKey;
  });
  let calls = 0;
  let selected: string | null = null;
  t.mock.method(globalThis, "fetch", async (_: unknown, options?: RequestInit) => {
    calls++;
    const content = JSON.stringify({ skill: selected });
    if (JSON.parse(String(options?.body)).stream) {
      const frame = { id: randomUUID(), object: "chat.completion.chunk", created: 1, model: "test" };
      return new Response(
        `data: ${JSON.stringify({ ...frame, choices: [{ index: 0, delta: { role: "assistant", content }, finish_reason: null }] })}\n\n` +
          `data: ${JSON.stringify({ ...frame, choices: [{ index: 0, delta: {}, finish_reason: "stop" }] })}\n\ndata: [DONE]\n\n`,
        { headers: { "content-type": "text/event-stream" } },
      );
    }
    return Response.json({
      id: randomUUID(), object: "chat.completion", created: 1, model: "test",
      choices: [{ index: 0, finish_reason: "stop", message: { role: "assistant", content } }],
    });
  });
  const catalog = createCoachCatalog({} as DataProvider);
  const recovery = catalog.seeds().find(({ id }) => id === "recovery");
  assert.ok(recovery);
  const managed = catalog.skill(recovery);
  const model = { name: "test", model: "test", endpoint: "http://127.0.0.1:2", api_key_env: key, api_kind: "chat-completions", max_tokens: 100, timeout_s: 5 } as const;
  const makeNode = () => () => ({ messages: [new AIMessage("执行了恢复专项")] });
  const graph = (explicit: boolean) =>
    new StateGraph(AgentsState)
      .addNode("qa", bindManagedSkills([managed], model, makeNode, undefined, explicit))
      .addEdge(START, "qa")
      .addEdge("qa", END)
      .compile();
  const input = () => ({ userId: "athlete", messages: [new HumanMessage("想了解训练")] });
  const run = (explicit: boolean) => graph(explicit).invoke(input());
  assert.match((await run(false)).messages.at(-1)?.text ?? "", /没能匹配/);
  selected = "recovery";
  assert.equal((await run(false)).messages.at(-1)?.text, "执行了恢复专项");
  assert.equal((await run(true)).messages.at(-1)?.text, "执行了恢复专项");
  assert.equal(calls, 2);
  const updates = await graph(false).stream(input(), { streamMode: "messages" });
  const texts: string[] = [];
  for await (const [message] of updates) texts.push(message.text);
  assert.deepEqual(texts, ["执行了恢复专项"]);
  assert.equal(calls, 3);
});
