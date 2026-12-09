import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test, { type TestContext } from "node:test";
import { AIMessage, HumanMessage, ToolMessage } from "@langchain/core/messages";
import { END, START, StateGraph } from "@langchain/langgraph";
import type { ModelConfig } from "../config/config.js";
import type { DataProvider } from "../data/dataProvider.js";
import { skillConversation } from "./messages.js";
import { currentActivityDetail } from "./qa/activityEvidence.js";
import { makeSkillQaNode, pendingEvidence } from "./qa/skillAgent.js";
import { type ActiveSkill, openSkillCatalog, readSkillCatalog, skillSelectionPrompt } from "./qa/skillCatalog.js";
import { AgentsState } from "./state.js";

const runReview = {
  id: "run-review",
  references: [],
  when: "复盘昨天的间歇跑",
  instructions: "用圈数据复盘",
  tools: ["get_activity_details"],
  requiredEvidence: ["get_activity_details"],
};

test("sessions pin a coherent release and ignore incomplete publications", async (t) => {
  const dir = await mkdtemp(join(tmpdir(), "coach-skill-test-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const path = join(dir, "active.json");
  const publish = (version: string, skills: unknown[]) =>
    writeFile(path, JSON.stringify({ version, agents: { qa: skills.length ? ["run-review"] : [] }, skills }));
  await assert.rejects(openSkillCatalog(path));
  await publish("1", [runReview]);
  assert.deepEqual(await readSkillCatalog(path, "unassigned"), []);
  const read = await openSkillCatalog(path);
  const first = await read();
  assert.ok(first[0]);
  const selection = skillSelectionPrompt(first);
  assert.ok(selection.includes(runReview.when));
  assert.ok(!selection.includes(runReview.instructions));
  await publish("2", [{ ...runReview, instructions: "新提示", tools: [], requiredEvidence: [] }]);
  const next = await read();
  assert.ok(next[0]);
  assert.equal(next[0].instructions, "新提示");
  assert.deepEqual(next[0].tools, []);
  assert.equal(first[0].version, "1");
  assert.deepEqual(first[0].tools, ["get_activity_details"]);
  assert.notEqual(next[0].digest, first[0].digest);
  await writeFile(path, "{");
  assert.deepEqual(await read(), next);
  await publish("1", [runReview]);
  assert.deepEqual(await read(), first);
  await publish("3", []);
  assert.deepEqual(await read(), []);
});

test("rejects write tools, unknown tools, duplicate IDs and missing evidence dependencies", async (t) => {
  const dir = await mkdtemp(join(tmpdir(), "coach-skill-test-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const path = join(dir, "catalog");
  for (const skills of [
    [{ ...runReview, tools: ["set_activity_feel"], requiredEvidence: [] }],
    [{ ...runReview, tools: ["made_up"], requiredEvidence: [] }],
    [runReview, runReview],
    [{ ...runReview, tools: [] }],
    [{ ...runReview, tools: ["get_activity_details", "get_activity_details"] }],
  ]) {
    await writeFile(path, JSON.stringify({ version: "bad", agents: { qa: ["run-review"] }, skills }));
    await assert.rejects(readSkillCatalog(path));
  }
});

test("current-turn evidence excludes earlier turns and failed calls; a successful empty data response counts", () => {
  const required = ["get_recovery_status"];
  const result = (status: "error" | "success") =>
    new ToolMessage({ name: "get_recovery_status", tool_call_id: "call", content: '{"available":false}', status });
  const messages = [new HumanMessage("先看恢复"), result("success"), new HumanMessage("那今天呢"), result("error")];
  assert.deepEqual(pendingEvidence(required, messages), required);
  assert.deepEqual(pendingEvidence(required, [...messages, result("success")]), []);
});

test("a new selection sees the conversation without another skill's tool calls, private references or hidden metadata", () => {
  const first = new HumanMessage("昨天跑得怎么样？");
  const read = new AIMessage({ content: "", tool_calls: [{ name: "read_skill_reference", args: { name: "laps.md" }, id: "ref", type: "tool_call" }] });
  const reference = new ToolMessage({ name: "read_skill_reference", tool_call_id: "ref", content: "only-in-prior-package" });
  const summary = new AIMessage({ content: "第三组慢了一点。", additional_kwargs: { hidden: "only-in-prior-package" } });
  const next = new HumanMessage("那我恢复得怎么样？");
  const conversation = skillConversation([first, read, reference, summary, next]);
  assert.deepEqual(
    conversation.map((message) => message.text),
    [first.text, summary.text, next.text],
  );
  assert.ok(!JSON.stringify(conversation).includes("only-in-prior-package"));
  assert.deepEqual(
    skillConversation([first, read, reference, next]).map((message) => message.text),
    [first.text, next.text],
  );
});

test("activity details are tied to a fresh list, including ambiguity, no match and deleted records", () => {
  const human = new HumanMessage("复盘昨天的跑步");
  const list = (...ids: string[]) =>
    new ToolMessage({
      tool_call_id: "list",
      name: "get_activities_by_date_range",
      content: JSON.stringify({ activities: ids.map((labelId) => ({ labelId, sport: labelId === "bike" ? "cycling" : "running" })), truncated: false }),
    });
  const detail = (id: string | null) =>
    new ToolMessage({ tool_call_id: "detail", name: "get_activity_details", content: JSON.stringify({ activity: id ? { labelId: id } : null }) });
  assert.equal(currentActivityDetail([human, list()]).type, "stop");
  assert.equal(currentActivityDetail([human, list("a", "b")]).type, "stop");
  assert.deepEqual(currentActivityDetail([new HumanMessage("活动编号 b"), list("a", "b")]), { type: "read", id: "b" });
  assert.equal(currentActivityDetail([new HumanMessage("活动编号 b"), list("a")]).type, "stop");
  assert.equal(currentActivityDetail([human, list("bike")]).type, "stop");
  assert.deepEqual(currentActivityDetail([human, list("a", "bike")]), { type: "read", id: "a" });
  assert.deepEqual(currentActivityDetail([human, list("a")]), { type: "read", id: "a" });
  for (const id of [null, "other"]) assert.equal(currentActivityDetail([human, list("a"), detail(id)]).type, "stop");
  assert.equal(currentActivityDetail([human, list("a"), detail("a")]).type, "ready");
});

function makeTestSkillRun(t: TestContext, store: DataProvider) {
  const envKey = "COACH_PILOT_TEST_KEY";
  const original = process.env[envKey];
  process.env[envKey] = "test";
  t.after(() => {
    if (original === undefined) delete process.env[envKey];
    else process.env[envKey] = original;
  });
  const config: ModelConfig = {
    name: "pilot-test",
    model: "pilot-test",
    endpoint: "http://127.0.0.1:1",
    api_key_env: envKey,
    api_kind: "chat-completions",
    max_tokens: 100,
    timeout_s: 5,
  };
  const graph = new StateGraph(AgentsState)
    .addNode("qa", makeSkillQaNode(store, config), { ends: [END] })
    .addEdge(START, "qa")
    .compile();
  return (required: ActiveSkill["tools"], question = "今天怎么样", references: ActiveSkill["references"] = []) =>
    graph.invoke(
      {
        messages: [new HumanMessage(JSON.stringify({ message: question, timestamp: "2026-12-09T08:00:00+08:00" }))],
        activeSkill: {
          id: "test",
          version: "1",
          digest: "digest",
          when: "test",
          instructions: "test",
          references,
          tools: required,
          requiredEvidence: required,
        },
      },
      { context: { userId: "fake", asof: "2026-12-09" } },
    );
}

test("real tool execution distinguishes a database failure, invalid arguments, and successful empty reads", async (t) => {
  let modelCalls = 0;
  let invalid = false;
  t.mock.method(globalThis, "fetch", async () => {
    modelCalls++;
    const message = invalid
      ? {
          role: "assistant",
          content: "",
          tool_calls: [{ id: "bad", type: "function", function: { name: "get_daily_training_load", arguments: '{"startDay":"invalid"}' } }],
        }
      : { role: "assistant", content: "没有同步会话" };
    return Response.json({
      id: randomUUID(),
      object: "chat.completion",
      created: 1,
      model: "pilot-test",
      choices: [{ index: 0, finish_reason: invalid ? "tool_calls" : "stop", message }],
    });
  });
  let dbError = true;
  const store = {
    async getSyncCoverage() {
      if (dbError) throw new Error("private database error");
      return null;
    },
  } as unknown as DataProvider;
  const run = makeTestSkillRun(t, store);
  const failed = await run(["get_sync_coverage"]);
  assert.match(failed.messages.at(-1)?.text ?? "", /没有取到同步覆盖/);
  assert.equal(modelCalls, 0);
  dbError = false;
  assert.equal((await run(["get_sync_coverage"])).messages.at(-1)?.text, "没有同步会话");
  invalid = true;
  const bad = await run(["get_daily_training_load"]);
  assert.match(bad.messages.at(-1)?.text ?? "", /没有取到每日负荷/);
  assert.equal(modelCalls, 2);
});

test("chat envelope selects the named run and the final model receives no optional tools", async (t) => {
  let ids = ["one", "two"];
  const reads: string[] = [];
  const store = {
    getActivitySummariesByDateRange: async () => ids.map((labelId) => ({ labelId, sport: "running" })),
    getActivityDetail: async (_user: string, labelId: string) => {
      reads.push(labelId);
      return { labelId };
    },
  } as unknown as DataProvider;
  let referenceAsked = false;
  let finalCalls = 0;
  t.mock.method(globalThis, "fetch", async (_: unknown, init?: RequestInit) => {
    const body = JSON.parse(String(init?.body));
    const names = (body.tools ?? []).map((tool: { function: { name: string } }) => tool.function.name);
    const call = (name: string, args: Record<string, unknown>, content: string) => ({
      content,
      tool_calls: [{ id: name, type: "function", function: { name, arguments: JSON.stringify(args) } }],
    });
    let message: { content: string } | ReturnType<typeof call>;
    if (names.includes("get_activities_by_date_range")) {
      message = call("get_activities_by_date_range", { startDay: "2026-12-08" }, "");
    } else if (names.includes("read_skill_reference") && !referenceAsked) {
      referenceAsked = true;
      message = call("read_skill_reference", { name: "laps.md" }, "我先查一下。");
    } else if (names.length) {
      message = { content: "就绪" };
    } else {
      finalCalls++;
      message = { content: "分段复盘。" };
    }
    return Response.json({
      id: randomUUID(),
      object: "chat.completion",
      created: 1,
      model: "pilot-test",
      choices: [{ index: 0, finish_reason: "tool_calls" in message ? "tool_calls" : "stop", message: { role: "assistant", ...message } }],
    });
  });
  const run = makeTestSkillRun(t, store);
  const required: ActiveSkill["tools"] = ["get_activities_by_date_range", "get_activity_details"];
  const selected = await run(required, "活动编号 two", [{ name: "laps.md", text: "圈说明" }]);
  assert.deepEqual(reads, ["two"]);
  assert.ok(referenceAsked);
  assert.equal(finalCalls, 1);
  assert.equal(selected.messages.at(-1)?.text, "分段复盘。");
  ids = ["one"];
  assert.match((await run(required, "活动编号 two")).messages.at(-1)?.text ?? "", /没有找到所选活动编号/);
  assert.deepEqual(reads, ["two"]);
});
