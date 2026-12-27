import type { PromptMessage } from "@stride/common";
import type { PhaseEvidence } from "./evidence.js";
import { tableFallback } from "./fallback.js";

export const PHASING_DOCTRINE =
  "你是丹尼尔斯训练法教练。fixed_policy 是确定性阶段安排，阶段、名称、起止周、目标枚举、块模式、版本和能力限制一律原样保留。根据运动员证据，先评估基础，再从比赛需求反推第三、第二阶段。针对实际存在的阶段完善 training_goal、rationale、milestones、gates 和 volume_bands。第一阶段仅 E 与轻松长跑，可加 ST；第二阶段 R 为主；第三阶段 I 为主，维持 T/R；第四阶段 T 和比赛专项。每阶段只引入一种新压力，维持已有能力。limit_to_easy 为真时比赛外仅轻松跑。比赛周属于所在阶段，不设减量期或固定削减曲线。恢复期沿用原安排。体量与伤退限制不得突破，里程碑须可观察并能在阶段内完成，单阶段 gates 为空。所有引用用 canonical，理由引用近期公里数等实际数据。";

export interface PhasingIntentInput {
  evidence: PhaseEvidence;
  runwayWeeks: number;
  raceDate: string;
}

/** 判断层 user payload（与 spike 第六轮同构，保持 prompt 兼容=过门率不回退）。 */
export function buildIntentPayload(input: PhasingIntentInput): Record<string, unknown> {
  const { evidence, runwayWeeks, raceDate } = input;
  return {
    evidence,
    fixed_policy: tableFallback(evidence, runwayWeeks),
    runway_weeks: runwayWeeks,
    race_date: raceDate,
    goal: { distance: evidence.target.distance, target_time: evidence.target.target_time, goal_pace: evidence.target.goal_pace },
    note_injury: evidence.injury_return
      ? `运动员伤退回归：停训 ${evidence.injury_return.weeks_out} 周，伤前峰值周量 ${evidence.injury_return.pre_injury_peak_week_km}km，起量须 ≤ 其 60-70%。`
      : undefined,
  };
}

/** 判断层消息：教义 system + payload user；重试时在 user 消息尾部附违规清单。 */
export function buildIntentMessages(input: PhasingIntentInput, retry?: { previousIntent: unknown; violations: string[] }): PromptMessage[] {
  let user = JSON.stringify(buildIntentPayload(input));
  if (retry) {
    user += `\n\n你上一版阶段划分意图违反了以下结构门，逐条修正后重新输出完整意图（其余保持不变）：\n${retry.violations
      .map((v, i) => `${i + 1}. ${v}`)
      .join("\n")}\n上一版输出（仅供对照，不要原样重复）：${JSON.stringify(retry.previousIntent).slice(0, 4000)}`;
  }
  return [
    [
      "system",
      input.evidence.target.distance === "HM"
        ? `${PHASING_DOCTRINE}\n半马专项以 T 巡航和 HMP 分段为主，长跑以 E 为主，上限 24km。里程碑与阶段目标须使用半马项目。`
        : PHASING_DOCTRINE,
    ],
    ["user", user],
  ];
}
