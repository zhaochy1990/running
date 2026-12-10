import { type CoachRelease, coachReleaseSchema } from "@stride/coach-agent";
import { z } from "zod/v4";
import type { MySqlCoachSkillTurns } from "../persistence/coachSkillTurns.js";

const responseSchema = z.object({ release: coachReleaseSchema.nullable() });

export type TurnIdentity = { threadId: string; clientTurnId: string; fingerprint: string };
type TurnPins = Pick<MySqlCoachSkillTurns, "get" | "pin">;

export class CoachReleaseSource {
  constructor(
    private readonly goApi: { baseUrl: string; internalToken: string },
    private readonly generation: string,
    private readonly pins: TurnPins,
  ) {}

  async forTurn(
    turn: TurnIdentity,
    resumedLegacyCheckpoint: boolean,
    continuedFrom?: Pick<TurnIdentity, "clientTurnId" | "fingerprint"> | null,
  ): Promise<CoachRelease | null> {
    const pinned = await this.pins.get(turn.threadId, turn.clientTurnId, turn.fingerprint);
    if (pinned) return pinned.releaseId ? this.get(pinned.releaseId) : null;
    const prior = continuedFrom ? await this.pins.get(turn.threadId, continuedFrom.clientTurnId, continuedFrom.fingerprint) : undefined;
    const release =
      continuedFrom !== undefined
        ? prior?.releaseId
          ? await this.get(prior.releaseId)
          : null
        : resumedLegacyCheckpoint || !this.generation
          ? null
          : await this.active();
    await this.pins.pin(
      turn.threadId,
      turn.clientTurnId,
      turn.fingerprint,
      release?.id ?? null,
      release && continuedFrom ? continuedFrom.clientTurnId : undefined,
    );
    return release;
  }

  private async get(releaseId: string): Promise<CoachRelease> {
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
