import { randomUUID } from "node:crypto";
import {
  type CoachAgentConfig,
  type CoachCatalog,
  coachEntries,
  coachSkillPackageSchema,
  createCoachAgent,
  type DataProvider,
  ToolTrialError,
} from "@stride/coach-agent";
import { getLogger } from "@stride/common";
import type { Hono, MiddlewareHandler } from "hono";
import { bodyLimit } from "hono/body-limit";
import { z } from "zod/v4";
import { type AuthEnv, createInternalTokenMiddleware } from "../auth.js";
import { toPublicResponse } from "../publicResponse.js";

export interface CoachManagementDeps {
  catalog: CoachCatalog;
  store: DataProvider;
  config: CoachAgentConfig;
  generation: string;
  internalToken: string;
  trialUsers: ReadonlySet<string>;
}

const prefix = "/api/internal/coach";
const logger = getLogger("coachApi:management");
const contextSchema = z.object({ user_id: z.string().min(1).max(128), as_of: z.iso.date() }).strict();
const trialContextSchema = z.object({ actor_id: z.string().min(1).max(128), context: contextSchema });
const toolTrialSchema = trialContextSchema
  .extend({
    tool_id: z.string().min(1).max(128),
    tool_version: z.string().min(1).max(128),
    input: z.record(z.string(), z.unknown()),
  })
  .strict();
const skillTrialSchema = trialContextSchema
  .extend({
    skill_id: z.string(),
    version: z.string().optional(),
    question: z.string().trim().min(1).max(8_000),
    package: coachSkillPackageSchema,
  })
  .strict();
const validateSkillSchema = z.object({ id: z.string(), files: z.record(z.string(), z.string()) });

function trialResult(traceId: string, started: number, status: string, output?: unknown) {
  const durationMs = Math.round(performance.now() - started);
  logger.info({ traceId, durationMs, status }, "Coach administrative trial");
  return {
    trace_id: traceId,
    duration_ms: durationMs,
    status,
    ...(status === "success" ? { output } : { error: status }),
  };
}

export function registerCoachManagementRoutes(app: Hono<AuthEnv>, deps: CoachManagementDeps): void {
  const auth = createInternalTokenMiddleware(deps.internalToken);
  const limit = bodyLimit({ maxSize: 350_000 });
  const sameGeneration: MiddlewareHandler<AuthEnv> = async (context, next) => {
    if (context.req.header("x-coach-skills-generation") !== deps.generation) return context.json({ error: "coach_generation_mismatch" }, 409);
    await next();
  };
  const body = { generation: deps.generation, tools: deps.catalog.tools, entries: coachEntries, seeds: deps.catalog.seeds() };
  app.get(`${prefix}/catalog`, auth, (context) => context.json(body));

  app.post(`${prefix}/validate-skill`, auth, sameGeneration, limit, async (context) => {
    try {
      const body = validateSkillSchema.parse(await context.req.json());
      const skill = deps.catalog.skill({ ...body, title: body.id, description: "", version: "draft" });
      return context.json({ entry: skill.config.entry, tools: skill.config.tools });
    } catch {
      return context.json({ error: "invalid_skill_package" }, 422);
    }
  });

  app.post(`${prefix}/tool-trials`, auth, sameGeneration, limit, async (context) => {
    const id = randomUUID();
    const started = performance.now();
    const body = toolTrialSchema.safeParse(await context.req.json().catch(() => null));
    if (!body.success) return context.json(trialResult(id, started, "invalid_input"), 422);
    if (!deps.trialUsers.has(body.data.context.user_id)) return context.json(trialResult(id, started, "forbidden"), 403);
    try {
      const outcome = await deps.catalog.trial(body.data.tool_id, body.data.tool_version, body.data.input, body.data.context, AbortSignal.timeout(15_000));
      return context.json(trialResult(id, started, "success", outcome));
    } catch (error) {
      const code = error instanceof ToolTrialError ? error.code : "invocation_failed";
      const status = code === "not_found" ? 404 : code === "invalid_input" ? 422 : code === "not_trialable" ? 403 : 502;
      return context.json(trialResult(id, started, code), status);
    }
  });

  app.post(`${prefix}/skill-trials`, auth, sameGeneration, limit, async (context) => {
    const id = randomUUID();
    const started = performance.now();
    const body = skillTrialSchema.safeParse(await context.req.json().catch(() => null));
    if (!body.success) return context.json(trialResult(id, started, "invalid_input"), 422);
    const trial = body.data;
    if (!deps.trialUsers.has(trial.context.user_id)) return context.json(trialResult(id, started, "forbidden"), 403);
    if (trial.skill_id !== trial.package.id || (trial.version && trial.version !== trial.package.version)) {
      return context.json(trialResult(id, started, "invalid_input"), 422);
    }
    let skill: ReturnType<CoachCatalog["skill"]>;
    try {
      skill = deps.catalog.skill(trial.package);
    } catch {
      return context.json(trialResult(id, started, "invalid_skill_package"), 422);
    }
    try {
      const entry = skill.config.entry;
      const graph = await createCoachAgent(deps.store, deps.config, {
        trialEntry: entry,
        managedSkills: { [entry]: [skill] },
        registeredTools: deps.catalog.registered,
      });
      const intent = entry === "training" ? "master_plan" : entry === "qa" || entry === "strength_review" ? "training_question" : entry;
      const result = await graph.invoke(
        {
          userId: trial.context.user_id,
          intent: { intent },
          messages: [{ role: "user", content: JSON.stringify({ message: trial.question, timestamp: `${trial.context.as_of}T00:00:00+08:00` }) }],
        },
        {
          context: { userId: trial.context.user_id, asof: trial.context.as_of },
          configurable: { thread_id: `trial:${id}` },
          signal: AbortSignal.timeout(90_000),
        },
      );
      const evidence = result.messages.flatMap((message) =>
        message.type === "tool" ? [{ tool: message.name, status: "status" in message ? message.status : undefined }] : [],
      );
      return context.json(trialResult(id, started, "success", { ...toPublicResponse(result), evidence }));
    } catch {
      return context.json(trialResult(id, started, "invocation_failed"), 502);
    }
  });
}
