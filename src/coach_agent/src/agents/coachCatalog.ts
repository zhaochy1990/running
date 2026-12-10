import type { StructuredTool } from "@langchain/core/tools";
import { stringify } from "yaml";
import { z } from "zod/v4";
import type { DataProvider } from "../data/dataProvider.js";
import type { ActivityFeelWriter } from "../tools/feel.js";
import { createRaceStrategyContextTools, type RaceTargetBindingGateway } from "../tools/raceStrategyContext.js";
import {
  type CoachEntry,
  type CoachRelease,
  type CoachSkillPackage,
  coachEntries,
  type ManagedSkills,
  parseManagedSkill,
  validateManagedSkill,
} from "./managedSkills.js";
import { getQaTools, QA_SUBAGENT_PROMPT } from "./qa/agent.js";
import { raceStrategyViewTool } from "./race_strategy/handoff.js";
import { loadSkillMarkdown, loadSkillReference } from "./skillLoader.js";
import { outputSchemas, type RegisteredCoachTool } from "./toolContracts.js";

const toolTitles: Record<string, string> = {
  get_master_plan: "查看赛季训练计划",
  get_weekly_plan: "查看周训练计划",
  get_day_plan_sessions: "查询某日训练安排",
  get_activities_by_date_range: "按日期查询运动记录",
  get_activity_details: "查询运动详情",
  get_strength_training_review: "读取手录力量训练",
  get_recovery_status: "查询恢复状态",
  get_running_calibration: "查询跑步能力与训练区间",
  get_daily_training_load: "查询每日训练负荷",
  get_sync_coverage: "查看手表同步覆盖",
  set_activity_feel: "登记运动体感",
  get_race_history: "查询历史比赛",
  get_personal_bests: "查询个人最好成绩",
  search_race_calendar: "检索赛事日历",
  get_race_calendar_detail: "查看赛事详情",
  get_race_calendar_context: "读取策略目标赛事",
  search_race_targets: "查找策略目标赛事",
  bind_race_target: "绑定策略目标赛事",
  offer_race_strategy: "提示查看比赛策略",
  handoff_race_strategy: "转入比赛策略",
};

const contextSchema = z.object({ user_id: z.string().min(1).max(128), as_of: z.iso.date() }).strict();
const workflowOnly = new Set(["handoff_race_strategy", "offer_race_strategy", "bind_race_target", "get_race_calendar_context", "search_race_targets"]);
const writeTools = new Set(["set_activity_feel", "bind_race_target"]);
const governedTools: Partial<Record<CoachEntry, string[]>> = {
  race_strategy: ["get_race_calendar_context", "search_race_targets", "bind_race_target", "offer_race_strategy"],
  strength_review: ["get_strength_training_review"],
};
const emptyWriter: ActivityFeelWriter = {
  async setActivityFeelNote() {
    throw new Error("写工具不允许直调");
  },
};
const trialRaceTargets: RaceTargetBindingGateway = {
  get: async () => null,
  candidates: async () => [],
  rememberCandidates: async () => {},
  async bind() {
    throw new Error("写工具不允许直调");
  },
};

function inputJsonSchema(tool: StructuredTool): Record<string, unknown> {
  return z.toJSONSchema(tool.schema as z.ZodType, { io: "input", unrepresentable: "any" });
}

function parseOutput(schema: z.ZodType | undefined, output: unknown) {
  if (!schema?.safeParse(output).success) throw new ToolTrialError("invalid_output");
  return output;
}

export class ToolTrialError extends Error {
  constructor(readonly code: "invalid_input" | "invalid_output" | "invocation_failed" | "not_trialable" | "not_found") {
    super(code);
  }
}

function toolSource(name: string) {
  if (name === "set_activity_feel") return "http";
  return workflowOnly.has(name) ? "internal" : "database";
}

function toolKey(id: string, version: string): string {
  return `${id}@${version}`;
}

