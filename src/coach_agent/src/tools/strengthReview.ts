import { type BaseMessage, isAIMessage, isHumanMessage, isToolMessage } from "@langchain/core/messages";
import { addDays, shanghaiDay, shanghaiIso } from "@stride/contract";
import * as z from "zod";
import type { CoachToolRuntime } from "../agents/coachAgent.js";
import type { DataProvider, ManualStrengthRecord, StrengthRecordSummary } from "../data/dataProvider.js";
import { defineCoachTool } from "./common.js";

const reviewSchema = z.object({
  startDay: z.iso.date().optional().describe("问题范围的上海开始日（含），单日复盘传该日。明确问最近一次但没指定日期时省略。"),
  endDay: z.iso.date().optional().describe("问题范围的上海结束日（含），单日时省略"),
  recordId: z.string().trim().min(1).max(191).optional().describe("用户选中记录后传候选返回的 ID，保持原问题的日期范围"),
  latest: z.boolean().optional().describe("仅用户明确要求最近一次时传 true"),
});

function candidate(record: StrengthRecordSummary) {
  return { id: record.id, name: record.name, recordingStartedAt: shanghaiIso(record.startedAt) };
}

const phaseContext = z.array(z.object({ name: z.string(), start_date: z.iso.date(), end_date: z.iso.date(), focus: z.string() }));

async function manualEvidence(store: DataProvider, userId: string, record: ManualStrengthRecord, scope: ReviewScope, asof: string) {
  const day = shanghaiDay(record.startedAt);
  const [profile, injuries, plan, race, sessions] = await Promise.allSettled([
    store.getUserProfile(userId),
    store.getUserInjuries(userId),
    store.getMasterPlanMetadataForDate(userId, day),
    store.getRaceTarget(userId),
    store.getPlanSessions(userId, addDays(day, -3), addDays(day, 3)),
  ]);
  const phases = phaseContext.safeParse(plan.status === "fulfilled" ? plan.value?.content.phases : undefined);
  const phase = phases.data?.find((item) => item.start_date <= day && day <= item.end_date);
  const goal = race.status === "fulfilled" ? race.value : null;
  return {
    status: "found",
    source: "manual",
    scope,
    record: { ...candidate(record), note: record.note, actions: record.actions },
    athleteContext: {
      asOfDay: asof,
      runningAgeRange: profile.status === "fulfilled" ? (profile.value?.runningAgeRange ?? null) : null,
      injuries: injuries.status === "fulfilled" ? injuries.value : null,
      phase: phase ?? null,
      currentRaceGoal:
        goal && goal.race_date >= asof
          ? {
              name: goal.race_name,
              date: goal.race_date,
              distance: goal.race_distance,
              targetFinishTime: goal.target_finish_time,
            }
          : null,
      plannedRuns:
        sessions.status === "fulfilled"
          ? sessions.value.filter((item) => item.source !== "watch" && item.kind === "run").map(({ date, name, summary }) => ({ date, name, summary }))
          : null,
    },
  };
}

export const STRENGTH_REVIEW_GUIDANCE = `以手录的动作、负重、组数、次数或单组秒数、备注为本次训练依据。结合工具返回的跑步经历、跑步安排、备赛目标、该日训练阶段和已记录伤病限制，点评动作选择与训练量对跑步的适配。计划安排不能当成实际已跑，背景缺失时不要猜测，伤病信息只用于说明训练限制。录入开始时间用于定位记录，训练总用时和组间休息未测量，不能从录入时间、单组秒数或历史回复推断。手表和心率不参与力量训练复盘，也不向用户索取。`;

