import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";
import test from "node:test";
import {
  type Checkpoint,
  type CheckpointMetadata,
  type CheckpointTuple,
  type CoachAgentConfig,
  InMemoryStore,
  MemorySaver,
  masterPlanToContent,
  type RunnableConfig,
  skillBindingSchema,
  type SkillBinding,
  type SkillSnapshot,
} from "@stride/coach-agent";
import { createTestCompletedOutcomeV3 } from "@stride/coach-agent/test-fixtures";
import type { PlanJob } from "@stride/coach-agent-worker";
import { requestWeek } from "../src/coach/requestWeek.js";
import { createApp } from "../src/app.js";
import { CoachInvokerImpl } from "../src/coach/coachInvoker.js";
import { CoachToolGateway } from "../src/coach/toolGateway.js";
import type { Persistence } from "../src/persistence/index.js";
import { turnCheckpointMetadata } from "../src/persistence/checkpointer.js";
import { gatewayActivityRow as activityRow } from "./fixtures/gatewayActivity.js";
import { tryToPublicResponse } from "../src/publicResponse.js";
import { CoordinatedTurnRunner } from "../src/turn/coordinator.js";
import { InMemoryTurnState, type TurnRecovery } from "../src/turn/receiptStore.js";

process.env.STRIDE_TEST_SKILL_KEY = "test-key";

const athleteA = "b94ccbc1-f3bd-4135-a9b4-5657674622ed";
const athleteB = "ddda710b-51b0-4d93-bc91-3090bf59c99f";
const digestA = "a".repeat(64);
const digestB = "b".repeat(64);
const bindingOf = (skills: SkillBinding["skills"]): SkillBinding => ({
  version: createHash("sha256").update(JSON.stringify(skills)).digest("hex"),
  skills,
});

interface WireMessage {
  role: string;
  content: unknown;
  tool_calls?: Array<{ id: string; type: string; function: { name: string; arguments: string } }>;
  tool_call_id?: string;
}

interface ToolView {
  name: string;
  args: Record<string, unknown>;
  output: unknown;
}

interface TurnView {
  question: string;
  results: ToolView[];
}

type ModelAnswer = { content: string; tool_calls?: Array<{ id: string; name: string; args: unknown }> };

const text = (content: string): ModelAnswer => ({ content });
const call = (name: string, args: unknown, id = `call-${name}`): ModelAnswer => ({ content: "", tool_calls: [{ id, name, args }] });

function blocks(content: unknown): string {
  if (typeof content === "string") return content;
  return (content as Array<{ text?: string }> | null | undefined)?.map((block) => block.text ?? "").join("\n") ?? "";
}

function turnView(messages: WireMessage[]): TurnView {
  const results: ToolView[] = [];
  const pending = new Map<string, { name: string; args: Record<string, unknown> }>();
  let question = "";
  for (const message of messages) {
    for (const toolCall of message.tool_calls ?? []) pending.set(toolCall.id, { name: toolCall.function.name, args: JSON.parse(toolCall.function.arguments) as Record<string, unknown> });
    if (message.role === "tool") {
      const source = pending.get(message.tool_call_id ?? "");
      if (!source) continue;
      try {
        results.push({ ...source, output: JSON.parse(blocks(message.content)) });
      } catch {
        results.push({ ...source, output: { error: blocks(message.content) } });
      }
    }
    if (message.role === "user") {
      try {
        question = (JSON.parse(blocks(message.content)) as { message?: string }).message ?? blocks(message.content);
      } catch {
        question = blocks(message.content);
      }
    }
  }
  return { question, results };
}

interface CoachCall {
  tool_id: string;
  tool_version: number;
  skill_id?: string;
  skill_version?: number;
  context_ref: { user_id: string; asof?: string };
  turn_id: string;
  input: Record<string, unknown>;
}

interface AthleteData {
  activities: Record<string, unknown>[];
  load: unknown[];
  recovery: unknown[] | null;
  baseline: unknown;
}


function runReview(version: number, digest: string, guidance = "先定位活动，再读详情。"): SkillSnapshot {
  return {
    skill_id: "run-review",
    version,
    digest,
    name: "跑步复盘",
    summary: "复盘一次跑步的分段",
    scenarios: ["单次跑步复盘"],
    files: { "SKILL.md": guidance },
    references: [],
    required_evidence: ["get_activity_details"],
    dependencies: [
      { tool_id: "get_activity_details", version: 1, required: true, available: true, access: "read" },
      { tool_id: "get_activities_by_date_range", version: 1, required: false, available: true, access: "read" },
      { tool_id: "get_sync_coverage", version: 1, required: false, available: true, access: "read" },
    ],
  };
}

const trainingStatus: SkillSnapshot = {
  skill_id: "training-status",
  version: 1,
  digest: digestA,
  name: "训练状态与恢复分析",
  summary: "结合负荷与恢复指标",
  scenarios: ["恢复情况"],
  files: { "SKILL.md": "先看负荷，再看恢复。" },
  references: [],
  required_evidence: ["get_daily_training_load"],
  dependencies: [
    { tool_id: "get_daily_training_load", version: 1, required: true, available: true, access: "read" },
    { tool_id: "get_daily_recovery", version: 1, required: true, available: true, access: "read" },
    { tool_id: "get_vendor_hrv_baseline", version: 1, required: true, available: true, access: "read" },
    { tool_id: "get_sync_coverage", version: 1, required: false, available: true, access: "read" },
  ],
};

class FakeGateway {
  readonly calls: CoachCall[] = [];
  readonly rejected: Array<{ call_id: string; tool_id: string; skill_id?: string; error: string }> = [];
  readonly published = new Map<string, SkillSnapshot>([
    ["run-review@1", runReview(1, digestA)],
    ["run-review@2", runReview(2, digestB, "新版指导")],
    ["training-status@1", trainingStatus],
  ]);
  masterPlan: Record<string, unknown> | null = null;
  weeklyPlan: Record<string, unknown> | null = null;
  readonly granted: Record<string, number> = {
    get_master_plan: 1,
    get_weekly_plan: 1,
    get_activity_details: 1,
    get_activities_by_date_range: 1,
    get_sync_coverage: 1,
    get_daily_training_load: 1,
    get_daily_recovery: 1,
    get_vendor_hrv_baseline: 1,
    set_activity_feel: 1,
  };
  readonly outages = new Set<string>();
  readonly contractRequests: Array<{ tool_id: string; version: number }[]> = [];
  readonly athletes = new Map<string, AthleteData>();
  private callCount = 0;

  constructor() {
    this.athletes.set(athleteA, {
      activities: [
        activityRow("A1", athleteA, { avgHr: 158, sportNote: "marker-xq1" }),
        activityRow("A2", athleteA, { date: "2026-12-05T22:10:00.000Z", name: "晨跑", sport: "run_outdoor" }),
        activityRow("A-STR", athleteA, { date: "2026-12-06T12:00:00.000Z", name: "力量", sport: "strength", isStrength: true }),
      ],
      load: [{ date: "2026-12-11", trainingDose: 80, acuteLoad: 62, chronicLoad: 71, form: 9, loadRatio: 0.87, coverageStatus: "complete" }],
      recovery: [{ date: "2026-12-11", rhr: 48, hrv: 42 }],
      baseline: { date: "2026-12-11", low: 26, high: 32, provider: "coros" },
    });
    this.athletes.set(athleteB, {
      activities: [activityRow("B1", athleteB, { name: "轻松跑", distanceM: 8000 })],
      load: [{ date: "2026-12-11", trainingDose: 20, acuteLoad: 30, chronicLoad: 55, form: 25, loadRatio: 0.55, coverageStatus: "complete" }],
      recovery: null,
      baseline: null,
    });
  }

