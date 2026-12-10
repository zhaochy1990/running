// Coach 对话服务层。

import { http, getToken, refreshToken, handleSessionExpired, requestSessionVersion } from './request';
import { SseParser, type SseEvent } from '../utils/sse';
import { COACH_BASE_URL, CLIENT_ID } from '../constants/config';
import type { CoachCardWire } from '../utils/coachCards';

// coach_agent_api 对话端点（见 constants/config.ts 的 COACH_BASE_URL）。
const COACH_CHAT_ENDPOINT = `${COACH_BASE_URL}/api/users/me/coach/chat`;

/**
 * 教练对话的权威目标引用（后端 `CoachTargetRef`）。首页「和教练聊一聊」把
 * 具体计划 session 作为上下文挂到一次对话：target 随每轮消息发送，服务端经
 * <coach_turn_scope> 注入模型，使其聚焦该 session（date + session_index）。
 * 赛事详情页策略卡（#396）以 kind=race 挂目标赛事：race_event_id +
 * item_type，教练据此取赛事内容并生成/更新比赛策略。
 */
export interface CoachSessionTarget {
  kind: 'master' | 'week' | 'session' | 'race';
  plan_id?: string | null;
  folder?: string | null;
  date?: string | null;
  session_index?: number | null;
  race_event_id?: number | null;
  item_type?: string | null;
}

let turnCounter = 0;

// ── 跨 tab 交接（首页「和教练聊一聊」→ 教练 tab）─────────────────────────────
// switchTab 不能携带 query，因此把待挂载的 target + 展示标签暂存到本地，
// 教练页 onShow 消费后清除。
const PENDING_CONTEXT_KEY = 'coach.pendingContext';
const STRENGTH_REVIEW_PREFIX = 'manual-strength-';
let pendingStrengthReview: { recordId: string; userId: string } | undefined;

export function strengthReviewSessionId(recordId: string): string {
  return STRENGTH_REVIEW_PREFIX + recordId;
}

export function isStrengthReviewSession(sessionId: string): boolean {
  return sessionId.toLowerCase().startsWith(STRENGTH_REVIEW_PREFIX);
}

export function openStrengthReview(recordId: string, userId: string): void {
  const handoff = { recordId, userId };
  pendingStrengthReview = handoff;
  wx.switchTab({
    url: '/pages/coach/coach',
    fail: () => {
      if (pendingStrengthReview === handoff) pendingStrengthReview = undefined;
      wx.showToast({ title: '暂时无法打开复盘', icon: 'none' });
    },
  });
}

export function takePendingStrengthReview(userId: string | undefined): string | undefined {
  const handoff = pendingStrengthReview;
  pendingStrengthReview = undefined;
  return handoff?.userId === userId ? handoff?.recordId : undefined;
}

/** 入口页交给教练页的上下文：机器可读 target + 展示标签。 */
export interface PendingCoachContext {
  target: CoachSessionTarget;
  /** 展示用，如「轻松跑 12km · 9月8日」；为空则只显示日期。 */
  label: string;
  /** 入口带入的首条用户消息（#513）：教练页建会话后自动发出，教练主动开场确认；兼作会话标题。 */
  kickoff?: string;
}

export function setPendingCoachContext(context: PendingCoachContext): void {
  try {
    wx.setStorageSync(PENDING_CONTEXT_KEY, context);
  } catch {
    /* ignore */
  }
}

/** 取走待挂载上下文（仅一次）：教练页创建会话并挂 target 后调用。 */
export function takePendingCoachContext(): PendingCoachContext | null {
  try {
    const v = wx.getStorageSync(PENDING_CONTEXT_KEY);
    if (v && typeof v === 'object' && v.target && typeof v.target.kind === 'string') {
      wx.removeStorageSync(PENDING_CONTEXT_KEY);
      // kickoff 是可选新增字段且有副作用（会替用户自动发消息）：旧数据/损坏数据
      // 里非 string 或空串一律不带。
      const context = v as PendingCoachContext;
      return typeof context.kickoff === 'string' && context.kickoff.trim()
        ? context
        : { ...context, kickoff: undefined };
    }
  } catch {
    /* ignore */
  }
  return null;
}

// ── 流式（SSE）发送 ──────────────────────────────────────────────────────────
// 请求体与同步路径相同，但 header 带 `Accept: text/event-stream`，服务端（coach_agent_api
// routes/chat.ts）据此走 streamSSE：status（phase 阶段）、text_delta（正文分段）、
// done（完整 message）、error。小程序用 wx.request + enableChunked + onChunkReceived
// 接收分块，经 utils/sse 解析。

