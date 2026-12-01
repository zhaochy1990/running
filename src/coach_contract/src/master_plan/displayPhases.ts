import { z } from "zod/v4";
import type { LoadPlan, PhaseDivisionIntent } from "./policy.js";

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
  const taperStart = skeleton.weeks.find((week) => week.canonical === "final_quality" && (week.role === "taper" || week.role === "race"))?.week;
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

export function displayPhaseAtWeek(phases: readonly DisplayPhase[], week: number): DisplayPhase | undefined {
  return phases.find((phase) => phase.start_week <= week && week <= phase.end_week);
}

export function displayPhaseWeekRange(phase: DisplayPhase): string {
  return phase.start_week === phase.end_week ? `W${phase.start_week}` : `W${phase.start_week}-W${phase.end_week}`;
}
