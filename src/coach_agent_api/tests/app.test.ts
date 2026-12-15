import assert from "node:assert/strict";
import test from "node:test";
import { Command } from "@stride/coach-agent";
import { createApp } from "../src/app.js";
import { AuthError } from "../src/auth.js";
import { ThreadBusyError } from "../src/turn/errors.js";
import { createInMemoryTurnCoordinator } from "../src/turn/index.js";
import { CoordinatedTurnRunner } from "../src/turn/coordinator.js";
import { InMemoryTurnState } from "../src/turn/receiptStore.js";

const fingerprintTurn = (payload: unknown) => createInMemoryTurnCoordinator().getFingerprint(payload);
/** streamEvents stub for tests that must never stream. */
const neverStream = () => {
  throw new Error("must not stream");
};

test("health is public", async () => {
  const app = createApp({
    jwtVerifier: {
      async verify() {
        throw new AuthError("no");
      },
    },
    coachInvoker: {
      async invoke() {
        throw new Error("must not invoke");
      },
      streamEvents: neverStream,
    },
  });
  const response = await app.request("/health");
  assert.equal(response.status, 200);
  assert.deepEqual(await response.json(), { status: "ok" });
});

test("OpenAPI document describes the live routes and bearer authentication", async () => {
  const app = createApp({
    jwtVerifier: {
      async verify() {
        throw new Error("must not verify");
      },
    },
    coachInvoker: {
      async invoke() {
        throw new Error("must not invoke");
      },
      streamEvents: neverStream,
    },
  });
  const response = await app.request("/openapi.json");
  assert.equal(response.status, 200);
  const document = (await response.json()) as Record<string, unknown>;
  assert.equal(document.openapi, "3.1.0");
  const paths = document.paths as Record<string, Record<string, unknown>>;
  assert.ok(paths["/health"]?.get);
  const chat = paths["/api/users/me/coach/chat"]?.post as Record<string, unknown>;
  assert.deepEqual(chat.security, [{ bearerAuth: [] }]);
  const components = document.components as Record<string, unknown>;
  assert.ok((components.schemas as Record<string, unknown>).ChatRequest);
});

test("Swagger UI is served for the OpenAPI document", async () => {
  const app = createApp({
    jwtVerifier: {
      async verify() {
        throw new Error("must not verify");
      },
    },
    coachInvoker: {
      async invoke() {
        throw new Error("must not invoke");
      },
      streamEvents: neverStream,
    },
  });
  const response = await app.request("/docs");
  assert.equal(response.status, 200);
  assert.match(response.headers.get("content-type") ?? "", /^text\/html/);
  const html = await response.text();
  assert.match(html, /Coach Agent API documentation/);
  assert.match(html, /\/openapi\.json/);
  assert.match(html, /swagger-ui-dist@5\.32\.14/);
  assert.match(html, /persistAuthorization: false/);
  assert.match(html, /integrity="sha384-/);
  assert.doesNotMatch(html, /swagger-ui-dist(?!@5\.32\.14)/);
});

test("chat derives user and thread identity from the verified token", async () => {
  let invocation: { input: unknown; config: Record<string, unknown> } | undefined;
  const app = createApp({
    jwtVerifier: {
      async verify(header) {
        assert.equal(header, "Bearer signed");
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke(input, config) {
        invocation = { input, config };
        return { messages: [{ type: "ai", content: "训练状态稳定。" }] };
      },
      streamEvents: neverStream,
    },
  });
  const response = await app.request("/api/users/me/coach/chat", {
    method: "POST",
    headers: {
      authorization: "Bearer signed",
      "content-type": "application/json",
    },
    body: JSON.stringify({
      session_id: "session-1",
      client_turn_id: "turn-1",
      message: "最近状态怎么样？",
      timestamp: "2026-05-09T14:30:00+08:00",
      user_id: "attacker",
    }),
  });
  assert.equal(response.status, 200);
  assert.deepEqual(await response.json(), {
    status: "completed",
    message: "训练状态稳定。",
    session_id: "session-1",
    client_turn_id: "turn-1",
  });
  assert.deepEqual(invocation, {
    input: {
      messages: [
        { role: "user", content: '{"timestamp":"2026-05-09T14:30:00+08:00","message":"最近状态怎么样？"}' },
      ],
    },
    config: {
      context: {
        userId: "athlete-1",
        asof: new Intl.DateTimeFormat("en-CA", {
          timeZone: "Asia/Shanghai",
          year: "numeric",
          month: "2-digit",
          day: "2-digit",
        }).format(new Date()),
        threadId: "athlete-1:coach:session-1",
      },
      configurable: {
        thread_id: "athlete-1:coach:session-1",
        client_turn_id: "turn-1",
      },
      metadata: {
        client_turn_id: "turn-1",
        turn_fingerprint: fingerprintTurn({
          sessionId: "session-1",
          clientTurnId: "turn-1",
          message: "最近状态怎么样？",
          timestamp: "2026-05-09T14:30:00+08:00",
        }),
      },
    },
  });
});

test("chat never exposes a tool message as the public answer", async () => {
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke() {
        return {
          messages: [
            { type: "ai", content: "安全回答" },
            { type: "tool", content: "private tool payload" },
          ],
        };
      },
      streamEvents: neverStream,
    },
  });
  const response = await app.request("/api/users/me/coach/chat", {
    method: "POST",
    headers: {
      authorization: "Bearer signed",
      "content-type": "application/json",
    },
    body: JSON.stringify({
      session_id: "session-1",
      client_turn_id: "turn-1",
      message: "hi",
    }),
  });
  assert.deepEqual(await response.json(), {
    status: "completed",
    message: "安全回答",
    session_id: "session-1",
    client_turn_id: "turn-1",
  });
});