export const STRENGTH_REVIEW_TOOL_NAME = "get_strength_training_review";
const LATEST_REQUEST = /(?:最近|最后|最新)(?:的|做的)?(?:一|这|那)次|上一次|most recent|latest|last (?:session|workout)/i;
const ORDINAL = /第\s*([一二三四五六七八九十]|\d{1,2})\s*条/g;
const CHANGE_RECORD = /另(?:外)?(?:一|那)(?:条|次|场)|换(?:一|另)?(?:条|次|场)|别的(?:一)?(?:条|次|场)|(?:other|another) (?:record|workout|session)/i;
const NEGATED_SELECTION =
  /不要|不用|无需|不需要|不想|别(?:看|查|用|选|复盘|补|加|提|参考)|忽略|不看|不查|不参考|不是|以外|之外|不复盘|don['’]t|do not|without|ignore|skip|except/i;
const recordIdSchema = z.string().min(1).max(191);
const priorEvidenceSchema = z.object({
  status: z.enum(["found", "ambiguous"]),
  source: z.literal("manual"),
  scope: z.object({ startDay: z.iso.date(), endDay: z.iso.date() }),
  record: z.object({ id: recordIdSchema }).optional(),
  candidates: z.array(z.object({ id: recordIdSchema })).min(1).max(10).optional(),
});
export type StrengthReviewContinuation = z.infer<typeof priorEvidenceSchema>;
type ReviewScope = StrengthReviewContinuation["scope"];
export const strengthReviewContinuationKey = Symbol("strengthReviewContinuation");

function requestedOrdinal(clauses: string[]): number | undefined {
  const choices = new Set(clauses.flatMap((clause) => [...clause.matchAll(ORDINAL)].map((match) => match[1] ?? "")));
  if (choices.size !== 1) return undefined;
  const ordinal = [...choices][0] ?? "";
  return /^\d+$/.test(ordinal) ? Number(ordinal) - 1 : "一二三四五六七八九十".indexOf(ordinal);
}

function isStrengthReview(message: unknown) {
  return isToolMessage(message) && message.name === STRENGTH_REVIEW_TOOL_NAME;
}

function choose<Record extends StrengthRecordSummary>(
  records: Record[],
  input: z.infer<typeof reviewSchema>,
  userText: string,
  priorEvidence: StrengthReviewContinuation | undefined,
) {
  const recordId = input.recordId;
  if (recordId) {
    const selected = records.find((record) => record.id === recordId);
    if (!selected) return undefined;
    // A candidate ID copied out of a tool result is not an athlete's choice.
    const sourceClauses = reviewClauses(userText).filter((clause) => !WATCH_WORD.test(clause));
    const affirmative = sourceClauses.filter((clause) => !NEGATED_SELECTION.test(clause));
    const names = records.filter((record) => affirmative.some((clause) => explicitlyMentions(record, clause)));
    if (names.length > 0) return names.length === 1 && names[0] === selected ? selected : undefined;
    if (sourceClauses.some((clause) => NEGATED_SELECTION.test(clause) && explicitlyMentions(selected, clause))) return undefined;
    if (priorEvidence?.record?.id === recordId && CHANGE_RECORD.test(userText)) return undefined;
    if (records.length === 1) return selected;
    if (!priorEvidence) return undefined;

    const index = requestedOrdinal(affirmative);
    if (index !== undefined && priorEvidence.status === "ambiguous" && priorEvidence.candidates?.[index]?.id === recordId) return selected;
    if (sourceClauses.some((clause) => clause.search(ORDINAL) >= 0)) return undefined;
    return priorEvidence.status === "found" && priorEvidence.record?.id === recordId ? selected : undefined;
  }
  if (records.length === 1) return records[0];
  const last = records.at(-1);
  if (input.latest && last?.startedAt.getTime() !== records.at(-2)?.startedAt.getTime()) return last;
  return undefined;
}

function unresolved(records: StrengthRecordSummary[], scope: ReviewScope, recordId?: string) {
  if (records.length === 0 || (recordId && !records.some((record) => record.id === recordId))) return { status: "missing", source: "manual" };
  const limit = 10;
  return { status: "ambiguous", source: "manual", scope, candidates: records.slice(-limit).map(candidate), truncated: records.length > limit };
}

function readEvidence(content: unknown): StrengthReviewContinuation | undefined {
  if (typeof content !== "string") return undefined;
  try {
    const result = priorEvidenceSchema.safeParse(JSON.parse(content));
    return result.success ? result.data : undefined;
  } catch {
    return undefined;
  }
}

export function priorStrengthReview(messages: BaseMessage[]): StrengthReviewContinuation | undefined {
  const currentUser = messages.findLastIndex(isHumanMessage);
  if (currentUser < 0) return undefined;
  const previous = messages.slice(0, currentUser);
  const previousUser = previous.findLastIndex(isHumanMessage);
  const reply = previous.at(-1);
  if (previousUser < 0 || !reply || !isAIMessage(reply) || reply.tool_calls?.length || !reply.text.trim()) return undefined;
  const tool = previous.slice(previousUser + 1).findLast(isStrengthReview);
  if (!tool || !isToolMessage(tool) || tool.status === "error") return undefined;
  const evidence = readEvidence(tool.content);
  if (!evidence || evidence.scope.startDay > evidence.scope.endDay) return undefined;
  if (evidence.status === "ambiguous" && evidence.candidates) {
    const { scope, candidates } = evidence;
    if (new Set(candidates.map(({ id }) => id)).size !== candidates.length) return undefined;
    return { status: "ambiguous", source: "manual", scope, candidates };
  }
  if (evidence.status === "found" && evidence.record) {
    return { status: "found", source: "manual", scope: evidence.scope, record: evidence.record };
  }
  return undefined;
}

export function readStrengthReviewContinuation(state: object): StrengthReviewContinuation | undefined {
  if (!(strengthReviewContinuationKey in state)) return undefined;
  return priorEvidenceSchema.safeParse(state[strengthReviewContinuationKey]).data;
}

export function isFoundManualStrengthEvidence(content: unknown): boolean {
  const evidence = readEvidence(content);
  return evidence?.status === "found" && evidence.source === "manual" && evidence.record !== undefined;
}

function readConversation(state: unknown): {
  userText: string;
  priorEvidence?: StrengthReviewContinuation;
  activeStrengthReview?: boolean;
  previousStrengthReview?: boolean;
} {
  if (typeof state !== "object" || state === null || !("messages" in state) || !Array.isArray(state.messages)) return { userText: "" };
  const messages = state.messages;
  const userIndex = messages.findLastIndex(isHumanMessage);
  if (userIndex < 0) return { userText: "" };
  const previousTurn = messages.slice(0, userIndex);
  const previousUserIndex = previousTurn.findLastIndex(isHumanMessage);
  const previousReview = previousTurn.slice(previousUserIndex + 1).findLast(isStrengthReview);
  const currentTurn = messages.slice(userIndex + 1);
  const currentToolCalls = currentTurn.findLast(isAIMessage)?.tool_calls;
  const activeStrengthReview =
    currentToolCalls?.some((call: { name: string }) => call.name === STRENGTH_REVIEW_TOOL_NAME) || currentTurn.some(isStrengthReview);
  let userText = messages[userIndex].text;
  try {
    // The chat API wraps the message with a timestamp. The envelope itself
    // must not count as an athlete's reference to a date or watch record.
    const envelope = JSON.parse(userText) as { message?: unknown } | null;
    if (typeof envelope?.message === "string") userText = envelope.message;
  } catch {
    // Graph callers can also supply plain user messages.
  }
  const priorEvidence = readEvidence(previousReview?.content);
  return { userText, ...(priorEvidence ? { priorEvidence } : {}), activeStrengthReview, previousStrengthReview: previousReview !== undefined };
}

const RUNNING_WORD = /跑步|晨跑|夜跑|长跑|慢跑|轻松跑|间歇跑|节奏跑|\brun(?:ning)?\b/i;
const DEVICE_RECORD =
  /(?:这|那|另|另外一)[条次场].{0,10}(?:手表|佳明|高驰)|(?:手表|佳明|高驰).*?(?:这|那|另|另外一)[条次场]|(?:this|that|another) watch (?:activity|record|workout)/i;

/** A mixed request can review actual runs while still excluding watch strength evidence. */
export function strengthReviewActivityScope(state: unknown): "all" | "non-strength" | "none" {
  const conversation = readConversation(state);
  if (!isStrengthReviewTurn(conversation)) return "all";
  return RUNNING_WORD.test(conversation.userText) ? "non-strength" : "none";
}

const STRENGTH_DETAILS = /心率|负重|重量|组数|几组|几次|几秒|几分钟|多久|休息|用时|时长|第[一二三四五六七八九十\d]+组|heart rate|duration|how long|rest time/i;

function isStrengthReviewTurn({ userText, activeStrengthReview, previousStrengthReview }: ReturnType<typeof readConversation>): boolean {
  if (activeStrengthReview || /手录|自由力量|力量.*复盘|复盘.*力量|manual strength|review.*strength/i.test(userText)) return true;
  const changesTopic = /换个话题|另一个问题|\bnew topic\b/i.test(userText);
  if (WATCH_WORD.test(userText)) {
    return previousStrengthReview === true && !changesTopic && !DEVICE_RECORD.test(userText);
  }
  if (/力量训练|strength training/i.test(userText)) return true;
  return (
    previousStrengthReview === true &&
    !changesTopic &&
    !RUNNING_WORD.test(userText) &&
    STRENGTH_DETAILS.test(userText)
  );
}

function mentionedDays(userText: string, asof: string): Set<string> {
  const days = new Set<string>();
  for (const match of userText.matchAll(/(?<!\d)\d{4}-\d{2}-\d{2}(?!\d)/g)) {
    if (z.iso.date().safeParse(match[0]).success) days.add(match[0]);
  }
  for (const match of userText.matchAll(/(?:(\d{4})年\s*)?(\d{1,2})月\s*(\d{1,2})(?:日|号)/g)) {
    const date = `${match[1] ?? asof.slice(0, 4)}-${match[2]?.padStart(2, "0")}-${match[3]?.padStart(2, "0")}`;
    if (z.iso.date().safeParse(date).success) days.add(match[1] === undefined && date > asof ? `${Number(date.slice(0, 4)) - 1}${date.slice(4)}` : date);
  }
  if (/今天|今日|今早|今晚|\btoday\b/i.test(userText)) days.add(asof);
  if (/明天|明日|明早|明晚|\btomorrow\b/i.test(userText)) days.add(addDays(asof, 1));
  if (/昨天|昨日|昨早|昨晚|\byesterday\b/i.test(userText)) days.add(addDays(asof, -1));
  if (/前天|前日|day before yesterday/i.test(userText)) {
    // The English phrase includes "yesterday" but refers to the earlier day.
    if (/day before yesterday/i.test(userText)) days.delete(addDays(asof, -1));
    days.add(addDays(asof, -2));
  }
  return days;
}

const DATE_RANGE = /(?:从|自).{1,24}(?:到|至)|到.{1,12}为止|截至|截止|(?:过去|最近|近)[零一二三四五六七八九十两\d]+天|(?:本|这|上)周(?![一二三四五六日天])|\bbetween\b|\bthrough\b|\bthis week\b|\blast week\b/i;

function clearDay(userText: string, asof: string): string | undefined {
  if (DATE_RANGE.test(userText)) return undefined;
  const days = mentionedDays(userText, asof);
  return days.size === 1 ? [...days][0] : undefined;
}

function references(record: StrengthRecordSummary): string[] {
  const started = shanghaiIso(record.startedAt);
  const hhmm = started.slice(11, 16);
  const hour = String(Number(hhmm.slice(0, 2)));
  const minute = hhmm.slice(3);
  const name = record.name?.trim();
  return [
    record.id,
    ...(name ? [name] : []),
    started.slice(0, 16).replace("T", " "),
    started.slice(11, 19),
    started,
    hhmm,
    `${hour}:${minute}`,
    `${hour}点${minute}`,
    `${hour}点${minute}分`,
    ...(minute === "30" ? [`${hour}点半`] : []),
  ];
}

function includesReference(text: string, reference: string): boolean {
  const startsWithDigit = /^\d/.test(reference);
  const endsWithDigit = /\d$/.test(reference);
  let position = text.indexOf(reference);
  while (position >= 0) {
    if ((!startsWithDigit || !/\d/.test(text.charAt(position - 1))) && (!endsWithDigit || !/\d/.test(text.charAt(position + reference.length)))) return true;
    position = text.indexOf(reference, position + reference.length);
  }
  return false;
}

function explicitlyMentions(record: StrengthRecordSummary, text: string): boolean {
  return references(record).some((reference) => {
    if (reference === record.name?.trim() && /^(?:\d{4}-\d{2}-\d{2}\s*)?(?:自由)?力量训练$/.test(reference)) {
      return [`「${reference}」`, `“${reference}”`, `"${reference}"`].some((quoted) => text.includes(quoted));
    }
    return includesReference(text, reference);
  });
}

const WATCH_WORD = /手表|高驰|佳明|garmin|coros|\bwatch\b/i;
function reviewClauses(text: string): string[] {
  return text.split(
    /[，,。；;！!？?\n]|(?:以及|或者|但是?|和|与|另外|同时)\s*(?=手录|手动|手工|手表|高驰|佳明|COROS|GARMIN|不要|不用|请|先看|再看)|\b(?:and|but)\s+(?=watch|garmin|coros|manual|don't|include|show)/i,
  );
}

function ordinalSelection(userText: string, continuation?: StrengthReviewContinuation): { recordId: string | undefined } | undefined {
  if (continuation?.status !== "ambiguous" || /换个话题|另一个问题|\bnew topic\b/i.test(userText) || RUNNING_WORD.test(userText)) return undefined;
  const clauses = reviewClauses(userText).filter((clause) => !WATCH_WORD.test(clause));
  if (!clauses.some((clause) => clause.search(ORDINAL) >= 0)) return undefined;
  const index = requestedOrdinal(clauses.filter((clause) => !NEGATED_SELECTION.test(clause)));
  return { recordId: index === undefined ? undefined : continuation.candidates?.[index]?.id };
}

export function isStrengthReviewContinuationRequest(state: unknown, continuation: StrengthReviewContinuation): boolean {
  const conversation = readConversation(state);
  const { userText } = conversation;
  if (DATE_RANGE.test(userText) || mentionedDays(userText, continuation.scope.endDay).size || LATEST_REQUEST.test(userText)) return false;
  return ordinalSelection(userText, continuation) !== undefined ||
    (continuation.status === "found" && STRENGTH_DETAILS.test(userText) &&
      !CHANGE_RECORD.test(userText) && isStrengthReviewTurn({ ...conversation, previousStrengthReview: true }));
}

export function createStrengthReviewTool(store: DataProvider, continuation?: StrengthReviewContinuation) {
  return defineCoachTool({
    name: STRENGTH_REVIEW_TOOL_NAME,
    description: "按上海日期范围读取本人已保存的手录力量训练、跑步计划、备赛目标、对应训练阶段与伤病背景。返回 ambiguous 时请用户选一条，不能猜。",
    schema: reviewSchema,
    handler: async (input, runtime: CoachToolRuntime) => {
      const userId = runtime.context?.userId;
      if (!userId) throw new Error("get_strength_training_review: missing userId in runtime context");

      const asof = runtime.context.asof;
      if (!asof) throw new Error("get_strength_training_review: missing asof in runtime context");
      const conversation = readConversation(runtime.state);
      const { userText } = conversation;
      const priorEvidence = continuation ?? conversation.priorEvidence;
      if (runtime.context.strengthReviewRecordId) {
        const record = await store.getManualStrengthDetail(userId, runtime.context.strengthReviewRecordId);
        if (!record) return { status: "missing", source: "manual" };
        const day = shanghaiDay(record.startedAt);
        return manualEvidence(store, userId, record, { startDay: day, endDay: day }, asof);
      }
      const namedDay = clearDay(userText, asof);
      if (input.latest && !LATEST_REQUEST.test(userText)) return { status: "scope_mismatch", ...(namedDay ? { expectedDay: namedDay } : {}) };
      const previousScope = continuation?.scope;
      const usesPreviousScope = previousScope && !input.latest &&
        (!namedDay || (previousScope.startDay === namedDay && previousScope.endDay === namedDay)) &&
        (!input.startDay || input.startDay === previousScope.startDay) &&
        (!input.endDay || input.endDay === previousScope.endDay);
      const ordinal = usesPreviousScope ? ordinalSelection(userText, continuation) : undefined;
      const rereadId = usesPreviousScope && continuation?.status === "found" &&
        isStrengthReviewContinuationRequest(runtime.state, continuation) ? continuation.record?.id : undefined;
      const recordId = ordinal ? ordinal.recordId : (input.recordId ?? rereadId);
      const inheritedScope = (ordinal || rereadId) && usesPreviousScope ? previousScope :
        (!namedDay && recordId && priorEvidence?.record?.id === recordId ? priorEvidence.scope : undefined);
      const endDay = input.endDay ?? namedDay ?? (input.latest ? asof : (inheritedScope?.endDay ?? input.startDay ?? asof));
      const startDay = input.startDay ?? namedDay ?? (input.latest ? "1000-01-01" : (inheritedScope?.startDay ?? endDay));
      if (namedDay && (startDay !== namedDay || endDay !== namedDay)) return { status: "scope_mismatch", expectedDay: namedDay };
      if (startDay > endDay || endDay > asof) return { status: "invalid_range" };
      const scope = { startDay, endDay };
      const inScopePrior = priorEvidence?.scope.startDay === startDay && priorEvidence.scope.endDay === endDay ? priorEvidence : undefined;
      const manual = await store.getManualStrengthSummaries(userId, startDay, endDay);
      const selected = ordinal
        ? (recordId ? choose(manual, { ...input, recordId }, userText, inScopePrior) : undefined)
        : choose(manual, recordId ? { ...input, recordId } : input, userText, inScopePrior);
      if (!selected) return unresolved(manual, scope, recordId);
      const detail = await store.getManualStrengthDetail(userId, selected.id);
      if (detail?.id !== selected.id) return { status: "missing", source: "manual" };
      const detailDay = shanghaiDay(detail.startedAt);
      return detailDay >= startDay && detailDay <= endDay
        ? manualEvidence(store, userId, detail, scope, asof)
        : { status: "missing", source: "manual" };
    },
  });
}