export type CoachPhase = 'in_subagent' | 'running_tool' | 'analyzing';

export type CoachStreamEvent =
  | { kind: 'status'; phase: CoachPhase; subagent?: string; tool?: string; toolStatus?: string }
  /** 工具调用前的一句话进度说明（不是回答正文），展示在进度区。 */
  | { kind: 'narration'; delta: string }
  | { kind: 'delta'; delta: string };

/** done 事件的 data（`{ turn_id, ...toPublicResponse }`）；非流式降级时同步 JSON 也走这里。
 * card：本轮 intent 命中的结构化产物信封 `{ $type, data }`（$type = 渲染器 key，
 * 如 'race-strategy'；未来 'weekly-plan' / 'master-plan'），聊天页经
 * utils/coachCards 翻译成通知卡片。旧后端的 race_strategy / race_strategy_saved
 * 字段已随「生成即落库」一起退场（落库改由用户在报告页「应用」触发）。 */
export interface CoachDone {
  turn_id?: string;
  status?: string;
  message?: string;
  interrupt?: unknown;
  card?: CoachCardWire;
}

export interface CoachStreamCallbacks {
  onEvent?: (event: CoachStreamEvent) => void;
  onComplete?: (done: CoachDone) => void;
  onError?: (error: { code: string; message: string }) => void;
}

export interface CoachStreamHandle {
  abort: () => void;
}

function safeParse(s: string): Record<string, unknown> {
  try {
    const v = JSON.parse(s);
    return v && typeof v === 'object' ? (v as Record<string, unknown>) : {};
  } catch {
    return {};
  }
}

function readCoachDone(value: unknown, clientTurnId: string): CoachDone | undefined {
  const wire = typeof value === 'string' ? safeParse(value) : value;
  if (wire === null || typeof wire !== 'object' || Array.isArray(wire)) return undefined;
  const result = wire as Record<string, unknown>;
  const replyTurnId = result.turn_id ?? result.client_turn_id;
  if (replyTurnId !== undefined && replyTurnId !== clientTurnId) return undefined;
  if (result.status === 'needs_input' && result.interrupt != null) return result as CoachDone;
  if (result.status !== undefined && result.status !== 'completed') return undefined;
  const card = result.card as Record<string, unknown> | undefined;
  if (typeof result.message !== 'string' && typeof card?.$type !== 'string') return undefined;
  return { ...(result as CoachDone), status: 'completed' };
}

/**
 * 流式发送一轮 Coach 对话。回调式 API：onEvent（status 阶段 / text_delta 分段）、
 * onComplete（done，携带完整 message）、onError。返回 { abort } 句柄。
 *
 * 401 自动处理：刷新 token 后重试一次；刷新失败清会话回登录页。旧基础库未触发
 * enableChunked 时整体响应落在 success.data（整段 SSE 文本），解析器一次性喂入，
 * 行为等价于同步返回，不会挂起。
 */