test("chat resumes an interrupt without requiring a new message", async () => {
  let input: unknown;
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke(value) {
        input = value;
        return { messages: [{ type: "ai", content: "继续处理" }] };
      },
      streamEvents: neverStream,
    },
  });
  const response = await app.request("/api/users/me/coach/chat", {
    method: "POST",
    headers: {
      authorization: "Bearer signed",
      "content-type": "application/json",
    },
    body: JSON.stringify({
      session_id: "session-1",
      client_turn_id: "turn-2",
      resume: "每周六长跑",
    }),
  });
  assert.equal(response.status, 200);
  assert.ok(input instanceof Command);
  assert.equal(input.resume, "每周六长跑");
});

test("chat accepts multi-select interrupt answers", async () => {
  let input: unknown;
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke(value) {
        input = value;
        return { messages: [{ type: "ai", content: "继续处理" }] };
      },
      streamEvents: neverStream,
    },
  });
  const response = await app.request("/api/users/me/coach/chat", {
    method: "POST",
    headers: {
      authorization: "Bearer signed",
      "content-type": "application/json",
    },
    body: JSON.stringify({
      session_id: "session-1",
      client_turn_id: "turn-2",
      resume: ["周六", "周日"],
    }),
  });
  assert.equal(response.status, 200);
  assert.ok(input instanceof Command);
  assert.deepEqual(input.resume, ["周六", "周日"]);
});

test("chat fails closed without a valid bearer token", async () => {
  const app = createApp({
    jwtVerifier: {
      async verify() {
        throw new AuthError("missing");
      },
    },
    coachInvoker: {
      async invoke() {
        throw new Error("must not invoke");
      },
      streamEvents: neverStream,
    },
  });
  const response = await app.request("/api/users/me/coach/chat", {
    method: "POST",
  });
  assert.equal(response.status, 401);
  assert.equal(response.headers.get("www-authenticate"), "Bearer");
});

test("chat validates the public request contract before invoking Coach", async () => {
  let called = false;
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke() {
        called = true;
        return {};
      },
      streamEvents: neverStream,
    },
  });
  const response = await app.request("/api/users/me/coach/chat", {
    method: "POST",
    headers: {
      authorization: "Bearer signed",
      "content-type": "application/json",
    },
    body: JSON.stringify({
      session_id: "bad/id",
      client_turn_id: "turn-1",
      message: "hi",
    }),
  });
  assert.equal(response.status, 400);
  assert.equal(called, false);
});

