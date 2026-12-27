import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { loadApiConfig } from "../src/config.js";

const BASE_YAML = [
  "api:",
  "  host: base-host",
  "  port: 8081",
  "auth:",
  "  public_key_pem: base-public-key",
  '  public_key_path: ""',
  "  issuer: base-issuer",
  "  audience: base-audience",
  "stride_database:",
  "  host: stride-base",
  "  port: 3306",
  "  user: stride-reader",
  "  password: stride-password",
  "  database: stride",
  "persistence_database:",
  "  host: persistence-base",
  "  port: 3307",
  "  user: coach-writer",
  "  password: coach-password",
  "  database: coach_agent",
  "go_api:",
  "  base_url: http://go-api-base:8080",
  "  internal_token: base-internal-token",
  "",
].join("\n");

/** Absolute config file paths for `loadApiConfig` in the temp repo (`<root>/config/`). */
function apiConfigFiles(root: string, env: string): string[] {
  const configDir = join(root, "config");
  const files = [join(configDir, "coach-api.yaml")];
  const overlay = join(configDir, `coach-api.${env}.yaml`);
  if (existsSync(overlay)) {
    files.push(overlay);
  }
  return files;
}

test("loads base YAML when the selected environment has no overlay", () => {
  withConfigRepo({ "coach-api.yaml": BASE_YAML }, (root) => {
    const config = loadApiConfig({
      configFiles: apiConfigFiles(root, "dev"),
      env: { STRIDE_COACH_ENV: "dev" },
    });
    assert.equal(config.host, "base-host");
    assert.equal(config.port, 8081);
    assert.equal(config.auth.publicKeyPem, "base-public-key");
    assert.deepEqual(config.strideDatabase, {
      host: "stride-base",
      port: 3306,
      user: "stride-reader",
      password: "stride-password",
      database: "stride",
    });
    // The Go internal API is where plan-job rows live now (ADR 0033).
    assert.deepEqual(config.goApi, { baseUrl: "http://go-api-base:8080", internalToken: "base-internal-token" });
    // #836: the turn lock waits by default; only an explicit config/env sets it.
    assert.equal(config.turnLock.waitSeconds, 90);
  });
});

test("environment YAML overrides base and environment variables override both", () => {
  withConfigRepo(
    {
      "coach-api.yaml": BASE_YAML,
      "coach-api.staging.yaml": [
        "api:",
        "  host: staging-host",
        "  port: 8082",
        "auth:",
        "  issuer: staging-issuer",
        "persistence_database:",
        "  user: staging-writer",
        "",
      ].join("\n"),
    },
    (root) => {
      const config = loadApiConfig({
        configFiles: apiConfigFiles(root, "staging"),
        env: {
          STRIDE_COACH_ENV: "staging",
          STRIDE_COACH_API_HOST: "env-host",
          STRIDE_COACH_API_PORT: "9090",
          COACH_AGENT_MYSQL_USER: "env-writer",
          STRIDE_COACH_TURN_LOCK_WAIT_SECONDS: "0",
        },
      });
      assert.equal(config.host, "env-host");
      assert.equal(config.port, 9090);
      assert.equal(config.auth.issuer, "staging-issuer");
      assert.equal(config.persistenceDatabase.user, "env-writer");
      // #836: the env knob overrides the config default (0 = fail-fast).
      assert.equal(config.turnLock.waitSeconds, 0);
    },
  );
});

test("an environment PEM replaces a YAML key path", () => {
  withConfigRepo(
    {
      "coach-api.yaml": BASE_YAML.replace(
        "  public_key_pem: base-public-key\n" + '  public_key_path: ""',
        '  public_key_pem: ""\n' + "  public_key_path: public.pem",
      ),
      "public.pem": "path-public-key",
    },
    (root) => {
      assert.equal(
        loadApiConfig({
          configFiles: apiConfigFiles(root, "dev"),
          env: { STRIDE_COACH_ENV: "dev" },
        }).auth.publicKeyPem,
        "path-public-key",
      );
      assert.equal(
        loadApiConfig({
          configFiles: apiConfigFiles(root, "dev"),
          env: {
            STRIDE_COACH_ENV: "dev",
            STRIDE_AUTH_PUBLIC_KEY_PEM: "env-public-key",
          },
        }).auth.publicKeyPem,
        "env-public-key",
      );
    },
  );
});

