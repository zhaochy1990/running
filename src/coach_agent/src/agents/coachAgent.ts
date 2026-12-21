import { AIMessage } from "@langchain/core/messages";
import { END, type GraphNode, InMemoryStore, MemorySaver, START, StateGraph } from "@langchain/langgraph";
import type { BaseCheckpointSaver, BaseStore } from "@langchain/langgraph-checkpoint";
import { getLogger } from "@stride/common";
import { type CoachAgentConfig, getAgentConfig } from "../config/config.js";
import type { DataProvider } from "../data/dataProvider.js";
import type { SkillPackReader } from "../skills-runtime/activePack.js";
import type { ActivityFeelWriter } from "../tools/feel.js";
import type { RaceTargetBindingGateway } from "../tools/raceStrategyContext.js";
import { getAgentNode, makeAgentNode } from "./agents.js";
import { CoachContext } from "./context.js";
import { withLangfuseInvokeTracing } from "./langfuse.js";
import { userMessageText } from "./messages.js";
import type { PackToolGateway } from "./qa/skillPackAgent.js";
import { AgentsState } from "./state.js";
import { getStrengthReviewAgent } from "./strengthReview.js";
import { createTrainingNode } from "./training/agent.js";
import {
  activeWeekRequestOf,
  type WeekRequestBinding,
  type WeekRequestMode,
  type WeekRequestReply,
  type WeekTarget,
  weekRequestKwargs,
  weekRequestOf,
} from "./weekRequest.js";

export { CoachContext, type CoachToolRuntime } from "./context.js";

const logger = getLogger("coachAgent");

export interface CoachAgentOptions {
  /** Runtime-owned LangGraph checkpointer adapter. */
  checkpointer?: BaseCheckpointSaver;
  /** Runtime-owned LangGraph long-term memory adapter. */
  store?: BaseStore;
  /** #508 体感写端口（走 Go API PATCH）；缺省时 qa agent 纯只读，不采集体感。 */
  activityFeelWriter?: ActivityFeelWriter;
  requestWeek?: (userId: string, day: string, target: WeekTarget, mode: WeekRequestMode, binding?: WeekRequestBinding) => Promise<WeekRequestReply | undefined>;
  /** #891 聊天内绑赛的 per-thread race target 持久化 seam；缺省时 bind_race_target 不可用。 */
  raceTargetGateway?: RaceTargetBindingGateway;
  skillPacks?: SkillPackReader;
  packToolGateway?: PackToolGateway;
}

export interface CoachAgent {
  invoke(input: unknown, invocationConfig: Record<string, unknown>): Promise<unknown>;
}

/**
 * Assemble the conversational coach graph: an intent-classifying orchestrator
 * routing to per-intent business nodes, each an inner ReAct agent whose final
 * AIMessage lands in the shared `messages` channel. No deepagents orchestrator
 * rewrite — the business node's answer IS the reply.
 */
export async function createCoachAgent(dataProvider: DataProvider, config: CoachAgentConfig, options: CoachAgentOptions = {}) {
  const orchestratorConfig = getAgentConfig(config, "orchestrator");
  logger.info(`creating orchestrator with model ${orchestratorConfig.name} (${orchestratorConfig.model})`);
  // training 节点在 turn 内同步跑 deepagent 版 generate-master-plan agent。
  const trainingNode = createTrainingNode(dataProvider, config);
  const strengthReview = getStrengthReviewAgent(dataProvider, getAgentConfig(config, "qa"));

  const scheduleWeek =
    (target: WeekTarget): GraphNode<typeof AgentsState> =>
    async (state, invocation) => {
      const { userId, asof } = CoachContext.parse(invocation.context);
      const latest = state.messages.at(-1);
      const intent = latest?.getType() === "human" ? weekRequestOf(userMessageText(latest.content).trim()) : undefined;
      const binding = activeWeekRequestOf(state.messages, asof);
      const mode: WeekRequestMode =
        intent?.kind === "status" || (intent?.kind === "carry_over" && binding?.jobId !== undefined)
          ? "status"
          : intent?.kind === "retry" || intent?.kind === "carry_over"
            ? intent.kind
            : "generate";
      const reply = await options.requestWeek?.(userId, asof, target, mode, binding ?? undefined);
      if (reply?.binding === undefined) {
        return {
          messages: [
            new AIMessage({
              content: reply?.message ?? `当前无法提交${target}排课，请稍后再试。`,
              additional_kwargs: reply?.job ? { card: { $type: "weekly-plan-job", data: reply.job } } : {},
            }),
          ],
        };
      }
      const stored: WeekRequestBinding = {
        ...reply.binding,
        ...(binding !== null && binding.target !== target ? { ambiguous: true } : {}),
      };
      const card = reply.job ? { $type: "weekly-plan-job" as const, data: reply.job } : undefined;
      return { messages: [new AIMessage({ content: reply.message, additional_kwargs: weekRequestKwargs(stored, card) })] };
    };

  const graph = new StateGraph(AgentsState)
    .addNode("orchestrator", getAgentNode("orchestrator", config, dataProvider, undefined, undefined, options.skillPacks), {
      ends: ["qa", "current_week", "next_week", "training", "race_strategy", "custom_workout", "workout_manage"],
    })
    .addNode("qa", getAgentNode("qa", config, dataProvider, options.activityFeelWriter, undefined, options.skillPacks, options.packToolGateway), {
      ends: ["race_strategy", END],
    })
    .addNode("current_week", scheduleWeek("本周"))
    .addNode("next_week", scheduleWeek("下周"))
    .addNode("training", trainingNode)
    .addNode("race_strategy", getAgentNode("race_strategy", config, dataProvider, undefined, options.raceTargetGateway))
    .addNode("custom_workout", getAgentNode("custom_workout", config, dataProvider))
    .addNode("workout_manage", getAgentNode("workout_manage", config, dataProvider))
    .addNode("strength_review", makeAgentNode(strengthReview))
    .addConditionalEdges(START, (_state, invocation) => (invocation?.context?.strengthReviewRecordId ? "strength_review" : "orchestrator"), [
      "strength_review",
      "orchestrator",
    ])
    .addEdge("current_week", END)
    .addEdge("next_week", END)
    .addEdge("training", END)
    .addEdge("race_strategy", END)
    .addEdge("custom_workout", END)
    .addEdge("workout_manage", END)
    .addEdge("strength_review", END)
    .compile({
      checkpointer: options.checkpointer ?? new MemorySaver(),
      store: options.store ?? new InMemoryStore(),
    });

  return withLangfuseInvokeTracing(graph as never) as typeof graph;
}
