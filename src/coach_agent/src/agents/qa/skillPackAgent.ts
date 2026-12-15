import { AIMessage, type BaseMessage, HumanMessage, isAIMessage, isHumanMessage } from "@langchain/core/messages";
import type { GraphNode } from "@langchain/langgraph";
import { buildModel, getLogger } from "@stride/common";
import type { ModelConfig } from "../../config/config.js";
import type { DataProvider } from "../../data/dataProvider.js";
import { activeSkillSchema, type SkillPackReader, skillBindingSchema } from "../../skills-runtime/activePack.js";
import type { SkillPackCardEnvelope } from "../../skills-runtime/artifacts.js";
import { createSkillChainRuntime, gatewayContractTool, packKey, readSkillChain, type SkillChainRuntime } from "../../skills-runtime/chain.js";
import type { SkillTrialTool } from "../../skills-runtime/snapshot.js";
import { createActivityDetailTool, createActivityLocatorTool } from "../../tools/activities.js";
import { type ActivityFeelWriter, createActivityFeelTools } from "../../tools/feel.js";
import { createRecoveryTools } from "../../tools/recovery.js";
import { createSyncCoverageTools } from "../../tools/syncCoverage.js";
import { createTrainingLoadTools } from "../../tools/trainingLoad.js";
import { CoachContext } from "../context.js";
import { normalizeMessageContent } from "../messages.js";
import { createLoggingMiddleware } from "../middleware.js";
import { raceStrategyHandoffMiddleware, raceStrategyHandoffTool } from "../race_strategy/handoff.js";
import type { AgentsState } from "../state.js";
import { createTurnScopeMiddleware } from "../turnScope.js";
import { QA_SKILL_PACK_PROMPT } from "./agent.js";
import { bindableSkillPackTools, evidenceLabel, uncoveredToolPins } from "./skillPackTools.js";

const logger = getLogger("coachAgent:skillPack");

export interface PackToolGateway {
  contracts(pins: { tool_id: string; version: number }[]): Promise<SkillTrialTool[]>;
  call(toolId: string, input: Record<string, unknown>): Promise<unknown>;
}

export interface SkillPackAgentOptions {
  feelWriter?: ActivityFeelWriter;
  packGateway?: PackToolGateway;
}

export function getSkillPackAgent(store: DataProvider, config: ModelConfig, options: SkillPackAgentOptions = {}): SkillChainRuntime {
  logger.info(`creating skill pack agent with model ${config.name} (${config.model})`);
  const coachTools = [
    createActivityLocatorTool(store),
    createActivityDetailTool(store),
    ...createSyncCoverageTools(store),
    ...createTrainingLoadTools(store),
    ...createRecoveryTools(store),
  ];
  const rootTools = [raceStrategyHandoffTool, ...(options.feelWriter ? createActivityFeelTools(options.feelWriter) : [])];
  const gateway = options.packGateway;
  return createSkillChainRuntime({
    model: buildModel(config),
    basePrompt: QA_SKILL_PACK_PROMPT,
    contextSchema: CoachContext,
    askAthlete: true,
    rootTools,
    middleware: [raceStrategyHandoffMiddleware, createTurnScopeMiddleware(), createLoggingMiddleware("agent:qa")],
    replies: {
      unavailable: (toolIds) => `这次没有取到${evidenceLabel(toolIds) || "所需数据"}，暂时无法据此判断，可以稍后再试。`,
      stepLimit: "这次查询次数过多，还没有完成分析，可以稍后再试。",
      reminder: (toolIds) =>
        `【系统提醒】必需证据（${toolIds.join("、")}）还没有取得，上面的回答不能作为结论。现在先调用工具取证；如果所查范围没有可分析的目标、无法确定是哪一次，或问题缺少必要信息，调用 ask_athlete 说明或提问。`,
    },
    tools: async (pack) => {
      const bound = coachTools.filter((candidate) => bindableSkillPackTools(pack.snapshot).includes(candidate.name));
      const uncovered = uncoveredToolPins(pack.snapshot);
      if (!uncovered.length) return bound;
      if (!gateway) {
        logger.warn({ skill: pack.snapshot.skill_id, tools: uncovered.map((pin) => pin.tool_id) }, "skill pack tools have no Coach adapter and no Gateway");
        return bound;
      }
      const contracts = await gateway.contracts(uncovered);
      return [...bound, ...contracts.map((contract) => gatewayContractTool(contract, (input) => gateway.call(contract.tool_id, input)))];
    },
  });
}

