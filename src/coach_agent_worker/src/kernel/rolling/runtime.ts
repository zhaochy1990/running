import {
  type ActiveMasterPlanMetadata,
  fromStoredContent,
  type MasterPlanContextProvider,
  type MasterPlanLlmModels,
  type RollingDeps,
  type RollingOutcome,
  type RollingProjectionInput,
  runRollingProjection,
  storedWeeklyDocOf,
} from "@stride/coach-agent";
import type { RollingMasterInput, WeeklyPlan } from "@stride/contract";
import {
  boundaryDocOf,
  type RollingHandlerDeps,
  rollingMasterIdOf,
  STAGE_L1_START,
  STAGE_L3,
  STAGE_L4,
  type StageHeartbeats,
  snapshotLastGeneratedWeek,
  weeklyMaxWeek,
} from "./handler.js";

export type RollingRun = (deps: RollingDeps, input: RollingProjectionInput) => Promise<RollingOutcome>;

export function observedRollingDeps(deps: RollingHandlerDeps, stages: StageHeartbeats, userId: string, strictBoundary = false): RollingDeps {
  const observedProvider: MasterPlanContextProvider = {
    ...(deps.contextProvider.loadRollingFacts ? { loadRollingFacts: deps.contextProvider.loadRollingFacts.bind(deps.contextProvider) } : {}),
    loadSnapshot: async (providerUserId, asOf) => {
      await stages.report(STAGE_L1_START);
      const snapshot = await deps.contextProvider.loadSnapshot(providerUserId, asOf);
      await stages.report(STAGE_L3);
      return snapshot;
    },
    loadActivities: async (providerUserId, startDay, endDay) => {
      await stages.report(STAGE_L1_START);
      const activities = await deps.contextProvider.loadActivities(providerUserId, startDay, endDay);
      await stages.report(STAGE_L3);
      return activities;
    },
  };
  const observedModels: Pick<MasterPlanLlmModels, "phasingModel" | "contentModel"> = {
    phasingModel: deps.models.phasingModel,
    contentModel: {
      invoke: async (input, retry) => {
        await stages.report(STAGE_L4);
        return deps.models.contentModel.invoke(input, retry);
      },
    },
  };
  return {
    contextProvider: observedProvider,
    models: observedModels,
    existingWeeklyDoc: async (weekStart) => {
      if (!strictBoundary) return boundaryDocOf(deps.weeklyDocs, userId, weekStart);
      const raw = await deps.weeklyDocs.getWeeklyPlan(userId, weekStart);
      return raw === null ? null : storedWeeklyDocOf(raw, weekStart);
    },
  };
}

export function storedRollingMaster(active: ActiveMasterPlanMetadata, rollingMasterId: string, weekStarts: string[]): RollingMasterInput {
  return fromStoredContent({
    content: active.content,
    masterPlanId: rollingMasterId,
    lastGeneratedWeek: Math.max(snapshotLastGeneratedWeek(active.content), weeklyMaxWeek(active.content, weekStarts)),
  });
}

export function rollingRunOf(deps: RollingHandlerDeps): RollingRun {
  return deps.projection ?? runRollingProjection;
}

export { rollingMasterIdOf };
