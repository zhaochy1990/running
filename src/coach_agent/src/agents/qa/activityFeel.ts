import { AIMessage, type BaseMessage, isAIMessage, isHumanMessage, isToolMessage } from "@langchain/core/messages";
import { z } from "zod/v4";
import { isRunningActivity } from "../../data/activityClassification.js";

export const ACTIVITY_FEEL_REQUEST = "coach_activity_feel_request";
export const ACTIVITY_FEEL_QUESTION = "这次跑步的体感怎么样？";

const requestedActivity = z.string().min(1).max(128);
const feelRequest = z.object({ labelId: requestedActivity, acceptsReply: z.boolean() });
const athleteMessage = z.object({ message: z.string() });
const activityDetail = z.object({
  activity: z.object({
    labelId: requestedActivity,
    sport: z.string().nullish(),
    sportName: z.string().nullish(),
    feel: z.number().nullable(),
    feelNote: z.string().nullable(),
  }),
});
const refusal = /(?:算了|不用了|不要了|别弄了|不说了|不记了|跳过|略过|免了|暂缓|改天再|下次再|换个话题|先说别的|(?:先不|暂不|别|拒绝|不必|无需|没必要|不方便|不愿|不想|不需要|不要|不用)[^。！？!?\n]{0,18}(?:记(?!得|住)|保存|写入|登记|补填|上报|落库|告诉你|回答|(?:说|报|提供)体感)|\b(?:don't|do not|no need to)\s+(?:save|log|write|record|answer)|\b(?:no thanks|skip (?:it|this))\b)/iu;
const explicitRequest = /^(?:(?:请|麻烦|能否|帮我|给我)\s*)*(?:记下|记录|登记|补记|补填|保存|写入)\s*(?:这次|本次|这堂课|这场跑步)?\s*(?:跑步|运动)?体感\s*(?:[:：]|为|是)\s*\S/iu;
const effortScore = /^(?:[1-9]|10)(?:[.．]\d+)?\s*(?:分|[／/]10)?[。！!]?$|^\s*RPE\s*[:：]?\s*\d/iu;
const effortDescription = /体感|轻松|吃力|乏力|疲劳|累|费劲|呼吸|喘|腿|沉重|酸|疼|紧|顶到|还能跑|跑不动|\b(?:easy|hard|tired|effort|fatigued|breathing)\b/iu;

export interface ActivityFeelCapture {
  note: string;
  labelId?: string;
}

function fromJson(text: string): unknown {
  try {
    return JSON.parse(text);
  } catch {
    return undefined;
  }
}

export function readActivityFeelRequest(message: BaseMessage | undefined): z.infer<typeof feelRequest> | undefined {
  if (!message || !isAIMessage(message) || message.tool_calls?.length) return undefined;
  return feelRequest.safeParse(message.additional_kwargs[ACTIVITY_FEEL_REQUEST]).data;
}

export function pendingActivityFeel(messages: BaseMessage[]): ActivityFeelCapture | undefined {
  const index = messages.findLastIndex(isHumanMessage);
  const user = messages[index];
  if (!user) return undefined;
  const envelope = athleteMessage.safeParse(fromJson(user.text));
  const note = (envelope.success ? envelope.data.message : user.text).trim();
  if (!note || [...note].length > 500 || refusal.test(note)) return undefined;
  if (explicitRequest.test(note)) return { note };
  const prior = readActivityFeelRequest(messages[index - 1]);
  const labelId = prior?.acceptsReply ? prior.labelId : undefined;
  if (!labelId || /[？?]\s*$/u.test(note) || (!effortScore.test(note) && !effortDescription.test(note))) return undefined;
  return { labelId, note };
}

function recentDetails(messages: BaseMessage[]) {
  return messages.flatMap((message) => {
    if (!isToolMessage(message) || message.name !== "get_activity_details" || message.status === "error") return [];
    const { data } = activityDetail.safeParse(fromJson(message.text));
    return data ? [data.activity] : [];
  });
}

function lastExerciseWithoutFeel(details: ReturnType<typeof recentDetails>) {
  const activity = details.at(-1);
  if (!activity || details.some(({ labelId }) => labelId !== activity.labelId) || activity.feel !== null || activity.feelNote !== null) return undefined;
  const { sport, sportName } = activity;
  return isRunningActivity({ sport: sport ?? null, sportName: sportName ?? null, name: null, sportNote: null, strideSessionClass: null }) ? activity : undefined;
}

export function canRecordActivityFeel(messages: BaseMessage[], args: Record<string, unknown>, capture?: ActivityFeelCapture): boolean {
  if (!capture || typeof args.feelNote !== "string" || args.feelNote.trim() !== capture.note) return false;
  const current = messages.slice(messages.findLastIndex(isHumanMessage) + 1);
  if (current.some((message) => isToolMessage(message) && message.name === "set_activity_feel" && message.status !== "error")) return false;
  const activity = lastExerciseWithoutFeel(recentDetails(current));
  return activity !== undefined && activity.labelId === args.labelId && (capture.labelId === undefined || capture.labelId === activity.labelId);
}

export function markActivityFeelQuestion(messages: BaseMessage[], history: BaseMessage[]): BaseMessage[] {
  const reply = messages.at(-1);
  if (!reply || !isAIMessage(reply) || reply.tool_calls?.length) return messages;
  if (!reply.text.split(/\r?\n/u).some((line) => line.trim() === ACTIVITY_FEEL_QUESTION)) return messages;
  const activity = lastExerciseWithoutFeel(recentDetails(messages));
  if (!activity || history.some((message) => readActivityFeelRequest(message)?.labelId === activity.labelId)) return messages;
  return [
    ...messages.slice(0, -1),
    new AIMessage({
      content: reply.text,
      additional_kwargs: { ...reply.additional_kwargs, [ACTIVITY_FEEL_REQUEST]: { labelId: activity.labelId, acceptsReply: true } },
      ...(reply.usage_metadata ? { usage_metadata: reply.usage_metadata } : {}),
      response_metadata: reply.response_metadata,
      ...(reply.id ? { id: reply.id } : {}),
    }),
  ];
}
