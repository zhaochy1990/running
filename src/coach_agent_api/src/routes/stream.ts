/**
 * SSE adapter for the Coach chat endpoint.
 *
 * Drives a single-pass LangGraph stream (`stream_mode: ["messages", "values"]`)
 * into the SSE event contract the client consumes:
 *
 * - `status` — phases the coach entered. `running_tool` is emitted once when a
 *   tool starts and once when it finishes (each invocation has a matching
 *   start/end). `analyzing` marks the switch from fetching data to composing the
 *   reply: it fires when the last in-flight tool lands, or — for a turn that
 *   calls no tool — when the reply text starts.
 * - `text_delta` — successive chunks of the final reply text, which the client
 *   concatenates to the message in `done`.
 * - `narration` — text the model wrote on a message that also calls tools, i.e.
 *   a note about what it is about to look up rather than part of the reply. It
 *   is progress, not answer: clients show it beside the phase label and must not
 *   append it to the reply.
 * - `done` — the same public response as the sync path (full message, usage),
 *   emitted once the run reaches its final state.
 *
 * The graph is a plain intent-router (no deepagents subagents), so there is no
 * `subagents` projection and no `in_subagent` phase. The final state arrives as
 * a `values` chunk on the same stream, so the run must be drained to completion
 * before `done` is built — a partial snapshot has no reply message.
 */
import { isFoundManualStrengthEvidence, SKILL_REPLY_EVENT } from "@stride/coach-agent";
import { getLogger } from "@stride/common";
import type { CoachStreamSource } from "../coach/coachInvoker.js";
import { toPublicResponse, tryToPublicResponse } from "../publicResponse.js";

const logger = getLogger("routes/stream");

/** Phase labels a `status` event can carry. */
export type CoachStatusPhase = "running_tool" | "analyzing";

export type ToolCallStatus = "running" | "finished" | "error";

/** A single event the adapter emits: a phase status, progress narration, or reply text. */
export type CoachStreamEvent =
  | { kind: "status"; phase: CoachStatusPhase; tool?: string; toolStatus?: ToolCallStatus }
  | { kind: "narration"; delta: string }
  | { kind: "text_delta"; delta: string };

export type CoachStreamEmitter = (event: CoachStreamEvent) => Promise<void>;

/** Structural view of a LangChain message chunk — avoids a `@langchain/core` dep. */
interface MessageLike {
  _getType?: () => string;
  content?: unknown;
  tool_calls?: Array<{ id?: string; name?: string }>;
  tool_call_id?: string;
  status?: string;
}

interface StatusPhases {
  readonly started: (tool: string) => Promise<void>;
  readonly finished: (tool: string, toolStatus: ToolCallStatus) => Promise<void>;
  readonly analyzing: () => Promise<void>;
}

/**
 * Drive a single-pass graph stream to completion while emitting status and
 * text_delta events, and return the public response for the `done` event. The
 * stream is authoritative: the last `values` chunk is the final state, so we
 * drain until it ends rather than bounding the wait — bounding it yields a
 * partial state with no reply and turns a slow-but-successful turn into an
 * error. A rejecting iterable is non-fatal only if the current turn already has a public response.
 */
export async function collectCoachStream(run: CoachStreamSource, emit: CoachStreamEmitter): Promise<Record<string, unknown>> {
  const phases = toolPhases(emit);
  const pendingTools = new Map<string, string>();
  const strengthReview = { evidenceReady: false };
  let output: unknown;
  let skillAnswerOpen = false;

  try {
    for await (const chunk of run.events) {
      const [mode, payload] = chunk;
      if (mode === "messages") {
        await handleMessage(payload, emit, phases, pendingTools, strengthReview, skillAnswerOpen);
      } else if (
        mode === "custom" &&
        typeof payload === "object" &&
        payload !== null &&
        "kind" in payload &&
        payload.kind === SKILL_REPLY_EVENT &&
        "open" in payload
      ) {
        skillAnswerOpen = payload.open === true;
      } else if (mode === "values") {
        output = payload;
      }
    }
  } catch (error) {
    // Distinguish "failed before the first values snapshot" (almost always an
    // early model/tool error — nothing usable to return) from "failed mid-stream
    // after a snapshot was seen" (a later node blew up, last snapshot is kept).
    logger.warn({ err: error, sawState: output !== undefined }, "coach stream iteration failed");
    if (!tryToPublicResponse(output)) throw error;
  }

  return withUsage(toPublicResponse(output), output);
}