test("chat rejects a malformed timestamp", async () => {
  let called = false;
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke() {
        called = true;
        return {};
      },
      streamEvents: neverStream,
    },
  });
  const response = await app.request("/api/users/me/coach/chat", {
    method: "POST",
    headers: {
      authorization: "Bearer signed",
      "content-type": "application/json",
    },
    body: JSON.stringify({
      session_id: "session-1",
      client_turn_id: "turn-1",
      message: "hi",
      timestamp: "not-a-date",
    }),
  });
  assert.equal(response.status, 400);
  assert.deepEqual(await response.json(), { error: "invalid_timestamp" });
  assert.equal(called, false);
});

test("chat defaults the message timestamp to Asia/Shanghai time", async () => {
  let input: unknown;
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke(value) {
        input = value;
        return { messages: [{ type: "ai", content: "ok" }] };
      },
      streamEvents: neverStream,
    },
  });
  const response = await app.request("/api/users/me/coach/chat", {
    method: "POST",
    headers: {
      authorization: "Bearer signed",
      "content-type": "application/json",
    },
    body: JSON.stringify({
      session_id: "session-1",
      client_turn_id: "turn-1",
      message: "hi",
    }),
  });
  assert.equal(response.status, 200);
  const raw = (input as { messages: { content: string }[] }).messages[0]!.content;
  const content = JSON.parse(raw) as { timestamp: string; message: string };
  assert.equal(content.message, "hi");
  assert.notEqual(content.timestamp, undefined);
  assert.match(content.timestamp, /\+08:00$/);
  assert.equal(new Date(content.timestamp).valueOf() <= Date.now(), true);
});

test("chat replays an identical client turn and conflicts on changed input", async () => {
  let calls = 0;
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke() {
        calls += 1;
        return { messages: [{ type: "ai", content: `answer-${calls}` }] };
      },
      streamEvents: neverStream,
    },
  });
  const request = (message: string) =>
    app.request("/api/users/me/coach/chat", {
      method: "POST",
      headers: {
        authorization: "Bearer signed",
        "content-type": "application/json",
      },
      body: JSON.stringify({
        session_id: "session-1",
        client_turn_id: "turn-1",
        message,
      }),
    });
  const first = await request("same");
  const replay = await request("same");
  assert.deepEqual(await first.json(), await replay.json());
  assert.equal(calls, 1);
  const conflict = await request("changed");
  assert.equal(conflict.status, 409);
  assert.equal(calls, 1);
});

test("chat without target falls back to the thread-persisted race binding (#891)", async () => {
  let invocation: { input: unknown; config: Record<string, unknown> } | undefined;
  const persisted = { kind: "race" as const, race_event_id: 61, item_type: "HalfMarathon" };
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke(input, config) {
        invocation = { input, config };
        return { messages: [{ type: "ai", content: "bound" }] };
      },
      streamEvents: neverStream,
    },
    threadRaceTargets: {
      async get(threadId) {
        return threadId === "athlete-1:coach:session-1" ? persisted : null;
      },
      async bind() {},
      async rememberCandidates() {},
      async candidates() {
        return null;
      },
    },
  });
  const response = await app.request("/api/users/me/coach/chat", {
    method: "POST",
    headers: { authorization: "Bearer signed", "content-type": "application/json" },
    body: JSON.stringify({ session_id: "session-1", client_turn_id: "turn-race", message: "南通马怎么跑" }),
  });
  assert.equal(response.status, 200);
  const runtimeContext = invocation?.config.context as Record<string, unknown>;
  assert.deepEqual(runtimeContext.target, persisted);
  assert.equal(runtimeContext.raceTargetFromThread, true);
});

