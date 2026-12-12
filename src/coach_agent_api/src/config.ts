import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import { dirname, isAbsolute, resolve } from "node:path";
import { gatewayIdSchema } from "@stride/coach-agent";
import { getLogger, loadConfig } from "@stride/common";
import convict from "convict";
import { z } from "zod";
import type { ApiConfig, LoadApiConfigOptions, MySqlConfig, RawApiConfig } from "./dto/config.js";

const logger = getLogger("CoachAgentApi:config");

convict.addFormat({
  name: "active-port",
  coerce: (value) => Number(value),
  validate: (value) => {
    if (!Number.isInteger(value) || value < 1 || value > 65535) {
      throw new Error("must be an integer between 1 and 65535");
    }
  },
});

const requiredString = (value: unknown): void => {
  if (typeof value !== "string" || value.trim().length === 0) {
    throw new Error("must be a non-empty string");
  }
};

const databaseName = (value: unknown): void => {
  requiredString(value);
  if (!/^[A-Za-z0-9_]+$/.test(value as string)) {
    throw new Error("must be a plain MySQL identifier");
  }
};

const defaultGatewayVersions = '{"get_activity_details":1,"set_activity_feel":1}';

const schema: convict.Schema<RawApiConfig> = {
  api: {
    host: {
      doc: "HTTP bind address",
      format: requiredString,
      default: "0.0.0.0",
      env: "STRIDE_COACH_API_HOST",
    },
    port: {
      doc: "HTTP listen port",
      format: "active-port",
      default: 8080,
      env: "STRIDE_COACH_API_PORT",
    },
  },
  auth: {
    public_key_pem: {
      doc: "Inline RS256 public key PEM",
      format: String,
      default: "",
      env: "STRIDE_AUTH_PUBLIC_KEY_PEM",
      sensitive: true,
    },
    public_key_path: {
      doc: "RS256 public key path, relative to the config file's directory",
      format: String,
      default: "",
      env: "STRIDE_AUTH_PUBLIC_KEY_PATH",
    },
    auth_service_url: {
      doc: "Auth service origin; the RS256 public key is fetched from <url>/api/system/public-key at startup",
      format: String,
      default: "",
      env: "STRIDE_AUTH_SERVICE_URL",
    },
    issuer: {
      doc: "Expected JWT issuer",
      format: requiredString,
      default: "auth-service",
      env: "STRIDE_AUTH_ISSUER",
    },
    audience: {
      doc: "Optional expected JWT audience",
      format: String,
      default: "",
      env: "STRIDE_AUTH_AUDIENCE",
    },
    admin_audience: {
      doc: "Audience identifying the admin dashboard token; grants the cross-user plan-job surface",
      format: String,
      default: "",
      env: "STRIDE_AUTH_ADMIN_AUDIENCE",
    },
  },
  stride_database: databaseSchema({
    host: "STRIDE_COACH_DATA_HOST",
    port: "STRIDE_COACH_DATA_PORT",
    user: "STRIDE_COACH_DATA_READONLY_USER",
    password: "STRIDE_COACH_DATA_READONLY_PASSWORD",
    database: "STRIDE_COACH_DATA_DATABASE",
  }),
  persistence_database: databaseSchema({
    host: "COACH_AGENT_MYSQL_HOST",
    port: "COACH_AGENT_MYSQL_PORT",
    user: "COACH_AGENT_MYSQL_USER",
    password: "COACH_AGENT_MYSQL_PASSWORD",
    database: "COACH_AGENT_MYSQL_DATABASE",
  }),
  plan_jobs: {
    amqp_url: { format: requiredString, default: "amqp://guest:guest@127.0.0.1:5672/", env: "STRIDE_COACH_PLAN_JOBS_AMQP_URL", sensitive: true },
    queues: {
      work: { format: String, default: "plan.jobs", env: "STRIDE_COACH_PLAN_JOBS_QUEUES_WORK" },
      retry: { format: String, default: "plan.jobs.retry", env: "STRIDE_COACH_PLAN_JOBS_QUEUES_RETRY" },
      poison: { format: String, default: "plan.jobs.poison", env: "STRIDE_COACH_PLAN_JOBS_QUEUES_POISON" },
    },
  },
  go_api: {
    base_url: {
      doc: "Go API origin; plan-job rows are created and polled through its internal endpoints",
      format: requiredString,
      default: "http://127.0.0.1:8080",
      env: "STRIDE_COACH_GO_API_BASE_URL",
    },
    internal_token: { format: requiredString, default: "", env: "STRIDE_COACH_GO_API_INTERNAL_TOKEN", sensitive: true },
  },
  tool_gateway: {
    base_url: { format: String, default: "", env: "STRIDE_COACH_TOOL_GATEWAY_URL" },
    token: { format: String, default: "", env: "STRIDE_COACH_TOOL_GATEWAY_TOKEN", sensitive: true },
    versions: { format: String, default: defaultGatewayVersions, env: "STRIDE_COACH_TOOL_GATEWAY_VERSIONS" },
  },
  skill_trials: {
    gateway_url: { format: String, default: "", env: "STRIDE_COACH_SKILL_GATEWAY_URL" },
    token: { format: String, default: "", env: "STRIDE_COACH_SKILL_TRIAL_TOKEN", sensitive: true },
  },
  qa_skills: {
    versions: { format: String, default: "", env: "STRIDE_COACH_QA_SKILL_VERSIONS" },
  },
  share: {
    wxacode_base_url: {
      doc: "Auth service origin exposing POST /api/internal/wxacode (#714); empty disables wxacode generation (share rows keep wxacode_url NULL)",
      format: String,
      default: "",
      env: "STRIDE_COACH_SHARE_WXACODE_BASE_URL",
    },
    wxacode_internal_token: {
      doc: "X-Internal-Token for the wxacode endpoint",
      format: String,
      default: "",
      env: "STRIDE_COACH_SHARE_WXACODE_INTERNAL_TOKEN",
      sensitive: true,
    },
    wxacode_page: {
      doc: "Miniprogram page the wxacode opens (coach tab)",
      format: String,
      default: "pages/coach/coach",
      env: "STRIDE_COACH_SHARE_WXACODE_PAGE",
    },
    wxacode_env_version: {
      doc: "Miniprogram version the wxacode opens: trial during gateway check_path bring-up, release afterwards (#715)",
      format: ["trial", "develop", "release"],
      default: "trial",
      env: "STRIDE_COACH_SHARE_WXACODE_ENV_VERSION",
    },
  },
  lottery: {
    staff_openid_endpoint: {
      doc: "Auth-service internal endpoint (full URL) resolving a wx.login code to the requester's openid for the #866 staff verify domain (X-Internal-Token POST {code}); empty disables the verify endpoints (they answer 503 until configured)",
      format: String,
      default: "",
      env: "STRIDE_COACH_LOTTERY_STAFF_OPENID_ENDPOINT",
    },
    staff_openid_internal_token: {
      doc: "X-Internal-Token for staff_openid_endpoint",
      format: String,
      default: "",
      env: "STRIDE_COACH_LOTTERY_STAFF_OPENID_INTERNAL_TOKEN",
      sensitive: true,
    },
  },
  internal: {
    token: {
      doc: "Inbound X-Internal-Token for this API's own internal endpoints (#858 rolling-scan nightly trigger); empty leaves them unmounted",
      format: String,
      default: "",
      env: "STRIDE_COACH_API_INTERNAL_TOKEN",
      sensitive: true,
    },
  },
  logging: {
    file: {
      doc: "Local-only debug log file (pretty text, tee'd alongside stdout). Empty disables it; relative paths resolve against the config directory",
      format: String,
      default: "",
      env: "STRIDE_COACH_LOG_FILE",
    },
  },
  turn_lock: {
    wait_seconds: {
      doc: "Seconds a Coach turn waits for its thread lock before failing busy (#836). Slow turns hold the lock for minutes; idempotent retries (same client_turn_id) wait out the holder and replay its receipt. 0 restores fail-fast.",
      format: "nat",
      default: 90,
      env: "STRIDE_COACH_TURN_LOCK_WAIT_SECONDS",
    },
  },
};