  private outputFor(request: CoachCall): { output: unknown; outcome: "ok" | "empty" } {
    const athlete = this.athletes.get(request.context_ref.user_id) ?? { activities: [], load: [], recovery: null, baseline: null };
    const input = request.input;
    const list = (rows: unknown[]) => (rows.length ? { output: rows, outcome: "ok" as const } : { output: rows, outcome: "empty" as const });
    switch (request.tool_id) {
      case "get_master_plan":
        return { output: this.masterPlan, outcome: this.masterPlan ? "ok" : "empty" };
      case "get_weekly_plan":
        return { output: this.weeklyPlan, outcome: this.weeklyPlan ? "ok" : "empty" };
      case "get_activities_by_date_range": {
        const from = String(input.dateFrom);
        const to = String(input.dateTo);
        const shanghaiDay = (value: unknown) => new Date(Date.parse(String(value)) + 8 * 60 * 60 * 1000).toISOString().slice(0, 10);
        const rows = athlete.activities.filter((row) => shanghaiDay(row.date) >= from && shanghaiDay(row.date) <= to);
        return list(rows.map((row) => ({ ...row, kilometerSplits: [] })));
      }
      case "get_activity_details": {
        const row = athlete.activities.find((candidate) => candidate.labelId === input.labelId);
        return row ? { output: { coach: row }, outcome: "ok" } : { output: null, outcome: "empty" };
      }
      case "get_daily_training_load":
        return list(athlete.load);
      case "get_daily_recovery":
        return list(athlete.recovery ?? []);
      case "get_vendor_hrv_baseline":
        return athlete.baseline ? { output: athlete.baseline, outcome: "ok" } : { output: null, outcome: "empty" };
      case "get_sync_coverage":
        return { output: null, outcome: "empty" };
      case "set_activity_feel": {
        const row = athlete.activities.find((candidate) => candidate.labelId === input.labelId);
        if (row) row.feelNote = input.feelNote;
        return { output: null, outcome: "ok" };
      }
      default:
        throw new Error(`unexpected tool ${request.tool_id}`);
    }
  }

  handle(request: IncomingMessage, response: ServerResponse, body: unknown, url: string): void {
    if (request.headers["x-gateway-token"] !== "fixture") {
      response.writeHead(401).end(JSON.stringify({ error: "unauthorized" }));
      return;
    }
    const skill = /\/internal\/coach\/skills\/([^/]+)\/versions\/(\d+)$/.exec(url);
    if (skill) {
      const snapshot = this.published.get(`${skill[1]}@${skill[2]}`);
      response.writeHead(snapshot ? 200 : 404).end(JSON.stringify(snapshot ?? { error: "not_found" }));
      return;
    }
    if (url === "/internal/coach/tool-versions") {
      const pins = body as { tool_id: string; version: number }[];
      this.contractRequests.push(pins);
      response.writeHead(200).end(
        JSON.stringify(
          pins.map((pin) => ({
            tool_id: pin.tool_id,
            version: pin.version,
            description: `${pin.tool_id} 日序列`,
            access: "read",
            input_schema: { type: "object", properties: { dateFrom: { type: "string" }, dateTo: { type: "string" } }, required: ["dateFrom", "dateTo"] },
          })),
        ),
      );
      return;
    }
    const callRequest = body as CoachCall;
    this.calls.push(callRequest);
    const callId = `gw-${++this.callCount}`;
    const record = { ...callRequest, skill_id: callRequest.skill_id ?? "", skill_version: callRequest.skill_version ?? 0 };
    const reject = (status: number, error: string, detail: string) => {
      this.rejected.push({ call_id: callId, tool_id: callRequest.tool_id, ...(callRequest.skill_id ? { skill_id: callRequest.skill_id } : {}), error });
      response.writeHead(status).end(
        JSON.stringify({
          call_id: callId,
          ...record,
          draft_revision: 0,
          data_source_id: "testing",
          data_source_version: 1,
          entry_point: "coach",
          actor_id: callRequest.context_ref.user_id,
          started_at: new Date().toISOString(),
          duration_ms: 1,
          outcome: error,
          output_validation: "not_checked",
          error,
          detail,
        }),
      );
    };
    if (this.granted[callRequest.tool_id] !== callRequest.tool_version) {
      reject(403, "forbidden", "tool version is not granted to Coach");
      return;
    }
    if (callRequest.skill_id) {
      const snapshot = this.published.get(`${callRequest.skill_id}@${callRequest.skill_version}`);
      const declared = snapshot?.dependencies.some((dependency) => dependency.tool_id === callRequest.tool_id && dependency.version === callRequest.tool_version && dependency.available);
      if (!declared) {
        reject(403, "forbidden", "tool is not declared by the skill");
        return;
      }
    }
    if (this.outages.has(callRequest.tool_id)) {
      reject(502, "upstream_error", "");
      return;
    }
    const { output, outcome } = this.outputFor(callRequest);
    response.writeHead(200).end(
      JSON.stringify({
        call_id: callId,
        ...record,
        draft_revision: 0,
        data_source_id: "testing",
        data_source_version: 1,
        entry_point: "coach",
        actor_id: callRequest.context_ref.user_id,
        started_at: new Date().toISOString(),
        duration_ms: 1,
        outcome,
        output_validation: "valid",
        upstream_status: 200,
        output,
      }),
    );
  }
}

interface ModelBehaviour {
  intent: string;
  skillOf: (question: string) => string | null;
  packTurn: (view: TurnView, system: string) => ModelAnswer;
  plainTurn: () => ModelAnswer;
  failPackRequestAt?: number;
  onPackRequest?: (requestIndex: number) => void;
}

async function readJson(request: IncomingMessage): Promise<unknown> {
  let raw = "";
  for await (const chunk of request) raw += chunk instanceof Buffer ? chunk.toString("utf8") : Buffer.from(chunk).toString("utf8");
  return raw ? JSON.parse(raw) : undefined;
}

