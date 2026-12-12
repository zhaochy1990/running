import { parseArgs } from "node:util";
import { pathToFileURL } from "node:url";

const skillPin = /^([a-z][a-z0-9_-]{0,63})@([1-9]\d*)$/;
const maxTrialQuestionBytes = 8000;

function trialQuestion(question, history) {
  if (Buffer.byteLength(question) > maxTrialQuestionBytes) throw new Error("Question exceeds Gateway's 8000-byte limit");
  const withHistory = (turns) => `已完成的对话仅供理解指代，本轮结论使用本轮工具证据。\n${JSON.stringify(turns)}\n\n本轮问题：${question}`;
  let recent = [];
  for (const turn of history.toReversed()) {
    const withReply = [turn, ...recent];
    if (Buffer.byteLength(withHistory(withReply)) <= maxTrialQuestionBytes) {
      recent = withReply;
      continue;
    }
    const withoutReply = [{ question: turn.question }, ...recent];
    if (Buffer.byteLength(withHistory(withoutReply)) <= maxTrialQuestionBytes) recent = withoutReply;
    break;
  }
  return recent.length ? withHistory(recent) : question;
}

export async function replay({ pins, questions, context, gateway, selectSkill, onTurn }) {
  const snapshots = await Promise.all(
    pins.map(async ([id, version]) => {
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
  const history = [];

  for (const question of questions) {
    const id = await selectSkill(
      catalog,
      history.map((turn) => turn.question),
      question,
    );
    if (id === null) {
      history.push({ question });
      onTurn({ question, outcome: "no_matching_skill" });
      continue;
    }
    const skill = skills.get(id);
    if (!skill) throw new Error("Model selected an unconfigured skill");
    const result = await gateway("/skill-trials", {
      skill_id: id,
      skill_version: skill.version,
      context,
      question: trialQuestion(question, history),
    });
    const { reply, trace, evidence, trial_id, outcome, error, data_source_id, data_source_version, skill_id, skill_version, digest } = result;
    if (skill_id !== id || skill_version !== skill.version || digest !== skill.digest || data_source_id !== "testing") {
      throw new Error(`Unexpected Gateway trial binding for ${id}@${skill.version}`);
    }
    if (
      trace.some(
        (call) =>
          call.data_source_id !== data_source_id ||
          call.data_source_version !== data_source_version ||
          call.turn_id !== trial_id ||
          !skill.dependencies.some((tool) => tool.available && tool.tool_id === call.tool_id && tool.version === call.tool_version),
      )
    ) {
      throw new Error(`Unexpected Gateway tool trace in trial ${trial_id}`);
    }
    onTurn({ question, reply, trial_id, skill_id, skill_version, digest, data_source_id, data_source_version, outcome, error, evidence, trace });
    if (outcome !== "ok" || !reply?.trim()) throw new Error(`Gateway trial ${trial_id} returned ${outcome}`);
    history.push({ question, reply });
  }
}

async function main() {
  const { values } = parseArgs({
    options: {
      athlete: { type: "string" },
      "as-of": { type: "string" },
      skill: { type: "string", multiple: true },
      question: { type: "string", multiple: true },
    },
  });
  const pins = (values.skill ?? []).map((value) => {
    const match = skillPin.exec(value);
    if (!match || !Number.isSafeInteger(Number(match[2]))) throw new Error(`Invalid skill pin: ${value}`);
    return [match[1], Number(match[2])];
  });
  if (
    !values.athlete ||
    !values["as-of"] ||
    !pins.length ||
    !values.question?.length ||
    new Set(pins.map(([id]) => id)).size !== pins.length ||
    values.question.some((question) => !question.trim())
  ) {
    throw new Error("Supply --athlete UUID, --as-of YYYY-MM-DD, unique --skill ID@VERSION and one or more --question TEXT");
  }
  const { STRIDE_ADMIN_ORIGIN, STRIDE_ADMIN_TOKEN, DEEPSEEK_API_KEY } = process.env;
  if (!STRIDE_ADMIN_ORIGIN || !STRIDE_ADMIN_TOKEN || !DEEPSEEK_API_KEY) {
    throw new Error("Set STRIDE_ADMIN_ORIGIN, STRIDE_ADMIN_TOKEN and DEEPSEEK_API_KEY");
  }
  const gateway = async (path, body) => {
    const response = await fetch(new URL(`/api/admin/coach${path}`, STRIDE_ADMIN_ORIGIN), {
      method: body ? "POST" : "GET",
      headers: { Authorization: `Bearer ${STRIDE_ADMIN_TOKEN}`, "Content-Type": "application/json" },
      body: body ? JSON.stringify(body) : undefined,
      redirect: "error",
      signal: AbortSignal.timeout(85_000),
    });
    const result = await response.json();
    if (!response.ok && !result.trial_id) throw new Error(`${path} returned HTTP ${response.status}: ${result.error ?? "unknown error"}`);
    return result;
  };
  const selectSkill = async (catalog, previousQuestions, question) => {
    const response = await fetch("https://api.deepseek.com/chat/completions", {
      method: "POST",
      headers: { Authorization: `Bearer ${DEEPSEEK_API_KEY}`, "Content-Type": "application/json" },
      body: JSON.stringify({
        model: "deepseek-flash",
        thinking: { type: "disabled" },
        response_format: { type: "json_object" },
        messages: [
          {
            role: "system",
            content: '按本轮问题从目录选一个技能。之前的问题只用于理解指代。只输出 JSON，如 {"skill_id":"目录中的 ID"}，无匹配时输出 {"skill_id":null}。',
          },
          { role: "user", content: JSON.stringify({ catalog, previousQuestions, question }) },
        ],
      }),
      signal: AbortSignal.timeout(45_000),
    });
    if (!response.ok) throw new Error(`DeepSeek selection returned HTTP ${response.status}`);
    const result = await response.json();
    return JSON.parse(result.choices[0].message.content).skill_id;
  };
  await replay({
    pins,
    questions: values.question,
    context: { user_id: values.athlete, as_of: values["as-of"] },
    gateway,
    selectSkill,
    onTurn: (turn) => console.log(JSON.stringify(turn)),
  });
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  main().catch((error) => {
    console.error(error.message);
    process.exitCode = 1;
  });
}