export function loadApiConfig(options: LoadApiConfigOptions): ApiConfig {
  logger.info(options, "Loading Coach Agent API config");

  const rawEnv = normalizeAuthEnvironment(options.env ?? process.env);
  const raw = loadConfig({ schema, configFiles: options.configFiles, env: rawEnv, strict: true });
  const configDir = dirname(options.configFiles[0] ?? "");
  const publicKeyPem = resolvePublicKey(raw.auth, configDir);
  const gateway = raw.tool_gateway;
  if (Boolean(gateway.base_url) !== Boolean(gateway.token)) {
    throw new Error("tool_gateway.base_url and tool_gateway.token must be configured together");
  }
  const versions = gateway.base_url
    ? z.record(z.string().regex(/^[a-z][a-z0-9_-]{0,63}$/), z.number().int().positive()).parse(JSON.parse(gateway.versions || defaultGatewayVersions))
    : undefined;

  const trials = raw.skill_trials;
  if (Boolean(trials.gateway_url) !== Boolean(trials.token)) {
    throw new Error("skill_trials.gateway_url and skill_trials.token must be configured together");
  }
  const qaSkills = parseQaSkillVersions(raw.qa_skills.versions);
  if (qaSkills && !versions) {
    throw new Error("qa_skills.versions requires tool_gateway.base_url and token");
  }
  if (trials.gateway_url) {
    const url = new URL(trials.gateway_url);
    if (!["http:", "https:"].includes(url.protocol) || url.origin !== trials.gateway_url) {
      throw new Error("skill_trials.gateway_url must be an HTTP(S) origin");
    }
  }

  return {
    host: raw.api.host,
    port: raw.api.port,
    strideDatabase: raw.stride_database,
    persistenceDatabase: raw.persistence_database,
    planJobs: { amqpUrl: raw.plan_jobs.amqp_url, queues: raw.plan_jobs.queues },
    goApi: { baseUrl: raw.go_api.base_url, internalToken: raw.go_api.internal_token },
    ...(versions ? { toolGateway: { baseUrl: gateway.base_url, token: gateway.token, versions } } : {}),
    ...(trials.gateway_url ? { skillTrials: { gatewayUrl: trials.gateway_url, token: trials.token } } : {}),
    ...(qaSkills ? { qaSkills } : {}),
    share: {
      wxacodeBaseUrl: raw.share.wxacode_base_url,
      wxacodeInternalToken: raw.share.wxacode_internal_token,
      wxacodePage: raw.share.wxacode_page,
      wxacodeEnvVersion: raw.share.wxacode_env_version,
    },
    lottery: {
      staffOpenidEndpoint: raw.lottery.staff_openid_endpoint,
      staffOpenidInternalToken: raw.lottery.staff_openid_internal_token,
    },
    internal: { token: raw.internal.token },
    logFile: raw.logging.file ? resolve(configDir, raw.logging.file) : "",
    turnLock: { waitSeconds: raw.turn_lock.wait_seconds },
    auth: {
      publicKeyPem,
      authServiceUrl: raw.auth.auth_service_url,
      issuer: raw.auth.issuer,
      ...(raw.auth.audience ? { audience: raw.auth.audience } : {}),
      ...(raw.auth.admin_audience ? { adminAudience: raw.auth.admin_audience } : {}),
    },
  };
}