async function startStack(behaviour: ModelBehaviour, rolling?: Omit<Parameters<typeof requestWeek>[0], "gateway">) {
  const gateway = new FakeGateway();
  let packRequests = 0;
  const llmRequests: Array<{ kind: string; body: Record<string, unknown> }> = [];
  const listen = (server: Server) => new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const gatewayServer = createServer(async (request, response) => gateway.handle(request, response, await readJson(request), request.url ?? ""));
  const llmServer = createServer(async (request, response) => {
    const body = (await readJson(request)) as Record<string, unknown>;
    const messages = body.messages as WireMessage[];
    const system = messages.filter((message) => message.role === "system").map((message) => blocks(message.content)).join("\n");
    const tools = ((body.tools as Array<{ function: { name: string } }>) ?? []).map((entry) => entry.function.name);
    let kind = "plain";
    let answer: ModelAnswer;
    if (system.includes("classify their intent")) {
      kind = "intent";
      answer = text(JSON.stringify({ intent: behaviour.intent }));
    } else if (system.includes("选择本轮要加载的技能包")) {
      kind = "skill";
      const payload = JSON.parse(blocks(messages.at(-1)?.content)) as { question: string };
      answer = text(JSON.stringify({ skill_id: behaviour.skillOf(payload.question) }));
    } else if (tools.includes("ask_athlete")) {
      kind = "pack";
      packRequests += 1;
      behaviour.onPackRequest?.(packRequests);
      if (behaviour.failPackRequestAt === packRequests) {
        response.writeHead(400).end(JSON.stringify({ error: { message: "model rejected the request", type: "invalid_request_error" } }));
        llmRequests.push({ kind, body });
        return;
      }
      answer = behaviour.packTurn(turnView(messages), system);
    } else {
      answer = behaviour.plainTurn();
    }
    llmRequests.push({ kind, body });
    const id = `chatcmpl-${llmRequests.length}`;
    if (body.stream === true) {
      const chunks: Record<string, unknown>[] = [{ choices: [{ index: 0, delta: { role: "assistant", content: "" }, finish_reason: null }] }];
      (answer.tool_calls ?? []).forEach((toolCall, index) => {
        chunks.push({
          choices: [
            {
              index: 0,
              delta: { tool_calls: [{ index, id: toolCall.id, type: "function", function: { name: toolCall.name, arguments: JSON.stringify(toolCall.args) } }] },
              finish_reason: null,
            },
          ],
        });
      });
      if (answer.content) chunks.push({ choices: [{ index: 0, delta: { content: answer.content }, finish_reason: null }] });
      chunks.push({ choices: [{ index: 0, delta: {}, finish_reason: answer.tool_calls?.length ? "tool_calls" : "stop" }] });
      response.writeHead(200, { "content-type": "text/event-stream" });
      for (const chunk of chunks) {
        response.write(`data: ${JSON.stringify({ id, object: "chat.completion.chunk", created: 0, model: "deepseek-test", ...chunk })}\n\n`);
      }
      response.write("data: [DONE]\n\n");
      response.end();
      return;
    }
    response.writeHead(200, { "content-type": "application/json" });
    response.end(
      JSON.stringify({
        id,
        object: "chat.completion",
        created: 0,
        model: "deepseek-test",
        choices: [
          {
            index: 0,
            message: {
              role: "assistant",
              content: answer.content,
              ...(answer.tool_calls
                ? { tool_calls: answer.tool_calls.map((toolCall) => ({ id: toolCall.id, type: "function", function: { name: toolCall.name, arguments: JSON.stringify(toolCall.args) } })) }
                : {}),
            },
            finish_reason: answer.tool_calls?.length ? "tool_calls" : "stop",
          },
        ],
        usage: { prompt_tokens: 10, completion_tokens: 4, total_tokens: 14 },
      }),
    );
  });
  await listen(gatewayServer);
  await listen(llmServer);

  const endpoint = `http://127.0.0.1:${(llmServer.address() as AddressInfo).port}`;
  const model = { name: "spy", model: "deepseek-test", endpoint, api_key_env: "STRIDE_TEST_SKILL_KEY", api_kind: "chat-completions", max_tokens: 2048, timeout_s: 20 };
  const roles = ["qa", "orchestrator", "weekly_plan", "master_plan", "phasing", "race_strategy", "custom_workout", "workout_manage", "reviewer", "commentary"];
  const coachConfig = { models: [model], agents: roles.map((name) => ({ name, model: "spy" })) } as unknown as CoachAgentConfig;
  const toolGateway = new CoachToolGateway({
    baseUrl: `http://127.0.0.1:${(gatewayServer.address() as AddressInfo).port}`,
    token: "fixture",
    versions: { set_activity_feel: 1, get_weekly_plan: 1, get_master_plan: 1 },
  });
  const legacyReads: string[] = [];
  const legacyProvider = new Proxy(
    {},
    {
      get: (_target, key) => () => {
        legacyReads.push(String(key));
        throw new Error(`legacy read must not run: ${String(key)}`);
      },
    },
  );
  const checkpointer = new RecoveringMemorySaver();
  let binding: SkillBinding | undefined;
  const receipts = new InMemoryTurnState();
  const coordinator = new CoordinatedTurnRunner(
    {
      get: (threadId, clientTurnId) => receipts.get(threadId, clientTurnId),
      put: (threadId, clientTurnId, receipt) => receipts.put(threadId, clientTurnId, receipt),
      prune: (threadId, keep) => receipts.prune(threadId, keep),
      recover: (threadId, clientTurnId) => checkpointer.recoverTurn(threadId, clientTurnId),
    },
    receipts,
    { resolve: async () => binding },
  );
  const invoker = new CoachInvokerImpl(
    toolGateway.bindDataProvider(legacyProvider as never),
    coachConfig,
    { checkpointer, store: new InMemoryStore() } as unknown as Persistence,
    toolGateway,
    toolGateway,
    toolGateway.skillReader(),
    toolGateway.packGateway(),
  );
  await invoker.initialize(
    rolling ? (userId, day, target, mode, binding) => requestWeek({ ...rolling, gateway: toolGateway }, userId, day, target, undefined, { mode, binding }) : undefined,
  );
  const app = createApp({
    jwtVerifier: {
      async verify(header) {
        return { userId: header === "Bearer athlete-b" ? athleteB : athleteA, isAdmin: false };
      },
    },
    coachInvoker: invoker,
    turnCoordinator: coordinator,
    checkpointer,
  });

  return {
    gateway,
    llmRequests,
    legacyReads,
    setBinding: (next: SkillBinding | undefined) => {
      binding = next;
    },
    send: async (options: { message: string; clientTurnId: string; session?: string; bearer?: string }) => {
      const response = await app.request("/api/users/me/coach/chat", {
        method: "POST",
        headers: { authorization: `Bearer ${options.bearer ?? "athlete-a"}`, "content-type": "application/json" },
        body: JSON.stringify({ session_id: options.session ?? "s1", client_turn_id: options.clientTurnId, message: options.message }),
      });
      const raw = await response.text();
      return { status: response.status, body: (raw.startsWith("{") ? JSON.parse(raw) : {}) as Record<string, unknown> };
    },
    stream: async (options: { message: string; clientTurnId: string }) => {
      const response = await app.request("/api/users/me/coach/chat", {
        method: "POST",
        headers: { authorization: "Bearer athlete-a", "content-type": "application/json", accept: "text/event-stream" },
        body: JSON.stringify({ session_id: "s1", client_turn_id: options.clientTurnId, message: options.message }),
      });
      const events = (await response.text())
        .split("\n\n")
        .filter((block) => block.trim().length > 0)
        .map((block) => {
          const lines = block.split("\n");
          const event = lines.find((line) => line.startsWith("event: "))?.slice("event: ".length) ?? "message";
          const data = lines.find((line) => line.startsWith("data: "))?.slice("data: ".length) ?? "{}";
          return { event, data: JSON.parse(data) as Record<string, unknown> };
        });
      return { status: response.status, events, done: events.find((event) => event.event === "done")?.data };
    },
    history: async (sessionId: string, bearer = "athlete-a") => {
      const response = await app.request(`/api/users/me/coach/sessions/${sessionId}/messages`, {
        headers: { authorization: `Bearer ${bearer}` },
      });
      return { status: response.status, body: (await response.json().catch(() => null)) as unknown };
    },
    callsFor: (clientTurnId: string) =>
      gateway.calls
        .filter((call) => call.turn_id.endsWith(`:${clientTurnId}`))
        .map(({ tool_id, tool_version, skill_id, skill_version, context_ref }) => ({
          tool_id,
          tool_version,
          skill: skill_id ? `${skill_id}@${skill_version}` : undefined,
          user_id: context_ref.user_id,
        })),
    close: async () => {
      await Promise.all([gatewayServer, llmServer].map((server) => new Promise<void>((resolve) => server.close(() => resolve()))));
    },
  };
}

class RecoveringMemorySaver extends MemorySaver {
  put(config: RunnableConfig, checkpoint: Checkpoint, metadata: CheckpointMetadata): Promise<RunnableConfig> {
    return super.put(config, checkpoint, turnCheckpointMetadata(config, metadata));
  }