test("rejects unknown YAML keys in strict mode", () => {
  withConfigRepo({ "coach-api.yaml": `${BASE_YAML}unknown_setting: true\n` }, (root) => {
    assert.throws(
      () => loadApiConfig({ configFiles: apiConfigFiles(root, "dev"), env: { STRIDE_COACH_ENV: "dev" } }),
      /configuration param 'unknown_setting' not declared/,
    );
  });
});

test("rejects invalid ports and ambiguous JWT key environment variables", () => {
  withConfigRepo({ "coach-api.yaml": BASE_YAML }, (root) => {
    assert.throws(
      () =>
        loadApiConfig({
          configFiles: apiConfigFiles(root, "dev"),
          env: {
            STRIDE_COACH_ENV: "dev",
            STRIDE_COACH_API_PORT: "70000",
          },
        }),
      /must be an integer between 1 and 65535/,
    );
    assert.throws(
      () =>
        loadApiConfig({
          configFiles: apiConfigFiles(root, "dev"),
          env: {
            STRIDE_COACH_ENV: "dev",
            STRIDE_AUTH_PUBLIC_KEY_PEM: "pem",
            STRIDE_AUTH_PUBLIC_KEY_PATH: "config/public.pem",
          },
        }),
      /Set only one of STRIDE_AUTH_PUBLIC_KEY_PEM, STRIDE_AUTH_PUBLIC_KEY_PATH, or STRIDE_AUTH_SERVICE_URL/,
    );
  });
});

test("fails closed when required database or JWT settings are absent", () => {
  withConfigRepo(
    {
      "coach-api.yaml": BASE_YAML.replace("  password: stride-password", '  password: ""'),
    },
    (root) => {
      assert.throws(
        () => loadApiConfig({ configFiles: apiConfigFiles(root, "dev"), env: { STRIDE_COACH_ENV: "dev" } }),
        /stride_database.password: must be a non-empty string/,
      );
    },
  );
  withConfigRepo(
    {
      "coach-api.yaml": BASE_YAML.replace("  public_key_pem: base-public-key", '  public_key_pem: ""'),
    },
    (root) => {
      assert.throws(
        () => loadApiConfig({ configFiles: apiConfigFiles(root, "dev"), env: { STRIDE_COACH_ENV: "dev" } }),
        /auth.public_key_pem, auth.public_key_path, or auth.auth_service_url must be configured/,
      );
    },
  );
});

test("logging.file defaults to empty, resolves relative to the config directory, and is env-overridable", () => {
  withConfigRepo(
    {
      "coach-api.yaml": BASE_YAML,
      "coach-api.dev.yaml": "logging:\n  file: logs/dev.log\n",
    },
    (root) => {
      assert.equal(
        loadApiConfig({ configFiles: apiConfigFiles(root, "dev"), env: { STRIDE_COACH_ENV: "dev" } }).logFile,
        join(root, "config", "logs", "dev.log"),
      );
      assert.equal(
        loadApiConfig({
          configFiles: apiConfigFiles(root, "dev"),
          env: { STRIDE_COACH_ENV: "dev", STRIDE_COACH_LOG_FILE: join(root, "absolute", "coach.log") },
        }).logFile,
        join(root, "absolute", "coach.log"),
      );
      assert.equal(loadApiConfig({ configFiles: apiConfigFiles(root, "local"), env: { STRIDE_COACH_ENV: "local" } }).logFile, "");
    },
  );
});

test("an auth_service_url defers the key to startup and replaces a YAML path", () => {
  withConfigRepo(
    {
      "coach-api.yaml": BASE_YAML.replace(
        "  public_key_pem: base-public-key\n" + '  public_key_path: ""',
        '  public_key_pem: ""\n' + "  public_key_path: public.pem",
      ),
      "public.pem": "file-public-key",
    },
    (root) => {
      const config = loadApiConfig({
        configFiles: apiConfigFiles(root, "dev"),
        env: { STRIDE_COACH_ENV: "dev", STRIDE_AUTH_SERVICE_URL: "https://auth.example.com" },
      });
      assert.equal(config.auth.publicKeyPem, "");
      assert.equal(config.auth.authServiceUrl, "https://auth.example.com");
    },
  );
});