/** 回复正文只来自白名单中的业务节点；orchestrator 的分类输出与
 * training / custom_workout 节点内层 agent 的结构化信封都不是正文——后者会把
 * 整段计划/课表 JSON 打进客户端打字机（分片是 token 级的，整块前缀的 echo
 * 过滤拦不住），它们的回复由节点渲染、只随最终 state 到达。 */
const REPLY_TEXT_NODES = new Set(["qa", "race_strategy", "custom_workout"]);

/** 结构化输出的伪工具名（langchain ToolStrategy/withStructuredOutput 内部
 * 生成 `extract` / `extract-N`）：是格式管道，不是运动员可见的工具工作，
 * 不产生 running_tool 状态。 */
const STRUCTURED_OUTPUT_TOOL_NAME = /^extract(-\d+)?$/;

/** Emit running_tool / analyzing / text_delta for one `messages` chunk. */
async function handleMessage(
  payload: unknown,
  emit: CoachStreamEmitter,
  phases: StatusPhases,
  pendingTools: Map<string, string>,
  strengthReview: { evidenceReady: boolean },
  skillAnswerOpen: boolean,
): Promise<void> {
  const [message, meta] = payload as [MessageLike, { langgraph_node?: string; langgraph_checkpoint_ns?: string } | undefined, ...unknown[]];
  const type = message?._getType?.();
  const inStrengthReview = meta?.langgraph_checkpoint_ns?.startsWith("strength_review:");

  // Tool-call lifecycle is extracted for EVERY node: running_tool status is
  // progress, not reply text, and the training node's in-turn context reads
  // must surface to the athlete (minutes-long generation would otherwise be a
  // silent keepalive stream). Fake structured-output tools are skipped above.
  const toolCalls = (message?.tool_calls ?? []).filter((call) => !STRUCTURED_OUTPUT_TOOL_NAME.test(call?.name ?? ""));
  for (const call of toolCalls) {
    if (!call?.name) continue;
    await phases.started(call.name);
    if (call.id !== undefined) pendingTools.set(call.id, call.name);
  }

  // Tool result end: a Tool message carrying `tool_call_id`.
  if (type === "tool") {
    if (inStrengthReview && message?.status !== "error" && isFoundManualStrengthEvidence(message?.content)) {
      strengthReview.evidenceReady = true;
    }
    const toolCallId = message?.tool_call_id;
    if (toolCallId !== undefined) {
      const name = pendingTools.get(toolCallId);
      if (name !== undefined) {
        const status = message?.status === "error" ? ("error" as const) : ("finished" as const);
        await phases.finished(name, status);
      }
      pendingTools.delete(toolCallId);
    }
  }

  // training 节点在 turn 内跑内层生成 agent，其 LLM 分片不是回复正文——turn
  // 的回复由节点渲染、只随最终 state 到达；转发这些文本会把结构化输出整段
  // JSON 打进客户端打字机。与工具调用同条的进度说明句除外：作为 narration
  // 事件转发（是进度不是答案，与工具状态同理）。没有 langgraph_node 的分片
  // 保持放行：历史消息回放与部分适配路径不携带该字段。
  const skillReply = meta?.langgraph_node === "model_request" && meta.langgraph_checkpoint_ns?.startsWith("qa:") && skillAnswerOpen;
  const strengthReviewReply = inStrengthReview && meta?.langgraph_node === "model_request" && strengthReview.evidenceReady;
  if (type === "ai" && meta?.langgraph_node !== undefined && !REPLY_TEXT_NODES.has(meta.langgraph_node) && !strengthReviewReply && !skillReply) {
    if (toolCalls.length > 0) {
      const narration = textContent(message?.content);
      if (narration.length > 0 && !isStructuredResponseEcho(narration)) await emit({ kind: "narration", delta: narration });
    }
    return;
  }

  // An AI message's text content: the reply, unless the same message also calls
  // tools — then it is the model saying what it is about to look up. That text
  // goes out as `narration` rather than reply text (a client that concatenated
  // it would prepend English progress notes to the answer), and it must not
  // flip the phase to `analyzing` while tools are still in flight.
  if (type === "ai") {
    const text = textContent(message?.content);
    if (text.length > 0) {
      if (isStructuredResponseEcho(text)) {
        // DeepSeek responses-API 在产出 ToolStrategy 结构化输出时会把信封以
        // 文本 echo 一遍（实测 race_strategy turn："Returning structured
        // response: {…}"）。它不是回复正文——最终回复以 done.message 为准——
        // 转发只会在客户端打字机里闪现整段 JSON。
        logger.info("dropped structured-response echo delta");
        return;
      }
      if (toolCalls.length > 0) {
        await emit({ kind: "narration", delta: text });
      } else {
        await phases.analyzing();
        await emit({ kind: "text_delta", delta: text });
      }
    }
  }
}