const slug: Record<CoachEntry, string> = {
  qa: "qa",
  training: "training",
  race_strategy: "race-strategy",
  custom_workout: "custom-workout",
  workout_manage: "workout-manage",
  strength_review: "strength-review",
};
const skillDescriptions: Record<CoachEntry, string> = {
  qa: "日常训练问答、计划解读、手表同步、赛事资料和历史成绩。",
  training: "向运动员收集赛季训练目标，生成计划确认表单。",
  race_strategy: "为明确赛事生成配速和补给策略。",
  custom_workout: "把自然语言训练结构整理成待确认的训练课。",
  workout_manage: "为已保存的自建训练课生成改期或删除确认。",
  strength_review: "复盘明确选定的已保存手录力量训练。",
};

export function createCoachCatalog(store: DataProvider, registered: RegisteredCoachTool[] = []) {
  const builtInQaTools: StructuredTool[] = getQaTools(store, emptyWriter);
  const qaTools = [...builtInQaTools, ...registered.map(({ tool }) => tool)];
  const raceTools = [...createRaceStrategyContextTools(store, trialRaceTargets), raceStrategyViewTool];
  const entryTools: Record<CoachEntry, StructuredTool[]> = {
    qa: qaTools,
    race_strategy: raceTools,
    custom_workout: qaTools.filter((tool) => tool.name === "get_running_calibration"),
    strength_review: qaTools.filter((tool) => tool.name === "get_strength_training_review"),
    training: [],
    workout_manage: [],
  };
  const builtinTools = new Map<string, StructuredTool>([...builtInQaTools, ...raceTools].map((tool) => [tool.name, tool]));
  const contracts = new Map(
    [...builtinTools].map(([id, tool]) => [toolKey(id, "v1"), {
      tool, outputSchema: outputSchemas[id], version: "v1", source: toolSource(id), owner: "STRIDE Coach",
    }]),
  );
  for (const contract of registered) {
    const key = toolKey(contract.tool.name, contract.version);
    if (builtinTools.has(contract.tool.name) || contracts.has(key)) throw new Error("Coach 工具编号或版本重复");
    contracts.set(key, { ...contract, owner: contract.owner ?? "STRIDE Coach" });
  }
  const tools = Array.from(contracts.values(), ({ tool, outputSchema, version, source, owner }) => ({
    id: tool.name,
    title: toolTitles[tool.name] ?? tool.name,
    description: tool.description,
    source,
    owner,
    effect: writeTools.has(tool.name) ? "write" : "read",
    version,
    input_schema: inputJsonSchema(tool),
    output_schema: outputSchema ? z.toJSONSchema(outputSchema, { io: "output" }) : null,
    context_schema: z.toJSONSchema(contextSchema, { io: "input" }),
    status: writeTools.has(tool.name) || workflowOnly.has(tool.name) ? "workflow_only" : outputSchema ? "ready" : "missing_output",
  }));

  function skill(pkg: CoachSkillPackage) {
    const parsed = parseManagedSkill(pkg);
    const allow = new Set(entryTools[parsed.config.entry].map((tool) => tool.name));
    validateManagedSkill(parsed, allow, governedTools[parsed.config.entry] ?? []);
    if (parsed.config.tools.some((id) => !contracts.has(toolKey(id, parsed.config.tool_versions[id] ?? "v1")))) {
      throw new Error("工具版本不存在或未固定");
    }
    if (parsed.config.required_evidence.some((name) => writeTools.has(name) || workflowOnly.has(name))) {
      throw new Error("写入或流程工具不能作为必需取证");
    }
    return parsed;
  }

  function seed(
    entry: CoachEntry,
    id: string,
    title: string,
    description: string,
    instructions: string,
    toolNames: string[],
    references: Record<string, string> = {},
    required: string[] = [],
  ): CoachSkillPackage {
    return {
      id,
      title,
      version: "v1",
      description,
      files: {
        "SKILL.md": instructions,
        "config.yaml": stringify({
          entry, tools: toolNames, description, required_evidence: required,
          ...(entry === "qa" && id === "qa" ? { general_fallback: true } : {}),
        }),
        ...references,
      },
    };
  }

  function seeds() {
    const references = {
      "references/analyze-activity.md": loadSkillMarkdown("analyze-activity"),
      "references/analyze-race.md": loadSkillMarkdown("analyze-race"),
      "references/analyze-body-status.md": loadSkillMarkdown("analyze-body-status"),
    };
    const base = coachEntries.map(({ id, title }) =>
      seed(
        id,
        slug[id],
        title,
        skillDescriptions[id],
        id === "qa"
          ? QA_SUBAGENT_PROMPT +
              "\n\n需使用分析技能时先调用 read_coach_skill_reference，按 analyze-activity.md、analyze-race.md、analyze-body-status.md 读取对应说明。"
          : id === "race_strategy"
            ? [loadSkillMarkdown("race-strategy"), loadSkillReference("race-strategy", "fueling-products.md")].join("\n\n")
            : skillDescriptions[id],
        (id === "qa" ? builtInQaTools : entryTools[id]).map((tool) => tool.name),
        id === "qa" ? references : {},
      ),
    );
    return [
      ...base,
      seed(
        "qa",
        "run-review",
        "跑步复盘",
        "复盘一场已经完成的具体跑步和分段，或在当前复盘中回答教练的体感追问。",
        "先定位用户提及的活动并读取详情。多个候选时先澄清；只对当前活动分析。按 analyze-activity.md 复盘和记录本人回答的体感原话。比赛、力量或负荷恢复问题选择其对应技能。",
        qaTools
          .filter((tool) =>
            ["get_sync_coverage", "get_activities_by_date_range", "get_activity_details", "set_activity_feel", "get_running_calibration"].includes(tool.name),
          )
          .map((tool) => tool.name),
        { "references/analyze-activity.md": references["references/analyze-activity.md"] },
        ["get_sync_coverage", "get_activities_by_date_range", "get_activity_details"],
      ),
      seed(
        "qa",
        "recovery",
        "恢复状态",
        "结合近期恢复指标和训练负荷判断恢复，不处理训练课更改。",
        "结合本轮恢复指标与每日训练负荷作答。资料不足时直说。解释数据覆盖、厂商基线和近期趋势，按 analyze-body-status.md 理解证据。",
        ["get_recovery_status", "get_daily_training_load", "get_sync_coverage", "get_running_calibration", "get_activities_by_date_range"],
        { "references/analyze-body-status.md": references["references/analyze-body-status.md"] },
        ["get_sync_coverage", "get_recovery_status", "get_daily_training_load"],
      ),
    ];
  }

  function resolve(release: CoachRelease): ManagedSkills {
    const published = new Map(release.skills.map((pkg) => [`${pkg.id}@${pkg.version}`, pkg]));
    const result: ManagedSkills = {};
    for (const entry of coachEntries) {
      const bindings = release.bindings[entry.id] ?? [];
      if (!bindings.length || bindings.length > 16 || (entry.id !== "qa" && bindings.length !== 1)) {
        throw new Error(`已发布的技能入口缺失或绑定数量无效：${entry.id}`);
      }
      if (new Set(bindings.map((binding) => binding.skill_id)).size !== bindings.length) throw new Error("同一入口不能绑定同一技能的多个版本");
      result[entry.id] = bindings.map(({ skill_id, version }) => {
        const pkg = published.get(`${skill_id}@${version}`);
        if (!pkg) throw new Error("已发布的技能版本缺失");
        const config = skill(pkg);
        if (config.config.entry !== entry.id) throw new Error("技能入口与配置不符");
        return config;
      });
    }
    return result;
  }

  async function trial(id: string, version: string, input: Record<string, unknown>, context: z.infer<typeof contextSchema>, signal?: AbortSignal) {
    const contract = contracts.get(toolKey(id, version));
    if (!contract) throw new ToolTrialError("not_found");
    const { tool, outputSchema } = contract;
    if (writeTools.has(id) || workflowOnly.has(id) || !outputSchema) throw new ToolTrialError("not_trialable");
    const checkedContext = contextSchema.safeParse(context);
    const parsed = (tool.schema as z.ZodType).safeParse(input);
    if (!checkedContext.success || !parsed.success) throw new ToolTrialError("invalid_input");
    let output: unknown;
    try {
      output = await tool.invoke(input, { context: { userId: context.user_id, asof: context.as_of }, ...(signal ? { signal } : {}) });
    } catch {
      throw new ToolTrialError("invocation_failed");
    }
    return parseOutput(outputSchema, output);
  }

  return { tools, seeds, resolve, skill, trial, registered };
}

export type CoachCatalog = ReturnType<typeof createCoachCatalog>;
