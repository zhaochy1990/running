import { existsSync, realpathSync } from "node:fs";
import { pathToFileURL } from "node:url";
import { runGatewaySkill } from "./run-gateway-skill.mjs";

const gatewayQuestionLimit = 8000;
const athleteUUID = /^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/;

async function loginAdmin({ adminOrigin, clientId, username, password }) {
  if (!username || !password) throw new Error("Fill in username and password in this script or supply STRIDE_ADMIN_TOKEN");
  const loginURL = new URL("/api/auth/login", adminOrigin);
  const loopback = ["localhost", "127.0.0.1", "[::1]"].includes(loginURL.hostname);
  if (loginURL.protocol !== "https:" && !(loginURL.protocol === "http:" && loopback)) {
    throw new Error("Admin password login requires HTTPS or a loopback address");
  }
  const response = await fetch(loginURL, {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-Client-Id": clientId },
    body: JSON.stringify({ email: username, password }),
    redirect: "error",
    signal: AbortSignal.timeout(15_000),
  });
  if (!response.ok) throw new Error(`Admin login failed: HTTP ${response.status}`);
  const { access_token } = (await response.json().catch(() => null)) ?? {};
  if (typeof access_token !== "string" || access_token !== access_token.trim() || !/^[A-Za-z0-9._~+/-]+=*$/.test(access_token)) {
    throw new Error("Admin login returned no usable access token");
  }
  return access_token;
}

function includeRecentHistory(question, history) {
  if (!question.trim() || Buffer.byteLength(question) > gatewayQuestionLimit) {
    throw new Error("Question must contain 1 to 8000 UTF-8 bytes");
  }
  const format = (turns) => `历史问答仅用于理解指代。本轮结论须使用本轮工具证据。\n${JSON.stringify(turns)}\n\n本轮问题：${question}`;
  let recent = [];
  for (const { question: previous, reply } of history.toReversed()) {
    const withReply = [{ question: previous, reply }, ...recent];
    if (Buffer.byteLength(format(withReply)) <= gatewayQuestionLimit) {
      recent = withReply;
      continue;
    }
    const withoutReply = [{ question: previous }, ...recent];
    if (Buffer.byteLength(format(withoutReply)) <= gatewayQuestionLimit) recent = withoutReply;
    break;
  }
  return recent.length ? format(recent) : question;
}