/** 文本形态的结构化输出 echo（见上）；仅匹配已知 DeepSeek 前缀与裸信封开头。 */
function isStructuredResponseEcho(text: string): boolean {
  const trimmed = text.trimStart();
  return trimmed.startsWith("Returning structured response:") || trimmed.startsWith('{"disposition"');
}

/**
 * Track tool-call in-flight count and the `analyzing` transition. `running_tool`
 * start/end keep the count balanced; `analyzing` fires once — either when the
 * last tool lands or when the reply text starts (a no-tool turn).
 */
function toolPhases(emit: CoachStreamEmitter): StatusPhases {
  let inFlight = 0;
  let analyzing = false;
  const analyzingStatus = async (): Promise<void> => {
    if (analyzing) return;
    analyzing = true;
    await emit({ kind: "status", phase: "analyzing" });
  };
  return {
    analyzing: analyzingStatus,
    async started(tool: string): Promise<void> {
      inFlight += 1;
      analyzing = false;
      await emit({ kind: "status", phase: "running_tool", tool, toolStatus: "running" });
    },
    async finished(tool: string, toolStatus: ToolCallStatus): Promise<void> {
      inFlight -= 1;
      await emit({ kind: "status", phase: "running_tool", tool, toolStatus });
      if (inFlight === 0) await analyzingStatus();
    },
  };
}

function textContent(content: unknown): string {
  if (typeof content === "string") return content;
  if (!Array.isArray(content)) return "";
  return content.flatMap((block) => (isRecord(block) && block.type === "text" && typeof block.text === "string" ? [block.text] : [])).join("\n");
}

/**
 * Attach aggregated token usage to the `done` payload. Both fields come from the
 * same authoritative final state: the reply text from `toPublicResponse`, the
 * usage by summing the AI messages' `usage_metadata` (`undefined` when none were
 * reported, so the client can omit it).
 */
function withUsage(response: Record<string, unknown>, output: unknown): Record<string, unknown> {
  const usage = usageFromOutput(output);
  return usage === undefined ? response : { ...response, usage };
}

function usageFromOutput(output: unknown): Record<string, unknown> | undefined {
  if (!isRecord(output) || !Array.isArray(output.messages)) return undefined;
  // Sum `usage_metadata` across messages: the coach runs several model steps
  // (orchestrator, business node, reply) and users want the total spend. This is
  // aggregate usage, so `input_tokens` may over-count the shared prompt prefix.
  let input = 0;
  let outputTokens = 0;
  let total = 0;
  let found = false;
  for (const message of output.messages) {
    if (!isRecord(message) || !isRecord(message.usage_metadata)) continue;
    const usage = message.usage_metadata as Record<string, unknown>;
    const i = readCount(usage.input_tokens);
    const o = readCount(usage.output_tokens);
    if (i === undefined && o === undefined) continue;
    found = true;
    input += i ?? 0;
    outputTokens += o ?? 0;
    const t = readCount(usage.total_tokens);
    total += t ?? (i ?? 0) + (o ?? 0);
  }
  return found ? { input_tokens: input, output_tokens: outputTokens, total_tokens: total } : undefined;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function readCount(value: unknown): number | undefined {
  return typeof value === "number" && Number.isFinite(value) && value >= 0 ? value : undefined;
}
