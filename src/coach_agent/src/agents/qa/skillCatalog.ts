import { createHash } from "node:crypto";
import { readFile } from "node:fs/promises";
import { getLogger } from "@stride/common";
import { z } from "zod/v4";

const pilotTool = z.enum(["get_sync_coverage", "get_activities_by_date_range", "get_activity_details", "get_recovery_status", "get_daily_training_load"]);
const unique = (items: string[]) => new Set(items).size === items.length;
const referenceName = z.string().regex(/^[a-zA-Z0-9_-]{1,64}\.md$/);
const reference = z.strictObject({ name: referenceName, text: z.string().trim().min(1).max(16000) });
const agentBindings = z.record(z.string().regex(/^[a-z][a-z0-9_-]{0,63}$/), z.array(z.string()).max(16).refine(unique));
const skillFields = z.strictObject({
  id: z.string().regex(/^[a-z][a-z0-9-]{0,63}$/),
  when: z.string().trim().min(1).max(500),
  references: z
    .array(reference)
    .max(8)
    .refine((items) => unique(items.map((item) => item.name))),
  instructions: z.string().trim().min(1).max(8000),
  tools: z.array(pilotTool).refine(unique, "duplicate skill tool"),
  requiredEvidence: z.array(pilotTool).refine(unique, "duplicate evidence requirement"),
});
const skill = skillFields.refine((item) => item.requiredEvidence.every((name) => item.tools.includes(name)), "required evidence tool is disabled");
export const catalogSchema = z
  .strictObject({
    version: z.string().regex(/^[a-zA-Z0-9][a-zA-Z0-9._-]{0,79}$/),
    agents: agentBindings,
    skills: z
      .array(skill)
      .max(16)
      .refine((items) => unique(items.map((item) => item.id)), "duplicate skill id"),
  })
  .refine(
    (catalog) =>
      Object.values(catalog.agents)
        .flat()
        .every((id) => catalog.skills.some((item) => item.id === id)),
    "agent references an unknown skill",
  );

export const activeSkillSchema = skill.safeExtend({ version: z.string(), digest: z.string() });
export type ActiveSkill = z.infer<typeof activeSkillSchema>;

export async function readSkillCatalog(path: string, agentId = "qa") {
  const catalog = catalogSchema.parse(JSON.parse(await readFile(path, "utf8")));
  const digest = createHash("sha256").update(JSON.stringify(catalog)).digest("hex");
  const assigned = catalog.agents[agentId] ?? [];
  return catalog.skills.filter((item) => assigned.includes(item.id)).map((item) => ({ ...item, version: catalog.version, digest }));
}

export type ReadActiveSkills = () => Promise<ActiveSkill[]>;

export async function openSkillCatalog(path: string): Promise<ReadActiveSkills> {
  let active = await readSkillCatalog(path);
  let pending: Promise<ActiveSkill[]> | undefined;
  return () => {
    pending ??= readSkillCatalog(path)
      .then((next) => {
        active = next;
        return active;
      })
      .catch(() => {
        getLogger("coachAgent:skillPilot").warn({ path }, "invalid skill release; keeping the last validated catalog");
        return active;
      })
      .finally(() => {
        pending = undefined;
      });
    return pending;
  };
}

export function skillSelectionPrompt(skills: ActiveSkill[]) {
  const directory = skills.map(({ id, when }) => ({ id, when }));
  return (
    "仅当 intent 为 training_question 且最新问题完全匹配以下一个只读技能时，在同一个 JSON 对象中增加 skill 字段，值为对应 id。按用户主要目的选技能，查日期等辅助取证不单列为任务。参考上下文判断追问；涉及写入、多个独立任务或无法匹配时返回 skill: null。技能目录：" +
    JSON.stringify(directory)
  );
}