  async recoverTurn(threadId: string, clientTurnId: string): Promise<TurnRecovery | undefined> {
    const tuples: CheckpointTuple[] = [];
    for await (const tuple of this.list({ configurable: { thread_id: threadId } })) tuples.push(tuple);
    const meta = (item: CheckpointTuple) => (item.metadata ?? {}) as Record<string, unknown>;
    const tagged = tuples.filter((item) => meta(item).client_turn_id === clientTurnId && typeof meta(item).turn_fingerprint === "string");
    const newest = tagged[0];
    if (!newest) return undefined;
    const fingerprint = meta(newest).turn_fingerprint as string;
    for (const item of tagged) {
      if (meta(item).turn_fingerprint !== fingerprint) continue;
      const parentId = item.parentConfig?.configurable?.checkpoint_id;
      const baseline = messagesOf(tuples.find((candidate) => candidate.config.configurable?.checkpoint_id === parentId)?.checkpoint).length;
      const reply = tryToPublicResponse({ messages: messagesOf(item.checkpoint).slice(baseline) });
      if (reply) return { kind: "complete", receipt: { fingerprint, response: reply } };
    }
    const binding = skillBindingSchema.safeParse(meta(newest).skill_binding);
    return { kind: "incomplete", fingerprint, ...(binding.success ? { binding: binding.data } : {}) };
  }
}

function messagesOf(checkpoint: Checkpoint | undefined): unknown[] {
  const messages = checkpoint?.channel_values.messages;
  return Array.isArray(messages) ? messages : [];
}

const bothPacks = () => bindingOf([
  { id: "run-review", version: 1 },
  { id: "training-status", version: 1 },
]);

const reviewByDate = (view: TurnView): ModelAnswer => {
  const listed = view.results.find((result) => result.name === "get_activities_by_date_range");
  if (!listed) return call("get_activities_by_date_range", { startDay: "2026-12-06", endDay: "2026-12-06" });
  const detail = view.results.find((result) => result.name === "get_activity_details");
  if (!detail) {
    const rows = (listed.output as { activities: Array<{ labelId: string; isRunning: boolean }> }).activities;
    const target = rows.find((row) => row.isRunning && row.labelId === "A1") ?? rows.find((row) => row.isRunning);
    return target ? call("get_activity_details", { labelId: target.labelId }) : call("ask_athlete", { message: "那天没有查到跑步记录，要复盘哪一天？" }, "ask");
  }
  const activity = (detail.output as { activity: { avgHr: number } | null }).activity;
  return text(activity ? `复盘完成，平均心率 ${activity.avgHr}。` : "没有找到这条活动。");
};

const recoveryFlow = (view: TurnView): ModelAnswer => {
  if (!view.results.some((result) => result.name === "get_daily_training_load")) return call("get_daily_training_load", { startDay: "2026-11-28" });
  const recovery = view.results.find((result) => result.name === "get_recovery_status" && result.output && typeof result.output === "object" && "lastNight" in result.output);
  if (!recovery) return call("get_recovery_status", {});
  const status = recovery.output as { lastNight: { hrv: number | null; vsBaseline: string }; rhrTrend: { deltaBpm?: number; reason?: string } };
  return text(`恢复：昨晚 HRV ${status.lastNight.hrv ?? "缺数"}（${status.lastNight.vsBaseline}），静息心率变化 ${status.rhrTrend.deltaBpm ?? status.rhrTrend.reason}。`);
};

const selectionForReviewThenRecovery = (question: string) => (question.includes("恢复") ? "training-status" : "run-review");

test("a review turn then a recovery turn each load the right pack and read this turn's evidence through the Gateway", async () => {
  const stack = await startStack({
    intent: "training_question",
    skillOf: selectionForReviewThenRecovery,
    packTurn: (view) => (view.question.includes("恢复") ? recoveryFlow(view) : reviewByDate(view)),
    plainTurn: () => {
      throw new Error("the regular QA agent must not answer a pack turn");
    },
  });
  try {
    stack.setBinding(bothPacks());
    const review = await stack.send({ clientTurnId: "turn-1", message: "复盘12月6日那跑" });
    assert.equal(review.status, 200);
    assert.equal(review.body.message, "复盘完成，平均心率 158。");
    assert.deepEqual(stack.callsFor("turn-1"), [
      { tool_id: "get_activities_by_date_range", tool_version: 1, skill: "run-review@1", user_id: athleteA },
      { tool_id: "get_activity_details", tool_version: 1, skill: "run-review@1", user_id: athleteA },
    ]);
    const recovery = await stack.stream({ clientTurnId: "turn-2", message: "结合刚才那次跑，我恢复得怎么样？" });
    assert.equal(recovery.done?.message, "恢复：昨晚 HRV 42（above），静息心率变化 insufficient_rhr_data。");
    assert.deepEqual(
      recovery.events.map((event) => event.event === "status" ? `tool:${String(event.data.tool)}` : event.event),
      [
        "tool:get_daily_training_load",
        "tool:get_daily_training_load",
        "tool:undefined",
        "tool:get_recovery_status",
        "tool:get_recovery_status",
        "tool:undefined",
        "done",
      ],
      "tool progress keeps flowing for pack turns; the reply itself arrives with done",
    );
    assert.equal(recovery.events.some((event) => event.event === "error" || event.event === "text_delta"), false);
    assert.deepEqual(stack.callsFor("turn-2"), [
      { tool_id: "get_daily_training_load", tool_version: 1, skill: "training-status@1", user_id: athleteA },
      { tool_id: "get_daily_recovery", tool_version: 1, skill: "training-status@1", user_id: athleteA },
      { tool_id: "get_vendor_hrv_baseline", tool_version: 1, skill: "training-status@1", user_id: athleteA },
    ]);
    assert.equal(stack.llmRequests.filter((request) => request.kind === "skill").length, 2, "each turn selects its pack");

    const secondTurnPrompts = stack.llmRequests.filter((request) => request.kind === "pack").slice(3);
    assert.equal(secondTurnPrompts.length, 3);
    const secondTurnWire = (secondTurnPrompts[0]?.body.messages as WireMessage[]).map((message) => message.role);
    assert.deepEqual(secondTurnWire, ["system", "user", "assistant", "user"], "the recovery turn sees the finished review, not its tool traffic");
    assert.equal(JSON.stringify(secondTurnPrompts).includes("marker-xq1"), false, "earlier tool evidence never enters the recovery turn");
    assert.deepEqual(stack.legacyReads, []);
  } finally {
    await stack.close();
  }
});

test("a known activity id reads the details directly while a date needs the locator first", async () => {
  const stack = await startStack({
    intent: "training_question",
    skillOf: () => "run-review",
    packTurn: (view) => {
      const named = /活动 (A\d)/.exec(view.question)?.[1];
      if (named) return view.results.length ? text("按编号复盘完成。") : call("get_activity_details", { labelId: named });
      return reviewByDate(view);
    },
    plainTurn: () => text("普通问答"),
  });
  try {
    stack.setBinding(bothPacks());
    const byId = await stack.send({ clientTurnId: "by-id", message: "复盘活动 A2" });
    assert.equal(byId.body.message, "按编号复盘完成。");
    assert.deepEqual(
      stack.gateway.calls.map(({ tool_id, input, context_ref }) => [tool_id, input.labelId, context_ref.user_id]),
      [["get_activity_details", "A2", athleteA]],
      "a named activity skips the locator and still reads under the athlete's own identity",
    );
  } finally {
    await stack.close();
  }
});

