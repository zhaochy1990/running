import { buildChatModel } from "@stride/common";
import { z } from "zod/v4";
import type { ModelConfig } from "../../config/config.js";

export interface SkillCatalogEntry {
  skill_id: string;
  name: string;
  summary: string;
  scenarios?: string[] | undefined;
}

export interface SkillSelectionInput {
  catalog: SkillCatalogEntry[];
  question: string;
  recent: { question: string; reply: string }[];
}

const SELECTION_PROMPT = `你为 STRIDE 跑步教练选择本轮要加载的技能包。根据最新问题的主要目的，从目录中选恰好一个技能，输出 {"skill_id":"目录中的 skill_id"}；问题不属于任何技能的适用场景时输出 {"skill_id":null}。
此前的问答只用于理解“刚才那次”这类指代，不要因为历史提问属于某个技能就选它。登记体感、制定或查看训练计划、生成比赛策略、复盘力量训练、查询比赛信息、通用跑步知识，以及同时要求多件独立事情时，都输出 {"skill_id":null}。
问题同时落在多个技能时，选回答主要目的所需的那个。只输出 JSON 对象。`;

const selectionSchema = z.object({ skill_id: z.string().nullable() });

function parseSelection(text: string, catalog: SkillCatalogEntry[]): string | null {
  let candidate: unknown;
  try {
    candidate = JSON.parse(text);
  } catch {
    return null;
  }
  const parsed = selectionSchema.safeParse(candidate);
  return parsed.success && catalog.some((skill) => skill.skill_id === parsed.data.skill_id) ? parsed.data.skill_id : null;
}

export function createSkillSelector(modelConfig: ModelConfig) {
  const model = buildChatModel(modelConfig);
  return async ({ catalog, question, recent }: SkillSelectionInput): Promise<string | null> => {
    if (!catalog.length) return null;
    const response = await model.invoke(
      [
        { role: "system", content: SELECTION_PROMPT },
        { role: "user", content: JSON.stringify({ catalog, recent, question }) },
      ],
      { response_format: { type: "json_object" } },
    );
    return parseSelection(response.text, catalog);
  };
}
