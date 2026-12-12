import type { SkillSnapshot } from "../../skills-runtime/trial.js";

export const SKILL_PACK_TOOL_SOURCES: Readonly<Record<string, readonly string[]>> = {
  get_activity_details: ["get_activity_details"],
  get_activities_by_date_range: ["get_activities_by_date_range"],
  get_sync_coverage: ["get_sync_coverage"],
  get_daily_training_load: ["get_daily_training_load"],
  get_recovery_status: ["get_daily_recovery", "get_vendor_hrv_baseline"],
};

export const EVIDENCE_LABELS: Readonly<Record<string, string>> = {
  get_activity_details: "活动详情",
  get_activities_by_date_range: "活动清单",
  get_sync_coverage: "同步覆盖",
  get_daily_training_load: "训练负荷",
  get_daily_recovery: "恢复数据",
  get_vendor_hrv_baseline: "厂商 HRV 基线",
};

function grantedToolIds(snapshot: SkillSnapshot): Set<string> {
  return new Set(snapshot.dependencies.filter((dependency) => dependency.available && dependency.access === "read").map((dependency) => dependency.tool_id));
}

export function bindableSkillPackTools(snapshot: SkillSnapshot): string[] {
  const granted = grantedToolIds(snapshot);
  return Object.keys(SKILL_PACK_TOOL_SOURCES).filter((name) => SKILL_PACK_TOOL_SOURCES[name]?.every((source) => granted.has(source)));
}

export function usableSkillPack(snapshot: SkillSnapshot): boolean {
  if (snapshot.version === undefined) return false;
  if (snapshot.dependencies.some((dependency) => dependency.available && dependency.access !== "read")) return false;
  const obtainable = new Set(bindableSkillPackTools(snapshot).flatMap((name) => [...(SKILL_PACK_TOOL_SOURCES[name] ?? [])]));
  return snapshot.required_evidence.every((toolId) => obtainable.has(toolId));
}

export function evidenceLabel(toolIds: string[]): string {
  return toolIds.map((toolId) => EVIDENCE_LABELS[toolId] ?? "所需数据").join("、");
}