test("several candidates, a missing record and an empty day are reported instead of guessed", async () => {
  const stack = await startStack({
    intent: "training_question",
    skillOf: () => "run-review",
    packTurn: (view) => {
      if (!view.results.some((result) => result.name === "get_activities_by_date_range")) return call("get_activities_by_date_range", { startDay: "2026-12-06", endDay: "2026-12-06" });
      const rows = (view.results[0]?.output as { activities: Array<{ labelId: string; isRunning: boolean; isStrength?: true }> }).activities;
      if (view.question.includes("哪一次")) {
        const names = rows.map((row) => `${row.labelId}${row.isRunning ? "" : "（非跑步）"}`).join("、");
        return call("ask_athlete", { message: `12月6日有多次记录：${names}。你想复盘哪一次？` }, "ask");
      }
      return reviewByDate(view);
    },
    plainTurn: () => text("普通问答"),
  });
  try {
    stack.setBinding(bothPacks());
    const ambiguous = await stack.send({ clientTurnId: "many", message: "复盘12月6日那一次，是哪一次？" });
    assert.equal(ambiguous.body.message, "12月6日有多次记录：A1、A2、A-STR（非跑步）。你想复盘哪一次？");
    assert.equal(stack.callsFor("many").some((call) => call.tool_id === "get_activity_details"), false);

    const athleteData = stack.gateway.athletes.get(athleteA);
    if (athleteData) athleteData.activities = [];
    const empty = await stack.send({ clientTurnId: "empty", message: "复盘12月20日那跑" });
    assert.equal(empty.body.message, "那天没有查到跑步记录，要复盘哪一天？");
    assert.deepEqual(stack.callsFor("empty"), [{ tool_id: "get_activities_by_date_range", tool_version: 1, skill: "run-review@1", user_id: athleteA }]);
    assert.equal(stack.gateway.rejected.length, 0);
  } finally {
    await stack.close();
  }
});

test("an upstream failure is reported as unavailable evidence and never filled from earlier turns", async () => {
  const stack = await startStack({ intent: "training_question", skillOf: () => "training-status", packTurn: recoveryFlow, plainTurn: () => text("普通问答") });
  try {
    stack.setBinding(bindingOf([{ id: "training-status", version: 1 }]));
    await stack.send({ clientTurnId: "ok", message: "恢复怎么样" });
    assert.equal(stack.llmRequests.at(-1)?.kind, "pack");
    stack.gateway.outages.add("get_daily_recovery");
    const failed = await stack.send({ clientTurnId: "down", message: "恢复怎么样" });
    assert.equal(failed.body.message, "这次没有取到恢复数据，暂时无法据此判断，可以稍后再试。");
    assert.deepEqual(
      stack.callsFor("down").map((call) => call.tool_id),
      ["get_daily_training_load", "get_daily_recovery", "get_vendor_hrv_baseline", "get_daily_recovery", "get_vendor_hrv_baseline"],
      "load is read once; the failing recovery read is attempted twice and then reported",
    );
    assert.ok(stack.gateway.rejected.some((call) => call.tool_id === "get_daily_recovery" && call.skill_id === "training-status"));
  } finally {
    await stack.close();
  }
});

test("a question about training load only never reads recovery and survives a recovery outage", async () => {
  const stack = await startStack({
    intent: "training_question",
    skillOf: () => "training-status",
    packTurn: (view) => (view.results.some((result) => result.name === "get_daily_training_load") ? text("最近四周负荷平稳。") : call("get_daily_training_load", { startDay: "2026-11-14" })),
    plainTurn: () => text("普通问答"),
  });
  try {
    stack.setBinding(bindingOf([{ id: "training-status", version: 1 }]));
    stack.gateway.outages.add("get_daily_recovery");
    const answer = await stack.send({ clientTurnId: "load-only", message: "最近训练负荷怎么样？" });
    assert.equal(answer.body.message, "最近四周负荷平稳。");
    assert.deepEqual(
      stack.callsFor("load-only").map((call) => call.tool_id),
      ["get_daily_training_load"],
      "recovery is a conditional read, so its outage does not touch a load question",
    );
  } finally {
    await stack.close();
  }
});

test("a recovery question ends by naming the HRV baseline when that read keeps failing", async () => {
  const stack = await startStack({ intent: "training_question", skillOf: () => "training-status", packTurn: recoveryFlow, plainTurn: () => text("普通问答") });
  try {
    stack.setBinding(bindingOf([{ id: "training-status", version: 1 }]));
    stack.gateway.outages.add("get_vendor_hrv_baseline");
    const answer = await stack.send({ clientTurnId: "baseline-down", message: "最近恢复怎么样？" });
    assert.equal(answer.body.message, "这次没有取到厂商 HRV 基线，暂时无法据此判断，可以稍后再试。");
    assert.deepEqual(
      stack.callsFor("baseline-down").map((call) => call.tool_id),
      ["get_daily_training_load", "get_daily_recovery", "get_vendor_hrv_baseline", "get_daily_recovery", "get_vendor_hrv_baseline"],
    );
  } finally {
    await stack.close();
  }
});

test("two athletes asking the same question only ever read their own evidence", async () => {
  const stack = await startStack({ intent: "training_question", skillOf: () => "run-review", packTurn: reviewByDate, plainTurn: () => text("普通问答") });
  try {
    stack.setBinding(bothPacks());
    const [first, second] = await Promise.all([
      stack.send({ clientTurnId: "a-turn", message: "复盘12月6日那跑" }),
      stack.send({ clientTurnId: "b-turn", message: "复盘12月6日那跑", bearer: "athlete-b" }),
    ]);
    assert.equal(first.body.message, "复盘完成，平均心率 158。");
    assert.equal(second.body.message, "复盘完成，平均心率 166。");
    assert.deepEqual(stack.callsFor("a-turn").map((call) => call.user_id), [athleteA, athleteA]);
    assert.deepEqual(stack.callsFor("b-turn").map((call) => call.user_id), [athleteB, athleteB]);
    assert.equal(stack.callsFor("b-turn").some((call) => call.user_id === athleteA), false);
  } finally {
    await stack.close();
  }
});

test("a turn keeps the pack version pinned at its start while the effective assignment changes around it", async () => {
  const original = bindingOf([{ id: "run-review", version: 1 }]);
  const enabled = bindingOf([{ id: "run-review", version: 2 }]);
  const control: { assign: (binding: SkillBinding | undefined) => void } = { assign: () => {} };
  const stack = await startStack({
    intent: "training_question",
    skillOf: () => "run-review",
    packTurn: reviewByDate,
    plainTurn: () => text("普通问答"),
    onPackRequest: (index) => {
      if (index === 1) control.assign(enabled);
    },
  });
  control.assign = stack.setBinding;
  try {
    stack.setBinding(original);
    const inflight = await stack.stream({ clientTurnId: "inflight", message: "复盘12月6日那跑" });
    assert.equal(inflight.done?.message, "复盘完成，平均心率 158。");
    assert.deepEqual(
      stack.callsFor("inflight").map((call) => call.skill),
      ["run-review@1", "run-review@1"],
      "the streaming turn keeps the version it started with",
    );
    assert.ok(
      stack.llmRequests.filter((request) => request.kind === "pack").every((request) => !JSON.stringify(request.body.messages).includes("新版指导")),
      "the in-flight turn never sees the new pack content",
    );

    const retry = await stack.send({ clientTurnId: "inflight", message: "复盘12月6日那跑" });
    assert.equal(retry.body.message, "复盘完成，平均心率 158。");
    assert.equal(stack.callsFor("inflight").length, 2, "retrying the original request replays it without reading again");

    stack.setBinding(enabled);
    const next = await stack.send({ clientTurnId: "next", message: "复盘12月6日那跑" });
    assert.equal(next.body.message, "复盘完成，平均心率 158。");
    assert.deepEqual(
      stack.callsFor("next").map((call) => call.skill),
      ["run-review@2", "run-review@2"],
    );
    assert.ok(JSON.stringify(stack.llmRequests.filter((request) => request.kind === "pack").at(-1)?.body.messages).includes("新版指导"));

    stack.setBinding(original);
    const restored = await stack.send({ clientTurnId: "restored", message: "复盘12月6日那跑" });
    assert.equal(restored.body.message, "复盘完成，平均心率 158。");
    assert.deepEqual(
      stack.callsFor("restored").map((call) => call.skill),
      ["run-review@1", "run-review@1"],
    );
  } finally {
    await stack.close();
  }
});