function completedConversation(history: BaseMessage[]): BaseMessage[] {
  const conversation: BaseMessage[] = [];
  let reply: AIMessage | undefined;
  for (const message of history) {
    if (isHumanMessage(message)) {
      if (reply) conversation.push(reply);
      conversation.push(new HumanMessage({ content: message.content }));
      reply = undefined;
    } else if (isAIMessage(message) && !message.tool_calls?.length && message.text.trim()) {
      reply = new AIMessage(message.text);
    } else {
      reply = undefined;
    }
  }
  if (reply) conversation.push(reply);
  return conversation;
}

function turnIdentifiers(config: { metadata?: unknown; configurable?: unknown } | undefined) {
  const metadata = config?.metadata as { client_turn_id?: unknown } | undefined;
  const configurable = config?.configurable as { thread_id?: unknown } | undefined;
  return {
    clientTurnId: typeof metadata?.client_turn_id === "string" ? metadata.client_turn_id : undefined,
    threadId: typeof configurable?.thread_id === "string" ? configurable.thread_id : undefined,
  };
}

async function readSelectedChain(reader: SkillPackReader, active: { skill_id: string; version: number; digest: string }) {
  const root = await reader.read(active.skill_id, active.version);
  if (root.skill_id !== active.skill_id || root.version !== active.version || root.digest !== active.digest) throw new Error("selected skill pack changed");
  const [selected, ...referenced] = await readSkillChain(reader, root);
  if (!selected) throw new Error("selected skill pack is missing from its own chain");
  return { root: selected, chain: [selected, ...referenced] };
}

function withSkillPackCard(messages: BaseMessage[], card: SkillPackCardEnvelope): BaseMessage[] {
  const index = messages.findLastIndex(isAIMessage);
  const last = messages.at(index);
  if (index < 0 || !last) return messages;
  return [...messages.slice(0, index), new AIMessage({ ...last, content: last.text, additional_kwargs: { ...last.additional_kwargs, card } })];
}

export interface SkillPackTurnDeps {
  runtime: SkillChainRuntime;
  plainQa: GraphNode<typeof AgentsState>;
  project: (messages: BaseMessage[], history: BaseMessage[]) => ReturnType<GraphNode<typeof AgentsState>>;
  reader: SkillPackReader;
}

export function makeSkillPackQaNode(deps: SkillPackTurnDeps): GraphNode<typeof AgentsState> {
  return async (state, config) => {
    const active = activeSkillSchema.safeParse(state.activeSkill);
    if (!active.success) return deps.plainQa(state, config);
    let selected: Awaited<ReturnType<typeof readSelectedChain>>;
    try {
      selected = await readSelectedChain(deps.reader, active.data);
    } catch (error) {
      logger.warn({ err: error, skill: active.data }, "skill pack chain is no longer readable; answering with the regular QA agent");
      return deps.plainQa(state, config);
    }
    const binding = skillBindingSchema.safeParse((config?.metadata as { skill_binding?: unknown } | undefined)?.skill_binding);
    const conversation = completedConversation(state.messages);
    const identifiers = turnIdentifiers(config);
    const skill = { skill_id: active.data.skill_id, version: active.data.version, digest: active.data.digest };
    logger.info(
      { ...identifiers, skill, binding: binding.success ? binding.data.version : undefined, chain: selected.chain.map(packKey) },
      "Coach skill pack turn started",
    );
    const run = await deps.runtime.run({
      root: selected.root,
      chain: selected.chain,
      messages: conversation,
      bindingVersion: binding.success ? binding.data.version : undefined,
      config: config ? { ...config } : undefined,
    });
    const delta = run.messages.map(normalizeMessageContent);
    logger.info(
      {
        ...identifiers,
        skill,
        outcome: run.outcome,
        packs: run.packs.map((pack) => ({ skill_id: pack.skill_id, version: pack.version, path: pack.path, outcome: pack.outcome, evidence: pack.evidence })),
        calls: run.trace,
      },
      "Coach skill pack turn finished",
    );
    const messages = run.outcome === "ok" && run.card ? withSkillPackCard(delta, run.card) : delta;
    return deps.project(messages, conversation);
  };
}
