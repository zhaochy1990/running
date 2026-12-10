import type { StructuredTool } from "@langchain/core/tools";
import { buildModel, getLogger } from "@stride/common";
import { RaceStrategyDirectResponseSchema } from "@stride/contract";
import { createAgent, ToolStrategy } from "langchain";
import type { ModelConfig } from "../../config/config.js";
import type { DataProvider } from "../../data/dataProvider.js";
import { createRaceStrategyContextTools, type RaceTargetBindingGateway } from "../../tools/raceStrategyContext.js";
import { CoachContext } from "../context.js";
import { type ManagedSkill, managedPrompt, managedTools, managedToolValidation } from "../managedSkills.js";
import { createLoggingMiddleware } from "../middleware.js";
import { RACE_STRATEGY_PROMPT } from "../prompts.js";
import { loadSkillMarkdown, loadSkillReference } from "../skillLoader.js";
import { createTurnScopeMiddleware } from "../turnScope.js";
import { raceStrategyHandoffMiddleware, raceStrategyViewTool } from "./handoff.js";
import { createRaceStrategyValidationMiddleware } from "./validationMiddleware.js";

const logger = getLogger("coachAgent:race_strategy");

/**
 * race_strategy 业务节点：一个带结构化输出的内层 ReAct agent。生成流程由
 * RACE_STRATEGY_PROMPT 硬约束——先取赛事内容；目标成绩只来自运动员本人的
 * 消息，没有就纯文本追问（下一轮拿到再生成）；内容齐全才提交 return_direct
 * 信封。DeepSeek chat-completions 不支持 json_schema response_format，结构化
 * 输出走 ToolStrategy（function calling），与 orchestrator 的做法一致。
 *
 * 注意不挂 askUserQuestionTool：内层 agent 不带 checkpointer 编译，interrupt()
 * 会直接抛错；且客户端对追问的下一条消息走新 message 而非 resume，中断语义
 * 两头都不成立。追问一律用普通文本回复。
 */
export function getRaceStrategyAgent(
  store: Pick<DataProvider, "getRaceCalendarContext" | "searchRaceCalendar">,
  config: ModelConfig,
  raceTargets?: RaceTargetBindingGateway,
  skill?: ManagedSkill,
) {
  logger.info(`creating race_strategy agent with model ${config.name} (${config.model})`);

  const tools: StructuredTool[] = managedTools(skill, [...createRaceStrategyContextTools(store, raceTargets ?? null), raceStrategyViewTool]);

  // 补给领域口径与补给品规格台账以内联技能文档附在系统提示末尾（与
  // generate-master-plan 同模式）：prompt 保留流程与输出契约，领域细节归 skill。
  const systemPrompt = skill
    ? [managedPrompt(skill), RACE_STRATEGY_PROMPT].join("\n\n")
    : [RACE_STRATEGY_PROMPT, loadSkillMarkdown("race-strategy"), loadSkillReference("race-strategy", "fueling-products.md")].join("\n\n");

  return createAgent({
    model: buildModel(config),
    tools,
    systemPrompt,
    contextSchema: CoachContext,
    ...(skill ? { checkpointer: false as const } : {}),
    responseFormat: ToolStrategy.fromSchema(RaceStrategyDirectResponseSchema),
    middleware: [
      managedToolValidation([], [], Boolean(skill)),
      raceStrategyHandoffMiddleware,
      createTurnScopeMiddleware(),
      createRaceStrategyValidationMiddleware(),
      createLoggingMiddleware("agent:race_strategy"),
    ],
  });
}
