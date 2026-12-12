import { pathToFileURL } from "node:url";

const gatewayQuestionLimit = 8000;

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
    if (!response.ok && !result.trial_id) throw new Error(`Gateway HTTP ${response.status}: ${result.error ?? "unknown error"}`);
    return result;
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
    const trialQuestion = includeRecentHistory(question, history);
    const response = await fetch("https://api.deepseek.com/chat/completions", {
      method: "POST",
      headers: { Authorization: `Bearer ${deepseekApiKey}`, "Content-Type": "application/json" },
      body: JSON.stringify({
        model: "deepseek-flash",
        thinking: { type: "disabled" },
        response_format: { type: "json_object" },
        messages: [
          {
            role: "system",
            content: '根据本轮问题从目录选一个技能。之前的问题只用于理解指代。只输出 JSON，如 {"skill_id":"目录中的 ID"}，无匹配时输出 {"skill_id":null}。',
          },
          { role: "user", content: JSON.stringify({ catalog, previousQuestions: history.map((turn) => turn.question), question }) },
        ],
      }),
      redirect: "error",
      signal: AbortSignal.timeout(45_000),
    });
    if (!response.ok) throw new Error(`DeepSeek selection returned HTTP ${response.status}`);
    const selection = await response.json();
    const id = JSON.parse(selection.choices[0].message.content).skill_id;
    if (id === null) return { outcome: "no_matching_skill" };
    const skill = skills.get(id);
    if (!skill) throw new Error("Model selected an unconfigured skill");

    const result = await gateway("/skill-trials", { skill_id: id, skill_version: skill.version, context, question: trialQuestion });
    if (result.skill_id !== id || result.skill_version !== skill.version || result.digest !== skill.digest || result.data_source_id !== "testing") {
      throw new Error(`Unexpected Gateway trial binding for ${id}@${skill.version}`);
    }
    if (
      result.trace.some((call) => {
        const sourceVersionMissingOnFailure = call.data_source_version === undefined && call.outcome !== "ok" && call.outcome !== "empty";
        return (
          call.data_source_id !== result.data_source_id ||
          (call.data_source_version !== result.data_source_version && !sourceVersionMissingOnFailure) ||
          call.turn_id !== result.trial_id ||
          !skill.dependencies.some((tool) => tool.available && tool.tool_id === call.tool_id && tool.version === call.tool_version)
        );
      })
    ) {
      throw new Error(`Unexpected Gateway tool trace in trial ${result.trial_id}`);
    }
    return result;
  };
}

const question = "我上周日跑的怎么样？";

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const {
    STRIDE_ADMIN_ORIGIN = "https://admin.stride-running.cn",
    STRIDE_ADMIN_TOKEN,
    DEEPSEEK_API_KEY,
    TESTING_ATHLETE_ID,
    TESTING_AS_OF = new Intl.DateTimeFormat("sv-SE", { timeZone: "Asia/Shanghai", dateStyle: "short" }).format(),
  } = process.env;
  if (!STRIDE_ADMIN_TOKEN || !DEEPSEEK_API_KEY || !TESTING_ATHLETE_ID) {
    throw new Error("Set STRIDE_ADMIN_TOKEN, DEEPSEEK_API_KEY and TESTING_ATHLETE_ID before running this example");
  }

  const ask = await createGatewayAgent({
    adminOrigin: STRIDE_ADMIN_ORIGIN,
    adminToken: STRIDE_ADMIN_TOKEN,
    deepseekApiKey: DEEPSEEK_API_KEY,
    skillVersions: { "poc-run-review": 1, "poc-recovery": 1 },
  });
  const { reply, skill_id, skill_version, trial_id, outcome } = await ask({
    question,
    context: { user_id: TESTING_ATHLETE_ID, as_of: TESTING_AS_OF },
  });
  if (skill_id) console.log(`${skill_id}@${skill_version} · ${trial_id}`);
  console.log(reply ?? outcome);
  if (outcome !== "ok") process.exitCode = 1;
}