export function sendCoachChatStream(
  message: string,
  sessionId = 'mini-default',
  clientTurnId = `mini-${Date.now()}-${++turnCounter}`,
  target?: CoachSessionTarget,
  callbacks: CoachStreamCallbacks = {},
): CoachStreamHandle {
  const sessionVersion = requestSessionVersion;
  let task: ReturnType<typeof wx.request> | null = null;
  let disposed = false;
  let retried = false;
  let terminalReached = false;

  const complete = (value: unknown): void => {
    if (disposed || terminalReached || !checkSession()) return;
    const done = readCoachDone(value, clientTurnId);
    if (!done) return;
    terminalReached = true;
    callbacks.onComplete?.(done);
  };

  const dispatch = (ev: SseEvent): void => {
    if (disposed || terminalReached || !checkSession()) return;
    const data = safeParse(ev.data);
    if (data.turn_id !== undefined && data.turn_id !== clientTurnId) return;
    if (ev.event === 'done') {
      complete(data);
    } else if (ev.event === 'error') {
      terminalReached = true;
      const e = data;
      callbacks.onError?.({ code: (e.code as string) ?? 'coach_turn_failed', message: (e.message as string) ?? 'coach turn failed' });
    } else if (ev.event === 'status') {
      const d = data;
      callbacks.onEvent?.({
        kind: 'status',
        phase: d.phase as CoachPhase,
        subagent: d.subagent as string | undefined,
        tool: d.tool as string | undefined,
        toolStatus: d.tool_status as string | undefined,
      });
    } else if (ev.event === 'narration') {
      const d = data;
      callbacks.onEvent?.({ kind: 'narration', delta: typeof d.delta === 'string' ? d.delta : '' });
    } else if (ev.event === 'text_delta') {
      const d = data;
      callbacks.onEvent?.({ kind: 'delta', delta: typeof d.delta === 'string' ? d.delta : '' });
    }
  };

  const failOnce = (code: string, message: string): void => {
    if (disposed || terminalReached) return;
    terminalReached = true;
    callbacks.onError?.({ code, message });
  };

  const checkSession = (): boolean => {
    if (sessionVersion === requestSessionVersion) return true;
    failOnce('session_changed', '当前账号已退出或切换');
    return false;
  };

  const attempt = (token: string): void => {
    if (disposed || !checkSession()) return;
    // parser 每次 attempt 新建：401 刷新重试后不残留上一轮未清空的字节缓冲。
    const parser = new SseParser();
    let cancelled = false;
    let sawChunk = false;
    let statusCode = 0;
    let reqTask: ReturnType<typeof wx.request> | null = null;

    const handle401 = (): void => {
      if (cancelled || disposed || !checkSession()) return;
      if (retried) {
        failOnce('unauthorized', '授权过期');
        return;
      }
      retried = true;
      cancelled = true;
      try {
        reqTask?.abort();
      } catch {
        /* abort 触发的 fail 由 cancelled 忽略 */
      }
      task = null;
      refreshToken()
        .then((newToken) => attempt(newToken))
        .catch(() => {
          if (!checkSession()) return;
          handleSessionExpired();
          failOnce('session_expired', '登录已过期');
        });
    };

    reqTask = wx.request({
      url: COACH_CHAT_ENDPOINT,
      method: 'POST',
      // 赛季计划生成的 turn 是分钟级的（kernel 全阶段同步跑），wx.request 默认
      // 60s 会在生成中途掐断连接。服务端单 turn 预算 10 分钟（超时出失败文案），
      // 客户端放宽到 11 分钟，保证文案先于客户端超时到达。
      timeout: 660_000,
      data: {
        session_id: sessionId,
        message,
        client_turn_id: clientTurnId,
        ...(target ? { target } : {}),
      },
      header: {
        'Content-Type': 'application/json',
        'X-Client-Id': CLIENT_ID,
        Accept: 'text/event-stream',
        Authorization: `Bearer ${token}`,
      },
      enableChunked: true,
      success: (res) => {
        if (cancelled || disposed || !checkSession()) return;
        if (res.statusCode === 401) {
          handle401();
          return;
        }
        if (res.statusCode < 200 || res.statusCode >= 300) {
          failOnce(`http_${res.statusCode}`, `请求失败(${res.statusCode})`);
          return;
        }
        // 旧基础库未触达 enableChunked：整段 SSE 文本在 res.data，一次性喂入。
        if (!sawChunk && !terminalReached && res.data != null) {
          const text = typeof res.data === 'string' ? res.data : '';
          if (text) {
            const events = parser.feed(text);
            for (const ev of events) dispatch(ev);
          }
          complete(res.data);
        }
        // 兜底：2xx 到达却没解析出 done/error —— 先 flush 残余字节，恢复被截断的
        // done/error 事件；仍没有才算失败，避免页面一直停在流式状态。
        if (!terminalReached) {
          const residual = parser.flush();
          for (const ev of residual) dispatch(ev);
        }
        if (!terminalReached) failOnce('empty', '连接已结束，本轮没有收到完整回复');
      },
      fail: (err) => {
        if (cancelled || disposed || !checkSession()) return;
        failOnce('network', err.errMsg || 'network error');
      },
    });
    task = reqTask;

    if (reqTask.onHeadersReceived) {
      reqTask.onHeadersReceived((res) => {
        statusCode = res.statusCode;
        if (res.statusCode === 401) handle401();
      });
    }
    if (reqTask.onChunkReceived) {
      reqTask.onChunkReceived((res) => {
        if (cancelled || disposed || statusCode === 401 || !checkSession()) return;
        sawChunk = true;
        const events = parser.feed(res.data);
        for (const ev of events) dispatch(ev);
      });
    }
  };

  getToken().then((token) => {
    if (disposed) return;
    attempt(token ?? '');
  });

  return {
    abort() {
      disposed = true;
      try {
        task?.abort();
      } catch {
        /* ignore */
      }
    },
  };
}

