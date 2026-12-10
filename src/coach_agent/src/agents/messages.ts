import type { BaseMessage } from "@langchain/core/messages";
import { AIMessage, HumanMessage, isAIMessage, isHumanMessage } from "@langchain/core/messages";
import { ACTIVITY_FEEL_REQUEST, readActivityFeelRequest } from "./qa/activityFeel.js";

/**
 * devops#833：responses API 模型的回复 AIMessage content 是 content-parts 数组
 * （[{type:"text",text}, …]，实测含空数组），原样写入会话历史后被 chat-completions
 * 侧（意图分类器）经 langchain 原样回传，DeepSeek 对数组形态的 assistant 历史发生
 * 格式模仿、json_object 约束被破坏（实测返回纯空白文本）→ 分类 decode 必挂
 * fallback、用户换不了意图。写入侧（业务节点写回前）与读取侧（orchestrator 构造
 * 分类输入时）都须归一化为纯字符串。
 *
 * 规则与 BaseMessage.text getter 一致：拼接 type==="text" 块，非 text 块丢弃，
 * 空数组→空串；字符串 content 原样透传（同一引用，干净消息零拷贝）。
 * additional_kwargs（card 等结构化产物）、tool_calls、id 等字段经构造器原样
 * 保留，只动 content。
 */
export function normalizeMessageContent(message: BaseMessage): BaseMessage {
  if (typeof message.content === "string") return message;
  // Serializable 内部属性（lc_kwargs/lc_namespace 等，均为 own enumerable）与
  // type/contentBlocks 不能进构造字段：lc_kwargs 会随新消息自己的 lc_kwargs
  // 嵌套进 checkpoint blob 且逐轮序列化循环每层加深一档（评审实证：三轮
  // dumpsTyped→load 719→944→1169 字节）；contentBlocks 是 v1 元数据形态的
  // content 伴生物，归一化为字符串后一并剥离。
  const fields: Record<string, unknown> = {};
  for (const [key, value] of Object.entries(message)) {
    if (key !== "type" && key !== "contentBlocks" && !key.startsWith("lc_")) fields[key] = value;
  }
  const Ctor = message.constructor as new (fields: Record<string, unknown>) => BaseMessage;
  const rebuilt = new Ctor({ ...fields, content: message.text });
  // 防御构造器把 content 又变回数组（如 response_metadata.output_version ===
  // "v1" 时 langchain 会把 content 转回 contentBlocks）：字符串不变式不成立就
  // 去掉 response_metadata 重建一次。
  if (typeof rebuilt.content === "string") return rebuilt;
  return new Ctor({ ...fields, response_metadata: {}, content: message.text });
}

export function skillConversation(
  history: BaseMessage[],
  { keepRaceStrategyCardType = false, keepActivityFeelRequest = false }: { keepRaceStrategyCardType?: boolean; keepActivityFeelRequest?: boolean } = {},
): BaseMessage[] {
  const conversation: BaseMessage[] = [];
  const latestUser = history.findLastIndex(isHumanMessage);
  const precedingUser = latestUser > 0 ? history.slice(0, latestUser).findLastIndex(isHumanMessage) : -1;
  let user: HumanMessage | undefined;
  let reply: AIMessage | undefined;
  for (const [index, message] of history.entries()) {
    if (isHumanMessage(message)) {
      if (reply) {
        if (user) conversation.push(user);
        conversation.push(reply);
      }
      user = new HumanMessage(message.text);
      reply = undefined;
      continue;
    }
    if (!isAIMessage(message) || message.tool_calls?.length) {
      reply = undefined;
      continue;
    }
    const card = message.additional_kwargs.card;
    const cardEnvelope = typeof card === "object" && card !== null && "$type" in card && typeof card.$type === "string" ? card : undefined;
    const raceStrategyCard = keepRaceStrategyCardType && cardEnvelope?.$type === "race-strategy";
    const publicCard = cardEnvelope && "data" in cardEnvelope && typeof cardEnvelope.data === "object" && cardEnvelope.data !== null;
    const cardDisplay = publicCard
      ? cardEnvelope?.$type === "race-strategy" ? "已显示比赛策略卡片。" : "已显示教练卡片。"
      : undefined;
    const text = message.text.trim() ? message.text : cardDisplay;
    if (!text) {
      reply = undefined;
      continue;
    }
    const feelRequest = keepActivityFeelRequest ? readActivityFeelRequest(message) : undefined;
    const acceptsFeelReply = feelRequest?.acceptsReply === true && index > precedingUser && index < latestUser;
    reply = new AIMessage({
      content: text,
      additional_kwargs: {
        ...(raceStrategyCard ? { card: { $type: "race-strategy" } } : {}),
        ...(feelRequest ? {
          [ACTIVITY_FEEL_REQUEST]: { ...feelRequest, acceptsReply: acceptsFeelReply },
        } : {}),
      },
    });
  }
  if (user) conversation.push(user);
  if (reply) conversation.push(reply);
  return conversation;
}