test("a retry of a failed turn resumes on its pinned pack and selection without asking the models again", async () => {
  const original = bindingOf([{ id: "run-review", version: 1 }]);
  const stack = await startStack({
    intent: "training_question",
    skillOf: () => "run-review",
    packTurn: reviewByDate,
    plainTurn: () => text("普通问答"),
    failPackRequestAt: 2,
  });
  try {
    stack.setBinding(original);
    const failed = await stack.send({ clientTurnId: "crash", message: "复盘12月6日那跑", session: "s-resume" });
    assert.equal(failed.status, 500);
    assert.equal(stack.callsFor("crash").length, 1, "the turn stopped after its first read");
    const decisions = stack.llmRequests.filter((request) => request.kind === "intent" || request.kind === "skill").length;

    stack.setBinding(bindingOf([{ id: "run-review", version: 2 }]));
    const resumed = await stack.send({ clientTurnId: "crash", message: "复盘12月6日那跑", session: "s-resume" });
    assert.equal(resumed.body.message, "复盘完成，平均心率 158。");
    assert.deepEqual(
      stack.callsFor("crash").map((call) => call.skill),
      ["run-review@1", "run-review@1", "run-review@1"],
      "the resumed run re-reads under the originally pinned pack",
    );
    assert.equal(stack.llmRequests.filter((request) => request.kind === "intent" || request.kind === "skill").length, decisions);
  } finally {
    await stack.close();
  }
});

test("general questions and feel capture keep working beside the packs", async () => {
  const stack = await startStack({
    intent: "training_question",
    skillOf: (question) => (question.includes("复盘") ? "run-review" : null),
    packTurn: (view) => {
      const reviewed = reviewByDate(view);
      if (reviewed.tool_calls?.length) return reviewed;
      if (!view.results.some((result) => result.name === "set_activity_feel")) return call("set_activity_feel", { labelId: "A1", feelNote: "后半程有点顶" }, "feel");
      return text("体感已记录。");
    },
    plainTurn: () => text("乳酸阈值跑是一种……"),
  });
  try {
    stack.setBinding(bothPacks());
    const general = await stack.send({ clientTurnId: "general", message: "什么是乳酸阈值跑？" });
    assert.equal(general.body.message, "乳酸阈值跑是一种……");
    assert.equal(stack.callsFor("general").length, 0);
    assert.equal(stack.llmRequests.filter((request) => request.kind === "pack").length, 0);

    const feel = await stack.send({ clientTurnId: "feel", message: "复盘12月6日那跑，体感是后半程有点顶" });
    assert.equal(feel.body.message, "体感已记录。");
    assert.deepEqual(
      stack.callsFor("feel").map((call) => [call.tool_id, call.skill]),
      [
        ["get_activities_by_date_range", "run-review@1"],
        ["get_activity_details", "run-review@1"],
        ["set_activity_feel", undefined],
      ],
    );
    assert.equal((stack.gateway.athletes.get(athleteA)?.activities[0] as { feelNote?: unknown } | undefined)?.feelNote, "后半程有点顶");
    assert.deepEqual(stack.legacyReads, []);
  } finally {
    await stack.close();
  }
});

const recapQuestion = "给我一份训练小结：复盘 12 月 6 日那次跑步，再结合恢复数据分析恢复。";
const recapOf = (version: number, statusVersion: number): SkillSnapshot => ({
  skill_id: "training-recap",
  version,
  digest: version === 1 ? digestA : digestB,
  name: "训练小结",
  summary: "汇总一次跑步复盘和恢复分析",
  scenarios: ["训练小结"],
  files: { "SKILL.md": "PARENT_GUIDE：先调用 run-review，再调用 training-status，最后汇总。" },
  references: [],
  required_evidence: [],
  dependencies: [],
  skill_dependencies: [
    { skill_id: "run-review", version: 1, digest: digestA },
    { skill_id: "training-status", version: statusVersion, digest: statusVersion === 1 ? digestA : digestB },
  ],
});
const statusOf = (version: number): SkillSnapshot => ({ ...trainingStatus, version, digest: version === 1 ? digestA : digestB });

function recapScript(view: TurnView, system: string): ModelAnswer {
  const steps = view.results.length;
  if (system.includes("PARENT_GUIDE")) {
    if (steps === 0) return call("run-review", { question: "复盘 12 月 6 日那次跑步" }, "c-review");
    if (steps === 1) return call("training-status", { question: "最近恢复怎么样" }, "c-status");
    return text("小结：跑步完成质量好，恢复平稳。");
  }
  if (system.includes("先定位活动")) {
    if (steps === 0) return call("get_activities_by_date_range", { startDay: "2026-12-06", endDay: "2026-12-06" }, "r-list");
    if (steps === 1) return call("get_activity_details", { labelId: "A1" }, "r-detail");
    return text("跑步复盘：完成质量良好。");
  }
  if (steps === 0) return call("get_daily_training_load", { startDay: "2026-11-28" }, "s-load");
  if (steps === 1) return call("get_recovery_status", {}, "s-recovery");
  return text("训练状态：负荷平稳，恢复正常。");
}

test("a parent pack turn runs its sub packs through the Gateway and returns one reply with a composed result", async () => {
  const stack = await startStack({
    intent: "training_question",
    skillOf: (question) => (question.includes("小结") ? "training-recap" : null),
    packTurn: recapScript,
    plainTurn: () => {
      throw new Error("the regular QA agent must not answer a pack turn");
    },
  });
  try {
    stack.gateway.published.set("training-recap@1", recapOf(1, 1));
    stack.setBinding(bindingOf([{ id: "training-recap", version: 1 }]));
    const reply = await stack.send({ clientTurnId: "recap-1", message: recapQuestion });
    assert.equal(reply.status, 200);
    assert.equal(reply.body.message, "小结：跑步完成质量好，恢复平稳。");
    assert.deepEqual(
      stack.callsFor("recap-1").map((call) => `${call.skill} ${call.tool_id}`),
      [
        "run-review@1 get_activities_by_date_range",
        "run-review@1 get_activity_details",
        "training-status@1 get_daily_training_load",
        "training-status@1 get_daily_recovery",
        "training-status@1 get_vendor_hrv_baseline",
      ],
    );
    const card = reply.body.card as { $type: string; data: { packs: Array<{ skill_id: string; version: number; path: string[]; outcome: string; summary?: string }> } };
    assert.equal(card.$type, "skill-pack-results");
    assert.deepEqual(
      card.data.packs.map((pack) => [pack.path.join(" > "), pack.version, pack.outcome]),
      [
        ["training-recap", 1, "ok"],
        ["training-recap > run-review", 1, "ok"],
        ["training-recap > training-status", 1, "ok"],
      ],
    );
    assert.equal(card.data.packs[1]?.summary, "跑步复盘：完成质量良好。");
    assert.equal(card.data.packs[2]?.summary, "训练状态：负荷平稳，恢复正常。");
    assert.equal(card.data.packs[0]?.summary, undefined, "the root reply is the message itself");
    assert.equal(stack.gateway.contractRequests.length, 0, "pack tools with Coach adapters need no raw contract");
    assert.equal(stack.llmRequests.filter((request) => request.kind === "skill").length, 1, "the parent is selected once");
    assert.deepEqual(stack.legacyReads, []);

    const stored = await stack.history("s1");
    const assistant = (stored.body as { messages: Array<{ role: string; content: string; card?: unknown }> }).messages.find((message) => message.role === "assistant");
    assert.equal(assistant?.content, "小结：跑步完成质量好，恢复平稳。");
    assert.equal((assistant?.card as { $type: string }).$type, "skill-pack-results", "the composed result stays reviewable in history");
  } finally {
    await stack.close();
  }
});