test("rejects more than one JWT key source", () => {
  withConfigRepo(
    {
      "coach-api.yaml": BASE_YAML.replace(
        '  public_key_path: ""',
        "  public_key_path: public.pem\n  auth_service_url: https://auth.example.com",
      ),
    },
    (root) => {
      assert.throws(
        () => loadApiConfig({ configFiles: apiConfigFiles(root, "dev"), env: { STRIDE_COACH_ENV: "dev" } }),
        /Configure only one of auth.public_key_pem, auth.public_key_path, or auth.auth_service_url/,
      );
    },
  );
});

test("QA skill versions name the published packs a chat turn may load, keyed by a digest of the assignment", () => {
  withConfigRepo({ "coach-api.yaml": BASE_YAML }, (root) => {
    const env = (versions: string) => ({
      STRIDE_COACH_ENV: "dev",
      STRIDE_COACH_TOOL_GATEWAY_URL: "http://stride-gateway:8080",
      STRIDE_COACH_TOOL_GATEWAY_TOKEN: "fixture",
      STRIDE_COACH_QA_SKILL_VERSIONS: versions,
    });
    const config = loadApiConfig({ configFiles: apiConfigFiles(root, "dev"), env: env('{"training-status":1,"run-review":2}') });
    assert.deepEqual(config.qaSkills, {
      version: createHash("sha256").update(JSON.stringify([{ id: "run-review", version: 2 }, { id: "training-status", version: 1 }])).digest("hex"),
      skills: [
        { id: "run-review", version: 2 },
        { id: "training-status", version: 1 },
      ],
    });
    const reordered = loadApiConfig({ configFiles: apiConfigFiles(root, "dev"), env: env('{"run-review":2, "training-status": 1}') });
    assert.equal(reordered.qaSkills?.version, config.qaSkills?.version);
    const nextRelease = loadApiConfig({ configFiles: apiConfigFiles(root, "dev"), env: env('{"training-status":1,"run-review":3}') });
    assert.notEqual(nextRelease.qaSkills?.version, config.qaSkills?.version);
    assert.equal(loadApiConfig({ configFiles: apiConfigFiles(root, "dev"), env: { STRIDE_COACH_ENV: "dev" } }).qaSkills, undefined);
  });
});

test("QA skill versions must name at least one published pack and require the Gateway", () => {
  withConfigRepo({ "coach-api.yaml": BASE_YAML }, (root) => {
    const gateway = { STRIDE_COACH_TOOL_GATEWAY_URL: "http://stride-gateway:8080", STRIDE_COACH_TOOL_GATEWAY_TOKEN: "fixture" };
    for (const invalid of ["{", "[]", "{}", '{"run-review":0}', '{"run-review":"2"}', '{"Run-Review":2}']) {
      assert.throws(
        () => loadApiConfig({ configFiles: apiConfigFiles(root, "dev"), env: { STRIDE_COACH_ENV: "dev", ...gateway, STRIDE_COACH_QA_SKILL_VERSIONS: invalid } }),
        /qa_skills\.versions must be a non-empty JSON object/,
        invalid,
      );
    }
    assert.throws(
      () => loadApiConfig({ configFiles: apiConfigFiles(root, "dev"), env: { STRIDE_COACH_ENV: "dev", STRIDE_COACH_QA_SKILL_VERSIONS: '{"run-review":2}' } }),
      /qa_skills\.versions requires tool_gateway/,
    );
  });
});

function withConfigRepo(files: Record<string, string>, run: (root: string) => void): void {
  const root = mkdtempSync(join(tmpdir(), "coach-api-config-"));
  try {
    mkdirSync(join(root, "config"));
    for (const [name, content] of Object.entries(files)) {
      writeFileSync(join(root, "config", name), content);
    }
    run(root);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
}
