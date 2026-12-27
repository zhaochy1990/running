import { z } from "zod/v4";
import type { LoadPlan, LoadRole, PhaseDivisionIntent } from "./policy.js";

export const PHASE_CANONICAL = z.enum(["recovery", "foundation", "early_quality", "transition_quality", "final_quality"]);
export const DisplayPhaseIdSchema = z.enum([...PHASE_CANONICAL.options, "taper"]);
export type DisplayPhaseId = z.infer<typeof DisplayPhaseIdSchema>;

export const PHASE_DISPLAY_NAME: Record<DisplayPhaseId, string> = {
  recovery: "恢复期",
  foundation: "第一阶段·基础期",
  early_quality: "第二阶段·早期质量期",
  transition_quality: "第三阶段·过渡质量期",
  final_quality: "第四阶段·最终质量期",
  taper: "赛前减量期",
};

export const DISPLAY_PHASE_FOCUS: Partial<Record<DisplayPhaseId, string>> & Record<"final_quality" | "taper", string> = {
  final_quality: "巩固比赛专项能力，练习目标比赛配速",
  taper: "降低训练量、消除疲劳，保留适量的比赛配速刺激",
};

export const DisplayPhaseSchema = z.object({
  id: DisplayPhaseIdSchema,
  name: z.string().min(1),
  start_week: z.int().positive(),
  end_week: z.int().positive(),
  focus: z.string().min(1),
});
export type DisplayPhase = z.infer<typeof DisplayPhaseSchema>;

export function buildDisplayPhases(policy: PhaseDivisionIntent, skeleton: LoadPlan): DisplayPhase[] {
  if ("periodization_version" in policy)
    return policy.phases.map((p) => ({
      ...displayPhase(p.canonical, p.start_week, p.end_week, p.training_goal),
      name: danielsPhaseName(p.canonical),
    }));
  let taperStart: number | undefined;
  for (const week of skeleton.weeks) {
    if (week.canonical === "final_quality" && isTaperWeekRole(week.role) && (taperStart === undefined || week.week < taperStart)) {
      taperStart = week.week;
    }
  }
  return [...policy.phases]
    .sort((a, b) => a.start_week - b.start_week)
    .flatMap((phase) => {
      const start = phase.start_week;
      const end = phase.end_week;
      const id = phase.canonical;
      const focus = DISPLAY_PHASE_FOCUS[id] ?? phase.training_goal;
      if (id !== "final_quality" || taperStart === undefined) {
        return [displayPhase(id, start, end, focus)];
      }
      const taper = displayPhase("taper", taperStart, end, DISPLAY_PHASE_FOCUS.taper);
      return start < taperStart ? [displayPhase(id, start, taperStart - 1, focus), taper] : [taper];
    });
}

function displayPhase(id: DisplayPhaseId, start_week: number, end_week: number, focus: string): DisplayPhase {
  return { id, name: PHASE_DISPLAY_NAME[id], start_week, end_week, focus };
}

export function danielsPhaseName(id: PhaseCanonicalForDisplay): string {
  return id === "early_quality" ? "第二阶段·初级质量期" : PHASE_DISPLAY_NAME[id];
}
type PhaseCanonicalForDisplay = z.infer<typeof PHASE_CANONICAL>;

export function displayPhaseAtWeek(phases: readonly DisplayPhase[], week: number): DisplayPhase | undefined {
  return phases.find((phase) => phase.start_week <= week && week <= phase.end_week);
}

export function displayPhaseWeekRange(phase: DisplayPhase): string {
  return phase.start_week === phase.end_week ? `W${phase.start_week}` : `W${phase.start_week}-W${phase.end_week}`;
}

export function isTaperWeekRole(role: LoadRole): boolean {
  return role === "taper" || role === "race";
}

export function isDisplayPhasePartition(phases: DisplayPhase[], totalWeeks: number): boolean {
  if (phases.at(-1)?.end_week !== totalWeeks) return false;
  let previousOrder = -1;
  let nextWeek = 1;
  for (const phase of phases) {
    const order = DisplayPhaseIdSchema.options.indexOf(phase.id);
    if (
      order <= previousOrder ||
      (phase.name !== PHASE_DISPLAY_NAME[phase.id] && (phase.id === "taper" || phase.name !== danielsPhaseName(phase.id))) ||
      phase.start_week !== nextWeek ||
      phase.end_week < nextWeek
    ) {
      return false;
    }
    previousOrder = order;
    nextWeek = phase.end_week + 1;
  }
  return true;
}