test("a streaming parent pack turn keeps tool progress and delivers the composed result once", async () => {
  const stack = await startStack({
    intent: "training_question",
    skillOf: () => "training-recap",
    packTurn: recapScript,
    plainTurn: () => text("普通问答"),
  });
  try {
    stack.gateway.published.set("training-recap@1", recapOf(1, 1));
    stack.setBinding(bindingOf([{ id: "training-recap", version: 1 }]));
    const streamed = await stack.stream({ clientTurnId: "recap-stream", message: recapQuestion });
    assert.equal(streamed.events.some((event) => event.event === "error"), false);
    assert.equal(streamed.done?.message, "小结：跑步完成质量好，恢复平稳。");
    assert.equal((streamed.done?.card as { $type: string }).$type, "skill-pack-results");
    const finishedTools = streamed.events
      .filter((event) => event.event === "status" && event.data.tool && event.data.tool_status === "finished")
      .map((event) => String(event.data.tool));
    assert.deepEqual(
      [...new Set(finishedTools)].sort(),
      ["get_activities_by_date_range", "get_activity_details", "get_daily_training_load", "get_recovery_status", "run-review", "training-status"],
      "each sub pack and its reads show up as tool progress",
    );
    const deltas = streamed.events.filter((event) => event.event === "text_delta").map((event) => String(event.data.delta)).join("");
    assert.equal(deltas.includes("跑步复盘：完成质量良好。"), false, "sub pack replies never leak into the reply stream");
    assert.equal(deltas.includes("训练状态：负荷平稳"), false);
  } finally {
    await stack.close();
  }
});

test("a parent keeps the sub pack versions pinned when the sub pack publishes a new version, and follows an explicit new parent", async () => {
  const stack = await startStack({
    intent: "training_question",
    skillOf: () => "training-recap",
    packTurn: recapScript,
    plainTurn: () => text("普通问答"),
    onPackRequest: (index) => {
      if (index === 1) stack.setBinding(bindingOf([{ id: "training-recap", version: 2 }]));
    },
  });
  try {
    stack.gateway.published.set("training-recap@1", recapOf(1, 1));
    stack.gateway.published.set("training-status@2", statusOf(2));
    stack.gateway.published.set("training-recap@2", recapOf(2, 2));
    stack.setBinding(bindingOf([{ id: "training-recap", version: 1 }]));
    const inflight = await stack.send({ clientTurnId: "recap-inflight", message: recapQuestion });
    assert.equal(inflight.body.message, "小结：跑步完成质量好，恢复平稳。");
    assert.deepEqual(
      stack.callsFor("recap-inflight").map((call) => call.skill),
      ["run-review@1", "run-review@1", "training-status@1", "training-status@1", "training-status@1"],
      "the in-flight turn keeps the chain it started with",
    );
    const retry = await stack.send({ clientTurnId: "recap-inflight", message: recapQuestion });
    assert.equal(retry.body.message, "小结：跑步完成质量好，恢复平稳。");
    assert.equal(stack.callsFor("recap-inflight").length, 5, "retrying the original request replays it");

    const next = await stack.send({ clientTurnId: "recap-next", message: recapQuestion });
    assert.equal(next.body.message, "小结：跑步完成质量好，恢复平稳。");
    assert.deepEqual(
      [...new Set(stack.callsFor("recap-next").map((call) => call.skill))],
      ["run-review@1", "training-status@2"],
      "the next new turn follows the newly enabled parent",
    );

    stack.setBinding(bindingOf([{ id: "training-recap", version: 1 }]));
    await stack.send({ clientTurnId: "recap-restored", message: recapQuestion });
    assert.deepEqual(
      [...new Set(stack.callsFor("recap-restored").map((call) => call.skill))],
      ["run-review@1", "training-status@1"],
      "switching back restores the original chain",
    );
  } finally {
    await stack.close();
  }
});

test("a parent turn that fails after a sub pack ran resumes on the same chain without selecting again", async () => {
  const stack = await startStack({
    intent: "training_question",
    skillOf: () => "training-recap",
    packTurn: recapScript,
    plainTurn: () => text("普通问答"),
    failPackRequestAt: 5,
  });
  try {
    stack.gateway.published.set("training-recap@1", recapOf(1, 1));
    stack.setBinding(bindingOf([{ id: "training-recap", version: 1 }]));
    const failed = await stack.send({ clientTurnId: "recap-crash", message: recapQuestion, session: "s-recap-resume" });
    assert.equal(failed.status, 500);
    const decisions = stack.llmRequests.filter((request) => request.kind === "intent" || request.kind === "skill").length;

    const resumed = await stack.send({ clientTurnId: "recap-crash", message: recapQuestion, session: "s-recap-resume" });
    assert.equal(resumed.body.message, "小结：跑步完成质量好，恢复平稳。");
    assert.deepEqual(
      [...new Set(stack.callsFor("recap-crash").map((call) => call.skill))],
      ["run-review@1", "training-status@1"],
    );
    assert.equal(
      stack.llmRequests.filter((request) => request.kind === "intent" || request.kind === "skill").length,
      decisions,
      "the resumed run reuses the selection already stored in the checkpoint",
    );
  } finally {
    await stack.close();
  }
});

test("a pack whose evidence tool has no Coach adapter reads it through its published Gateway contract", async () => {
  const rawSnapshot: SkillSnapshot = {
    skill_id: "raw-recovery",
    version: 1,
    digest: digestA,
    name: "原始恢复",
    summary: "直接读取恢复日序列",
    scenarios: ["恢复"],
    files: { "SKILL.md": "RAW_GUIDE：查询最近 14 天的恢复日序列。" },
    references: [],
    required_evidence: ["get_daily_recovery"],
    dependencies: [{ tool_id: "get_daily_recovery", version: 1, required: true, available: true, access: "read" }],
  };
  const stack = await startStack({
    intent: "training_question",
    skillOf: () => "raw-recovery",
    packTurn: (view) =>
      view.results.length === 0 ? call("get_daily_recovery", { dateFrom: "2026-11-29", dateTo: "2026-12-12" }, "raw-1") : text("最近 14 天有恢复数据。"),
    plainTurn: () => text("普通问答"),
  });
  try {
    stack.gateway.published.set("raw-recovery@1", rawSnapshot);
    stack.setBinding(bindingOf([{ id: "raw-recovery", version: 1 }]));
    const reply = await stack.send({ clientTurnId: "raw-1", message: "最近恢复怎么样？" });
    assert.equal(reply.body.message, "最近 14 天有恢复数据。");
    assert.deepEqual(stack.callsFor("raw-1"), [{ tool_id: "get_daily_recovery", tool_version: 1, skill: "raw-recovery@1", user_id: athleteA }]);
    assert.deepEqual(stack.gateway.contractRequests, [[{ tool_id: "get_daily_recovery", version: 1 }]]);
    const offered = (packRequestsOf(stack)[0]?.body.tools as Array<{ function: { name: string; description: string } }>).find((entry) => entry.function.name === "get_daily_recovery");
    assert.equal(offered?.function.description, "get_daily_recovery 日序列");
    assert.equal(reply.body.card, undefined, "a single pack turn carries no composed result");
  } finally {
    await stack.close();
  }
});

function packRequestsOf(stack: Awaited<ReturnType<typeof startStack>>) {
  return stack.llmRequests.filter((request) => request.kind === "pack");
}