export async function createGatewayAgent({ adminOrigin, adminToken, deepseekApiKey, skillVersions }) {
  const pins = Object.entries(skillVersions ?? {});
  if (!adminOrigin || !adminToken || !deepseekApiKey || !pins.length) {
    throw new Error("Gateway origin, Admin token, DeepSeek key and published skill versions are required");
  }

  async function gateway(path, body) {
    const response = await fetch(new URL(`/api/admin/coach${path}`, adminOrigin), {
      method: body ? "POST" : "GET",
      headers: { Authorization: `Bearer ${adminToken}`, "Content-Type": "application/json" },
      body: body ? JSON.stringify(body) : undefined,
      redirect: "error",
      signal: AbortSignal.timeout(85_000),
    });
    const result = await response.json();
    if (!response.ok && !(path === "/tool-trials" && result.call_id)) {
      throw new Error(`Gateway HTTP ${response.status}: ${result.error ?? "unknown error"}`);
    }
    return result;
  }

  async function complete(messages, options = {}) {
    const response = await fetch("https://api.deepseek.com/chat/completions", {
      method: "POST",
      headers: { Authorization: `Bearer ${deepseekApiKey}`, "Content-Type": "application/json" },
      body: JSON.stringify({ model: "deepseek-flash", thinking: { type: "disabled" }, messages, ...options }),
      redirect: "error",
      signal: AbortSignal.timeout(45_000),
    });
    if (!response.ok) throw new Error(`DeepSeek returned HTTP ${response.status}`);
    const result = await response.json();
    const choice = result.choices?.[0];
    if (!choice?.message || choice.finish_reason === "length") throw new Error("DeepSeek returned an incomplete message");
    return choice.message;
  }

  const snapshots = await Promise.all(
    pins.map(async ([id, version]) => {
      if (!/^[a-z][a-z0-9_-]{0,63}$/.test(id) || !Number.isSafeInteger(version) || version < 1) {
        throw new Error("Invalid published skill ID or version");
      }
      const snapshot = await gateway(`/skills/${id}/versions/${version}`);
      if (snapshot.skill_id !== id || snapshot.version !== version || !/^[a-f0-9]{64}$/.test(snapshot.digest)) {
        throw new Error(`Unexpected published snapshot for ${id}@${version}`);
      }
      if (snapshot.dependencies.some((tool) => tool.available && tool.access !== "read")) {
        throw new Error(`Skill ${id}@${version} has a dependency that is not read-only`);
      }
      return snapshot;
    }),
  );
  const skills = new Map(snapshots.map((skill) => [skill.skill_id, skill]));
  const catalog = snapshots.map(({ skill_id, name, summary, scenarios }) => ({ skill_id, name, summary, scenarios }));

  return async function ask({ question, context, history = [] }) {
    const { user_id, as_of } = context ?? {};
    if (
      typeof user_id !== "string" ||
      !athleteUUID.test(user_id) ||
      user_id === "00000000-0000-0000-0000-000000000000" ||
      typeof as_of !== "string" ||
      !/^\d{4}-\d{2}-\d{2}$/.test(as_of) ||
      new Date(as_of).toJSON()?.slice(0, 10) !== as_of
    ) {
      throw new Error("Testing context requires a canonical athlete UUID and an as_of date in YYYY-MM-DD format");
    }
    const trialQuestion = includeRecentHistory(question, history);
    const selection = await complete(
      [
        {
          role: "system",
          content: '根据本轮问题从目录选一个技能。之前的问题只用于理解指代。只输出 JSON，如 {"skill_id":"目录中的 ID"}，无匹配时输出 {"skill_id":null}。',
        },
        { role: "user", content: JSON.stringify({ catalog, previousQuestions: history.map((turn) => turn.question), question }) },
      ],
      { response_format: { type: "json_object" } },
    );
    const id = JSON.parse(selection.content).skill_id;
    if (id === null) return { outcome: "no_matching_skill" };
    const skill = skills.get(id);
    if (!skill) throw new Error("Model selected an unconfigured skill");
    return runGatewaySkill({ skill, question: trialQuestion, context: { user_id, as_of }, complete, gateway });
  };
}

const username = "";
const password = "";
const question = "我上周日跑的怎么样？";

const entry = process.argv[1];
if (entry && existsSync(entry) && import.meta.url === pathToFileURL(realpathSync(entry)).href) {
  const {
    STRIDE_ADMIN_ORIGIN = "https://admin.stride-running.cn",
    STRIDE_ADMIN_CLIENT_ID = "app_34d7a7c6b07f418b90734beb",
    STRIDE_ADMIN_TOKEN,
    DEEPSEEK_API_KEY,
    TESTING_ATHLETE_ID,
    TESTING_AS_OF = new Intl.DateTimeFormat("sv-SE", { timeZone: "Asia/Shanghai", dateStyle: "short" }).format(),
  } = process.env;
  if (!DEEPSEEK_API_KEY || !TESTING_ATHLETE_ID) {
    throw new Error("Set DEEPSEEK_API_KEY and TESTING_ATHLETE_ID before running this example");
  }

  const adminToken =
    !username && !password && STRIDE_ADMIN_TOKEN
      ? STRIDE_ADMIN_TOKEN
      : await loginAdmin({ adminOrigin: STRIDE_ADMIN_ORIGIN, clientId: STRIDE_ADMIN_CLIENT_ID, username, password });
  const ask = await createGatewayAgent({
    adminOrigin: STRIDE_ADMIN_ORIGIN,
    adminToken,
    deepseekApiKey: DEEPSEEK_API_KEY,
    skillVersions: { "poc-run-review": 1, "poc-recovery": 1 },
  });
  const {
    reply,
    skill_id,
    skill_version,
    trace = [],
    outcome,
  } = await ask({
    question,
    context: { user_id: TESTING_ATHLETE_ID, as_of: TESTING_AS_OF },
  });
  if (skill_id) console.log(`${skill_id}@${skill_version}`);
  for (const call of trace) console.log([`${call.tool_id}@${call.tool_version}`, call.outcome, call.call_id].filter(Boolean).join(" · "));
  console.log(reply ?? outcome);
  if (outcome !== "ok") process.exitCode = 1;
}