function parseQaSkillVersions(raw: string): ApiConfig["qaSkills"] {
  if (!raw.trim()) return undefined;
  const guide = "qa_skills.versions must be a non-empty JSON object of skill id to published version";
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    throw new Error(guide);
  }
  const entries = z.record(z.string(), z.number().int().positive().safe()).safeParse(parsed);
  if (!entries.success || !Object.keys(entries.data).length || Object.keys(entries.data).some((id) => !gatewayIdSchema.safeParse(id).success)) {
    throw new Error(guide);
  }
  const skills = Object.entries(entries.data)
    .map(([id, version]) => ({ id, version }))
    .sort((left, right) => left.id.localeCompare(right.id));
  return { version: createHash("sha256").update(JSON.stringify(skills)).digest("hex"), skills };
}

function databaseSchema(env: { host: string; port: string; user: string; password: string; database: string }): convict.Schema<MySqlConfig> {
  return {
    host: { format: requiredString, default: "", env: env.host },
    port: { format: "active-port", default: 3306, env: env.port },
    user: { format: requiredString, default: "", env: env.user },
    password: {
      format: requiredString,
      default: "",
      env: env.password,
      sensitive: true,
    },
    database: { format: databaseName, default: "", env: env.database },
  };
}

/** An environment-supplied key source replaces the key source from YAML. */
function normalizeAuthEnvironment(env: NodeJS.ProcessEnv): NodeJS.ProcessEnv {
  const normalized = { ...env };
  const hasPem = Boolean(env.STRIDE_AUTH_PUBLIC_KEY_PEM);
  const hasPath = Boolean(env.STRIDE_AUTH_PUBLIC_KEY_PATH);
  const hasUrl = Boolean(env.STRIDE_AUTH_SERVICE_URL);

  if ([hasPem, hasPath, hasUrl].filter(Boolean).length > 1) {
    throw new Error("Set only one of STRIDE_AUTH_PUBLIC_KEY_PEM, STRIDE_AUTH_PUBLIC_KEY_PATH, or STRIDE_AUTH_SERVICE_URL");
  }
  if (hasPem) {
    normalized.STRIDE_AUTH_PUBLIC_KEY_PATH = "";
    normalized.STRIDE_AUTH_SERVICE_URL = "";
  }
  if (hasPath) {
    normalized.STRIDE_AUTH_PUBLIC_KEY_PEM = "";
    normalized.STRIDE_AUTH_SERVICE_URL = "";
  }
  if (hasUrl) {
    normalized.STRIDE_AUTH_PUBLIC_KEY_PEM = "";
    normalized.STRIDE_AUTH_PUBLIC_KEY_PATH = "";
  }
  return normalized;
}

function resolvePublicKey(auth: RawApiConfig["auth"], configDir: string): string {
  const sources = [auth.public_key_pem, auth.public_key_path, auth.auth_service_url].filter(Boolean);
  if (sources.length > 1) {
    throw new Error("Configure only one of auth.public_key_pem, auth.public_key_path, or auth.auth_service_url");
  }

  if (auth.public_key_pem) {
    return auth.public_key_pem;
  }

  if (auth.public_key_path) {
    const keyPath = isAbsolute(auth.public_key_path) ? auth.public_key_path : resolve(configDir, auth.public_key_path);
    return readFileSync(keyPath, "utf8");
  }

  // No static key: fetch from the auth-service at startup (runtime.ts).
  if (auth.auth_service_url) {
    return "";
  }

  throw new Error("auth.public_key_pem, auth.public_key_path, or auth.auth_service_url must be configured");
}