test("本周和下周排课经 Gateway 读取已激活半马计划，和夜检共用任务，SSE 与历史保留任务卡", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: Date.parse("2026-12-13T15:59:00Z") });
  const { artifact } = createTestCompletedOutcomeV3({ totalWeeks: 13 });
  const planId = "99999999-8888-7777-6666-555555555555";
  const content = {
    ...masterPlanToContent(artifact.plan, planId, { weekly_run_days_max: 6 }),
    master_plan_id: planId,
    start_date: "2026-12-07",
    end_date: "2027-03-06",
    goal: { race_date: "2027-03-06", race_name: "半马", distance: "HM", target_time: "1:19:59" },
    policy: artifact.policy,
    anchor: artifact.anchor,
    skeleton: artifact.skeleton,
    weekly_docs: [],
  };
  const jobs: PlanJob[] = [];
  let currentPlan = planId;
  let hasFirstWeek = true;
  let injured = false;
  const stack = await startStack({
    intent: "weekly_plan",
    skillOf: () => "training-status",
    plainTurn: () => text("查看课表"),
    packTurn: () => text("状态"),
  }, {
    weeklyPlans: {
      async getInjuryState() {
        return injured ? { master_plan_id: planId, mode: "rest", detail: "", maintenance_km: null, needs_verdict: false, last_checkin_day: null, last_checkin_answer: null } : null;
      },
      async listWeeklyPlanWeeks(user, master) {
        assert.equal(user, athleteA);
        assert.equal(master, currentPlan);
        if (!hasFirstWeek) return [];
        return [{ week_start: "2026-12-07", master_plan_id: master, revision: 1 }];
      },
    },
    planJobs: {
      async findByKey(user, key) {
        return jobs.find((row) => row.idempotencyKey === key && row.userId === user) ?? null;
      },
      async enqueue(input) {
        let job = jobs.find((row) => row.idempotencyKey === input.idempotencyKey);
        if (!job) {
          job = { ...input, jobId: `job-${jobs.length}`, status: "queued" } as PlanJob;
          jobs.push(job);
        }
        return { jobId: job.jobId, estimatedDurationSeconds: 300 };
      },
      async get(user, id) {
        return jobs.find((row) => row.jobId === id && row.userId === user) ?? null;
      },
    },
  });
  t.after(stack.close);
  stack.setBinding(bothPacks());
  const message = "帮我生成下周的课表";
  const send = async (clientTurnId: string, question = message) => (await stack.send({ clientTurnId, message: question })).body;
  const active = { planId, status: "active", revision: 1, content };
  stack.gateway.masterPlan = active;
  const turn = await stack.stream({ message, clientTurnId: "week" });
  const card = { $type: "weekly-plan-job", data: { job_id: "job-0", week_start: "2026-12-14" } };
  assert.deepEqual(turn.done?.card, card, JSON.stringify(turn));
  assert.match(String(turn.done?.message), /已提交/);
  assert.deepEqual(stack.gateway.calls.map((call) => [call.tool_id, call.context_ref.user_id, call.input]), [
    ["get_weekly_plan", athleteA, { weekName: "2026-12-14_12-20" }],
    ["get_master_plan", athleteA, { asof: "2026-12-13" }],
  ]);
  assert.deepEqual(stack.legacyReads, []);
  assert.equal(stack.llmRequests.length, 0);
  assert.equal(jobs[0]?.jobType, "generate_rolling_block");
  assert.equal(jobs[0]?.idempotencyKey, `rolling:${athleteA}:${planId}:2:20261213`);
  assert.equal(JSON.parse(jobs[0]!.inputJson).master_plan_id, planId);
  assert.deepEqual((await send("week")).card, card);
  assert.equal(stack.gateway.calls.length, 2);
  assert.match(JSON.stringify((await stack.history("s1")).body), /weekly-plan-job/);
  assert.deepEqual((await send("week2", "请帮我安排下周训练计划")).card, card);
  assert.equal(jobs.length, 1);

  const readsBeforeStatus = stack.gateway.calls.length;
  const llmBeforeStatus = stack.llmRequests.length;
  const status = await send("status", "下周课表生成了吗？");
  assert.match(String(status.message), /还在排课/);
  assert.deepEqual(status.card, card);
  assert.deepEqual((await send("carry", "嗯，目标没变，你给我生成")).card, card);
  assert.equal(jobs.length, 1, "carry-over reads the bound job and never adds another");
  assert.equal(stack.gateway.calls.length, readsBeforeStatus + 2, "each follow-up verifies the active plan");
  assert.equal(stack.llmRequests.length, llmBeforeStatus, "a bound follow-up never reaches the intent model");
  assert.deepEqual((await send("week3", "请帮我安排下周训练计划")).card, card);
  assert.equal(jobs.length, 1);

  for (const question of ["本周怎么练？", "不要帮我生成本周的课表", "本周三改成休息", "不要生成下周的课表", "下周三改成休息"]) {
    assert.equal((await send(`read-${stack.llmRequests.length}`, question)).message, "查看课表");
  }
  const llmBeforeUnbound = stack.llmRequests.length;
  assert.equal(
    (await send("unbound", "目标没变，给我生成")).message,
    "请直接告诉我要生成哪一周的课表，例如「帮我生成下周的课表」。",
  );
  assert.equal(stack.llmRequests.length, llmBeforeUnbound, "an unbound carry-over is answered without the intent model");
  assert.equal(jobs.length, 1);
  assert.equal(stack.gateway.calls.length, readsBeforeStatus + 4);
  stack.gateway.weeklyPlan = { sessions: [] };
  assert.match(String((await send("exists")).message), /已有课表/);
  stack.gateway.weeklyPlan = null;
  injured = true;
  assert.match(String((await send("injury")).message), /伤病模式/);
  injured = false;
  stack.gateway.masterPlan = { ...active, status: "archived" };
  assert.match(String((await send("archived")).message), /请先启用/);
  stack.gateway.masterPlan = null;
  assert.match(String((await send("missing")).message), /请先启用/);
  stack.gateway.masterPlan = active;
  stack.gateway.outages.add("get_weekly_plan");
  assert.match(String((await send("outage")).message), /无法确认/);
  assert.equal(jobs.length, 1);
  stack.gateway.outages.clear();
  jobs[0]!.status = "failed";
  jobs[0]!.errorCode = "publish_failed";
  assert.deepEqual((await send("retry")).card, { ...card, data: { ...card.data, job_id: "job-1" } });
  jobs[1]!.status = "done";
  assert.match(String((await send("noop")).message), /还没查到/);
  assert.equal(jobs.length, 2);

  currentPlan = "11111111-2222-3333-4444-555555555555";
  stack.gateway.masterPlan = { ...active, planId: currentPlan, content: { ...content, master_plan_id: currentPlan } };
  assert.deepEqual((await send("replaced")).card, { ...card, data: { ...card.data, job_id: "job-2" } });
  assert.equal(JSON.parse(jobs[2]!.inputJson).master_plan_id, currentPlan);

  assert.match(String((await send("sunday", "本周排课")).message), /周日/);
  t.mock.timers.setTime(Date.parse("2026-12-16T09:01:57Z"));
  hasFirstWeek = false;
  const thisWeek = "帮我生成本周的课表";
  const catchUp = await stack.stream({ message: thisWeek, clientTurnId: "catch-up" });
  assert.match(String(catchUp.done?.message), /本周仅从明天起排课.*跳过本周/);
  assert.deepEqual(stack.gateway.calls.at(-2)?.input, { weekName: "2026-12-14_12-20" });
  const catchUpCard = { ...card, data: { ...card.data, job_id: "job-3" } };
  assert.deepEqual(catchUp.done?.card, catchUpCard);
  assert.equal(jobs[3]?.idempotencyKey, `rolling:${athleteA}:${currentPlan}:2:20261216`);
  assert.deepEqual((await send("catch-up-again", "请帮我安排这周的训练计划")).card, catchUpCard);
  assert.equal(jobs.length, 4);
  stack.gateway.weeklyPlan = { sessions: [] };
  assert.match(String((await send("current-exists", thisWeek)).message), /已有课表/);
  assert.equal(jobs.length, 4);
});