test("chat carries validated target and review context into request identity and runtime", async () => {
  let invocation: { input: unknown; config: Record<string, unknown> } | undefined;
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke(input, config) {
        invocation = { input, config };
        return { messages: [{ type: "ai", content: "scoped" }] };
      },
      streamEvents: neverStream,
    },
  });
  const target = { kind: "week", folder: "2026-08-17_08-23" };
  const reviewContext = {
    kind: "weekly_create",
    proposal: { folder: target.folder, days: [] },
  };
  const response = await app.request("/api/users/me/coach/chat", {
    method: "POST",
    headers: {
      authorization: "Bearer signed",
      "content-type": "application/json",
    },
    body: JSON.stringify({
      session_id: "session-1",
      client_turn_id: "turn-scope",
      message: "解释这个草稿",
      target,
      review_context: reviewContext,
    }),
  });
  assert.equal(response.status, 200);
  const runtimeContext = invocation?.config.context as Record<string, unknown>;
  assert.deepEqual(runtimeContext.target, target);
  assert.deepEqual(runtimeContext.reviewContext, reviewContext);
  assert.ok(invocation);
  const fingerprint = (invocation.config.metadata as Record<string, unknown>).turn_fingerprint;
  assert.equal(
    fingerprint,
    fingerprintTurn({
      sessionId: "session-1",
      clientTurnId: "turn-scope",
      message: "解释这个草稿",
      target,
      reviewContext,
    }),
  );
});

test("chat rejects review context that does not match the target week", async () => {
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke() {
        throw new Error("must not invoke");
      },
      streamEvents: neverStream,
    },
  });
  const response = await app.request("/api/users/me/coach/chat", {
    method: "POST",
    headers: {
      authorization: "Bearer signed",
      "content-type": "application/json",
    },
    body: JSON.stringify({
      session_id: "session-1",
      client_turn_id: "turn-scope",
      message: "解释这个草稿",
      target: { kind: "week", folder: "2026-08-17_08-23" },
      review_context: {
        kind: "weekly_create",
        proposal: { folder: "2026-08-24_08-30" },
      },
    }),
  });
  assert.equal(response.status, 400);
  assert.deepEqual(await response.json(), { error: "invalid_turn_scope" });
});

test("chat returns an explicit retryable response when the thread is busy", async () => {
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke() {
        throw new Error("must not invoke");
      },
      streamEvents: neverStream,
    },
    turnCoordinator: {
      getFingerprint() {
        return "fingerprint";
      },
      async run() {
        throw new ThreadBusyError("busy");
      },
    },
  });
  const response = await app.request("/api/users/me/coach/chat", {
    method: "POST",
    headers: {
      authorization: "Bearer signed",
      "content-type": "application/json",
    },
    body: JSON.stringify({
      session_id: "session-1",
      client_turn_id: "turn-1",
      message: "hi",
    }),
  });
  assert.equal(response.status, 429);
  assert.equal(response.headers.get("retry-after"), "5");
  assert.deepEqual(await response.json(), { error: "coach_thread_busy" });
});

test("chat rejects empty interrupt answers", async () => {
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke() {
        throw new Error("must not invoke");
      },
      streamEvents: neverStream,
    },
  });
  const response = await app.request("/api/users/me/coach/chat", {
    method: "POST",
    headers: {
      authorization: "Bearer signed",
      "content-type": "application/json",
    },
    body: JSON.stringify({
      session_id: "session-1",
      client_turn_id: "turn-1",
      resume: "   ",
    }),
  });
  assert.equal(response.status, 400);
});

// ── Session history ─────────────────────────────────────────────────────────

import type { CheckpointTuple } from "@stride/coach-agent";
import { toPublicHistory } from "../src/publicResponse.js";

type StubMessage = Record<string, unknown> & { content: unknown };

function stubCheckpointer(messages: StubMessage[]) {
  return {
    async getTuple() {
      return {
        checkpoint: { channel_values: { messages } },
      } as unknown as CheckpointTuple;
    },
  };
}

test("history requires a valid bearer token", async () => {
  const app = createApp({
    jwtVerifier: {
      async verify() {
        throw new AuthError("missing");
      },
    },
    coachInvoker: {
      async invoke() {
        throw new Error("must not invoke");
      },
      streamEvents: neverStream,
    },
    checkpointer: stubCheckpointer([]),
  });
  const response = await app.request("/api/users/me/coach/sessions/session-1/messages", { method: "GET" });
  assert.equal(response.status, 401);
  assert.equal(response.headers.get("www-authenticate"), "Bearer");
});