// GET /api/users/me/coach/sessions/{session_id}/messages 的历史行（stride-coach-api）。
// 只含 user / assistant 两种气泡；assistant 正文即 GFM markdown。
// card：结构化产物信封（与 done.card 同形），挂在产生它的 assistant 行上，
// 用于重开会话时恢复通知卡片；卡片功能上线前的历史行无此字段。
export interface CoachHistoryMessage {
  role: 'user' | 'assistant';
  content: string;
  card?: CoachCardWire;
}

export interface CoachHistoryResponse {
  session_id: string;
  thread_id: string;
  messages: CoachHistoryMessage[];
  strength_review?: { record_id: string; name: string; started_at: string };
}

/**
 * 拉取某会话的完整历史。同一 sessionId 与服务端 thread 一一对应；
 * 页面 onLoad 用它恢复对话，切页/刷新后不再丢历史。
 */
export function fetchCoachHistory(sessionId = 'mini-default'): Promise<CoachHistoryResponse> {
  return http.get<CoachHistoryResponse>(
    `${COACH_BASE_URL}/api/users/me/coach/sessions/${encodeURIComponent(sessionId)}/messages`,
  );
}

// GET /api/users/me/coach/sessions —— 列出当前用户所有教练会话（历史抽屉用）。
// 每项含 session_id、updated_at、preview（首条用户消息，可为空）。
export interface CoachSessionSummary {
  session_id: string;
  updated_at?: string | null;
  preview?: string;
}

export interface CoachSessionsResponse {
  sessions: CoachSessionSummary[];
}

/**
 * 拉取当前用户的教练会话列表（新→旧）。供历史抽屉展示；
 * 后端未部署/网络异常时由调用方回退到本地列表，不阻塞会话功能。
 */
export function fetchCoachSessions(): Promise<CoachSessionsResponse> {
  return http.get<CoachSessionsResponse>(`${COACH_BASE_URL}/api/users/me/coach/sessions`);
}

// ── 教练聊天分享公开读取（devops#715/#718）───────────────────────────────────

/** 分享快照消息行（server publicResponse.SessionHistoryMessage 投影），与
 *  CoachHistoryMessage 同形：user / assistant 气泡，assistant 可带卡片信封。 */
export interface CoachShareMessage {
  role: 'user' | 'assistant';
  content: string;
  card?: CoachCardWire;
}

/** GET /api/coach-shares/{sid} 200 快照：30 天过期（410 expired）在服务端
 *  读取时计算，频控 60/min/IP（429）。sharer_name 快照未带时不出现。 */
export interface CoachShareSnapshot {
  status: 'active';
  sharer_name?: string;
  message_count: number;
  created_at: string;
  wxacode_url: string | null;
  messages: CoachShareMessage[];
}

/**
 * 公开读取分享快照（阅读端 devops#718）：免登录不发 Authorization
 * （{auth:false}，同 workout-share / strategy-share 的公开端点）。
 * 404 不存在（含非法 sid）/ 410 过期由调用方按状态码分流空态。
 */
export function getCoachShare(sid: string): Promise<CoachShareSnapshot> {
  return http.get<CoachShareSnapshot>(`/api/coach-shares/${encodeURIComponent(sid)}`, {
    auth: false,
  });
}

// ── 分享创建（devops#715 服务端契约，devops#717 客户端接入）──────────────────

/** POST /api/users/me/coach/sessions/:id/share 的响应。201 fresh（reused:false）
 *  / 200 同选集幂等复用（reused:true）；wxacode_url 可为 null（服务端 fail-soft）。 */
export interface CoachShareCreateResult {
  /** 22 位 base62 分享 id，阅读端路径 ?sid= 用。 */
  sid: string;
  reused: boolean;
  wxacode_url: string | null;
}

/**
 * 创建一条教练对话分享快照。只传所选消息的**服务端投影序号**（升序去重 ≤30，
 * 去重/排序服务端也会做）；服务端自己重投影 checkpoint 抽取消息，客户端伪造
 * 不了内容。超限（>30 条 / 体积）返回 422 中文提示；序号越界 400 invalid_indices。
 */
export function createCoachShare(
  sessionId: string,
  indices: number[],
  sharerName?: string,
): Promise<CoachShareCreateResult> {
  return http.post<CoachShareCreateResult, { indices: number[]; sharer_name?: string }>(
    `${COACH_BASE_URL}/api/users/me/coach/sessions/${encodeURIComponent(sessionId)}/share`,
    { indices, ...(sharerName ? { sharer_name: sharerName } : {}) },
  );
}
