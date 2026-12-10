import {
  type ActivityFeelWriter,
  type CoachAgentConfig,
  type CoachCatalog,
  type CoachRelease,
  createCoachAgent,
  type DataProvider,
  getAgentConfig,
} from "@stride/coach-agent";
import type { Persistence } from "../persistence/index.js";
import { warnOnDegradedReply } from "../publicResponse.js";
import type { CoachReleaseSource, TurnIdentity } from "./releaseSource.js";

/**
 * One LangGraph stream chunk: `[stream_mode, payload]`. The adapter requests
 * `stream_mode: ["messages", "values"]` on the plain graph:
 * - `messages` payloads are `[message, metadata]` tuples (AI/tool messages).
 * - `values` payloads are full state snapshots (the last is the final state).
 */
export interface CoachStreamSource {
  events: AsyncIterable<readonly [string, unknown]>;
}

export interface CoachInvoker {
  invoke(input: unknown, config: Record<string, unknown>): Promise<unknown>;
  streamEvents(input: unknown, config: Record<string, unknown>): Promise<CoachStreamSource>;
}

/** Minimal surface of the compiled coach graph the invoker drives. */
interface CoachGraph {
  invoke(input: unknown, config?: Record<string, unknown>): Promise<unknown>;
  stream(input: unknown, config?: Record<string, unknown>): Promise<AsyncIterable<readonly [string, unknown]>>;
}

export class CoachInvokerImpl implements CoachInvoker {
  private agent!: CoachGraph;
  private readonly releasedAgents = new Map<string, Promise<CoachGraph>>();
  private readonly dataProvider: DataProvider;
  private readonly coachConfig: CoachAgentConfig;
  private readonly persistence: Persistence;
  /** #508 体感写端口；缺省时 qa agent 不挂 set_activity_feel（纯只读）。 */
  private readonly activityFeelWriter: ActivityFeelWriter | undefined;
  /** The qa role's output ceiling, i.e. the budget reasoning tokens also draw on. */
  private readonly maxOutputTokens: number;

  constructor(
    dataProvider: DataProvider,
    coachConfig: CoachAgentConfig,
    persistence: Persistence,
    activityFeelWriter?: ActivityFeelWriter,
    private readonly managed?: { catalog: CoachCatalog; releases: CoachReleaseSource; activityFeelWriter: ActivityFeelWriter },
  ) {
    this.dataProvider = dataProvider;
    this.coachConfig = coachConfig;
    this.persistence = persistence;
    this.activityFeelWriter = activityFeelWriter;
    this.maxOutputTokens = getAgentConfig(coachConfig, "qa").max_tokens;
  }

  async invoke(input: unknown, invocationConfig: Record<string, unknown>) {
    const graph = await this.graphForTurn(input, invocationConfig);
    const result = await graph.invoke(input, invocationConfig);
    warnOnDegradedReply(result, this.maxOutputTokens, this.turnContext(invocationConfig));
    return result;
  }

  async streamEvents(input: unknown, invocationConfig: Record<string, unknown>) {
    const graph = await this.graphForTurn(input, invocationConfig);
    const events = await graph.stream(input, { ...invocationConfig, streamMode: ["messages", "values", "custom"] });
    return { events: this.watchForDegradedReply(events, invocationConfig) };
  }

  /**
   * Pass the event stream through untouched, keeping the last `values` snapshot
   * so the finished turn can be checked once the stream ends. Both chat paths
   * (sync and SSE) therefore share one place that notices a turn which completed
   * with no usable reply.
   */
  private async *watchForDegradedReply(
    events: AsyncIterable<readonly [string, unknown]>,
    invocationConfig: Record<string, unknown>,
  ): AsyncIterable<readonly [string, unknown]> {
    let lastState: unknown;
    for await (const chunk of events) {
      if (chunk[0] === "values") {
        lastState = chunk[1];
      }
      yield chunk;
    }
    warnOnDegradedReply(lastState, this.maxOutputTokens, this.turnContext(invocationConfig));
  }

