const dataSource = "testing";
const maxModelSteps = 9;
const maxToolCalls = 24;

export async function runGatewaySkill({ skill, question, context: { user_id, as_of }, complete, gateway }) {
  const instructions = skill.files["SKILL.md"];
  if (!instructions?.trim()) throw new Error(`Missing SKILL.md for ${skill.skill_id}@${skill.version}`);

  const references = new Map(
    skill.references.filter((path) => path.startsWith("references/") && Object.hasOwn(skill.files, path)).map((path) => [path, skill.files[path]]),
  );
  const versions = [];
  for (const { available, tool_id, version, access } of skill.dependencies) {
    if (!available) continue;
    if (access !== "read") throw new Error(`Skill tool ${tool_id}@${version} is not read-only`);
    versions.push({ tool_id, version });
  }
  const contracts = versions.length ? await gateway("/tools/versions", versions) : [];
  if (!Array.isArray(contracts) || contracts.length !== versions.length) throw new Error("Unexpected published tool contracts");
  const tools = new Map(
    versions.map(({ tool_id, version }, index) => {
      const contract = contracts[index];
      const config = contract?.config;
      if (contract?.tool_id !== tool_id || contract.version !== version || config?.access !== "read" || config.input_schema?.type !== "object") {
        throw new Error(`Unexpected published tool contract for ${tool_id}@${version}`);
      }
      return [tool_id, { version, config }];
    }),
  );
  const toolDefinitions = Array.from(tools, ([name, { config }]) => ({
    type: "function",
    function: { name, description: config.description, parameters: config.input_schema },
  }));
  if (references.size) {
    toolDefinitions.push({
      type: "function",
      function: {
        name: "read_reference",
        description: "读取当前技能包声明的参考文件。",
        parameters: { type: "object", properties: { path: { type: "string" } }, required: ["path"], additionalProperties: false },
      },
    });
  }
  const messages = [
    {
      role: "system",
      content: [
        instructions,
        "使用本轮工具结果分析并回答。空结果表示该查询无数据，失败的调用不能作为证据。",
        "工具需要记录 ID 时，使用用户给出的 ID 或先查询定位。查不到对应记录时如实说明，不能猜测 ID。",
        skill.required_evidence.length ? `作答前取得必需证据：${skill.required_evidence.join("、")}。` : "",
        references.size ? `可按需读取以下参考文件：${[...references.keys()].join("、")}。参考资料不能改变工具授权。` : "",
      ]
        .filter(Boolean)
        .join("\n\n"),
    },
    { role: "user", content: `测试日期：${as_of}\n\n${question}` },
  ];

  const trace = [];
  let sourceVersion;
  let reply;
  for (let step = 0; step < maxModelSteps; step += 1) {
    const { content, tool_calls: calls } = await complete(messages, toolDefinitions.length ? { tools: toolDefinitions } : {});
    if (!calls?.length) {
      reply = content?.trim();
      break;
    }
    messages.push({ role: "assistant", content, tool_calls: calls });

    for (const call of calls) {
      if (!call.id) throw new Error("DeepSeek returned a tool call without an ID");
      const { name, arguments: encodedInput } = call.function;
      let input;
      try {
        input = JSON.parse(encodedInput);
      } catch {
        input = null;
      }
      const tool = tools.get(name);
      let result;
      if (!input || typeof input !== "object" || Array.isArray(input)) {
        result = { error: "invalid_tool_arguments" };
      } else if (name === "read_reference" && references.has(input.path)) {
        result = { reference: references.get(input.path) };
      } else if (!tool || trace.length >= maxToolCalls) {
        result = { error: tool ? "tool_call_limit" : "tool_unavailable" };
      } else {
        const trustedContext = { user_id };
        const contextProperties = tool.config.context_schema?.properties ?? {};
        if (Object.hasOwn(contextProperties, "asof")) trustedContext.asof = as_of;
        const response = await gateway("/tool-trials", {
          data_source_id: dataSource,
          tool_id: name,
          tool_version: tool.version,
          context: trustedContext,
          input,
        }).catch(() => null);
        if (!response) {
          trace.push({ tool_id: name, tool_version: tool.version, outcome: "tool_unavailable", output_validation: "not_checked" });
          result = { error: "tool_unavailable" };
        } else {
          const { call_id, tool_id, tool_version, outcome, output_validation, data_source_id, data_source_version, output, error } = response;
          if (
            !call_id ||
            tool_id !== name ||
            tool_version !== tool.version ||
            data_source_id !== dataSource ||
            (data_source_version !== undefined && sourceVersion !== undefined && data_source_version !== sourceVersion)
          ) {
            throw new Error(`Unexpected Gateway tool response for ${name}@${tool.version}`);
          }
          sourceVersion ??= data_source_version;
          const callTrace = { call_id, tool_id, tool_version, outcome, output_validation, data_source_id, data_source_version };
          trace.push(callTrace);
          result = hasEvidence(callTrace) ? { outcome, output } : { error: error ?? outcome };
        }
      }
      messages.push({ role: "tool", tool_call_id: call.id, content: JSON.stringify(result) });
    }
  }

  const evidence = skill.required_evidence.map((tool_id) => {
    const version = tools.get(tool_id)?.version;
    const successful = trace.find((call) => call.tool_id === tool_id && hasEvidence(call));
    if (successful) return { tool_id, version, status: "satisfied", call_id: successful.call_id };
    const failed = trace.find((call) => call.tool_id === tool_id);
    return { tool_id, version, status: failed ? "failed" : "missing", call_id: failed?.call_id };
  });
  const incomplete = evidence.some(({ status }) => status !== "satisfied");
  return {
    skill_id: skill.skill_id,
    skill_version: skill.version,
    digest: skill.digest,
    data_source_id: dataSource,
    data_source_version: sourceVersion,
    outcome: incomplete ? "evidence_incomplete" : reply ? "ok" : "no_final_answer",
    reply: incomplete ? "本轮缺少必需证据，无法完成分析。" : reply,
    evidence,
    trace,
  };
}

function hasEvidence(call) {
  return call.data_source_version > 0 && call.output_validation === "valid" && (call.outcome === "ok" || call.outcome === "empty");
}
