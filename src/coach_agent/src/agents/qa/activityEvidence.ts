import { type BaseMessage, isHumanMessage, isToolMessage } from "@langchain/core/messages";
import { z } from "zod/v4";

const listResult = z.object({
  activities: z.array(z.object({ labelId: z.string(), name: z.string().nullish(), shanghaiDay: z.string().optional() })),
  truncated: z.boolean(),
});
const detailResult = z.object({ activity: z.object({ labelId: z.string() }).nullable() });

function parseJson(text: string): unknown {
  try {
    return JSON.parse(text);
  } catch {
    return undefined;
  }
}

export function currentActivityDetail(messages: BaseMessage[]) {
  const user = messages.findLastIndex(isHumanMessage);
  const current = messages.slice(user + 1).filter(isToolMessage);
  const list = current.findLast((message) => message.name === "get_activities_by_date_range" && message.status !== "error");
  if (!list) return { type: "list" } as const;
  const rows = listResult.safeParse(parseJson(list.text));
  if (!rows.success) return { type: "stop", reply: "这次未能核对活动清单，暂时无法复盘分段。" } as const;
  const { activities, truncated } = rows.data;
  if (!activities.length) return { type: "stop", reply: "这个日期范围没有查到可复盘的活动。请核对训练日期。" } as const;
  const text = messages[user]?.text ?? "";
  const envelope = z.object({ message: z.string() }).safeParse(parseJson(text));
  const answer = (envelope.success ? envelope.data.message : text).trim();
  const chosen =
    activities.length === 1 && !truncated ? activities[0] : activities.find((row) => answer === row.labelId || answer === `活动编号 ${row.labelId}`);
  if (!chosen) {
    const candidates = activities
      .slice(0, 8)
      .map((row) => `${row.shanghaiDay ?? ""} ${row.name ?? "训练"}（${row.labelId}）`)
      .join("、");
    return { type: "stop", reply: `查到多条活动：${candidates}。请缩小日期范围，或回复“活动编号”加上所选编号。` } as const;
  }
  const detail = current.findLast((message) => message.name === "get_activity_details");
  if (!detail) return { type: "read", id: chosen.labelId } as const;
  const result = detailResult.safeParse(parseJson(detail.text));
  if (detail.status === "error" || !result.success || result.data.activity?.labelId !== chosen.labelId) {
    return { type: "stop", reply: "这次没有取到所选活动的详情，暂时无法判断各组分段。" } as const;
  }
  return { type: "ready" } as const;
}