  /** Turn identifiers to correlate a warning with the request that caused it. */
  private turnContext(invocationConfig: Record<string, unknown>): Record<string, unknown> {
    const configurable = invocationConfig.configurable;
    const metadata = invocationConfig.metadata;
    return {
      threadId: isRecord(configurable) ? configurable.thread_id : undefined,
      clientTurnId: isRecord(metadata) ? metadata.client_turn_id : undefined,
    };
  }

  public async initialize(): Promise<void> {
    this.agent = await this.makeGraph();
  }

  private async graphForTurn(input: unknown, invocation: Record<string, unknown>): Promise<CoachGraph> {
    if (!this.managed) return this.agent;
    const context = this.turnContext(invocation);
    const meta = invocation.metadata;
    const fingerprint = isRecord(meta) ? meta.turn_fingerprint : undefined;
    if (typeof context.threadId !== "string" || typeof context.clientTurnId !== "string" || typeof fingerprint !== "string") {
      throw new Error("Coach turn identity is missing");
    }
    const continuedFrom = isRecord(input) && input.resume !== undefined ? await this.interruptedTurn(context.threadId) : undefined;
    const { catalog, releases } = this.managed;
    const graph = await releases.forTurn(
      { threadId: context.threadId, clientTurnId: context.clientTurnId, fingerprint },
      input === null,
      (release) => this.graphForRelease(release, catalog),
      continuedFrom,
    );
    return graph ?? this.agent;
  }

  private async graphForRelease(release: CoachRelease, catalog: CoachCatalog): Promise<CoachGraph> {
    const cached = this.releasedAgents.get(release.id);
    if (cached) return cached;
    const version = this.makeGraph(catalog.resolve(release));
    this.releasedAgents.set(release.id, version);
    if (this.releasedAgents.size > 8) {
      const oldest = this.releasedAgents.keys().next().value;
      if (oldest) this.releasedAgents.delete(oldest);
    }
    try {
      return await version;
    } catch (error) {
      if (this.releasedAgents.get(release.id) === version) this.releasedAgents.delete(release.id);
      throw error;
    }
  }

  private async interruptedTurn(threadId: string): Promise<Pick<TurnIdentity, "clientTurnId" | "fingerprint"> | null> {
    const checkpoint = await this.persistence.checkpointer.getTuple({ configurable: { thread_id: threadId } });
    if (!checkpoint?.pendingWrites?.some(([, channel]) => channel === "__interrupt__")) return null;
    const meta = checkpoint.metadata as Record<string, unknown>;
    if (typeof meta?.client_turn_id !== "string" || typeof meta?.turn_fingerprint !== "string") return null;
    return { clientTurnId: meta.client_turn_id, fingerprint: meta.turn_fingerprint };
  }

  private async makeGraph(managedSkills?: ReturnType<CoachCatalog["resolve"]>): Promise<CoachGraph> {
    const feelWriter = managedSkills && this.managed ? this.managedActivityFeelWriter(this.managed.activityFeelWriter) : this.activityFeelWriter;
    const graph = await createCoachAgent(this.dataProvider, this.coachConfig, {
      checkpointer: this.persistence.checkpointer,
      store: this.persistence.store,
      raceTargetGateway: this.persistence.threadRaceTargets,
      ...(feelWriter ? { activityFeelWriter: feelWriter } : {}),
      ...(managedSkills ? { managedSkills, skillSelection: this.persistence.coachSkillTurns } : {}),
      ...(this.managed ? { registeredTools: this.managed.catalog.registered } : {}),
    });
    return graph as unknown as CoachGraph;
  }

  private managedActivityFeelWriter(writer: ActivityFeelWriter): ActivityFeelWriter {
    return {
      setActivityFeelNote: async (userId, labelId, note) => {
        const activity = await this.dataProvider.getActivityDetail(userId, labelId, { excludeStrength: true });
        if (!activity) throw new Error("找不到可登记的本人跑步记录");
        if (activity.feelNote === note) return;
        if (activity.feel != null || activity.feelNote != null) throw new Error("该活动已经记录体感");
        return writer.setActivityFeelNote(userId, labelId, note);
      },
    };
  }
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}
