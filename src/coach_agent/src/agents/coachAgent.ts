import { END, type GraphNode, InMemoryStore, MemorySaver, START, StateGraph } from "@langchain/langgraph";
import type { BaseCheckpointSaver, BaseStore } from "@langchain/langgraph-checkpoint";
import { getLogger } from "@stride/common";
import { type CoachAgentConfig, getAgentConfig } from "../config/config.js";
import type { DataProvider } from "../data/dataProvider.js";
import type { ActivityFeelWriter } from "../tools/feel.js";
import type { RaceTargetBindingGateway } from "../tools/raceStrategyContext.js";
import { priorStrengthReview, strengthReviewContinuationKey } from "../tools/strengthReview.js";
import { getAgentNode, makeAgentNode } from "./agents.js";
import { withLangfuseInvokeTracing } from "./langfuse.js";
import { bindManagedSkills, type CoachEntry, type ManagedSkillSelection, type ManagedSkills } from "./managedSkills.js";
import { skillConversation } from "./messages.js";
import { AgentsState } from "./state.js";
import { getStrengthReviewAgent } from "./strengthReview.js";
import type { RegisteredCoachTool } from "./toolContracts.js";
import { createTrainingNode } from "./training/agent.js";

export { CoachContext, type CoachToolRuntime } from "./context.js";

const logger = getLogger("coachAgent");

export interface CoachAgentOptions {
  /** Runtime-owned LangGraph checkpointer adapter. */
  checkpointer?: BaseCheckpointSaver;
  /** Runtime-owned LangGraph long-term memory adapter. */
  store?: BaseStore;
  /** #508 体感写端口（走 Go API PATCH）；缺省时 qa agent 纯只读，不采集体感。 */
  activityFeelWriter?: ActivityFeelWriter;
  /** #891 聊天内绑赛的 per-thread race target 持久化 seam；缺省时 bind_race_target 不可用。 */
  raceTargetGateway?: RaceTargetBindingGateway;
  managedSkills?: ManagedSkills;
  skillSelection?: ManagedSkillSelection;
  trialEntry?: CoachEntry;
  registeredTools?: RegisteredCoachTool[];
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
  const scopeDialogue = (node: GraphNode<typeof AgentsState>, entry?: CoachEntry): GraphNode<typeof AgentsState> => {
    if (!options.managedSkills) return node;
    return (state, invocation) => {
      const scopedState = {
        ...state,
        [strengthReviewContinuationKey]: entry === "qa" ? priorStrengthReview(state.messages) : undefined,
        messages: skillConversation(state.messages, {
          keepRaceStrategyCardType: entry === "qa" || entry === "race_strategy",
          keepActivityFeelRequest: entry === "qa",
        }),
      };
      return node(scopedState, invocation);
    };
  };

  const bind = (entry: CoachEntry) =>
    scopeDialogue(
      bindManagedSkills(
        options.managedSkills ? (options.managedSkills[entry] ?? []) : undefined,
        orchestratorConfig,
        (skill) => {
          if (entry === "training") return createTrainingNode(dataProvider, config, skill);
          if (entry === "strength_review") return makeAgentNode(getStrengthReviewAgent(dataProvider, getAgentConfig(config, "qa"), skill));
          return getAgentNode(entry, config, dataProvider, options.activityFeelWriter, options.raceTargetGateway, skill, options.registeredTools);
        },
        options.skillSelection,
        options.trialEntry === entry,
      ),
      entry,
    );

  const graph = new StateGraph(AgentsState)
    .addNode("orchestrator", scopeDialogue(getAgentNode("orchestrator", config, dataProvider)), {
      ends: ["qa", "training", "race_strategy", "custom_workout", "workout_manage"],
    })
    .addNode("qa", bind("qa"), { ends: ["race_strategy", END] })
    .addNode("training", bind("training"))
    .addNode("race_strategy", bind("race_strategy"))
    .addNode("custom_workout", bind("custom_workout"))
    .addNode("workout_manage", bind("workout_manage"))
    .addNode("strength_review", bind("strength_review"))
    .addConditionalEdges(
      START,
      (_state, invocation) => options.trialEntry ?? (invocation?.context?.strengthReviewRecordId ? "strength_review" : "orchestrator"),
      ["strength_review", "orchestrator", "qa", "training", "race_strategy", "custom_workout", "workout_manage"],
    )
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
