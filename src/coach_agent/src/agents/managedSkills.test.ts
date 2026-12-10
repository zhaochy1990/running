import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import test from "node:test";
import { HumanMessage } from "@langchain/core/messages";
import { END, START, StateGraph } from "@langchain/langgraph";
import type { CoachAgentConfig } from "../config/config.js";
import type { DataProvider } from "../data/dataProvider.js";
import { getAgentNode } from "./agents.js";
import { createCoachCatalog, ToolTrialError } from "./coachCatalog.js";
import { coachEntries } from "./managedSkills.js";
import { AgentsState } from "./state.js";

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
  assert.throws(() => catalog.resolve({ ...release, bindings: { race_strategy: [{ skill_id: "qa", version: "v1" }] } }), /入口/);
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
