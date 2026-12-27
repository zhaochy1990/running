import { sendCoachChatStream, fetchCoachHistory, fetchCoachSessions, takePendingCoachContext, createCoachShare, isStrengthReviewSession, strengthReviewSessionId, takePendingStrengthReview } from '../../services/coach';
import type { CoachHistoryMessage, CoachSessionTarget, PendingCoachContext, CoachStreamEvent, CoachDone, CoachStreamHandle } from '../../services/coach';
import {
  applyMasterPlanFromContent,
  getCurrentMasterPlan,
  isMasterPlanApplied,
  setPendingPlanPreview,
  type CurrentSeasonPlan,
  type MasterPlanCard,
  type MasterPlanFormCard,
  type MasterPlanReplacementExpectation,
} from '../../services/master-plan';
import { enqueueGenerateMasterPlan, pollPlanJob, randomRequestId } from '../../services/plan-jobs';
import type { PlanJobPollResponse } from '../../services/plan-jobs';
import { ApiError } from '../../services/request';
import {
  deleteCustomWorkout,
  getPlanSessions,
  getWeeklyPlan,
  moveCustomWorkout,
  pushCustomWorkout,
  upsertCustomWorkout,
} from '../../services/plan';
import type { CustomWorkoutCard, PlanSessionRow, WorkoutOpCard } from '../../types/plan';
import { setPendingStrategyDraft, type RaceStrategy } from '../../services/race-strategy';
import { userStore } from '../../store/index';
import { openLogin } from '../../utils/authGate';
import { buildCoachCard, looksLikeJsonText, restoreCoachCard, shanghaiMonthDayLabel, weeklyJobView, type WeeklyJob, type CoachCardView } from '../../utils/coachCards';
import { markdownToHtml } from '../../utils/markdown';
import { initialWeeksNotice } from '../../utils/masterPlanApplyResult';
import {
  buildMasterPlanJobRequest,
  decideRetryAction,
  isValidPlanTargetTime,
  listPlanJobs,
  planJobPollBackoffMs,
  planJobPollFailureAction,
  type PlanJobProbeOutcome,
  planJobCardView,
  planJobFormValues,
  planJobResultContent,
  planJobResultView,
  readPlanJobCached,
  removePlanJob,
  savePlanJob,
  updatePlanJobRecord,
  type MasterPlanFormValues,
  type PlanJobCardView,
  type PlanJobRecord,
} from '../../utils/planJobCards';
import { PLAN_JOB_POLL_MS } from '../../utils/planJobProgress';
import { epochToShanghaiHm, epochToShanghaiYmd, shanghaiToday, weekFolderName } from '../../utils/date';
import { friendlyMessage } from '../../utils/friendlyError';
import { defaultShareAppMessage, defaultShareTimeline } from '../../utils/share';
import { theme } from '../../utils/theme';

interface CoachMessage {
  id: number;
  role: 'user' | 'assistant';
  content: string;
  // assistant 消息渲染用（GFM→HTML，经 <mp-html> 渲染）；user 消息保持纯文本。
  html?: string;
  // 结构化产物通知卡片（done.card 经 utils/coachCards 翻译）：存在时替代
  // markdown 正文渲染，content 保留作复制全文的兜底；inlineBody 产物
  // （master-plan 摘要即卡片）例外——html 同帧渲染在卡片下方。
  card?: CoachCardView;
  // user 消息：本轮 client_turn_id（重试时复用）；failed 表示发送失败需重试。
  clientTurnId?: string;
  failed?: boolean;
  // 本地合成的赛季计划 job 卡（进度/结果/失败，非 checkpoint 消息；#1024
  // R3）。job 状态以 plan-jobs 轮询为真源，卡面由 components/plan-job-card
  // 渲染；不可多选转发（不在服务端投影里）。
  planJob?: PlanJobCardView;
  // 该消息在服务端历史投影数组中的序号（分享创建 indices 用，devops#717）。
  // undefined = 不在服务端投影（欢迎语 / 失败 / 生成中），不可多选转发。
  shareIndex?: number;
  // 多选转发：可勾选（投影内已发出消息）与当前勾选态（选择模式渲染用）。
  selectable?: boolean;
  selected?: boolean;
  // 暂不渲染（表单卡提交后由 syncPlanJobCards 打标，#1024）：不删消息，保留给
  // 「修改目标」找回组件实例；渲染层按此跳过。
  hidden?: boolean;
  // 找不到历史表单时，从已提交任务恢复的本地编辑卡。
  editPlanJobId?: string;
  // 展示时间戳（HH:mm）。服务端历史无逐条时间，只有本会话内新产生的消息带。
  ts?: string;
}

/** 本地维护的会话元信息。id 与服务端 thread `{user}:coach:{id}` 一一对应。 */
interface CoachSession {
  id: string;
  title: string;
  /** 该会话锚定的计划 session（首页「和教练聊一聊」移交）；随每轮消息发送。 */
  target?: CoachSessionTarget;
  /** 展示标签，如「轻松跑 12km · 9月8日」。 */
  contextLabel?: string;
}

// 本地存储 key
const SESSIONS_KEY = 'coach.sessions';
const CURRENT_SESSION_KEY = 'coach.currentSessionId';
// 默认会话：与服务端/历史版本保持一致，保证老用户首次进入不丢历史。
const DEFAULT_SESSION_ID = 'mini-default';
const PLACEHOLDER_TITLE = '新对话';

// 服务端 status 事件的 phase → 提示文案。用户可见的就两个阶段：数据查询（工具 /
// 子 agent 在取数）→ 取数结束、模型开始出正文时切「正在分析」。
const PHASE_LABEL: Record<string, string> = {
  in_subagent: '正在查询数据…',
  running_tool: '正在查询数据…',
  analyzing: '正在分析…',
};

// 当前流式的运行期状态（单会话单流；放 module 级避免给 Page 实例加自定义属性带来的 TS 收窄问题）。
let streamAbort: CoachStreamHandle | null = null;
let streamBuffer = '';
// 已冲刷进气泡的原始正文累积（streamText 是呈现层文本：JSON 泄漏时被替换成
// 占位文案，不能反向参与累积）。
let streamRawText = '';
let streamFlushTimer: number | null = null;
// 流式气泡 id 自增：scroll-into-view 只在值变化时滚动，打字机文本不断变长，需跟着滚。
let streamScrollTick = 0;
// master-plan 应用进行中的 apply_token（串行化动作，防双击重复提交）。
let planActionInFlight = '';

// ── 赛季计划 job 卡（#1024 PR-2）───────────────────────────────────────────
// job 卡是本地合成消息：轮询定时器按 job 挂在模块级 Map（页面只有一个
// 实例），页面卸载全部清掉；pageActive 拦住卸载后才返回的请求回调（不能再
// setData）。表单投递串行化，防双击重复创建 job。
let coachPageActive = false;
const planJobTimers = new Map<string, ReturnType<typeof setTimeout>>();
let planFormSubmitInFlight = false;
// 连续轮询失败计数（指数退避；到上限只暂停轮询，绝不本地判 failed——#1029）。
const planJobPollFailures = new Map<string, number>();
// 网络持续失败而暂停轮询的 job（轻触恢复 / onShow 自动恢复，先 poll 再定状态）。
const planJobPaused = new Set<string>();
// 记录编辑中的消息和对应任务，切页回来保持展开，重复点击同一任务保留当前输入。
// 换会话或重载历史时，消息 id 会重排，清空这个映射。
const reopenedForms = new Map<number, string>();
let localPlanFormIds = new Map<string, number>();

function resetPlanFormBindings(): void {
  reopenedForms.clear();
  localPlanFormIds = new Map();
}

function clearPlanJobTimers(): void {
  for (const timer of planJobTimers.values()) clearTimeout(timer);
  planJobTimers.clear();
}

function sessionPlanJobs(sessionId: string): PlanJobRecord[] {
  return listPlanJobs().filter((job) => job.sessionId === sessionId);
}

function findPlanFormMessage(forms: CoachMessage[], record: PlanJobRecord): CoachMessage | undefined {
  if (typeof record.formShareIndex === 'number') {
    return forms.find((form) => form.shareIndex === record.formShareIndex);
  }
  const localId = localPlanFormIds.get(record.jobId);
  const local = forms.find((form) => form.shareIndex === undefined && form.id === localId);
  if (local) return local;
  // 没拿到投影序号时，在历史中找与源卡片唯一匹配的表单。
  const sourceGoal = record.formSourceGoal;
  const goalToMatch = sourceGoal ?? (typeof record.formMessageId === 'number' ? record.request.goals?.[0] : undefined);
  if (!goalToMatch) return undefined;
  const matchingHistory = forms.filter((form) => {
    if (form.ts || form.shareIndex === undefined) return false;
    const goal = (form.card?.data as MasterPlanFormCard | undefined)?.goal;
    return goal && goal.race_name.trim() === goalToMatch.race_name.trim() &&
      goal.distance === goalToMatch.distance && goal.race_date === goalToMatch.race_date &&
      (!sourceGoal || goal.target_time === sourceGoal.target_time);
  });
  return matchingHistory.length === 1 ? matchingHistory[0] : undefined;
}

function planFormMessages(messages: CoachMessage[]): CoachMessage[] {
  return messages.filter((message) => message.card?.type === 'master-plan-form' && !message.editPlanJobId);
}

function syncPlanFormVisibility(base: CoachMessage[], records: PlanJobRecord[]): CoachMessage[] {
  const forms = planFormMessages(base);
  const submittedIds = new Set(records.map((job) => findPlanFormMessage(forms, job)?.id));
  const hideAllForms = records.some((job) => job.status === 'running');
  return base.map((message) => {
    if (message.card?.type !== 'master-plan-form') return message;
    // 失败卡也从「修改目标」回填提交值，避免原始预填值重新出现。
    const hidden = !reopenedForms.has(message.id) && (hideAllForms || submittedIds.has(message.id));
    if (hidden === Boolean(message.hidden)) return message;
    return { ...message, hidden, selectable: !hidden && message.shareIndex !== undefined, selected: hidden ? false : message.selected };
  });
}

/** 当前时刻（或给定时刻）→ 上海时区 HH:mm（HARD 时区规则）。 */
function currentTimeHhmm(date: Date = new Date()): string {
  return epochToShanghaiHm(date.getTime());
}

/** 本地 job 记录 → 卡片视图（applied/paused 是本页运行期状态）。 */
function jobCardView(record: PlanJobRecord): PlanJobCardView {
  return planJobCardView(
    record,
    record.status === 'done' && isMasterPlanApplied(record.jobId),
    planJobPaused.has(record.jobId),
  );
}

function planJobMessage(record: PlanJobRecord): CoachMessage {
  return {
    id: ++seq,
    role: 'assistant',
    content: '训练计划生成',
    ts: currentTimeHhmm(new Date(record.createdAt)),
    planJob: jobCardView(record),
    selectable: false,
  };
}

// ── 多选转发（devops#717）────────────────────────────────────────────────────
// 单次分享条数上限（与服务端 422 口径一致）。
const MAX_SHARE_MESSAGES = 30;
// 分享阅读端页面（P5 落地，路径先按 epic #713 定稿写死）。
const COACH_SHARE_PAGE = '/pages/coach-share/coach-share';
// 当前会话已加载的服务端投影长度：历史加载后 = history.messages.length，
// 之后每条确认落库的新消息（finishStream）递增。本地新气泡按它领投影序号。
let projectionLength = 0;
let activeHistoryLoad: { sessionId: string } | undefined;
let unsubscribeStrengthReviewer: (() => void) | undefined;
// 最近一次历史加载是否失败。失败时本地投影序号不可信（欢迎语兜底视图缺服务端
// 前缀），多选入口 toast 拦截，onShow 静默重拉直到同步成功。
let historySyncFailed = false;
// 分享封面本地临时路径（canvas 预生成，5:4）；生成失败保持空，回落默认截图。
let shareCoverPath = '';
let shareCoverTimer: number | null = null;

/** needs_input 时后端 interrupt 里的可展示文本（AskUserQuestionPayload 的 question 优先）。 */
function interruptText(interrupt: unknown): string | undefined {
  if (typeof interrupt === 'string') return interrupt;
  if (interrupt && typeof interrupt === 'object') {
    const o = interrupt as Record<string, unknown>;
    if (typeof o.question === 'string' && o.question) return o.question;
    if (typeof o.header === 'string' && o.header) return o.header;
  }
  return undefined;
}

/** 本地消息的展示时间戳（HH:mm）。 */
/** 清掉一组消息的勾选态（退出选择模式 / 重新全选前的复位）。 */
function clearSelectionFlags(messages: CoachMessage[]): CoachMessage[] {
  return messages.map((m) => (m.selected ? { ...m, selected: false } : m));
}