test("history derives the thread from the verified token and maps messages", async () => {
  let requestedThread: string | undefined;
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke() {
        throw new Error("must not invoke");
      },
      streamEvents: neverStream,
    },
    checkpointer: {
      async getTuple(config) {
        requestedThread = config.configurable.thread_id;
        return {
          checkpoint: {
            channel_values: {
              messages: [
                { type: "human", content: '{"timestamp":"2026-05-09T14:30:00+08:00","message":"最近状态怎么样？"}' },
                { type: "ai", content: "训练状态稳定。" },
                { type: "ai", tool_calls: [{ name: "x" }], content: "工具调用中间步骤" },
                { type: "tool", content: "私密工具输出" },
              ],
            },
          },
        } as unknown as CheckpointTuple;
      },
    },
  });
  const response = await app.request("/api/users/me/coach/sessions/session-2/messages", {
    method: "GET",
    headers: { authorization: "Bearer signed" },
  });
  assert.equal(response.status, 200);
  assert.equal(requestedThread, "athlete-1:coach:session-2");
  assert.deepEqual(await response.json(), {
    session_id: "session-2",
    thread_id: "athlete-1:coach:session-2",
    messages: [
      { role: "user", content: "最近状态怎么样？" },
      { role: "assistant", content: "训练状态稳定。" },
    ],
  });
});

test("history returns an empty list when the thread has no checkpoint", async () => {
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke() {
        throw new Error("must not invoke");
      },
      streamEvents: neverStream,
    },
    checkpointer: {
      async getTuple() {
        return undefined;
      },
    },
  });
  const response = await app.request("/api/users/me/coach/sessions/session-1/messages", {
    method: "GET",
    headers: { authorization: "Bearer signed" },
  });
  assert.equal(response.status, 200);
  assert.deepEqual(await response.json(), {
    session_id: "session-1",
    thread_id: "athlete-1:coach:session-1",
    messages: [],
  });
});

test("history restores the card envelope on the artifact turn and stays plain on later turns", async () => {
  // 信封挂在策略消息自身随 checkpoint 持久化：重开会话按行恢复卡片，后续
  // 普通轮（如「谢谢」）的行保持纯文本，多策略会话逐张保真。
  const envelope = { $type: "race-strategy", data: { race_name: "杭州马拉松", pace_segments: [{ segment: "0–10 km" }] } };
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke() {
        throw new Error("must not invoke");
      },
      streamEvents: neverStream,
    },
    checkpointer: stubCheckpointer([
      { type: "human", content: '{"timestamp":"2026-10-01T20:00:00+08:00","message":"帮我制定策略"}' },
      { type: "ai", content: "初稿如下……", additional_kwargs: { card: envelope } },
      { type: "human", content: '{"timestamp":"2026-10-01T20:05:00+08:00","message":"谢谢"}' },
      { type: "ai", content: "不客气！" },
    ]),
  });
  const response = await app.request("/api/users/me/coach/sessions/session-3/messages", {
    method: "GET",
    headers: { authorization: "Bearer signed" },
  });
  assert.equal(response.status, 200);
  assert.deepEqual(await response.json(), {
    session_id: "session-3",
    thread_id: "athlete-1:coach:session-3",
    messages: [
      { role: "user", content: "帮我制定策略" },
      { role: "assistant", content: "初稿如下……", card: envelope },
      { role: "user", content: "谢谢" },
      { role: "assistant", content: "不客气！" },
    ],
  });
});

test("history rejects an invalid session id", async () => {
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke() {
        throw new Error("must not invoke");
      },
      streamEvents: neverStream,
    },
    checkpointer: stubCheckpointer([]),
  });
  const response = await app.request("/api/users/me/coach/sessions/bad%20id/messages", {
    method: "GET",
    headers: { authorization: "Bearer signed" },
  });
  assert.equal(response.status, 400);
  assert.deepEqual(await response.json(), { error: "invalid_session_id" });
});

