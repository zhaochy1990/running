import type { SkillBinding } from "@stride/coach-agent";

export interface TurnRequest {
  threadId: string;
  clientTurnId: string;
  fingerprint: string;
  binding?: SkillBinding;
}
