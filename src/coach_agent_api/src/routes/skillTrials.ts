import { type SkillTrialRunner, skillTrialEnvelopeSchema } from "@stride/coach-agent";
import { buildModel, getLogger, type ModelConfig } from "@stride/common";
import type { Hono } from "hono";
import { bodyLimit } from "hono/body-limit";
import { z } from "zod";
import { type AuthEnv, createInternalTokenMiddleware } from "../auth.js";

const log = getLogger("coachApi:skillTrials");

export interface SkillTrialRouteConfig {
  token: string;
  gatewayUrl: string;
  run: SkillTrialRunner;
  fetchImpl?: typeof fetch;
}

export function buildSkillTrialModel(model: ModelConfig) {
  if (model.api_kind === "chat-completions" && model.model.toLowerCase().startsWith("deepseek")) {
    return buildModel({ ...model, thinking: "disabled" });
  }
  return buildModel(model);
}

const toolResult = z.object({
  call_id: z.string().optional(),
  tool_id: z.string().optional(),
  tool_version: z.number().optional(),
  outcome: z.string(),
  output_validation: z.string().optional(),
  output: z.unknown().optional(),
  error: z.string().optional(),
});

export function registerSkillTrialRoutes(app: Hono<AuthEnv>, config: SkillTrialRouteConfig) {
  const transport = config.fetchImpl ?? fetch;
  app.post(
    "/api/internal/coach/skill-trials",
    createInternalTokenMiddleware(config.token),
    bodyLimit({ maxSize: 2 << 20, onError: (c) => c.json({ error: "skill_trial_too_large" }, 413) }),
    async (c) => {
      const requested: unknown = await c.req.json().catch(() => null);
      const parsed = skillTrialEnvelopeSchema.safeParse(requested);
      if (!parsed.success) return c.json({ error: "invalid_skill_trial_envelope" }, 400);
      const envelope = parsed.data;
      const signal = AbortSignal.any([c.req.raw.signal, AbortSignal.timeout(60_000)]);
      try {
        const result = await config.run(
          envelope,
          async (skillId, skillVersion, id, version, input) => {
            const response = await transport(`${config.gatewayUrl}/internal/coach/skill-trials/${envelope.trial_id}/tool-calls`, {
              method: "POST",
              headers: { "content-type": "application/json", "x-skill-trial-token": envelope.tool_token },
              body: JSON.stringify({ tool_id: id, tool_version: version, skill_id: skillId, skill_version: skillVersion, input }),
              redirect: "error",
              signal: AbortSignal.any([signal, AbortSignal.timeout(12_000)]),
            });
            const payload = toolResult.safeParse(await response.json());
            if (!payload.success) return { outcome: "gateway_error", error: "gateway_error" };
            if (response.ok && (payload.data.tool_id !== id || payload.data.tool_version !== version || !payload.data.call_id)) {
              return { outcome: "gateway_tool_mismatch", error: "gateway_tool_mismatch" };
            }
            if (!response.ok) {
              return {
                ...payload.data,
                outcome: payload.data.error ?? "gateway_error",
                output_validation: "not_checked",
                error: payload.data.error ?? "gateway_error",
              };
            }
            return payload.data;
          },
          signal,
        );
        return c.json(result);
      } catch (error) {
        log.warn({ trialId: envelope.trial_id, errorType: error instanceof Error ? error.name : "Error" }, "skill trial failed");
        return c.json({ error: "skill_trial_failed" }, 502);
      }
    },
  );
}