test("session list requires a valid bearer token", async () => {
  const app = createApp({
    jwtVerifier: {
      async verify() {
        throw new AuthError("missing");
      },
    },
    coachInvoker: {
      async invoke() {
        throw new Error("must not invoke");
      },
      streamEvents: neverStream,
    },
    checkpointer: stubCheckpointer([]),
  });
  const response = await app.request("/api/users/me/coach/sessions", { method: "GET" });
  assert.equal(response.status, 401);
  assert.equal(response.headers.get("www-authenticate"), "Bearer");
});

test("session list scopes threads to the caller and maps session_id/preview", async () => {
  let requestedUser: string | undefined;
  const app = createApp({
    jwtVerifier: {
      async verify() {
        return { userId: "athlete-1", isAdmin: false };
      },
    },
    coachInvoker: {
      async invoke() {
        throw new Error("must not invoke");
      },
      streamEvents: neverStream,
    },
    checkpointer: {
      async listThreadsForUser(userId: string) {
        requestedUser = userId;
        return [
          { sessionId: "session-2", updatedAt: "2026-05-10T09:00:00+08:00", preview: "最近状态怎么样？" },
          { sessionId: "session-1", updatedAt: "2026-05-09T09:00:00+08:00", preview: "明天该怎么跑？" },
        ];
      },
    } as never,
  });
  const response = await app.request("/api/users/me/coach/sessions", {
    method: "GET",
    headers: { authorization: "Bearer signed" },
  });
  assert.equal(response.status, 200);
  assert.equal(requestedUser, "athlete-1");
  assert.deepEqual(await response.json(), {
    sessions: [
      { session_id: "session-2", updated_at: "2026-05-10T09:00:00+08:00", preview: "最近状态怎么样？" },
      { session_id: "session-1", updated_at: "2026-05-09T09:00:00+08:00", preview: "明天该怎么跑？" },
    ],
  });
});

test("toPublicHistory unwraps user JSON, skips tool reasoning, and joins text blocks", () => {
  assert.deepEqual(
    toPublicHistory([
      { type: "human", content: '{"message":"a"}' },
      { type: "ai", content: [{ type: "text", text: "line1" }, { type: "text", text: "line2" }] },
      { type: "ai", tool_calls: [{ name: "x" }], content: "intermediate" },
      { type: "human", content: "plain not json" },
    ]),
    [
      { role: "user", content: "a" },
      { role: "assistant", content: "line1\nline2" },
      { role: "user", content: "plain not json" },
    ],
  );
});

test("a chat turn pins the effective QA skill binding into the graph invocation and a replay resolves nothing", async () => {
  const binding = { version: "d".repeat(64), skills: [{ id: "run-review", version: 1 }] };
  let resolutions = 0;
  const state = new InMemoryTurnState();
  const coordinator = new CoordinatedTurnRunner(state, state, {
    resolve: async () => {
      resolutions += 1;
      return binding;
    },
  });
  const invocations: Record<string, unknown>[] = [];
  const app = createApp({
    jwtVerifier: { async verify() { return { userId: "athlete-1", isAdmin: false }; } },
    coachInvoker: {
      async invoke(_input, config) {
        invocations.push(config);
        return { messages: [{ type: "ai", content: "训练状态稳定。" }] };
      },
      streamEvents: neverStream,
    },
    turnCoordinator: coordinator,
  });
  const send = (clientTurnId: string, message: string) =>
    app.request("/api/users/me/coach/chat", {
      method: "POST",
      headers: { authorization: "Bearer signed", "content-type": "application/json" },
      body: JSON.stringify({ session_id: "session-1", client_turn_id: clientTurnId, message }),
    });
  assert.equal((await send("turn-1", "最近状态怎么样？")).status, 200);
  assert.deepEqual((invocations[0] as { metadata: Record<string, unknown> }).metadata.skill_binding, binding);
  assert.equal((await send("turn-1", "最近状态怎么样？")).status, 200);
  assert.equal((await send("turn-2", "那恢复呢？")).status, 200);
  assert.equal(resolutions, 2, "each new turn resolves the binding once; the replay did not");
  assert.equal(invocations.length, 2);
});
