import { type RollingWeeklyChannel, rollingMasterIdOf } from "@stride/coach-agent-worker";
import { getLogger } from "@stride/common";
import { addDays, mondayOnOrBefore, RollingJobRequest, shanghaiDay, weekFolder } from "@stride/contract";
import type { PlanJobsService } from "../routes/planJobs.js";
import { judgeUserScan } from "./rollingScan.js";
import type { CoachToolGateway } from "./toolGateway.js";

const logger = getLogger("coachApi:requestWeek");

interface WeekDeps {
  gateway: Pick<CoachToolGateway, "getMasterPlanMetadataForDate" | "getWeeklyPlan">;
  weeklyPlans: Pick<RollingWeeklyChannel, "listWeeklyPlanWeeks" | "getInjuryState">;
  planJobs: PlanJobsService;
}

export async function requestWeek({ gateway, weeklyPlans, planJobs }: WeekDeps, userId: string, day: string, target: "本周" | "下周") {
  const asOf = new Date().toISOString();
  const monday = mondayOnOrBefore(day);
  const week = target === "本周" ? monday : addDays(monday, 7);
  const range = `${week.slice(5)} 至 ${addDays(week, 6).slice(5)}`;
  const existing = { message: `${range} 已有课表，保留了原安排。可以在「训练」里查看，或直接问我「${target}怎么练？」` };
  try {
    if (shanghaiDay(asOf) !== day) return { message: "日期已变化，请重新发送排课请求。" };
    if (await gateway.getWeeklyPlan(userId, weekFolder(week))) return existing;
    const active = await gateway.getMasterPlanMetadataForDate(userId, day);
    if (active?.status !== "active") return { message: `目前没有覆盖本周的激活计划。请先启用赛季训练计划，再生成${target}课表。` };
    if (typeof active.content.end_date === "string" && active.content.end_date < week) {
      return { message: `当前计划在 ${active.content.end_date} 结束，未覆盖${target}。可以一起制定下一阶段的计划。` };
    }
    if (target === "本周" && day === addDays(monday, 6)) return { message: "今天是周日，本周没有可补排的日期。可以发送「帮我生成下周的课表」。" };
    if (await weeklyPlans.getInjuryState(userId)) return { message: "当前处于伤病模式，已暂停常规排课。请先在「训练」中更新恢复状态。" };
    const masterId = rollingMasterIdOf(active.content, active.planId);
    const weeklyRows = await weeklyPlans.listWeeklyPlanWeeks(userId, masterId);
    if (weeklyRows.some((row) => row.week_start === week)) return existing;
    const decision = judgeUserScan({
      plan: { userId, planId: active.planId, content: active.content },
      context: { weeklyRows, eventWeekDoc: null, eventWeekActivities: [] },
      asOf,
    });
    const action = decision.actions.find((candidate) => candidate.kind === "rolling");
    const window = decision.rollingWindow;
    const requested = target === "本周" ? decision.currentWeek : decision.currentWeek + 1;
    if (!action || !window || window.startWeek > requested || window.endWeek < requested) {
      return { message: `当前计划可续排的范围没有覆盖 ${range}，这次没有生成新课表。` };
    }
    const submit = async (idempotencyKey: string) => {
      const receipt = await planJobs.enqueue({ userId, jobType: action.jobType, inputJson: JSON.stringify(action.input), idempotencyKey });
      const job = await planJobs.get(userId, receipt.jobId);
      if (!job || job.jobType !== action.jobType || RollingJobRequest.parse(JSON.parse(job.inputJson)).master_plan_id !== masterId) {
        throw new Error("rolling job does not match the active plan");
      }
      return job;
    };
    let job = await submit(action.idempotencyKey);
    if (job.status === "failed") job = await submit(`${action.idempotencyKey}:retry`);
    if (job.status === "failed") return { message: "今天的排课重试未成功，请明天再查看训练安排。" };
    if (job.status === "done") {
      return (await gateway.getWeeklyPlan(userId, weekFolder(week))) ? existing : { message: `排课任务已结束，但还没查到 ${range} 的课表。` };
    }
    return {
      message: `已提交 ${range} 的排课请求。系统会按当前计划生成包含${target}的整批课表。${target === "本周" ? "本周仅从明天起排课。" : ""}完成后可在「训练」中查看。`,
      job: { job_id: job.jobId, week_start: week },
    };
  } catch (error) {
    logger.warn({ err: error, week }, "could not confirm weekly schedule generation");
    return { message: `暂时无法确认${target}排课状态，请稍后再试。` };
  }
}