/** 封面气泡里的正文节选：去掉 markdown 装饰符并压成单行。 */
function plainExcerpt(text: string): string {
  return text
    .replace(/[#*`>|_~]/g, '')
    .replace(/\s+/g, ' ')
    .trim()
    .slice(0, 60);
}

/** 分享封面 canvas 2d 上下文的最小结构（wx typings 不带 DOM Canvas 类型）。 */
interface ShareCoverCtx {
  fillStyle: string;
  strokeStyle: string;
  font: string;
  fillRect(x: number, y: number, w: number, h: number): void;
  fillText(text: string, x: number, y: number): void;
  measureText(text: string): { width: number };
  beginPath(): void;
  moveTo(x: number, y: number): void;
  arcTo(x1: number, y1: number, x2: number, y2: number, radius: number): void;
  closePath(): void;
  fill(): void;
  stroke(): void;
}

/** 封面气泡文本折行：每行 16 个全角字符，最多两行，超长省略号收尾。 */
function coverLines(text: string): string[] {
  const perLine = 16;
  if (text.length <= perLine * 2) {
    return [text.slice(0, perLine), text.slice(perLine)].filter((line) => line.length > 0);
  }
  return [text.slice(0, perLine), `${text.slice(perLine, perLine * 2 - 1)}…`];
}

function roundRectPath(ctx: ShareCoverCtx, x: number, y: number, w: number, h: number, r: number): void {
  ctx.beginPath();
  ctx.moveTo(x + r, y);
  ctx.arcTo(x + w, y, x + w, y + h, r);
  ctx.arcTo(x + w, y + h, x, y + h, r);
  ctx.arcTo(x, y + h, x, y, r);
  ctx.arcTo(x, y, x + w, y, r);
  ctx.closePath();
}

/** 分享封面（5:4，#717）：前两条所选对话气泡节选，浅色底纯气泡、无品牌字样。
 *  纯绘制闭函数，参照配速卡海报 canvas 先例（strategy.ts drawPoster）。 */
function drawShareCover(
  ctx: ShareCoverCtx,
  width: number,
  height: number,
  picks: Array<{ role: 'user' | 'assistant'; text: string }>,
): void {
  ctx.fillStyle = theme.bg;
  ctx.fillRect(0, 0, width, height);
  ctx.fillStyle = theme.accent;
  ctx.fillRect(0, 0, width, 6);

  // 先折行算总高，气泡组整体垂直居中。
  const wrapped = picks.map((pick) => ({ isUser: pick.role === 'user', lines: coverLines(pick.text) }));
  const total = wrapped.reduce((sum, w) => sum + w.lines.length * 32 + 28, 0) + (wrapped.length - 1) * 18;
  let y = Math.max(48, (height - total) / 2);
  ctx.strokeStyle = theme.hairline;
  for (const w of wrapped) {
    ctx.font = '22px sans-serif';
    const textWidth = Math.max(...w.lines.map((line) => ctx.measureText(line).width));
    const bubbleWidth = Math.min(Math.ceil(textWidth) + 44, width - 72);
    const bubbleHeight = w.lines.length * 32 + 28;
    const x = w.isUser ? width - 36 - bubbleWidth : 36;
    // 浅色海报规格：教练白卡气泡 + 发丝线描边，用户气泡 accentTint。
    ctx.fillStyle = w.isUser ? theme.accentTint : theme.card;
    roundRectPath(ctx, x, y, bubbleWidth, bubbleHeight, 14);
    ctx.fill();
    if (!w.isUser) ctx.stroke(); // 白卡气泡加发丝线描边，避免与浅底融为一体
    ctx.fillStyle = w.isUser ? theme.accentDeep : theme.textPrimary;
    w.lines.forEach((line, i) => ctx.fillText(line, x + 22, y + 34 + i * 32));
    y += bubbleHeight + 18;
  }
}

interface CoachPageData {
  statusBarHeight: number;
  contentPaddingTop: number;
  /** 游客态（未登录）：欢迎页替代消息流，输入栏换登录引导 */
  guest: boolean;
  messages: CoachMessage[];
  input: string;
  sending: boolean;
  scrollIntoId: string;
  // 流式回复：streaming 时展示流式气泡；streamPhase 为阶段文案（无正文时显示）；
  // streamNarration 为模型工具调用前的进度说明；streamText 为累积纯文本（打字机）。
  // done 后转入 messages 的完整 markdown 消息，三者都清空。
  streaming: boolean;
  streamPhase: string;
  streamNarration: string;
  streamText: string;
  // 流式气泡 id（随打字机变长自增，drive scroll-into-view 跟随）。
  streamScrollId: string;
  // 键盘高度（px）>0 时把输入栏垫到键盘上方，避免页面被 adjust-position 顶出屏幕。
  keyboardPaddedStyle: string;
  keyboardHeight: number;
  // 会话抽屉
  drawerOpen: boolean;
  sessions: CoachSession[];
  currentSessionId: string;
  // 顶部上下文提示条：存在时表示当前会话锚定了一项计划训练。
  contextHint: string;
  strengthReviewRecordId: string;
  strengthReviewReady: boolean;
  // mp-html 样式：容器兜底颜色/字重 + 结构化 tag 样式（浅色主题）。
  containerStyle: string;
  tagStyle: Record<string, string>;
  // 多选转发（devops#717）：selectMode 时顶栏切「已选 N 条」、底栏切
  // [取消][全选][转发 N]，消息行出现勾选框。
  selectMode: boolean;
  selectCount: number;
  allSelected: boolean;
}

interface CoachPageHandlers {
  onShareAppMessage(): WechatMiniprogram.Page.ICustomShareContent | WechatMiniprogram.Page.IAsyncCustomShareContent;
  onShareTimeline(): WechatMiniprogram.Page.ICustomTimelineContent;
  onInput(e: WechatMiniprogram.Input): void;
  onKeyboardHeightChange(e: WechatMiniprogram.InputKeyboardHeightChange): void;
  onBlur(): void;
  onSend(): Promise<void>;
  onRetry(e: WechatMiniprogram.TouchEvent): void;
  onMessageLongPress(e: WechatMiniprogram.TouchEvent): void;
  /** 选择模式中点消息：可勾选的切换勾选，不可选的 toast 原因；常态空操作。 */
  onMessageTap(e: WechatMiniprogram.TouchEvent): void;
  /** 消息 footer 的复制按钮（双叠方框线性 icon，#623 决议）。 */
  onCopyFooterTap(e: WechatMiniprogram.TouchEvent): void;
  /** 不可勾选消息的 toast 原因文案（失败 / 非投影消息）。 */
  unselectableReason(message: CoachMessage): string;
  onToggleSelectAll(): void;
  copyMessageText(messageId: number): void;
  /** 结构化产物卡片 tap（卡片主体）：产物经 storage 交接后跳目标页（如报告页草稿模式）。 */
  onCardOpen(e: WechatMiniprogram.TouchEvent): void;
  /** 卡片主 CTA：导航类产物（策略）走 onCardOpen 同款跳转；动作类产物
   *  （master-plan 启用、custom-workout 保存）直调端点。 */
  refreshWeeklyJob(message: CoachMessage): Promise<void>;
  onCardCta(e: WechatMiniprogram.TouchEvent): void;
  /** 卡片次级 CTA（custom-workout 推送到手表）。 */
  onCardSecondary(e: WechatMiniprogram.TouchEvent): void;
  onCardSubOpen(e: WechatMiniprogram.CustomEvent<{ url?: string }>): void;
  onMenuTap(): void;
  onCloseDrawer(): void;
  onSearchTap(): void;
  onClearContext(): void;
  onNewConversation(): void;
  onSelectSession(e: WechatMiniprogram.TouchEvent): void;
  noop(): void;
  // 内部方法（以 this. 调用，需在接口中声明以便类型收窄）。
  loadSessions(): Promise<void>;
  loadSession(sessionId: string): Promise<void>;
  sendText(text: string): Promise<void>;
  doSend(text: string, clientTurnId: string, userMsgId: number): Promise<void>;
  startContextSession(pending: PendingCoachContext): void;
  startStrengthReview(recordId: string, userId: string): void;
  leaveStrengthReview(reload: boolean): void;
  onStrengthReviewBack(): void;
  onCoachTabReselect(): void;
  onCoachTabLeave(): void;
  currentSessionTarget(): CoachSessionTarget | undefined;
  contextHintOf(session: CoachSession | undefined): string;
  // master-plan 卡片动作（#429）：启用（含替换确认）/放弃 + 卡片状态回写。
  applyMasterPlanCard(messageId: number): Promise<void>;
  // custom-workout 卡片动作（devops#587）：保存 / 推送 + 角标回写。
  saveCustomWorkoutCard(messageId: number, opts?: { alreadyGuarded?: boolean; silent?: boolean }): Promise<PlanSessionRow | null>;
  pushCustomWorkoutCard(messageId: number): Promise<void>;
  // workout-op 确认卡动作（devops#698）：删除（modal 双重确认）/ 改期 + 终态回写。
  deleteWorkoutOpCard(messageId: number): Promise<void>;
  moveWorkoutOpCard(messageId: number): Promise<void>;
  markCustomWorkoutCard(messageId: number, badge: string, keepPrimary: boolean, keepSecondary: boolean): void;
  reconcileCustomWorkoutCards(msgs: CoachMessage[]): Promise<void>;
  applyPlanContent(
    messageId: number,
    userId: string,
    applyToken: string,
    content: Record<string, unknown>,
    expectation?: MasterPlanReplacementExpectation,
  ): Promise<void>;
  markMasterPlanCard(messageId: number, badge: string): void;
  // 赛季计划 job 卡（#1024 PR-2）：表单提交 → plan-jobs 投递 → 轮询刷卡。
  onPlanFormSubmit(e: WechatMiniprogram.CustomEvent): void;
  schedulePlanJobPoll(jobId: string, delayMs?: number): void;
  pollPlanJobOnce(jobId: string): Promise<void>;
  applyPlanJobUpdate(record: PlanJobRecord): void;
  /** 把本会话的本地 job 卡同步进消息列表（补卡/刷新/恢复轮询）。 */
  syncPlanJobCards(sessionId: string, base: CoachMessage[]): CoachMessage[];
  /** onShow：同步本地 job 卡（补卡 + 回写「已启用」角标 + 恢复在途轮询）。 */
  refreshPlanJobCards(): void;
  onPlanJobRetry(e: WechatMiniprogram.TouchEvent): void;
  onPlanJobView(e: WechatMiniprogram.TouchEvent): void;
  onPlanJobEdit(e: WechatMiniprogram.TouchEvent): void;
  /** 当前会话是否有在跑的计划生成任务（提交/重试共用护栏）。 */
  hasRunningPlanJob(): boolean;
  /** 呈现/刷新一张本地 job 卡并开始轮询（提交与重试共用）。 */
  presentPlanJobRecord(record: PlanJobRecord, previousJobId?: string): void;
  /** 落盘 + 刷当前会话的消息（单一入口）。 */
  commitPlanJobPatch(jobId: string, patch: Partial<PlanJobRecord>): PlanJobRecord | null;
  /** 轮询暂停后的恢复（轻触卡片文案触发）。 */
  onPlanJobResume(e: WechatMiniprogram.TouchEvent): void;
  fetchCurrentPlanSafely(userId: string): Promise<CurrentSeasonPlan | null | 'unknown'>;
  confirmReplacePlan(uncertain: boolean): Promise<boolean>;
  // 流式回调（事件驱动，页面内以 this. 调用）。
  handleStreamEvent(ev: CoachStreamEvent): void;
  finishStream(done: CoachDone, userMsgId: number): void;
  failStream(error: { code: string; message: string }, userMsgId: number): void;
  resetStream(): void;
  // 多选转发（内部方法，页面内以 this. 调用）。
  enterSelectMode(firstId?: number): void;
  exitSelectMode(): void;
  toggleSelect(id: number): void;
  refreshAllSelected(): void;
  scheduleShareCover(): void;
  drawShareCover(): void;
  createSelectedShare(): Promise<WechatMiniprogram.Page.ICustomShareContent>;
}

let seq = 0;

/**
 * 业务性失败（确定性复现，重试无意义）与临时失败（网络/服务端抖动，可重试）的
 * 分界（devops#891）：前者展示原因不给重试按钮，后者维持失败标记 + 重试按钮。
 * SSE 路径的业务码只有 client_turn_id_conflict；coach_turn_failed 是服务端对所有
 * 内部异常的兜底码（多为上游抖动），保持可重试。429 带 Retry-After，可重试。
 */
function isBusinessTurnError(code: string): boolean {
  if (code === 'client_turn_id_conflict') return true;
  return /^http_4(?!29)/.test(code);
}
let turnSeq = 0;
function nextClientTurnId(): string {
  return `mini-${Date.now()}-${++turnSeq}`;
}
function nextSessionId(): string {
  return `mini-${Date.now()}-${++turnSeq}`;
}
/** 状态栏高度（px）。顶部栏总高沿用固定 128rpx（与 index 页一致）。 */
function statusBarHeight(): number {
  try {
    return wx.getWindowInfo().statusBarHeight || 0;
  } catch {
    return wx.getSystemInfoSync().statusBarHeight || 0;
  }
}

function contentPaddingTopRpx(): number {
  let statusPx = statusBarHeight();
  let width = 375;
  try {
    const win = wx.getWindowInfo();
    statusPx = win.statusBarHeight;
    width = win.windowWidth || 375;
  } catch {
    const sys = wx.getSystemInfoSync();
    statusPx = sys.statusBarHeight;
    width = sys.windowWidth || 375;
  }
  const statusRpx = Math.round((statusPx * 750) / width);
  return statusRpx + 128 + 24;
}

// 欢迎语里的计划入口措辞：11–2 月是冬训季，点明「冬训计划」；其余月份用通用说法，
// 避免写死「冬训」在换季后过期。月份按上海时区取（见 utils/date）。
function planCtaLabel(): string {
  const month = Number(shanghaiToday().slice(5, 7));
  return month === 11 || month === 12 || month === 1 || month === 2 ? '冬训计划' : '训练计划';
}

function welcomeMessages(): CoachMessage[] {
  const content =
    `你好，我是你的 AI 教练。可以问我今天的训练安排、疲劳状态、配速建议，或复盘某次训练。\n\n` +
    `想系统备赛，可以让我为你制定${planCtaLabel()}。`;
  // 欢迎语不在服务端投影里（历史为空时的本地兜底）：shareIndex 缺省 → 不可多选转发。
  return [{ id: ++seq, role: 'assistant', content, html: markdownToHtml(content), selectable: false }];
}

// 游客态欢迎语（审核合规：先体验后自行登录）：以真对话形态主动介绍产品能力，
// 第一屏零登录元素；想深入提问时由 guestReply 引导登录。纯本地消息，不投影。
function guestWelcomeMessages(): CoachMessage[] {
  const intro =
    '你好，我是砺跑马拉松助手的 AI 跑步教练 👋';
  const features = [
    '**我能帮你做什么**',
    `- 制定系统性${planCtaLabel()}：根据近期训练经历规划到比赛周，每天安排具体课表`,
    '- 赛前策略：目标配速分段、补给清单、路线难度提醒',
    '- 训练复盘：结合手表同步的数据分析负荷、疲劳与进步',
    '- 课表推送：训练安排直接推送到你的运动手表',
    '',
    '你可以直接问我任何跑步训练相关的问题，先随便聊聊～',
  ].join('\n');
  const mk = (c: string): CoachMessage => ({
    id: ++seq, role: 'assistant', content: c, html: markdownToHtml(c), selectable: false,
  });
  return [mk(intro), mk(features)];
}

// 游客提问后的本地回复：不调后端（无 token 会 401 触发会话失效兜底，反而把
// 用户甩去登录页），直接以对话告知未登录拿不到运动数据，并附登录引导卡。
function guestReplyCard(): CoachCardView {
  return {
    type: 'guest-login',
    icon: '/assets/icons/person.svg',
    title: '登录后解锁完整教练服务',
    subtitle: '登录注册后我可以读取你的运动数据，给出专属的个性化指导',
    badge: '',
    buttonText: '去登录',
    secondaryButtonText: '',
    url: '',
    data: null,
    inlineBody: false,
  };
}

function guestReplyMessages(): CoachMessage[] {
  const reply =
    '你现在还没有登录，我获取不到你的运动数据 📊\n\n登录注册后，我可以结合你的训练记录、手表数据和比赛目标，给出个性化的训练安排与建议。通用的问题我现在也可以聊～';
  return [
    { id: ++seq, role: 'assistant', content: reply, html: markdownToHtml(reply), selectable: false },
    { id: ++seq, role: 'assistant', content: '登录引导', card: guestReplyCard(), selectable: false },
  ];
}

/** 卡片消息的气泡内容：inlineBody 产物（master-plan 摘要即卡片）正文摘要
 *  保留在卡片下方渲染；其余产物（race-strategy）卡片替代正文，content 留作
 *  复制兜底。 */
function cardCoachMessage(card: CoachCardView, content: string, shareIndex?: number): CoachMessage {
  if (!card.inlineBody) {
    return { id: ++seq, role: 'assistant', content: card.title, card, shareIndex, selectable: true };
  }
  return { id: ++seq, role: 'assistant', content, card, shareIndex, selectable: true, html: markdownToHtml(content) };
}

function toCoachMessage(m: CoachHistoryMessage, index: number): CoachMessage {
  if (m.role === 'assistant') {
    const restored = restoreCoachCard(m);
    if (restored) {
      return cardCoachMessage(restored.card, restored.content, index);
    }
  }
  const msg: CoachMessage = {
    id: ++seq,
    role: m.role === 'user' ? 'user' : 'assistant',
    content: m.content,
    // 消息序号映射（devops#717）：历史行序 = 服务端投影序，分享创建直接引用。
    shareIndex: index,
    selectable: true,
  };
  if (m.role === 'assistant') msg.html = markdownToHtml(m.content);
  return msg;
}

/** 从本地读会话列表；空则回退默认会话。 */
function readSessions(): CoachSession[] {
  try {
    const raw = wx.getStorageSync(SESSIONS_KEY);
    if (Array.isArray(raw)) {
      const list = raw.filter((s) => s && typeof s.id === 'string' && !isStrengthReviewSession(s.id) && typeof s.title === 'string');
      if (list.length > 0) return list as CoachSession[];
    }
  } catch {
    /* ignore */
  }
  return [{ id: DEFAULT_SESSION_ID, title: '与教练的对话' }];
}

function writeSessions(list: CoachSession[]): void {
  try {
    wx.setStorageSync(SESSIONS_KEY, list);
  } catch {
    /* ignore */
  }
}

function readCurrentSessionId(): string {
  try {
    const id = wx.getStorageSync(CURRENT_SESSION_KEY);
    if (typeof id === 'string' && id && !isStrengthReviewSession(id)) return id;
  } catch {
    /* ignore */
  }
  return DEFAULT_SESSION_ID;
}

function writeCurrentSessionId(id: string): void {
  try {
    wx.setStorageSync(CURRENT_SESSION_KEY, id);
  } catch {
    /* ignore */
  }
}

/** 截取消息正文作为会话标题。 */
function titleFromText(text: string): string {
  const trimmed = text.trim().replace(/\s+/g, ' ');
  return trimmed.length > 12 ? `${trimmed.slice(0, 12)}…` : trimmed;
}

Page<CoachPageData, CoachPageHandlers>({
  /**
   * 多选中且已有勾选 → 转发所选对话；其余（含胶囊菜单转发、未同步态）走品牌
   * 默认卡。静态字段是兜底（微信对 promise 自带 3 秒预算，超时用它）；promise
   * 里调创建端点换真 sid。封面用预生成图，生成失败回落默认截图。
   */
  onShareAppMessage() {
    if (!this.data.strengthReviewRecordId && this.data.selectMode && this.data.selectCount > 0 && !historySyncFailed) {
      return {
        ...defaultShareAppMessage(),
        ...(shareCoverPath ? { imageUrl: shareCoverPath } : {}),
        promise: this.createSelectedShare(),
      };
    }
    return defaultShareAppMessage();
  },
  onShareTimeline: defaultShareTimeline,
  data: {
    statusBarHeight: 0,
    contentPaddingTop: 232,
    messages: welcomeMessages(),
    input: '',
    sending: false,
    streaming: false,
    streamPhase: '',
    streamNarration: '',
    streamText: '',
    streamScrollId: 'msg-streaming',
    scrollIntoId: '',
    keyboardHeight: 0,
    keyboardPaddedStyle: '',
    drawerOpen: false,
    // 游客态(未登录):欢迎页替代消息流,输入栏换登录引导(微信审核:不强制登录)
    guest: false,
    sessions: [],
    currentSessionId: DEFAULT_SESSION_ID,
    contextHint: '',
    strengthReviewRecordId: '',
    strengthReviewReady: false,
    // mp-html 样式：容器兜底 + 结构化 tag 样式，与 declaration / roadmap-detail
    // 页同源（theme 常量插值，深色视觉零变化；勿随手改色）。
    containerStyle: `color:${theme.textPrimary};font-size:13px;line-height:1.6;`,
    tagStyle: {
      p: `margin:0 0 10px;color:${theme.textPrimary};`,
      ul: `margin:0 0 10px;padding-left:20px;color:${theme.textPrimary};`,
      ol: `margin:0 0 10px;padding-left:20px;color:${theme.textPrimary};`,
      li: `margin:0 0 4px;color:${theme.textPrimary};`,
      h1: `margin:14px 0 8px;font-size:17px;line-height:1.4;font-weight:700;color:${theme.textMax};`,
      h2: `margin:14px 0 6px;font-size:15px;line-height:1.45;font-weight:700;color:${theme.textMax};`,
      h3: `margin:12px 0 6px;font-size:14px;line-height:1.45;font-weight:600;color:${theme.textPrimary};`,
      h4: `margin:10px 0 4px;font-size:13px;line-height:1.5;font-weight:600;color:${theme.textPrimary};`,
      h5: `margin:10px 0 4px;font-size:13px;line-height:1.5;font-weight:600;color:${theme.textPrimary};`,
      h6: `margin:10px 0 4px;font-size:12px;line-height:1.5;font-weight:600;color:${theme.textSecondary};`,
      blockquote:
        `margin:0 0 10px;padding-left:10px;border-left:3px solid rgba(${theme.overlayRgb},0.18);color:${theme.textSecondary};`,
      // pre 底与 declaration / roadmap-detail 同令牌 bgSunken（浅色 pre 底，devops#819）。
      pre: `margin:0 0 10px;padding:10px;background:${theme.bgSunken};border-radius:8px;overflow-x:auto;color:${theme.textPrimary};`,
      code: `font-family:monospace;background:${theme.hairline};border-radius:4px;padding:0 4px;color:${theme.textPrimary};`,
      a: `color:${theme.accentDeep};`,
      // markdownToHtml 会产出 GFM 表格；无样式时无边框无对齐，不可读。
      table: `width:100%;margin:0 0 10px;border-collapse:collapse;color:${theme.textPrimary};`,
      th: `padding:6px 8px;border:1px solid rgba(${theme.overlayRgb},0.14);color:${theme.textSecondary};font-weight:600;text-align:left;`,
      td: `padding:6px 8px;border:1px solid rgba(${theme.overlayRgb},0.14);color:${theme.textPrimary};`,
    },
    selectMode: false,
    selectCount: 0,
    allSelected: false,
  },

  onLoad(options: Record<string, string | undefined> = {}) {
    coachPageActive = true;
    const sessions = readSessions();
    const currentSessionId = readCurrentSessionId();
    const current = sessions.find((s) => s.id === currentSessionId);
    this.setData({
      statusBarHeight: statusBarHeight(),
      contentPaddingTop: contentPaddingTopRpx(),
      sessions,
      currentSessionId,
      contextHint: this.contextHintOf(current),
    });
    // 本页是冷启动落地页（tabBar 首位）：先等认证 settle 再拉会话/消息，
    // 避免首屏请求在异步登录完成前发出（无 token / 过期 token）被数据面 401。
    userStore.waitForAuth().then(() => {
      const { isAuthenticated } = userStore.getState();
      if (!isAuthenticated) {
        // 未绑定/会话失效：游客态进入真对话（欢迎语即产品介绍，提问时引导
        // 登录），第一屏无登录元素（微信审核：先体验后自行选择登录）；
        // 登录成功 switchTab 回来时由 onShow 恢复加载并覆盖游客消息。
        this.setData({ guest: true, messages: guestWelcomeMessages() });
        return;
      }
      void this.loadSessions();
      if (!this.data.strengthReviewRecordId) void this.loadSession(currentSessionId);
    });
  },

  /**
   * 从后端刷新会话列表（历史抽屉数据）。成功后以服务端为准（跨设备共享）；
   * 失败（后端未部署/网络异常）保留本地列表，保证会话功能可用。
   */
  async loadSessions() {
    try {
      const res = await fetchCoachSessions();
      const locals = readSessions();
      const localOf = (id: string): CoachSession | undefined => locals.find((l) => l.id === id);
      const list: CoachSession[] = (res.sessions ?? [])
        .map((s) => {
          const local = localOf(s.session_id);
          return {
            id: s.session_id,
            title: s.preview?.trim() ? s.preview : PLACEHOLDER_TITLE,
            ...(local?.target ? { target: local.target } : {}),
            ...(local?.contextLabel ? { contextLabel: local.contextLabel } : {}),
          };
        })
        .filter((s, i, arr) => s.id && !isStrengthReviewSession(s.id) && arr.findIndex((x) => x.id === s.id) === i);
      // 后端尚未落库的新会话（本地刚新建、还没发过消息）不在列表里，
      // 保持它的条目标记在当前会话，避免抽屉里“当前”徽标失效。
      const currentId = readCurrentSessionId();
      if (currentId && !list.some((s) => s.id === currentId)) {
        const local = readSessions().find((s) => s.id === currentId);
        list.unshift(local ?? { id: currentId, title: PLACEHOLDER_TITLE });
      }
      if (list.length > 0) {
        writeSessions(list);
        this.setData({ sessions: list });
      }
    } catch {
      // 后端不可用时保留本地列表（readSessions 已带回退）。
    }
  },

  onShow() {
    const tabBar = this.getTabBar && this.getTabBar();
    if (tabBar) {
      tabBar.setData({ selected: 0 });
    }
    const { user, isAuthenticated } = userStore.getState();
    const review = takePendingStrengthReview(isAuthenticated ? user?.id : undefined);
    if (review && user) {
      takePendingCoachContext();
      this.startStrengthReview(review, user.id);
      return;
    }
    if (this.data.strengthReviewRecordId) return;
    // 游客态期间用户去登录页完成登录，switchTab 回来：退出游客态并补拉会话/消息。
    if (this.data.guest && userStore.getState().isAuthenticated) {
      this.setData({ guest: false });
      void this.loadSessions();
      void this.loadSession(this.data.currentSessionId);
    }
    // 首页「和教练聊一聊」移交的上下文：新建会话并锚定 target。
    const pending = takePendingCoachContext();
    if (pending) {
      this.startContextSession(pending);
    }
    // 上次历史加载失败的静默重拉：同步成功前多选转发保持拦截（投影序号不可信）。
    if (historySyncFailed && !this.data.guest) {
      void this.loadSession(this.data.currentSessionId);
    }
    // 赛季计划 job 卡（#1024）：补回本会话的本地卡、回写预览页启用后的
    // 「已启用」角标、并恢复在途 job 的轮询（离开页面期间状态一直由服务端推进）。
    this.refreshPlanJobCards();
  },

  onHide() {
    // tabBar 页切走只触发 onHide（不卸载）：停掉轮询，避免隐藏页持续请求；
    // 服务端继续推进，回来 onShow 的 refreshPlanJobCards 会立即拉齐。
    clearPlanJobTimers();
  },

  onUnload() {
    unsubscribeStrengthReviewer?.();
    unsubscribeStrengthReviewer = undefined;
    coachPageActive = false;
    activeHistoryLoad = undefined;
    clearPlanJobTimers();
    resetPlanFormBindings();
    // 离开页面时中止在途流式请求，避免后台继续占用连接/接收 chunk。
    this.resetStream();
    if (shareCoverTimer != null) {
      clearTimeout(shareCoverTimer);
      shareCoverTimer = null;
    }
  },

  startStrengthReview(recordId: string, userId: string) {
    this.resetStream();
    wx.hideShareMenu({ menus: ['shareAppMessage', 'shareTimeline'] });
    unsubscribeStrengthReviewer?.();
    unsubscribeStrengthReviewer = userStore.subscribe((current) => {
      if (current.isAuthenticated && current.user?.id === userId) return;
      this.setData({ guest: !current.isAuthenticated });
      this.leaveStrengthReview(false);
    });
    seq = 0;
    projectionLength = 0;
    activeHistoryLoad = undefined;
    historySyncFailed = false;
    resetPlanFormBindings();
    const sessionId = strengthReviewSessionId(recordId);
    this.setData({
      strengthReviewRecordId: recordId,
      strengthReviewReady: false,
      currentSessionId: sessionId,
      messages: [],
      scrollIntoId: '',
      input: '',
      guest: false,
      drawerOpen: false,
      contextHint: '正在加载训练记录…',
      selectMode: false,
      selectCount: 0,
      allSelected: false,
    });
    void this.loadSession(sessionId);
  },

  leaveStrengthReview(reload: boolean) {
    this.resetStream();
    wx.showShareMenu({ menus: ['shareAppMessage', 'shareTimeline'] });
    unsubscribeStrengthReviewer?.();
    unsubscribeStrengthReviewer = undefined;
    seq = 0;
    projectionLength = 0;
    activeHistoryLoad = undefined;
    historySyncFailed = true;
    resetPlanFormBindings();
    const sessionId = readCurrentSessionId();
    const session = this.data.sessions.find((item) => item.id === sessionId);
    this.setData({
      strengthReviewRecordId: '',
      strengthReviewReady: false,
      currentSessionId: sessionId,
      contextHint: this.contextHintOf(session),
      messages: this.data.guest ? guestWelcomeMessages() : welcomeMessages(),
      input: '',
      scrollIntoId: '',
    });
    if (reload) void this.loadSession(sessionId);
  },

  onStrengthReviewBack() {
    const recordId = this.data.strengthReviewRecordId;
    if (recordId) {
      wx.navigateTo({
        url: `/pages/manual-strength-detail/manual-strength-detail?recordId=${encodeURIComponent(recordId)}`,
        success: () => this.onCoachTabLeave(),
      });
    }
  },

  onCoachTabReselect() {
    if (this.data.strengthReviewRecordId) this.leaveStrengthReview(true);
  },

  onCoachTabLeave() {
    if (this.data.strengthReviewRecordId) this.leaveStrengthReview(false);
  },

  /** 入口「和教练聊一聊」：新建会话并挂 target，展示上下文提示条；带 kickoff 时自动发出首条消息。 */
  startContextSession(pending: PendingCoachContext) {
    this.resetStream();
    const newSession: CoachSession = {
      id: nextSessionId(),
      title: PLACEHOLDER_TITLE,
      target: pending.target,
      contextLabel: pending.label,
    };
    const sessions = [newSession, ...this.data.sessions];
    writeSessions(sessions);
    writeCurrentSessionId(newSession.id);
    seq = 0;
    projectionLength = 0;
    activeHistoryLoad = undefined;
    historySyncFailed = false;
    resetPlanFormBindings();
    this.setData({
      sessions,
      currentSessionId: newSession.id,
      // kickoff 入口：消息区从入口对话开始，不放通用欢迎语
      messages: pending.kickoff ? [] : welcomeMessages(),
      scrollIntoId: '',
      drawerOpen: false,
      contextHint: this.contextHintOf(newSession),
      selectMode: false,
      selectCount: 0,
      allSelected: false,
    });
    // #513：按钮已把意图说清，直接替用户发出首条消息让教练主动开场；
    // 失败时该消息带重试按钮，与手动发送一致。
    if (pending.kickoff) {
      void this.sendText(pending.kickoff);
    }
  },

  /** 当前会话锚定的计划 session；无则 undefined（普通对话）。 */
  currentSessionTarget(): CoachSessionTarget | undefined {
    const s = this.data.sessions.find((x) => x.id === this.data.currentSessionId);
    return s?.target;
  },

  /** 上下文提示条文案；无标签返回空（不显示）。 */
  contextHintOf(session: CoachSession | undefined): string {
    if (!session?.contextLabel) return '';
    return `正在围绕「${session.contextLabel}」对话`;
  },

  /** 清空当前会话的 target：不再围绕该训练对话，后续消息不带 target。 */
  onClearContext() {
    if (this.data.strengthReviewRecordId) {
      this.leaveStrengthReview(true);
      return;
    }
    const id = this.data.currentSessionId;
    const sessions = this.data.sessions.map((s) =>
      s.id === id ? { ...s, target: undefined, contextLabel: undefined } : s,
    );
    writeSessions(sessions);
    this.setData({ sessions, contextHint: '' });
  },

  /**
   * 加载指定会话的历史。会话不存在（新会话）时保留欢迎语；
   * 加载失败（后端未配置/网络异常）时也保留欢迎语，便于继续提问。
   */
  async loadSession(sessionId: string) {
    if (this.data.currentSessionId !== sessionId) return;
    const load = { sessionId };
    activeHistoryLoad = load;
    const isCurrent = () => coachPageActive && activeHistoryLoad === load && this.data.currentSessionId === sessionId;
    this.resetStream();
    try {
      const history = await fetchCoachHistory(sessionId);
      // 等待网络期间用户可能已切换会话（或首页移交新建了会话），丢弃过期结果。
      if (!isCurrent()) return;
      const reviewId = this.data.strengthReviewRecordId;
      if (reviewId) {
        const review = history.strength_review;
        if (review?.record_id !== reviewId) {
          this.setData({ contextHint: '暂时无法打开训练复盘' });
          return;
        }
        seq = 0;
        const messages = history.messages.map(toCoachMessage);
        const startedAt = Date.parse(review.started_at);
        projectionLength = messages.length;
        historySyncFailed = false;
        this.setData({
          strengthReviewReady: true,
          contextHint: `正在复盘「${review.name}」 · ${epochToShanghaiYmd(startedAt)} ${epochToShanghaiHm(startedAt)}`,
          messages,
          scrollIntoId: messages.length ? `msg-${messages[messages.length - 1].id}` : '',
        });
        return;
      }
      let msgs = this.data.messages;
      if (history && Array.isArray(history.messages) && history.messages.length) {
        seq = 0;
        // 消息 id 重排：进程内按 id 记的「临时展开表单」全部失效。
        resetPlanFormBindings();
        msgs = history.messages.map(toCoachMessage);
        // 消息序号映射（devops#717）：历史行序即服务端投影序，作为分享 indices 基准。
        projectionLength = history.messages.length;
      } else {
        seq = 0;
        projectionLength = 0;
        resetPlanFormBindings();
        msgs = welcomeMessages();
      }
      // 自建课卡片对账：历史是静态快照，卡片按钮态只活在内存里，刷新即回退
      // （10-20 用户实证）。用课表行的 save_token 对上卡片信封，恢复终态。
      try {
        await this.reconcileCustomWorkoutCards(msgs);
      } catch {
        // 对账失败按未保存渲染（旧版 Go api 无 save_token 时同样静默降级）。
      }
      if (!isCurrent()) return;
      // 本地 job 卡（非 checkpoint 消息）挂在消息尾部，按创建时间序。
      msgs = this.syncPlanJobCards(sessionId, msgs);
      historySyncFailed = false;
      this.setData({
        messages: msgs,
        scrollIntoId: `msg-${msgs[msgs.length - 1].id}`,
      });
    } catch (error) {
      if (!isCurrent()) return;
      if (this.data.strengthReviewRecordId) {
        const unavailable = error instanceof ApiError && error.statusCode === 404;
        this.setData({ contextHint: unavailable ? '未找到这条训练记录' : '暂时无法加载复盘，请重新打开', strengthReviewReady: false });
        return;
      }
      historySyncFailed = true;
      this.refreshPlanJobCards();
    } finally {
      if (activeHistoryLoad === load) activeHistoryLoad = undefined;
    }
  },

  onInput(e: WechatMiniprogram.Input) {
    this.setData({ input: e.detail.value });
  },

  onKeyboardHeightChange(e: WechatMiniprogram.InputKeyboardHeightChange) {
    const h = e.detail?.height || 0;
    if (h === this.data.keyboardHeight) return;
    this.setData({
      keyboardHeight: h,
      // 键盘打开时用实心 padding 顶起输入栏（覆盖底部 tabBar 预留的 calc(120rpx+…)，因为 tabBar 已让位给键盘）；
      // 关闭时清空，回落到底部 tabBar 的常规预留。
      keyboardPaddedStyle: h > 0 ? `padding-bottom:${h}px;` : '',
    });
  },

  // 键盘收起时，微信走 blur 而非 keyboardheightchange=0，这里兜底清掉顶起的 padding，
  // 否则输入栏会停在半空回不到页面底部。
  onBlur() {
    this.setData({ keyboardHeight: 0, keyboardPaddedStyle: '' });
  },

  /**
   * 长按消息 → 直接进选择模式且该条预选中（#623 定稿 B 直进式，无菜单）。
   * 「复制全文」入口已迁移到每条 assistant 消息下方的常驻 footer。
   * 选择模式中长按 = 切换勾选（微信范式）；不可选消息 toast 原因。
   */
  onMessageLongPress(e: WechatMiniprogram.TouchEvent) {
    if (this.data.strengthReviewRecordId) return;
    const { id } = e.currentTarget.dataset as { id?: number };
    if (typeof id !== 'number') return;
    if (this.data.selectMode) {
      this.toggleSelect(id);
      return;
    }
    if (historySyncFailed) {
      wx.showToast({ title: '对话尚未同步，暂时无法多选转发', icon: 'none' });
      return;
    }
    const message = this.data.messages.find((m) => m.id === id);
    if (!message) return;
    if (!message.selectable) {
      wx.showToast({ title: this.unselectableReason(message), icon: 'none' });
      return;
    }
    this.enterSelectMode(id);
  },

  /** 选择模式中点消息行：可勾选的切换勾选，不可选的 toast 原因（#717）。 */
  onMessageTap(e: WechatMiniprogram.TouchEvent) {
    if (!this.data.selectMode) return;
    const { id } = e.currentTarget.dataset as { id?: number };
    if (typeof id !== 'number') return;
    this.toggleSelect(id);
  },

  /** 消息 footer 复制按钮：复制全文（复用 mp-html getText 逻辑，与原长按菜单同源）。
   *  卡片消息（含 inlineBody 摘要型）不渲染 icon，点击也不触发——卡片即产物
   *  本体无全文可复制（与 wxml 的隐藏条件同款闸门，10-23 用户反馈全卡片统一）。 */
  onCopyFooterTap(e: WechatMiniprogram.TouchEvent) {
    const id = e.currentTarget.dataset.id as number;
    if (typeof id !== 'number') return;
    const message = this.data.messages.find((m) => m.id === id);
    // 卡片消息与本地 job 卡无全文可复制（与 wxml 隐藏条件同款闸门）。
    if (message?.card || message?.planJob) return;
    this.copyMessageText(id);
  },

  /** 不可勾选的原因文案（点击灰显消息时 toast）。 */
  unselectableReason(message: CoachMessage): string {
    if (message.failed) return '发送失败的消息不可转发';
    return '该消息暂不可转发';
  },

  /** 进入选择模式；长按的那条直接预选中（0→1 触发封面预生成）。上次选中的
   *  旧封面一并作废：新封面生成前转发回落默认截图，避免张冠李戴。 */
  enterSelectMode(firstId?: number) {
    shareCoverPath = '';
    this.setData({ selectMode: true, selectCount: 0, allSelected: false });
    if (firstId !== undefined) this.toggleSelect(firstId);
  },

  /** 退出选择模式：清全部勾选，顶栏/底栏还原。 */
  exitSelectMode() {
    if (!this.data.selectMode) return;
    this.setData({
      selectMode: false,
      selectCount: 0,
      allSelected: false,
      messages: clearSelectionFlags(this.data.messages),
    });
  },

  /** 勾选/取消一条：上限 30 拦截；不可选 toast 原因。 */
  toggleSelect(id: number) {
    const index = this.data.messages.findIndex((m) => m.id === id);
    if (index < 0) return;
    const message = this.data.messages[index];
    if (!message.selectable) {
      wx.showToast({ title: this.unselectableReason(message), icon: 'none' });
      return;
    }
    if (!message.selected) {
      if (this.data.selectCount >= MAX_SHARE_MESSAGES) {
        wx.showToast({ title: `一次最多转发 ${MAX_SHARE_MESSAGES} 条`, icon: 'none' });
        return;
      }
      this.setData({ [`messages[${index}].selected`]: true, selectCount: this.data.selectCount + 1 });
    } else {
      this.setData({ [`messages[${index}].selected`]: false, selectCount: this.data.selectCount - 1 });
    }
    this.refreshAllSelected();
    this.scheduleShareCover();
  },

  /** 全选/取消全选：全选超限自动截前 30（#717）。 */
  onToggleSelectAll() {
    if (!this.data.selectMode) return;
    if (this.data.allSelected) {
      this.setData({ messages: clearSelectionFlags(this.data.messages), selectCount: 0, allSelected: false });
      return;
    }
    // 从清空状态重选前 30 条可选消息，避免与已有勾选并集突破上限。
    const messages = clearSelectionFlags(this.data.messages);
    let count = 0;
    for (let i = 0; i < messages.length && count < MAX_SHARE_MESSAGES; i += 1) {
      const m = messages[i];
      if (m.selectable) {
        messages[i] = { ...m, selected: true };
        count += 1;
      }
    }
    const selectableCount = messages.filter((m) => m.selectable).length;
    this.setData({
      messages,
      selectCount: count,
      allSelected: selectableCount > 0 && count >= selectableCount,
    });
    if (selectableCount > MAX_SHARE_MESSAGES) {
      wx.showToast({ title: `一次最多转发 ${MAX_SHARE_MESSAGES} 条`, icon: 'none' });
    }
    this.scheduleShareCover();
  },

  /** 已选是否等于可选全集（底栏「全选/取消全选」文案切换）。 */
  refreshAllSelected() {
    const selectable = this.data.messages.filter((m) => m.selectable);
    const selectCount = selectable.filter((m) => m.selected).length;
    const allSelected = selectable.length > 0 && selectCount === selectable.length;
    const countChanged = selectCount !== this.data.selectCount;
    if (countChanged || allSelected !== this.data.allSelected) this.setData({ allSelected, selectCount });
    if (countChanged) this.scheduleShareCover();
  },

  /** 复制一条助手消息。优先取渲染后的纯文本，取不到时退回原始 markdown。 */
  copyMessageText(messageId: number) {
    const message = this.data.messages.find((m) => m.id === messageId);
    if (!message) return;
    const component = this.selectComponent(`#md-${messageId}`) as { getText?: () => string } | null;
    const rendered = component?.getText?.();
    // setClipboardData 自带“内容已复制”toast，不再自己弹。
    wx.setClipboardData({ data: rendered && rendered.trim() ? rendered : message.content });
  },

  /** 卡片主体 tap：按产物类型交接后跳目标页。策略草稿经 pending storage 交给报告页；
   *  动作型卡片（master-plan 摘要即卡片）主体不可跳转，动作只走 CTA 按钮。 */
  onCardOpen(e: WechatMiniprogram.TouchEvent) {
    const id = e.currentTarget.dataset.id as number;
    const message = this.data.messages.find((m) => m.id === id);
    if (!message?.card) return;
    const card = message.card;
    if (!card.url) return;
    if (card.type === 'race-strategy' && card.raceId) {
      setPendingStrategyDraft({ raceId: card.raceId, strategy: card.data as RaceStrategy });
    }
    wx.navigateTo({ url: card.url });
  },

  /** 主 CTA：master-plan 走启用流；custom-workout 走保存流；workout-op 走
   *  删除/改期确认流；其余产物与主体 tap 同款跳转。 */
  onCardCta(e: WechatMiniprogram.TouchEvent): void {
    const id = e.currentTarget.dataset.id as number;
    const message = this.data.messages.find((m) => m.id === id);
    if (!message?.card) return;
    if (message.card.type === 'weekly-plan-job' && !message.card.url) {
      void this.refreshWeeklyJob(message);
      return;
    }
    if (message.card.type === 'race-strategy-offer') {
      const messages = this.data.messages;
      if (!this.data.selectMode && messages[messages.length - 1]?.id === id) {
        void this.sendText(message.card.buttonText);
      }
      return;
    }
    if (message.card.type === 'master-plan') {
      void this.applyMasterPlanCard(id);
      return;
    }
    if (message.card.type === 'custom-workout') {
      void this.saveCustomWorkoutCard(id);
      return;
    }
    if (message.card.type === 'workout-op') {
      const op = message.card.data as WorkoutOpCard;
      if (op.op === 'move') {
        void this.moveWorkoutOpCard(id);
      } else {
        void this.deleteWorkoutOpCard(id);
      }
      return;
    }
    if (message.card.type === 'guest-login') {
      // 游客登录引导卡：用户主动点击才进登录页（可返回/可跳过）。
      openLogin();
      return;
    }
    this.onCardOpen(e);
  },

  /** 次级 CTA（devops#587）：自建课卡片「推送到手表」——未保存先保存
   * （save_token 幂等链）再调推送端点。 */
  onCardSecondary(e: WechatMiniprogram.TouchEvent) {
    const id = e.currentTarget.dataset.id as number;
    const message = this.data.messages.find((m) => m.id === id);
    if (!message?.card) return;
    if (message.card.type === 'custom-workout') {
      void this.pushCustomWorkoutCard(id);
      return;
    }
  },

  onCardSubOpen(e: WechatMiniprogram.CustomEvent<{ url?: string }>) {
    const url = e.detail?.url;
    if (url) {
      wx.navigateTo({ url });
    }
  },

  async refreshWeeklyJob(message: CoachMessage) {
    const card = message.card;
    const userId = userStore.getState().user?.id;
    if (!card || !userId || planActionInFlight) return;
    const { job_id, week_start } = card.data as WeeklyJob;
    const session = this.data.currentSessionId;
    planActionInFlight = job_id;
    try {
      const job = await pollPlanJob(job_id, week_start);
      const week = job.rolling?.state === 'delivered' || job.rolling?.state === 'available' ? await getWeeklyPlan(userId, weekFolderName(week_start)).catch((error) => {
        if (error instanceof ApiError && error.statusCode === 404) return undefined;
        throw error;
      }) : undefined;
      if (!coachPageActive || this.data.currentSessionId !== session || userStore.getState().user?.id !== userId) return;
      const index = this.data.messages.findIndex((row) => row.id === message.id && row.card?.type === 'weekly-plan-job' && (row.card.data as WeeklyJob).job_id === job_id && (row.card.data as WeeklyJob).week_start === week_start);
      if (index !== -1) this.setData({ [`messages[${index}].card`]: weeklyJobView(card, job, week) });
    } catch {
      wx.showToast({ title: '暂时无法读取进度，请稍后再试', icon: 'none' });
    } finally {
      planActionInFlight = '';
    }
  },

  /** 保存自建课卡片：save_token 幂等 upsert，成功回写「已保存」角标并收掉主
   * CTA（推送按钮保留，保存后仍可推送）；失败不写终态可重试。返回 workout
   * 行（推送链复用同一入口，silent 不弹 toast 以免顶掉推送 loading）。 */
  async saveCustomWorkoutCard(messageId: number, opts: { alreadyGuarded?: boolean; silent?: boolean } = {}): Promise<PlanSessionRow | null> {
    const message = this.data.messages.find((m) => m.id === messageId);
    const card = message?.card?.data as CustomWorkoutCard | undefined;
    if (!card?.save_token || !card.spec) {
      this.markCustomWorkoutCard(messageId, '已失效', false, false);
      wx.showToast({ title: '这张卡片不可再保存，请重新生成', icon: 'none' });
      return null;
    }
    if (!userStore.getState().user?.id) {
      wx.showToast({ title: '请先登录后再保存', icon: 'none' });
      return null;
    }
    if (!opts.alreadyGuarded && planActionInFlight) return null;
    planActionInFlight = card.save_token;
    try {
      const row = await upsertCustomWorkout(card);
      this.markCustomWorkoutCard(messageId, '已保存', false, true);
      if (!opts.silent) wx.showToast({ title: '已保存', icon: 'success' });
      return row;
    } catch {
      wx.showToast({ title: '保存失败，请稍后再试', icon: 'none' });
      return null;
    } finally {
      planActionInFlight = '';
    }
  },

  /** 推送自建课到手表：未保存先保存（幂等），再调推送端点；成功角标「已推
   * 送」（隐含已保存），失败不写终态可重试。手表未绑定/不支持沿用服务端
   * 失败文案。 */
  async pushCustomWorkoutCard(messageId: number) {
    if (planActionInFlight) return;
    planActionInFlight = 'push';
    wx.showLoading({ title: '推送中...', mask: true });
    try {
      const row = await this.saveCustomWorkoutCard(messageId, { alreadyGuarded: true, silent: true });
      if (!row?.workout_id) return;
      await pushCustomWorkout(row.workout_id);
      this.markCustomWorkoutCard(messageId, '已推送', false, false);
      wx.showToast({ title: '已推送到手表', icon: 'success' });
    } catch (err: any) {
      const msg = err?.detail || err?.message || '推送失败';
      wx.showToast({ title: msg.length > 15 ? '推送失败' : msg, icon: 'none' });
    } finally {
      wx.hideLoading();
      planActionInFlight = '';
    }
  },

  /**
   * 删除确认卡 CTA（devops#698）：wx.showModal 双重确认（#669 决策：删除破坏
   * 性最强，卡片确认之外再过一道 modal）→ 现有软删端点。404 = 该课已在今天页
   * 等别处删除，同样是删除终态（「该课已删除」），不按失败处理。modal 期间
   * 持有 planActionInFlight，防 modal 未答时重复触发其它卡动作。
   */
  async deleteWorkoutOpCard(messageId: number) {
    const message = this.data.messages.find((m) => m.id === messageId);
    const op = message?.card?.data as WorkoutOpCard | undefined;
    if (!op?.workout_id) return;
    if (planActionInFlight) return;
    const userId = userStore.getState().user?.id;
    if (!userId) {
      wx.showToast({ title: '请先登录后再操作', icon: 'none' });
      return;
    }
    planActionInFlight = op.workout_id;
    try {
      const dayLabel = shanghaiMonthDayLabel(op.date);
      const confirmed = await new Promise<boolean>((resolve) => {
        wx.showModal({
          title: '删除训练课',
          content: `确定删除「${op.name}」（${dayLabel}）吗？`,
          confirmText: '删除',
          success: (res) => resolve(res.confirm),
          fail: () => resolve(false),
        });
      });
      if (!confirmed) return;
      await deleteCustomWorkout(userId, op.workout_id);
      this.markCustomWorkoutCard(messageId, '已删除', false, false);
      wx.showToast({ title: '已删除', icon: 'success' });
    } catch (err) {
      if (err instanceof ApiError && err.statusCode === 404) {
        this.markCustomWorkoutCard(messageId, '已删除', false, false);
        wx.showToast({ title: '该课已删除', icon: 'none' });
        return;
      }
      wx.showToast({ title: '删除失败，请稍后再试', icon: 'none' });
    } finally {
      planActionInFlight = '';
    }
  },

  /**
   * 改期确认卡 CTA（devops#698）：直调 T1 move 端点（devops#696）。服务端先
   * 改 DB 日期，已推送课 best-effort 重推：watch_synced=true → 「已改期」；
   * false → 「已改期·手表未同步」（改期已生效，仅手表副本未跟上，toast 说明）。
   * 失败不写终态可重试；watch_synced 只活在本次响应里，刷新后对账只能恢复
   * 「已改期」（已知局限，devops#669）。
   */
  async moveWorkoutOpCard(messageId: number) {
    const message = this.data.messages.find((m) => m.id === messageId);
    const op = message?.card?.data as WorkoutOpCard | undefined;
    if (op?.op !== 'move' || !op.workout_id || !op.new_date) return;
    if (planActionInFlight) return;
    const userId = userStore.getState().user?.id;
    if (!userId) {
      wx.showToast({ title: '请先登录后再操作', icon: 'none' });
      return;
    }
    planActionInFlight = op.workout_id;
    wx.showLoading({ title: '改期中...', mask: true });
    try {
      const res = await moveCustomWorkout(userId, op.workout_id, op.new_date);
      if (res.watch_synced) {
        this.markCustomWorkoutCard(messageId, '已改期', false, false);
        wx.showToast({ title: '已改期', icon: 'success' });
      } else {
        this.markCustomWorkoutCard(messageId, '已改期·手表未同步', false, false);
        wx.showToast({ title: res.watch_detail || '已改期，请核对手表日程', icon: 'none' });
      }
    } catch {
      wx.showToast({ title: '改期失败，请稍后再试', icon: 'none' });
    } finally {
      wx.hideLoading();
      planActionInFlight = '';
    }
  },

  /**
   * 应用 master-plan 卡片（#585 apply-from-content）：卡片携带完整 v2 content
   * + 一次性 apply_token。先查当前启用计划（#537 三态预检）——有则弹替换确认、
   * 带确认身份应用；确认没有才直接应用；查不到按「可能有」保守确认后应用。
   * 409（身份过期/存在未确认）/422（内容无效）由复查收口，区分「已失效/保留
   * 重试」。旧卡片（#429 只带 plan_id）与降级卡片：draft 已下线，直接已失效
   * 兜底。
   */
  async applyMasterPlanCard(messageId: number) {
    const message = this.data.messages.find((m) => m.id === messageId);
    const plan = message?.card?.data as MasterPlanCard | undefined;
    if (planActionInFlight) return;
    const applyToken = plan?.apply_token;
    const content = plan?.content;
    if (!applyToken || !content) {
      // 旧卡片/降级卡片：无 apply 载荷（draft 端点已随 #585 下线）。
      this.markMasterPlanCard(messageId, '已失效');
      wx.showToast({ title: '这版计划不可再应用，请重新生成', icon: 'none' });
      return;
    }
    const userId = userStore.getState().user?.id;
    if (!userId) {
      wx.showToast({ title: '请先登录后再应用', icon: 'none' });
      return;
    }
    planActionInFlight = applyToken;
    try {
      const current = await this.fetchCurrentPlanSafely(userId);
      if (current !== null && current !== 'unknown') {
        const confirmed = await this.confirmReplacePlan(false);
        if (!confirmed) return;
        await this.applyPlanContent(messageId, userId, applyToken, content, {
          expected_active_plan_id: current.plan_id,
          // v1（markdown）行没有 revision 概念，按 API 契约传哨兵值 1（服务端
          // 只比对 plan_id）；v2 传真实 revision。
          expected_active_revision: current.revision ?? 1,
        });
        return;
      }
      if (current === 'unknown') {
        // 查不到当前状态：按「可能有」保守确认（绝不把查不到当没有）。
        const confirmed = await this.confirmReplacePlan(true);
        if (!confirmed) return;
      }
      await this.applyPlanContent(messageId, userId, applyToken, content);
    } finally {
      planActionInFlight = '';
    }
  },

  /**
   * 调用户端 apply 端点并回写卡片终态。409 = 确认身份已过期或存在未确认的
   * active（并发场景）；422 = 内容无效。复查一次：查不到 → 不写终态角标、
   * CTA 保留可重试；查得到 → 这版已失效（服务端幂等保证同一 token 重放不会
   * 产生第二份计划，因此不存在「已在别处应用」的歧义态）。
   */
  async applyPlanContent(
    messageId: number,
    userId: string,
    applyToken: string,
    content: Record<string, unknown>,
    expectation?: MasterPlanReplacementExpectation,
  ) {
    try {
      const result = await applyMasterPlanFromContent(applyToken, content, expectation);
      this.markMasterPlanCard(messageId, '已应用');
      const notice = initialWeeksNotice(result.initial_weeks);
      if (notice) {
        wx.showModal({ title: '赛季计划已应用', content: notice, showCancel: false });
      } else {
        wx.showToast({ title: '已应用，可在「我的训练计划」查看', icon: 'none' });
      }
    } catch (err) {
      if (err instanceof ApiError && err.code === 'initial_week_conflict') {
        wx.showModal({ title: '周课表未更改', content: '现有周课表与待替换的计划不一致，请先查看本周课表。', showCancel: false });
        return;
      }
      if (err instanceof ApiError && (err.statusCode === 409 || err.statusCode === 422)) {
        const recheck = await this.fetchCurrentPlanSafely(userId);
        if (recheck === 'unknown') {
          wx.showToast({ title: '该计划状态暂时查不到，请稍后再试', icon: 'none' });
          return;
        }
        this.markMasterPlanCard(messageId, '已失效');
        wx.showToast({
          title: err.statusCode === 422 ? '这版计划内容无效，无法应用' : '当前计划已更新，这版已失效',
          icon: 'none',
        });
        return;
      }
      wx.showToast({ title: '应用失败，请稍后再试', icon: 'none' });
    }
  },

  /** 应用/失效终态回写：改角标并收掉 CTA（消息数据是静态快照，不回改服务端历史）。 */
  markMasterPlanCard(messageId: number, badge: string) {
    const index = this.data.messages.findIndex((m) => m.id === messageId);
    if (index < 0) return;
    this.setData({
      [`messages[${index}].card.badge`]: badge,
      [`messages[${index}].card.buttonText`]: '',
      [`messages[${index}].card.secondaryButtonText`]: '',
    });
  },

  /** 自建课卡片状态回写：badge + 双 CTA 独立收放（保存只收主 CTA，推送收双）。 */
  markCustomWorkoutCard(messageId: number, badge: string, keepPrimary: boolean, keepSecondary: boolean) {
    const index = this.data.messages.findIndex((m) => m.id === messageId);
    if (index < 0) return;
    const card = this.data.messages[index]?.card;
    if (!card) return;
    this.setData({
      [`messages[${index}].card.badge`]: badge,
      [`messages[${index}].card.buttonText`]: keepPrimary ? card.buttonText : '',
      [`messages[${index}].card.secondaryButtonText`]: keepSecondary ? card.secondaryButtonText : '',
    });
  },

  /**
   * 自建课卡片对账：历史消息是 checkpoint 静态快照，按钮终态只活在内存，
   * 刷新/重进后卡片会回到「待保存/待确认」原状（10-20 用户实证）。
   * - custom-workout 卡（含 devops#698 reissue 卡——复用原 save_token，同一
   *   匹配天然恢复）：按 save_token 对上课表行，恢复「已保存/已推送」。
   * - workout-op 卡（devops#698）：按 workout_id 对账——行消失 → 「已删除」
   *   终态；行在且日期已等于 move 的 new_date → 「已改期」（watch_synced 只
   *   活在 CTA 响应里，对账恢复不了，已知局限见 devops#669）。
   * 对账窗口取 custom 卡日期与 op 卡 date/new_date 的并集 min~max；任何失败
   * 静默保持原状（旧版 Go api 无 save_token 时同样降级为未保存）。
   */
  async reconcileCustomWorkoutCards(msgs: CoachMessage[]) {
    const uid = userStore.getState().user?.id;
    if (!uid) return;
    const customCards = msgs
      .map((m) => m.card)
      .filter((c): c is CoachCardView & { type: 'custom-workout'; data: CustomWorkoutCard } =>
        Boolean(c && c.type === 'custom-workout' && (c.data as CustomWorkoutCard)?.save_token),
      );
    const opCards = msgs
      .map((m) => m.card)
      .filter((c): c is CoachCardView & { type: 'workout-op'; data: WorkoutOpCard } =>
        Boolean(c && c.type === 'workout-op' && (c.data as WorkoutOpCard)?.workout_id),
      );
    if (customCards.length === 0 && opCards.length === 0) return;
    const dates = [
      ...customCards.map((c) => c.data.date),
      ...opCards.flatMap((c) => [c.data.date, ...(c.data.op === 'move' ? [c.data.new_date] : [])]),
    ].sort();
    const { sessions } = await getPlanSessions(uid, dates[0], dates[dates.length - 1]);
    const byToken = new Map(
      sessions
        .filter((r) => r.source === 'custom' && r.save_token)
        .map((r) => [r.save_token as string, r]),
    );
    for (const card of customCards) {
      const row = byToken.get(card.data.save_token);
      if (!row) continue;
      if (row.pushed === true) {
        card.badge = '已推送';
        card.buttonText = '';
        card.secondaryButtonText = '';
      } else {
        card.badge = '已保存';
        card.buttonText = '';
      }
    }
    // workout-op 卡按 workout_id 对账（workout 行 ID 全局唯一，直接索引）。
    const byWorkoutId = new Map(sessions.map((r) => [r.workout_id, r]));
    for (const card of opCards) {
      const op = card.data;
      const row = byWorkoutId.get(op.workout_id);
      if (!row) {
        // 行消失（软删/归档后不再出现在 active 投影里）：删除终态。move 卡的
        // 行同样可能已被别处删除，一并归「已删除」。
        card.badge = '已删除';
        card.buttonText = '';
        card.secondaryButtonText = '';
        continue;
      }
      if (op.op === 'move' && row.date === op.new_date) {
        card.badge = '已改期';
        card.buttonText = '';
        card.secondaryButtonText = '';
      }
    }
  },

  /**
   * 当前启用计划查询三态：计划 | 确认没有（null，服务层已把 404 归一）| 查不
   * 到（网络/5xx）。「查不到」绝不当作「没有」——替换确认等破坏性决策按
   * 「可能有」保守处理。
   */
  async fetchCurrentPlanSafely(userId: string): Promise<CurrentSeasonPlan | null | 'unknown'> {
    try {
      return await getCurrentMasterPlan(userId);
    } catch {
      return 'unknown';
    }
  },

  /** 替换确认弹窗（Promise 化 wx.showModal）；uncertain=当前状态查不到时的保守文案。 */
  confirmReplacePlan(uncertain: boolean): Promise<boolean> {
    return new Promise((resolve) => {
      wx.showModal({
        title: '替换当前计划',
        content: uncertain
          ? '暂时查不到你的计划状态。若已有一版启用中的训练计划，应用这版会替换它（旧计划归档）。确定应用吗？'
          : '你已有一版启用中的训练计划，应用这版会替换它（旧计划归档）。确定应用吗？',
        confirmText: '替换并应用',
        success: (res) => resolve(res.confirm),
        fail: () => resolve(false),
      });
    });
  },

  // ── 赛季计划 job 卡（#1024 PR-2）─────────────────────────────────────────

  /** 当前会话是否有在跑的计划生成任务（提交/重试共用护栏）。 */
  hasRunningPlanJob(): boolean {
    return this.data.messages.some((m) => m.planJob?.status === 'running');
  },

  /**
   * 表单卡提交（组件已完成必填校验）：组装 kernel request → 投 plan-jobs
   * （confirmations 全真 = 提交即确认）→ 本地进度卡 + 轮询。
   * idempotency_key 每次提交独立；失败重试复用记录里的同一键。
   */
  async onPlanFormSubmit(e: WechatMiniprogram.CustomEvent<MasterPlanFormValues>) {
    const messageId = e.currentTarget.dataset.id as number | undefined;
    const form = e.detail?.form;
    const options = e.detail?.options;
    if (!form || !options) return;
    const sessionId = this.data.currentSessionId;
    const formMessage = this.data.messages.find((m) => m.id === messageId && m.card?.type === 'master-plan-form');
    if (!formMessage) return;
    const formShareIndex = formMessage.shareIndex;
    const formSourceGoal = formShareIndex === undefined && !formMessage.editPlanJobId
      ? (formMessage.card?.data as MasterPlanFormCard | undefined)?.goal
      : undefined;
    const localBindings = localPlanFormIds;
    const failForm = (): void => {
      if (!coachPageActive || this.data.currentSessionId !== sessionId || typeof messageId !== 'number') return;
      const component = this.selectComponent(`#artifact-${messageId}`) as { submitFailed?: () => void } | null;
      component?.submitFailed?.();
    };
    if (activeHistoryLoad?.sessionId === sessionId) {
      wx.showToast({ title: '对话加载中，请稍候', icon: 'none' });
      failForm();
      return;
    }
    if (planFormSubmitInFlight) {
      wx.showToast({ title: '正在提交，请稍候', icon: 'none' });
      failForm();
      return;
    }
    if (this.data.guest) {
      wx.showToast({ title: '请先登录后再生成计划', icon: 'none' });
      failForm();
      return;
    }
    const userId = userStore.getState().user?.id;
    if (!userId) {
      wx.showToast({ title: '请先登录后再生成计划', icon: 'none' });
      failForm();
      return;
    }
    // 同会话同时只跑一个生成任务：并发候选会互相争抢 apply，且进度卡会叠堆。
    if (this.hasRunningPlanJob()) {
      wx.showToast({ title: '已有训练计划在生成中，请稍候', icon: 'none' });
      failForm();
      return;
    }
    planFormSubmitInFlight = true;
    try {
      const idempotencyKey = randomRequestId(`mp-plan-${userId.slice(0, 8)}`);
      const request = buildMasterPlanJobRequest(form, randomRequestId('mp-plan-req'), options);
      const res = await enqueueGenerateMasterPlan({ request, idempotencyKey });
      const record: PlanJobRecord = {
        jobId: res.job_id,
        sessionId,
        createdAt: Date.now(),
        status: 'running',
        stage: '',
        progressPct: 0,
        idempotencyKey,
        request,
        ...(typeof formShareIndex === 'number' ? { formShareIndex } : {}),
        ...(formSourceGoal ? { formSourceGoal } : {}),
      };
      // 投递期间切走了会话：卡只落 storage，回到该会话时 syncPlanJobCards 补回。
      if (!coachPageActive || this.data.currentSessionId !== sessionId) {
        savePlanJob(record);
        return;
      }
      // 无历史序号的表单只绑定到发起请求时那一批消息，id 不写入任务记录。
      if (formShareIndex === undefined && !formMessage.editPlanJobId && localBindings === localPlanFormIds) {
        localBindings.set(record.jobId, formMessage.id);
      }
      const submittedForm = findPlanFormMessage(planFormMessages(this.data.messages), record);
      if (submittedForm) reopenedForms.delete(submittedForm.id);
      const editPlanJobId = formMessage.editPlanJobId;
      if (editPlanJobId) {
        reopenedForms.delete(formMessage.id);
        this.setData({ messages: this.data.messages.filter((m) => m.editPlanJobId !== editPlanJobId) });
      }
      this.presentPlanJobRecord(record);
    } catch (err) {
      console.error('[coach] 训练计划投递失败', err);
      wx.showToast({ title: '提交失败，请稍后再试', icon: 'none' });
      failForm();
    } finally {
      planFormSubmitInFlight = false;
    }
  },

  /** 轮询接力：默认 2.5s 一次（定时器按 job 挂模块级 Map）。已排程时不重置，
   *  避免反复 onShow 把下一次 poll 无限后移；网络异常时用退避延迟。 */
  schedulePlanJobPoll(jobId: string, delayMs: number = PLAN_JOB_POLL_MS) {
    if (!coachPageActive) return;
    if (planJobTimers.has(jobId)) return;
    planJobTimers.set(
      jobId,
      setTimeout(() => {
        planJobTimers.delete(jobId);
        void this.pollPlanJobOnce(jobId);
      }, delayMs),
    );
  },

  /**
   * 呈现一张本地 job 卡：写内存缓存 + storage，插到消息尾部（或就地刷新
   * 指定消息）并开始轮询。提交与重试共用这一条序列。
   */
  presentPlanJobRecord(record: PlanJobRecord, previousJobId?: string) {
    if (!savePlanJob(record)) {
      wx.showToast({ title: '本地进度记录保存失败，重启后可能无法恢复', icon: 'none' });
    }
    if (!coachPageActive || this.data.currentSessionId !== record.sessionId) return;
    const messages = [...this.data.messages];
    const index = messages.findIndex((m) => m.planJob && (m.planJob.jobId === previousJobId || m.planJob.jobId === record.jobId));
    let message: CoachMessage;
    if (index >= 0) {
      message = { ...messages[index], planJob: jobCardView(record) };
      messages[index] = message;
    } else {
      message = planJobMessage(record);
      messages.push(message);
    }
    this.setData({
      messages: syncPlanFormVisibility(messages, sessionPlanJobs(record.sessionId)),
      scrollIntoId: `msg-${message.id}`,
    });
    this.refreshAllSelected();
    this.schedulePlanJobPoll(record.jobId);
  },

  /** 落盘 + 刷当前会话的消息（单一入口，done/failed 时滚到卡片）。 */
  commitPlanJobPatch(jobId: string, patch: Partial<PlanJobRecord>): PlanJobRecord | null {
    const updated = updatePlanJobRecord(jobId, patch);
    if (updated) this.applyPlanJobUpdate(updated);
    return updated;
  },

  /**
   * 拉一次 job：running → 刷新锚点继续轮询；done → 结果卡；failed → 失败
   * 卡。网络失败**绝不本地判死**——连续失败只暂停轮询（卡上给恢复入口），
   * 恢复时先 poll 一次真实状态（#1029）；404 表示这单确实不存在。
   */
  async pollPlanJobOnce(jobId: string) {
    const record = readPlanJobCached(jobId);
    if (!record || record.status !== 'running') return;
    let res: PlanJobPollResponse;
    try {
      res = await pollPlanJob(jobId);
    } catch (err) {
      if (err instanceof ApiError && err.statusCode === 404) {
        this.commitPlanJobPatch(jobId, { status: 'failed' });
        return;
      }
      const failures = (planJobPollFailures.get(jobId) ?? 0) + 1;
      planJobPollFailures.set(jobId, failures);
      if (planJobPollFailureAction(failures) === 'pause') {
        // worker 可能还在跑：只暂停查询，不动 job 状态；轻触卡片/onShow 恢复。
        planJobPaused.add(jobId);
        this.applyPlanJobUpdate(record);
        return;
      }
      console.warn('[coach] plan job 轮询失败，退避重试', err);
      this.schedulePlanJobPoll(jobId, planJobPollBackoffMs(failures));
      return;
    }
    if (!coachPageActive) return;
    planJobPollFailures.delete(jobId);
    planJobPaused.delete(jobId);
    if (res.status === 'done') {
      const view = planJobResultView(planJobResultContent(res.result_json));
      this.commitPlanJobPatch(jobId, {
        status: 'done',
        stage: res.stage || 'outputting',
        progressPct: 100,
        resultTitle: view?.title ?? record.resultTitle,
        resultSubtitle: view?.subtitle ?? record.resultSubtitle,
      });
      return;
    }
    if (res.status === 'failed') {
      this.commitPlanJobPatch(jobId, {
        status: 'failed',
        ...(res.error_code==='kernel_season_too_long'?{resultSubtitle:'有效备赛时间超过 30 周，建议分两个周期备赛。请先修改目标，设定第一周期的阶段目标和日期。'}:{}),
        stage: res.stage || record.stage,
        progressPct: res.progress_pct ?? record.progressPct,
      });
      return;
    }
    this.commitPlanJobPatch(jobId, {
      status: 'running',
      stage: res.stage || record.stage,
      progressPct: res.progress_pct ?? record.progressPct,
    });
    this.schedulePlanJobPoll(jobId);
  },

  /** 把 storage 里的最新状态刷到当前会话的消息上（别的会话只落 storage）。 */
  applyPlanJobUpdate(record: PlanJobRecord) {
    if (this.data.currentSessionId !== record.sessionId) return;
    const index = this.data.messages.findIndex((m) => m.planJob?.jobId === record.jobId);
    if (index < 0) return;
    const message = this.data.messages[index];
    if (message.planJob?.status === record.status) {
      this.setData({ [`messages[${index}].planJob`]: jobCardView(record) });
      return;
    }
    const messages = [...this.data.messages];
    messages[index] = { ...message, planJob: jobCardView(record) };
    this.setData({
      messages: syncPlanFormVisibility(messages, sessionPlanJobs(record.sessionId)),
      ...(record.status !== 'running' ? { scrollIntoId: `msg-${message.id}` } : {}),
    });
    this.refreshAllSelected();
  },

  /**
   * 把本会话的本地 job 卡同步进消息列表：缺失的补到尾部（按创建时间序）、
   * 已有的刷新状态/「已启用」角标、running 的恢复轮询。历史加载与 onShow
   * 共用这一份实现。
   */
  syncPlanJobCards(sessionId: string, base: CoachMessage[]): CoachMessage[] {
    const records = sessionPlanJobs(sessionId);
    const out = syncPlanFormVisibility(base, records);
    for (const record of records) {
      const index = out.findIndex((m) => m.planJob?.jobId === record.jobId);
      const next = jobCardView(record);
      if (index < 0) {
        out.push(planJobMessage(record));
      } else if (JSON.stringify(next) !== JSON.stringify(out[index].planJob)) {
        out[index] = { ...out[index], planJob: next };
      }
      if (record.status === 'running') {
        if (planJobPaused.delete(record.jobId)) {
          // onShow/重进恢复：先 poll 一次现有 job 的真实状态，再决定刷什么卡（#1029）。
          planJobPollFailures.delete(record.jobId);
          void this.pollPlanJobOnce(record.jobId);
        } else {
          this.schedulePlanJobPoll(record.jobId);
        }
      }
    }
    return out;
  },

  /** onShow：同步本地 job 卡（有变化才 setData）。 */
  refreshPlanJobCards() {
    const messages = this.syncPlanJobCards(this.data.currentSessionId, this.data.messages);
    if (messages.length !== this.data.messages.length || messages.some((m, i) => m !== this.data.messages[i])) {
      this.setData({ messages });
      this.refreshAllSelected();
    }
  },

  /**
   * 失败卡重试（#1029 两步）：先 poll 原 job 的真实状态——服务端才是真源。
   * 网络失败不建新单（避免旧单还在跑时双跑）；仍在跑 → 继续原单轮询；
   * 已完成 → 直接切结果卡；确实 failed / 404（无此单）才用**新**
   * idempotency_key 重投（同 key 命中终态行不会重新 publish）。
   */
  async onPlanJobRetry(e: WechatMiniprogram.TouchEvent) {
    const id = e.currentTarget.dataset.id as number | undefined;
    const message = typeof id === 'number' ? this.data.messages.find((m) => m.id === id) : undefined;
    const jobId = message?.planJob?.jobId;
    if (!jobId) return;
    if (planFormSubmitInFlight) {
      wx.showToast({ title: '正在提交，请稍候', icon: 'none' });
      return;
    }
    const record = readPlanJobCached(jobId);
    if (!record) {
      wx.showToast({ title: '这张卡已失效，请重新填写目标', icon: 'none' });
      return;
    }
    planFormSubmitInFlight = true;
    try {
      let probe: PlanJobPollResponse | null = null;
      try {
        probe = await pollPlanJob(jobId);
      } catch (err) {
        if (!(err instanceof ApiError) || err.statusCode !== 404) {
          wx.showToast({ title: '网络不稳定，暂无法确认任务状态', icon: 'none' });
          return;
        }
      }
      const outcome: PlanJobProbeOutcome = probe ? probe.status : 'gone';
      const action = decideRetryAction(outcome);
      if (action === 'resume' && probe) {
        // 原单还在跑（之前的失败卡是本地误判/过期）：恢复原单，不新建。
        planJobPaused.delete(jobId);
        planJobPollFailures.delete(jobId);
        this.commitPlanJobPatch(jobId, {
          status: 'running',
          stage: probe.stage || record.stage,
          progressPct: probe.progress_pct ?? record.progressPct,
        });
        this.schedulePlanJobPoll(jobId);
        wx.showToast({ title: '任务仍在进行中', icon: 'none' });
        return;
      }
      if (action === 'show-result' && probe) {
        const view = planJobResultView(planJobResultContent(probe.result_json));
        this.commitPlanJobPatch(jobId, {
          status: 'done',
          stage: probe.stage || 'outputting',
          progressPct: 100,
          resultTitle: view?.title ?? record.resultTitle,
          resultSubtitle: view?.subtitle ?? record.resultSubtitle,
        });
        return;
      }
      if (!isValidPlanTargetTime(record.request.goals?.[0]?.target_time)) {
        wx.showToast({ title: '请先修改目标并填写目标成绩', icon: 'none' });
        return;
      }
      if (probe?.status === 'failed') {
        wx.showToast({ title: '任务已失败，正在重新提交', icon: 'none' });
      }
      // 已确认 failed 或 404：新 key 重投。
      if (this.hasRunningPlanJob()) {
        wx.showToast({ title: '已有训练计划在生成中，请稍候', icon: 'none' });
        return;
      }
      const idempotencyKey = randomRequestId('mp-plan-retry');
      const res = await enqueueGenerateMasterPlan({ request: record.request, idempotencyKey });
      if (res.job_id !== jobId) {
        const localFormId = localPlanFormIds.get(jobId);
        if (localFormId !== undefined) {
          localPlanFormIds.delete(jobId);
          localPlanFormIds.set(res.job_id, localFormId);
        }
        removePlanJob(jobId);
        planJobPaused.delete(jobId);
        planJobPollFailures.delete(jobId);
      }
      const next: PlanJobRecord = {
        ...record,
        jobId: res.job_id,
        idempotencyKey,
        createdAt: Date.now(),
        status: 'running',
        stage: '',
        progressPct: 0,
        resultTitle: undefined,
        resultSubtitle: undefined,
      };
      this.presentPlanJobRecord(next, jobId);
    } catch (err) {
      console.error('[coach] 训练计划重试失败', err);
      wx.showToast({ title: '重试失败，请稍后再试', icon: 'none' });
    } finally {
      planFormSubmitInFlight = false;
    }
  },

  /** 轮询暂停后的恢复入口：清暂停标记并立即 poll 服务端真实状态（#1029）。 */
  onPlanJobResume(e: WechatMiniprogram.TouchEvent) {
    const id = e.currentTarget.dataset.id as number | undefined;
    const message = typeof id === 'number' ? this.data.messages.find((m) => m.id === id) : undefined;
    const jobId = message?.planJob?.jobId;
    if (!jobId) return;
    planJobPaused.delete(jobId);
    planJobPollFailures.delete(jobId);
    const record = readPlanJobCached(jobId);
    if (record) this.applyPlanJobUpdate(record);
    if (!planJobTimers.has(jobId)) void this.pollPlanJobOnce(jobId);
  },

  /**
   * 查看完整计划：按 job 现取 result_json.content（服务端 done 任务保留结果），
   * 经 storage 交接给训练计划页预览模式。content 必须原样传递——
   * Go verifyCandidate 用 DeepEqual 比对 job 结果，且 apply_token 必须等于
   * 候选 job id（candidate_job_id），否则应用时 422 invalid_candidate。
   */
  async onPlanJobView(e: WechatMiniprogram.TouchEvent) {
    const id = e.currentTarget.dataset.id as number | undefined;
    const message = typeof id === 'number' ? this.data.messages.find((m) => m.id === id) : undefined;
    const jobId = message?.planJob?.jobId;
    if (!jobId) return;
    wx.showLoading({ title: '加载计划…', mask: true });
    try {
      const res = await pollPlanJob(jobId);
      const content = planJobResultContent(res.result_json);
      if (!content) {
        wx.showToast({ title: '计划结果暂不可用，请稍后再试', icon: 'none' });
        return;
      }
      setPendingPlanPreview({ apply_token: jobId, content });
      wx.navigateTo({ url: '/pages/training-plan/training-plan?preview=1' });
    } catch (err) {
      console.error('[coach] 拉取计划结果失败', err);
      wx.showToast({ title: '计划结果加载失败，请稍后再试', icon: 'none' });
    } finally {
      wx.hideLoading();
    }
  },

  /** 修改目标：展开任务对应的表单，从上次提交的输入继续编辑。 */
  onPlanJobEdit(e: WechatMiniprogram.TouchEvent) {
    const id = e.currentTarget.dataset.id as number | undefined;
    const message = typeof id === 'number' ? this.data.messages.find((m) => m.id === id) : undefined;
    const record = message?.planJob ? readPlanJobCached(message.planJob.jobId) : null;
    const values = record ? planJobFormValues(record.request) : null;
    if (!record || !values) {
      wx.showToast({ title: '当前对话里没有可修改的表单', icon: 'none' });
      return;
    }
    const messages = this.data.messages;
    const existing = messages.find((m) => m.editPlanJobId === record.jobId)
      ?? findPlanFormMessage(planFormMessages(messages), record);
    const card = existing?.card ?? buildCoachCard({ $type: 'master-plan-form', data: values.form }, undefined);
    if (!card) return;
    const formMessage: CoachMessage = existing ?? {
      ...cardCoachMessage(card, ''),
      editPlanJobId: record.jobId,
    };
    const opened = { ...formMessage, hidden: false, selectable: formMessage.shareIndex !== undefined };
    const sessionId = this.data.currentSessionId;
    const restoreValues = reopenedForms.get(formMessage.id) !== record.jobId;
    reopenedForms.set(formMessage.id, record.jobId);
    // wx:if 隐藏的组件需要等 setData 渲染完成才能回填。
    this.setData({
      messages: existing ? messages.map((m) => m.id === existing.id ? opened : m) : [...messages, opened],
    }, () => {
      if (!coachPageActive || this.data.currentSessionId !== sessionId || reopenedForms.get(formMessage.id) !== record.jobId) return;
      const component = this.selectComponent(`#artifact-${formMessage.id}`) as { reopenForm?: (values?: MasterPlanFormValues) => void } | null;
      component?.reopenForm?.(restoreValues ? values : undefined);
      this.setData({ scrollIntoId: `msg-${formMessage.id}` });
      this.refreshAllSelected();
    });
  },

  async onSend() {
    const text = this.data.input.trim();
    if (!text || this.data.sending) return;
    // 游客态：本地对话——不调后端（无 token 的 401 会触发会话失效兜底把
    // 用户甩去登录页），以对话告知未登录拿不到运动数据并引导登录注册。
    if (this.data.guest) {
      const replies = guestReplyMessages();
      this.setData({
        messages: [
          ...this.data.messages,
          { id: ++seq, role: 'user', content: text, ts: currentTimeHhmm() },
          ...replies.map((m) => ({ ...m, ts: currentTimeHhmm() })),
        ],
        input: '',
        scrollIntoId: `msg-${replies[replies.length - 1].id}`,
      });
      return;
    }
    await this.sendText(text);
  },

  /** 发送一条用户消息（输入框发送与入口 kickoff 共用）：刷会话标题、落用户气泡、发起本轮。 */
  async sendText(text: string) {
    if (this.data.sending) return;
    if (this.data.strengthReviewRecordId && !this.data.strengthReviewReady) return;
    if (activeHistoryLoad?.sessionId === this.data.currentSessionId) {
      wx.showToast({ title: '对话加载中，请稍候', icon: 'none' });
      return;
    }
    // 新会话用首条消息当标题（覆盖占位标题）。
    const sessions = this.data.sessions;
    let refreshedSessions = sessions;
    if (this.data.currentSessionId === DEFAULT_SESSION_ID) {
      refreshedSessions = sessions.map((s) =>
        s.id === DEFAULT_SESSION_ID ? { ...s, title: titleFromText(text) } : s,
      );
    } else {
      refreshedSessions = sessions.map((s) =>
        s.id === this.data.currentSessionId && s.title === PLACEHOLDER_TITLE
          ? { ...s, title: titleFromText(text) }
          : s,
      );
    }
    if (refreshedSessions !== sessions) {
      writeSessions(refreshedSessions);
      this.setData({ sessions: refreshedSessions });
    }

    const clientTurnId = nextClientTurnId();
    // user 气泡先占位（无投影序号，流结束确认落库后由 finishStream 领号）。
    const userMsg: CoachMessage = { id: ++seq, role: 'user', content: text, clientTurnId, ts: currentTimeHhmm() };
    this.setData({
      messages: [...this.data.messages, userMsg],
      input: '',
      sending: true,
      scrollIntoId: `msg-${userMsg.id}`,
    });
    await this.doSend(text, clientTurnId, userMsg.id);
  },

  onRetry(e: WechatMiniprogram.TouchEvent) {
    // 选择模式下重试按钮只提示不可转发，不触发重发（catchtap 已阻止冒泡勾选）。
    if (this.data.selectMode) {
      wx.showToast({ title: '发送失败的消息不可转发', icon: 'none' });
      return;
    }
    if (this.data.sending || activeHistoryLoad?.sessionId === this.data.currentSessionId) return;
    const id = e.currentTarget.dataset.id as number;
    const msg = this.data.messages.find((m) => m.id === id);
    if (!msg || msg.role !== 'user' || !msg.clientTurnId) return;
    // 重试复用上一轮的 client_turn_id：服务端幂等，命中则返回同 turn，不重开生成。
    void this.doSend(msg.content, msg.clientTurnId, msg.id);
  },

  // 发一条消息（新发送 or 重试）。改为流式：立即展示流式气泡（阶段指示 + 打字机），
  // 收到的分段先以纯文本累积，done 后才把完整 markdown 渲染成富文本（mp-html）。
  // DB 幂等仍由 clientTurnId 承担：失败重试复用同一 id，服务端返回同 turn。
  async doSend(text: string, clientTurnId: string, userMsgId: number) {
    this.resetStream();
    this.setData({
      sending: true,
      streaming: true,
      // 空文案：真实阶段由服务端 status 事件驱动（无工具调用的轮次没有查询阶段，
      // 直接跳到「正在分析」）。
      streamPhase: '',
      streamNarration: '',
      streamText: '',
      streamScrollId: 'msg-streaming',
      scrollIntoId: 'msg-streaming',
    });
    streamAbort = sendCoachChatStream(
      text,
      this.data.currentSessionId,
      clientTurnId,
      this.currentSessionTarget(),
      {
        onEvent: (ev) => this.handleStreamEvent(ev),
        onComplete: (done) => this.finishStream(done, userMsgId),
        onError: (error) => this.failStream(error, userMsgId),
      },
    );
  },

  /** 流式事件：status 更新阶段文案；narration 更新进度说明；delta 累积纯文本（打字机）。 */
  handleStreamEvent(ev: CoachStreamEvent) {
    if (ev.kind === 'narration') {
      // 模型调用工具前的一句话说明。整段一次到达（不是逐 token），展示最新一条即可；
      // 它属于进度区，绝不进 streamText，否则会被当成回答正文。
      const text = ev.delta.trim();
      if (text.length > 0 && this.data.streamNarration !== text) this.setData({ streamNarration: text });
      return;
    }
    if (ev.kind === 'delta') {
      // 轻量节流：同一帧内的多个 delta 合并成一次 setData，避免每 token 都刷一次 WXML。
      streamBuffer += ev.delta;
      if (streamFlushTimer == null) {
        streamFlushTimer = setTimeout(() => {
          streamFlushTimer = null;
          streamRawText += streamBuffer;
          streamBuffer = '';
          // 旧后端可能把信封 JSON 当正文流出（防御解析上线前）：呈现层换成
          // 中性占位文案（不预设产物类型），done 后由卡片/历史自愈接管。
          const display = looksLikeJsonText(streamRawText) ? '正在整理内容…' : streamRawText;
          const sid = `msg-streaming-${++streamScrollTick}`;
          this.setData({ streamText: display, streamScrollId: sid, scrollIntoId: sid });
        }, 16);
      }
    } else {
      const label = PHASE_LABEL[ev.phase] ?? '正在分析…';
      if (this.data.streamPhase !== label) this.setData({ streamPhase: label });
    }
  },

  /** 流结束：结构化产物出通知卡片，其余把完整 markdown 一次性渲染为富文本。 */
  finishStream(done: CoachDone, userMsgId: number) {
    streamAbort = null;
    if (streamFlushTimer != null) {
      clearTimeout(streamFlushTimer);
      streamFlushTimer = null;
    }
    streamBuffer = '';
    streamRawText = '';
    // completed → 正文 done.message；needs_input → interrupt 是追问 payload
    // （AskUserQuestionPayload 含 question），渲染成 assistant 追问，不算失败。
    let content = done.status === 'completed' ? done.message : interruptText(done.interrupt);
    // 本轮 intent 命中的结构化产物：翻译成通知卡片替代 markdown 气泡（保存由
    // 用户在报告页「应用」触发，不再生成即落库弹窗）。信封不认识时降级 markdown。
    const card = buildCoachCard(done.card, this.currentSessionTarget());
    const userShareIndex = historySyncFailed ? undefined : projectionLength;
    if ((!content || !content.trim()) && !card) {
      if (done.status === 'completed') {
        // 空回复降级（服务端实证：reasoning 吃满 output budget）：turn 已完成落库，
        // user 消息照常可分享；空 assistant 回复在服务端投影里也占一位（无气泡
        // 渲染）。两处都计入长度，防止后续轮次序号漂移。
        const messages = this.data.messages.map((m) =>
          m.id === userMsgId ? { ...m, failed: false, shareIndex: userShareIndex, selectable: userShareIndex !== undefined, ts: currentTimeHhmm() } : m,
        );
        if (userShareIndex !== undefined) projectionLength += 2;
        this.setData({
          messages,
          sending: false,
          streaming: false,
          streamPhase: '',
          streamNarration: '',
          streamText: '',
          scrollIntoId: `msg-${userMsgId}`,
        });
        this.refreshAllSelected();
        return;
      }
      this.failStream({ code: 'empty', message: 'no_answer' }, userMsgId);
      return;
    }
    if (!content || !content.trim()) content = card?.title ?? '';
    // 本轮确认落库：user 气泡占一个服务端投影位；completed 才有 assistant 回复
    // 占下一个位。needs_input 的追问泡只是本地渲染（服务端 checkpoint 的 AI 消息
    // 带 tool_calls，投影层剔除），不领序号、不可多选。
    if (userShareIndex !== undefined) projectionLength += 1;
    const assistantShareIndex = userShareIndex !== undefined && done.status === 'completed' ? projectionLength++ : undefined;
    const ts = currentTimeHhmm();
    const messages = this.data.messages.map((m) =>
      m.id === userMsgId ? { ...m, failed: false, shareIndex: userShareIndex, selectable: userShareIndex !== undefined, ts } : m,
    );
    const assistantMsg: CoachMessage = {
      id: ++seq,
      role: 'assistant',
      content,
      ts,
      selectable: assistantShareIndex !== undefined,
      ...(assistantShareIndex !== undefined ? { shareIndex: assistantShareIndex } : {}),
      // 卡片存在时不渲染 markdown 正文（报告页才是完整视图）；inlineBody 产物
      // （master-plan 摘要即卡片）例外——摘要正文跟卡片同泡渲染。
      ...(card && !card.inlineBody
        ? { card }
        : card
          ? { card, html: markdownToHtml(content) }
          : { html: markdownToHtml(content) }),
    };
    const appended = [...messages, assistantMsg];
    const visibleMessages = card?.type === 'master-plan-form'
      ? syncPlanFormVisibility(appended, sessionPlanJobs(this.data.currentSessionId))
      : appended;
    this.setData({
      messages: visibleMessages,
      sending: false,
      streaming: false,
      streamPhase: '',
      streamNarration: '',
      streamText: '',
      scrollIntoId: `msg-${visibleMessages[visibleMessages.length - 1].hidden ? userMsgId : assistantMsg.id}`,
    });
    // 选择模式下流结束追加了新消息：全集变了，重算「全选」态（无选择模式时为无害空转）。
    this.refreshAllSelected();
  },

  /** 流失败：清掉流式气泡，给该 user 消息打 failed 标记以展示重试按钮。 */
  failStream(error: { code: string; message: string }, userMsgId: number) {
    streamAbort = null;
    if (streamFlushTimer != null) {
      clearTimeout(streamFlushTimer);
      streamFlushTimer = null;
    }
    streamBuffer = '';
    streamRawText = '';
    const messages = this.data.messages.map((m) =>
      m.id === userMsgId ? { ...m, failed: !isBusinessTurnError(error.code) } : m,
    );
    // 业务性拒绝（如 client_turn_id 冲突）：原因落一条教练气泡让人读得见，
    // 不给重试按钮——确定性失败重试必然复现（devops#891 的重试风暴教训）。
    // 服务端 message 可能是英文（友好文案归服务端；英文一律兜底）。
    if (isBusinessTurnError(error.code)) {
      const reason = friendlyMessage(error.message, '本轮未完成：请调整后再试');
      messages.push({ id: ++seq, role: 'assistant', content: reason, html: markdownToHtml(reason), selectable: false });
    }
    this.setData({
      messages,
      sending: false,
      streaming: false,
      streamPhase: '',
      streamNarration: '',
      streamText: '',
      scrollIntoId: `msg-${messages[messages.length - 1].id}`,
    });
  },

  /** 中止在途流 + 清流式状态（切会话 / 新建 / 卸载时调用）。 */
  resetStream() {
    streamAbort?.abort();
    streamAbort = null;
    if (streamFlushTimer != null) {
      clearTimeout(streamFlushTimer);
      streamFlushTimer = null;
    }
    streamBuffer = '';
    streamRawText = '';
    this.setData({ sending: false, streaming: false, streamPhase: '', streamNarration: '', streamText: '' });
  },


  /**
   * 分享封面预生成（devops#717）：勾选变化后防抖重画 5:4 封面（前两条所选对
   * 话节选，浅色底纯气泡），本地临时路径备用。全链路 fail-soft：
   * canvas 不可用/绘制失败只意味着分享卡回落微信默认截图。
   */
  scheduleShareCover() {
    if (this.data.selectCount === 0) return;
    if (shareCoverTimer != null) clearTimeout(shareCoverTimer);
    shareCoverTimer = setTimeout(() => {
      shareCoverTimer = null;
      this.drawShareCover();
    }, 300);
  },

  drawShareCover() {
    if (this.data.selectCount === 0) return;
    const picks = this.data.messages
      .filter((m) => m.selected)
      .slice(0, 2)
      .map((m) => ({ role: m.role, text: plainExcerpt(m.content) }));
    if (picks.length === 0) return;
    const query = wx.createSelectorQuery().in(this as never);
    query
      .select('#share-cover')
      .fields({ node: true }, (res) => {
        const canvas = (res as { node?: unknown })?.node as
          | { width: number; height: number; getContext(type: '2d'): unknown }
          | undefined;
        if (!canvas) return;
        const width = 500;
        const height = 400;
        canvas.width = width;
        canvas.height = height;
        const ctx = canvas.getContext('2d') as ShareCoverCtx;
        drawShareCover(ctx, width, height, picks);
        wx.canvasToTempFilePath({
          canvas: canvas as unknown as WechatMiniprogram.Canvas,
          x: 0,
          y: 0,
          width,
          height,
          destWidth: width,
          destHeight: height,
          success: (out) => {
            shareCoverPath = out.tempFilePath;
          },
          fail: () => {
            // fail-soft：无封面时微信用页面默认截图。
          },
        });
      })
      .exec();
  },

  /**
   * 创建分享快照并产出真转发内容：path 带短 sid（阅读端 P5 落地）、标题
   * `{昵称} 与砺跑马拉松助手的对话 · N 条`、封面用预生成图。任何失败/超时都回落
   * 默认品牌分享并 toast，绝不阻塞转发面板。
   */
  createSelectedShare(): Promise<WechatMiniprogram.Page.ICustomShareContent> {
    const selected = this.data.messages.filter((m) => m.selected && m.shareIndex !== undefined);
    // 升序去重（服务端会再规范化一次，这里发干净数据）。
    const indices = [...new Set(selected.map((m) => m.shareIndex as number))].sort((a, b) => a - b);
    const name = (userStore.getState().user?.name ?? '').trim().slice(0, 64);
    const title = name
      ? `${name} 与砺跑马拉松助手的对话 · ${indices.length} 条`
      : `我与砺跑马拉松助手的对话 · ${indices.length} 条`;
    const fallback = defaultShareAppMessage();
    return new Promise((resolve) => {
      let settled = false;
      const finishFallback = (reason: string) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        wx.showToast({ title: reason, icon: 'none' });
        resolve(fallback);
      };
      // 抢在微信 3 秒预算之前主动回落，保证转发面板拿到完整兜底字段。
      const timer = setTimeout(() => {
        finishFallback('分享创建超时，将发送默认卡片');
      }, 2800);
      createCoachShare(this.data.currentSessionId, indices, name || undefined)
        .then((res) => {
          if (settled) return;
          settled = true;
          clearTimeout(timer);
          resolve({
            title,
            path: `${COACH_SHARE_PAGE}?sid=${res.sid}`,
            ...(shareCoverPath ? { imageUrl: shareCoverPath } : {}),
          });
        })
        .catch((err: unknown) => {
          const detail = err instanceof ApiError && err.detail && err.detail.length <= 20 ? err.detail : '';
          finishFallback(detail ? `分享创建失败：${detail}` : '分享创建失败，将发送默认卡片');
        });
    });
  },

  onMenuTap() {
    // 游客态：历史会话需登录，toast 提示（不跳登录页，弱化引导）。
    if (this.data.guest) {
      wx.showToast({ title: '登录后可查看历史对话', icon: 'none' });
      return;
    }
    // 与会话抽屉互斥（#623 决议）：进抽屉先退出选择模式。
    if (this.data.selectMode) {
      this.exitSelectMode();
      wx.showToast({ title: '已退出多选', icon: 'none' });
    }
    this.setData({ drawerOpen: true });
  },

  noop() {
    // 阻止抽屉内容点击冒泡到遮罩关闭（catchtap 占位）。
  },

  onCloseDrawer() {
    this.setData({ drawerOpen: false });
  },

  onSearchTap() {
    wx.showToast({ title: '暂未开放', icon: 'none' });
  },

  onNewConversation() {
    this.resetStream();
    const newSession: CoachSession = { id: nextSessionId(), title: PLACEHOLDER_TITLE };
    const sessions = [newSession, ...this.data.sessions];
    writeSessions(sessions);
    writeCurrentSessionId(newSession.id);
    seq = 0;
    projectionLength = 0;
    activeHistoryLoad = undefined;
    historySyncFailed = false;
    resetPlanFormBindings();
    this.setData({
      sessions,
      currentSessionId: newSession.id,
      messages: welcomeMessages(),
      scrollIntoId: '',
      drawerOpen: false,
      contextHint: '',
      selectMode: false,
      selectCount: 0,
      allSelected: false,
    });
  },

  onSelectSession(e: WechatMiniprogram.TouchEvent) {
    const id = e.currentTarget.dataset.id as string;
    if (!id) return;
    if (id === this.data.currentSessionId) {
      this.setData({ drawerOpen: false });
      if (historySyncFailed && !activeHistoryLoad) void this.loadSession(id);
      return;
    }
    writeCurrentSessionId(id);
    const selected = this.data.sessions.find((s) => s.id === id);
    seq = 0;
    projectionLength = 0;
    historySyncFailed = false;
    resetPlanFormBindings();
    this.setData({
      currentSessionId: id,
      drawerOpen: false,
      contextHint: this.contextHintOf(selected),
      messages: welcomeMessages(),
      scrollIntoId: '',
      selectMode: false,
      selectCount: 0,
      allSelected: false,
    });
    void this.loadSession(id);
  },
});
