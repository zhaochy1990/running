import { getLogger } from "@stride/common";
import { type CoachRelease, coachReleaseSchema } from "@stride/coach-agent";
import { z } from "zod/v4";
import type { MySqlCoachSkillTurns } from "../persistence/coachSkillTurns.js";

const logger = getLogger("coachApi:releaseSource");
const responseSchema = z.object({ release: coachReleaseSchema.nullable() });

export type TurnIdentity = { threadId: string; clientTurnId: string; fingerprint: string };
type TurnPins = Pick<MySqlCoachSkillTurns, "get" | "pin">;

export class CoachReleaseSource {
  private readonly prepared = new Map<string, CoachRelease>();
  private lastGood: CoachRelease | undefined;

  constructor(
    private readonly goApi: { baseUrl: string; internalToken: string },
    private readonly generation: string,
    private readonly pins: TurnPins,
  ) {}

  async forTurn<T>(
    turn: TurnIdentity,
    resumedLegacyCheckpoint: boolean,
    prepare: (release: CoachRelease) => Promise<T>,
    continuedFrom?: Pick<TurnIdentity, "clientTurnId" | "fingerprint"> | null,
  ): Promise<T | null> {
    const pinned = await this.pins.get(turn.threadId, turn.clientTurnId, turn.fingerprint);
    if (pinned) {
      return pinned.releaseId ? (await this.prepare(await this.get(pinned.releaseId), prepare)).graph : null;
    }

    let selected: { id: string; graph: T } | null = null;
    if (continuedFrom) {
      const prior = await this.pins.get(turn.threadId, continuedFrom.clientTurnId, continuedFrom.fingerprint);
      if (prior?.releaseId) selected = await this.prepare(await this.get(prior.releaseId), prepare);
    } else if (continuedFrom === undefined && !resumedLegacyCheckpoint && this.generation) {
      selected = await this.prepareActive(prepare);
    }

    await this.pins.pin(
      turn.threadId,
      turn.clientTurnId,
      turn.fingerprint,
      selected?.id ?? null,
      selected && continuedFrom ? continuedFrom.clientTurnId : undefined,
    );
    return selected?.graph ?? null;
  }

  private async prepare<T>(release: CoachRelease, build: (release: CoachRelease) => Promise<T>) {
    const graph = await build(release);
    this.prepared.delete(release.id);
    this.prepared.set(release.id, release);
    if (this.prepared.size > 8) {
      const oldest = this.prepared.keys().next().value;
      if (oldest) this.prepared.delete(oldest);
    }
    return { id: release.id, graph };
  }

  private async prepareActive<T>(build: (release: CoachRelease) => Promise<T>) {
    try {
      const release = await this.active();
      if (!release) {
        if (this.lastGood) throw new Error("当前 Coach 发布指针缺失");
        return null;
      }
      const selected = await this.prepare(release, build);
      this.lastGood = release;
      return selected;
    } catch (error) {
      if (!this.lastGood) throw error;
      logger.warn({ generation: this.generation, releaseId: this.lastGood.id }, "Coach is serving the last prepared release");
      return this.prepare(this.lastGood, build);
    }
  }

  private async get(releaseId: string): Promise<CoachRelease> {
    const cached = this.prepared.get(releaseId);
    if (cached) return cached;
    if (this.lastGood?.id === releaseId) return this.lastGood;
    const release = await this.read(encodeURIComponent(releaseId));
    if (!release || release.id !== releaseId) throw new Error("固定的 Coach 发布版本不可用");
    return release;
  }

  private async active(): Promise<CoachRelease | null> {
    const release = await this.read(`active?generation=${encodeURIComponent(this.generation)}`);
    if (release && release.generation !== this.generation) throw new Error("Coach 发布与当前部署不匹配");
    return release;
  }

  private async read(path: string): Promise<CoachRelease | null> {
    const endpoint = new URL(`/api/internal/coach/releases/${path}`, this.goApi.baseUrl);
    const response = await fetch(endpoint, {
      headers: { "x-internal-token": this.goApi.internalToken },
      signal: AbortSignal.timeout(5_000),
    });
    if (!response.ok) throw new Error("当前 Coach 发布版本不可用");
    return responseSchema.parse(await response.json()).release;
  }
}
