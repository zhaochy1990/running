import { randomUUID } from "node:crypto";
import { isDeepStrictEqual } from "node:util";
import {
  cannotCompleteWeek,
  completedWork,
  computeRollingWindow,
  currentWeekOf,
  effectiveFixedWeek,
  fromStoredContent,
  knownRollingClass,
  longRunResidual,
  type MasterPlanContextProvider,
  pendingRuns,
  type RollingFacts,
  type RollingWindow,
  reservedCalendar,
  residualDays,
  rollingMasterForDay,
  schedulingAvailabilityOf,
  storedWeeklyDocOf,
  verifiedReservedRun,
  verifyRollingFacts,
  type WeekRequestBinding,
  type WeekRequestMode,
  type WeekRequestReply,
  type WeekTarget,
  weekIndexAt,
} from "@stride/coach-agent";
import { type PlanJob, type RollingWeeklyChannel, rollingMasterIdOf, type WeeklyPlanWeekRow, weeklyMaxWeek } from "@stride/coach-agent-worker";
import { getLogger } from "@stride/common";
import {
  addDays,
  mondayOnOrBefore,
  RollingJobRequest,
  type RollingMasterInput,
  type RollingScope,
  RollingScopeSchema,
  shanghaiDay,
  weekFolder,
} from "@stride/contract";
import { z } from "zod";
import type { PlanJobKeyLookup, PlanJobsService } from "../routes/planJobs.js";
import { hasUsableRun, resolveRollingWeek, scopedRequestOf } from "./rollingAttribution.js";
import { blockKeyOf, blockScopeOf, hasPublicationHole, type ScopePlanFacts, targetKeyOf, targetScopeOf } from "./rollingScope.js";
import type { CoachToolGateway } from "./toolGateway.js";

const logger = getLogger("coachApi:requestWeek");

interface WeekDeps {
  loadSnapshot?: MasterPlanContextProvider["loadSnapshot"];
  latestCompute?: (userId: string, asOf: string) => Promise<"zero" | "running" | null>;
  loadFacts?: (userId: string, start: string, end: string, fixedThrough?: string) => Promise<RollingFacts>;
  gateway: Pick<CoachToolGateway, "getMasterPlanMetadataForDate" | "getWeeklyPlan">;
  weeklyPlans: Pick<RollingWeeklyChannel, "listWeeklyPlanWeeks" | "getInjuryState">;
  planJobs: Pick<PlanJobsService, "enqueue" | "get"> & Partial<PlanJobKeyLookup>;
}

interface PlanFacts extends ScopePlanFacts {
  master: RollingMasterInput;
}

interface JobResult {
  decision?: unknown;
  reason?: unknown;
  publish_verified?: unknown;
  weekly_weeks?: unknown;
  omitted_weeks?: unknown;
}

const TRANSIENT_FAILURES = new Set(["publish_failed", "heartbeat_timeout", "rolling_queue_unclaimed"]);

const FAILURE_HINTS: Record<string, string> = {
  rolling_fixed_session_conflict: "请在「训练」核对冲突日期和已有课程，调整安排后再试。",
  rolling_evidence_missing: "目前无法确认所缺日期的负荷，请核对记录覆盖与分析结果后再试。",
  rolling_schedule_conflict: "按当前的可用训练日和训练约束，这次排不出安全的课表。请检查可用训练日或调整计划后再试。",
  rolling_state_changed: "计划状态在排课期间发生了变化，请刷新训练计划后重新发送排课请求。",
  rolling_dependency_pending: "请先核实或生成本周课表，再请求下周。",
  rolling_publish_unsupported: "排课服务正在升级，请稍后重新发送排课请求。",
  kernel_rolling_infeasible: "按最近的训练记录，这次排不出符合负荷要求的课表。请核对近期训练记录或调整赛季目标。",
  kernel_rolling_no_master_plan: "目前没有覆盖这段时间的激活计划，请先启用赛季训练计划。",
  kernel_rolling_master_plan_not_active: "赛季训练计划已停用，请先重新启用计划。",
  kernel_rolling_master_plan_mismatch: "计划已经更新，请刷新训练计划后重新发送排课请求。",
  kernel_rolling_content_invalid: "当前计划内容无法用于排课，请重新启用赛季训练计划。",
  publish_failed: "排课任务没能进入队列，请稍后重新发送排课请求。",
  rolling_queue_unclaimed: "排课请求排队超时未被处理，请重新发送排课请求。",
};

function rangeOf(week: string): string {
  return `${week.slice(5)} 至 ${addDays(week, 6).slice(5)}`;
}

function parseResult(resultJson: string | null): JobResult | null {
  if (resultJson === null) return null;
  try {
    const parsed: unknown = JSON.parse(resultJson);
    return typeof parsed === "object" && parsed !== null ? (parsed as JobResult) : null;
  } catch {
    return null;
  }
}

function failureMessageOf(errorCode: string | null): string {
  const hint = errorCode === null ? undefined : FAILURE_HINTS[errorCode];
  return hint ?? "这次排课没有成功，请核对近期训练记录后重新发送排课请求。";
}

async function evidenceHint(deps: WeekDeps, userId: string, missing: string | undefined, asOf: string, raw?: RollingFacts) {
  const day = shanghaiDay(asOf);
  const facts = raw ?? (await deps.loadFacts?.(userId, addDays(mondayOnOrBefore(day), -28), day).catch(() => undefined));
  const coverage = facts?.coverage;
  const recent = coverage?.stages.find((s) => s.stage === "recent_raw");
  if (missing && recent?.gaps.some((g) => g.kind !== "empty" && g.from <= missing && missing <= g.to)) return "该日原始数据覆盖不完整，请核对手表同步范围。";
  if (coverage?.readiness?.recentData === "running" || coverage?.readiness?.recentData === "pending") return "近期记录仍在同步，请等待完成后核实负荷。";
  const compute = await deps.latestCompute?.(userId, asOf);
  if (compute === "running" || coverage?.recentAnalysisDetail?.refreshing || ["running", "pending"].includes(coverage?.readiness?.recentAnalysis ?? ""))
    return "近期负荷仍在分析中，请等待结果更新。";
  if (compute === "zero") return "最近一次分析未写入派生数据，所缺日期的负荷仍需核实。";
  if (facts?.activities.some((a) => a.syncedAt && (a.strideDose == null || !a.algorithmVersion)))
    return "已有运动记录，但负荷分析尚无法核实，请查看分析状态及日期覆盖。";
  return FAILURE_HINTS.rolling_evidence_missing!;
}

const residualSchema = z.object({
  since: z.number(),
  remaining: z.array(z.number().int().min(0).max(6)).max(7),
  daysMax: z.number().int().positive(),
  double: z.boolean(),
  quality: z.number().nonnegative(),
  target: z.number().positive(),
  lr: z.number().positive(),
  easy: z.number().positive(),
  easyFast: z.number().positive().optional(),
  capMinutes: z.number().positive(),
  windows: z.array(z.number().nonnegative()).nullable(),
});

function segmentHint(day: string) {
  return `${day} 的训练分段无法核实。加速跑或自动公里圈不能证明质量课的工作量。只有补齐有效分段或更正分类后才可重试。`;
}

function evidenceGap(job: PlanJob) {
  const m = job.errorMessage?.match(/rolling_(?:evidence_missing|fixed_session_conflict)：(\d{4}-\d{2}-\d{2}) ([^；]+)/);
  const day = m?.[1],
    detail = m?.[2] ?? "";
  const kind = detail.startsWith("分类")
    ? "分类"
    : detail.startsWith("手表")
      ? "手表"
      : detail.startsWith("已跑长跑")
        ? "长跑"
        : detail.startsWith("训练负荷") || detail.startsWith("负荷")
          ? "负荷"
          : "安排";
  const identity = detail.match(/\[(\d{4}-\d{2}-\d{2})\/(\d+)\]/);
  const subject = kind === "手表" ? "手表日期或活动与课程的完成关联" : detail.startsWith("保留") ? "自建或手表课的日期、剂量和关联" : kind;
  const course = detail.match(/\[reserved:([^:\]]+):(\d{4}-\d{2}-\d{2})\]/);
  const long = detail.match(/\[long:([^:\]]+):(\{.*\})\]/);
  return {
    day,
    kind,
    identity,
    ledger: detail.startsWith("训练负荷或同步覆盖待核实"),
    work: detail.match(/\[work:([^:\]]+):([0-9.]+)\]/),
    course,
    long,
    legacyCourse: !course && detail.startsWith("保留的自建或手表课"),
    calendar: detail.includes("[calendar]"),
    hint:
      job.errorCode === "rolling_fixed_session_conflict"
        ? `${day} ${FAILURE_HINTS.rolling_fixed_session_conflict}`
        : detail.startsWith("训练分段")
          ? segmentHint(day!)
          : detail.startsWith("手表或当日活动")
            ? `${day} 的运动记录与课表尚未确认关联。请在「训练」核对课程日期和完成记录，无法关联时可次日重新请求。`
            : day
              ? day + " 的" + subject + "待核实。"
              : "",
  };
}

async function repairedEvidence(deps: WeekDeps, user: string, job: PlanJob, asOf: string, scope: RollingScope, masterId: string) {
  const gap = evidenceGap(job),
    missing = gap.day;
  if (!missing || !deps.loadFacts) return FAILURE_HINTS.rolling_evidence_missing!;
  const monday = mondayOnOrBefore(scope.day);
  const raw = await deps.loadFacts(user, addDays(monday, -28), scope.day, addDays(scope.week_starts.at(-1)!, 6));
  const facts = verifyRollingFacts(raw, asOf);
  const newer = (t?: Date) => !!t && t > job.updatedAt && t.getTime() <= Date.parse(asOf);
  if (!facts.pmc) return facts.watch ? facts.missing + " 的手表记录待核实。" : await evidenceHint(deps, user, facts.missing, asOf, raw);
  const beforeStart = scope.start_week === 1 && scope.day < scope.week_starts[0]!;
  if ((beforeStart || gap.course || gap.legacyCourse) && !facts.calendarRead) return gap.hint;
  if (gap.course || gap.legacyCourse || (gap.calendar && beforeStart)) {
    if (gap.calendar) await deps.gateway.getWeeklyPlan(user, weekFolder(monday));
    const first = gap.course?.[2] ?? scope.targets[0];
    if (!first || !scope.targets.includes(first)) return gap.hint;
    const { ordered, conflict } = reservedCalendar(facts.reserved, first);
    if (conflict) return `${conflict.date} ${FAILURE_HINTS.rolling_fixed_session_conflict}`;
    const rows = ordered.filter((r) => (gap.course ? encodeURIComponent(r.id) === gap.course[1] : r.date === missing));
    if (!gap.calendar && (rows.length > 1 || (gap.legacyCourse && rows.length === 1 && !newer(rows[0]!.updatedAt)))) return gap.hint;
    if (!facts.reserved.length) return null;
    if (!deps.loadSnapshot) return gap.hint;
    const snapshot = await deps.loadSnapshot(user, asOf);
    const invalid = ordered.find((row) => !verifiedReservedRun(row, snapshot.running_calibration, asOf, first, !!facts.dayStart));
    return invalid ? `${invalid.date} 的自建或手表课的日期、剂量和关联待核实。` : null;
  }
  const activities = (gap.kind === "分类" ? facts.activities : facts.runs).filter((a) => a.shanghaiDay === missing);
  if (gap.ledger && missing >= addDays(monday, -28) && missing <= scope.day) return null;
  const updated = activities.some((a) => newer(a.computedAt) || newer(a.syncedAt));
  let runs = facts.runs;
  if (gap.long) {
    const [, label, rawParams] = gap.long;
    const run = (gap.work ? runs : activities).find((a) => encodeURIComponent(a.labelId) === label);
    if (!run || !runs.every(knownRollingClass)) return gap.hint;
    if (!gap.work && !runs.some((a) => a.strideSessionClass?.startsWith("long_"))) return null;
    if (run.strideSessionClass !== "long_easy") return gap.hint;
    try {
      const params = residualSchema.parse(JSON.parse(rawParams!));
      if (!longRunResidual({ ...params, monday, runs, km: facts.km })) return gap.work ? `${run.shanghaiDay} 的长跑记录待核实。` : gap.hint;
    } catch {
      return gap.hint;
    }
    if (!gap.work) return null;
    runs = runs.filter((a) => a !== run);
  }
  if (gap.work) {
    const [, label, pace] = gap.work;
    const run = activities.find((a) => encodeURIComponent(a.labelId) === label);
    const easy = Number(pace);
    if (!run || !(easy > 0) || !completedWork([run], easy)) return gap.hint;
    const next = runs.find((a) => !completedWork([a], easy));
    return next ? segmentHint(next.shanghaiDay) : null;
  }
  if (gap.kind === "分类" || (gap.kind === "长跑" && !facts.runs.some((a) => a.strideSessionClass?.startsWith("long_"))))
    return updated && activities.every(knownRollingClass) && facts.runs.every(knownRollingClass) ? null : gap.hint;
  if (gap.kind === "手表") {
    const changed = facts.fixed.filter(
      (r) =>
        (gap.identity ? r.planned === gap.identity[1] && r.index === Number(gap.identity[2]) : r.date === missing) && (newer(r.updatedAt) || newer(r.pushedAt)),
    );
    if (changed.length !== 1) return gap.hint;
    const week = mondayOnOrBefore(changed[0]!.date);
    if (
      week < monday ||
      (scope.targets.includes(week) && !(await deps.weeklyPlans.listWeeklyPlanWeeks(user, masterId)).some((r) => r.week_start === week && r.materialized))
    )
      return gap.hint;

    const rawDoc = await deps.gateway.getWeeklyPlan(user, weekFolder(week));
    if (!rawDoc) return gap.hint;
    const doc = effectiveFixedWeek(storedWeeklyDocOf(rawDoc, week), week, facts.fixed);
    if (
      !doc ||
      doc.week_name.slice(0, 10) !== week ||
      !pendingRuns(
        doc.sessions.filter((s) => s.kind === "run" && s.date === scope.day),
        facts.fixed,
        facts.runs,
      )
    )
      return gap.hint;
    return null;
  }
  if (gap.kind === "负荷")
    return raw.loads.some((l) => l.date === missing && newer(l.computedAt)) ||
      raw.activities.some((a) => a.shanghaiDay === missing && (newer(a.computedAt) || newer(a.syncedAt)))
      ? null
      : await evidenceHint(deps, user, missing, asOf, raw);
  return gap.hint;
}

async function attemptReply(
  deps: WeekDeps,
  userId: string,
  job: PlanJob,
  target: WeekTarget,
  week: string,
  range: string,
  existingMessage: string,
  day: string,
  asOf: string,
): Promise<WeekEvaluation> {
  const resolution = await resolveRollingWeek(deps, userId, job, week, day);
  if (resolution.kind !== "binding" || resolution.binding.state === "stale") return { message: FAILURE_HINTS.rolling_state_changed! };
  if (resolution.binding.state === "pending")
    return { message: `${target}课表（${range}）还在排课，完成后可在「训练」里查看。`, job: { job_id: job.jobId, week_start: week } };
  if (resolution.binding.state === "delivered") return { message: `${target}课表已生成（${range}）。可以在「训练」里查看。` };
  if (resolution.binding.state === "available") return { message: existingMessage };
  if (job.status === "failed" && job.idempotencyKey?.endsWith(":retry")) {
    const history =
      job.errorCode === "rolling_fixed_session_conflict"
        ? "上次排课时已有课程冲突。"
        : job.errorCode === "publish_failed"
          ? "上次排课任务没能进入队列。"
          : "上次排课未成功。";
    const firstEligibleDay = addDays(scopedRequestOf(job)?.scope.day ?? day, 1);
    const nextDay = firstEligibleDay > day ? firstEligibleDay : day;
    const recovery =
      nextDay >= addDays(week, 6)
        ? `${nextDay > day ? "明天起" : "今天"}已无法补排这周，请在「训练」里核对已有安排。`
        : `${nextDay > day ? "明天" : "今天"}如仍需排课，请发起新请求「帮我生成${nextDay >= week ? "本周" : "下周"}的课表」。`;
    return { message: `${history}目前还没查到 ${range} 的有效课表，本次排课的重试次数已用完。${recovery}` };
  }
  if (job.status === "failed" && (job.errorCode === "rolling_evidence_missing" || job.errorCode === "rolling_fixed_session_conflict")) {
    const gap = evidenceGap(job);
    if (gap.day && gap.kind !== "负荷") return { message: target + "课表没有生成。" + gap.hint };
  }
  if (job.status === "failed")
    return {
      message: `${target}课表没有生成。${resolution.binding.missing_day ? resolution.binding.missing_day + " 的负荷待核实。" : ""}${job.errorCode === "rolling_evidence_missing" || job.errorCode === "rolling_fixed_session_conflict" ? await evidenceHint(deps, userId, resolution.binding.missing_day, asOf) : failureMessageOf(job.errorCode)}`,
    };
  const result = parseResult(job.resultJson);
  const omitted = Array.isArray(result?.omitted_weeks) ? result.omitted_weeks : [];
  const reason = typeof result?.reason === "string" ? result.reason : "";
  return {
    message: `排课任务已结束，但还没查到 ${range} 的课表。${omitted.length > 0 ? "本周没有可安全安排的剩余课程，已跳过本周。" : ""}${reason}`,
  };
}

function planFactsOf(
  content: Record<string, unknown>,
  masterPlanId: string,
  masterRowId: string,
  revision: number,
  rows: WeeklyPlanWeekRow[],
): PlanFacts | null {
  try {
    const master = fromStoredContent({
      content,
      masterPlanId,
      lastGeneratedWeek: weeklyMaxWeek(
        content,
        rows.map((r) => r.week_start),
      ),
    });

    return {
      planStartMonday: master.planStartMonday,
      masterPlanId,
      revision,
      masterRowId,
      master,
    };
  } catch {
    return null;
  }
}

function crossBlockTarget(facts: PlanFacts, window: RollingWindow, currentWeek: number, weeklyRows: WeeklyPlanWeekRow[], asOf: string): number | null {
  if (window.mode !== "catch_up" || window.startWeek !== currentWeek || window.endWeek !== currentWeek) return null;
  const next = computeRollingWindow({ skeleton: facts.master.skeleton, planStartMonday: facts.planStartMonday, asOf, lastGeneratedWeek: currentWeek });
  if (next === null || next.startWeek !== currentWeek + 1) return null;
  if (weeklyRows.some((row) => row.week_start === addDays(facts.planStartMonday, currentWeek * 7))) return null;
  if (hasPublicationHole(weeklyRows, facts.planStartMonday, currentWeek)) return null;
  return currentWeek + 1;
}

async function dependencyMessage(
  deps: WeekDeps,
  args: {
    asOf: string;
    userId: string;
    masterId: string;
    day: string;
    facts: PlanFacts;
    window: RollingWindow;
    currentWeek: number;
    weeklyRows: WeeklyPlanWeekRow[];
  },
): Promise<WeekRequestReply | null> {
  const currentMonday = addDays(args.facts.planStartMonday, (args.currentWeek - 1) * 7);
  if (
    !residualDays(currentMonday, args.day, schedulingAvailabilityOf(args.facts.master.availability.detail).availableWeekdays).length ||
    args.weeklyRows.some((row) => row.week_start === currentMonday)
  )
    return null;
  const key = blockKeyOf(args.userId, args.masterId, args.window.startWeek, args.day);
  const batch = await deps.planJobs.findByKey?.(args.userId, key);
  if (!batch) return null;
  const job = batch.status === "failed" ? await deps.planJobs.findByKey?.(args.userId, key + ":retry") : batch;
  if (!job || !["queued", "running"].includes(job.status)) return null;
  const request = scopedRequestOf(job);
  if (
    request?.master_plan_id !== args.masterId ||
    request.scope.master_row_id !== args.facts.masterRowId ||
    request.scope.master_revision !== args.facts.revision ||
    request.scope.day !== args.day ||
    request.scope.kind !== "block" ||
    !request.scope.targets.includes(currentMonday)
  )
    return null;
  if (deps.loadFacts) {
    const data = await deps.loadFacts(args.userId, addDays(currentMonday, -28), args.day);
    const facts = verifyRollingFacts(data, args.asOf);
    const plan = args.facts.master;
    const availability = schedulingAvailabilityOf(plan.availability.detail);
    const days = residualDays(currentMonday, args.day, availability.availableWeekdays);
    const week = plan.skeleton.weeks[args.currentWeek - 1];
    if (
      facts.pmc &&
      week &&
      week.role !== "race" &&
      (facts.runs.some((a) => a.strideSessionClass?.startsWith("long_")) ||
        availability.windowMinutes !== null ||
        cannotCompleteWeek(facts.runs, days, plan.availability.weeklyRunDaysMax, week, availability, args.day))
    )
      return null;
  }
  return { message: `本周（${rangeOf(currentMonday)}）的排课进行中，完成后可再请求下周。` };
}

interface WeekEvaluation {
  message: string;
  job?: { job_id: string; week_start: string };
}

async function latestAttempt(jobs: WeekDeps["planJobs"], userId: string, job: PlanJob, binding: WeekRequestBinding): Promise<PlanJob | null> {
  const request = scopedRequestOf(job);
  if (!request || job.userId !== userId || !request.master_plan_id) return null;
  const { scope, master_plan_id: master } = request;
  const { day, weekStart, masterId, masterRowId, revision } = binding;
  if (
    scope.day !== day ||
    !scope.targets.includes(weekStart) ||
    (masterId !== undefined && (masterId !== master || masterRowId !== scope.master_row_id || revision !== scope.master_revision))
  )
    return null;
  const key = scope.kind === "block" ? blockKeyOf(userId, master, scope.start_week, day) : targetKeyOf(userId, master, scope.master_revision, weekStart, day);
  const retryKey = key + ":retry";
  const isRetry = job.idempotencyKey === retryKey;
  if (!isRetry && job.idempotencyKey !== key) return null;
  if (!isRetry && job.status !== "failed") return job;
  const other = await jobs.findByKey?.(userId, isRetry ? key : retryKey);
  if (!other) return isRetry ? null : job;
  const original = isRetry ? other : job;
  const retry = isRetry ? job : other;
  const paired = scopedRequestOf(other);
  if (
    other.userId !== userId ||
    original.status !== "failed" ||
    original.idempotencyKey !== key ||
    retry.idempotencyKey !== retryKey ||
    paired?.master_plan_id !== master ||
    !isDeepStrictEqual(paired.scope, scope)
  )
    return null;
  return retry;
}

export async function requestWeek(
  deps: WeekDeps,
  userId: string,
  day: string,
  target: WeekTarget,
  now: () => Date = () => new Date(),
  options: { mode?: WeekRequestMode; binding?: WeekRequestBinding | undefined } = {},
): Promise<WeekRequestReply> {
  const week = target === "本周" ? mondayOnOrBefore(day) : addDays(mondayOnOrBefore(day), 7);
  const bound = options.mode !== "generate" && options.binding?.target === target && options.binding.weekStart === week ? options.binding : undefined;
  const binding: WeekRequestBinding = bound ? { ...bound } : { target, day, weekStart: week };
  const reply = await evaluateWeekRequest(deps, userId, day, target, now, options, binding);
  if (shanghaiDay(now().toISOString()) !== day) return reply;

  const jobId = reply.job?.job_id ?? binding.jobId;
  return {
    ...reply,
    binding: { ...binding, ...(jobId !== undefined ? { jobId } : {}), ...(bound?.ambiguous === true ? { ambiguous: true } : {}) },
  };
}

async function evaluateWeekRequest(
  deps: WeekDeps,
  userId: string,
  day: string,
  target: WeekTarget,
  now: () => Date,
  options: { mode?: WeekRequestMode; binding?: WeekRequestBinding | undefined },
  binding: WeekRequestBinding,
): Promise<WeekEvaluation> {
  const asOf = now().toISOString();
  const monday = mondayOnOrBefore(day);
  const week = target === "本周" ? monday : addDays(monday, 7);
  const range = rangeOf(week);
  const existing = { message: `${range} 已有课表，保留了原安排。可以在「训练」里查看，或直接问我「${target}怎么练？」` };
  try {
    if (shanghaiDay(asOf) !== day) return { message: "日期已变化，请重新发送排课请求。" };
    const stale = { message: FAILURE_HINTS.rolling_state_changed! };
    const bound = options.binding?.target === target && options.binding.weekStart === week ? options.binding : undefined;
    const boundJob = async () => {
      const stored = bound?.jobId ? await deps.planJobs.get(userId, bound.jobId) : null;
      return stored && bound ? latestAttempt(deps.planJobs, userId, stored, bound) : null;
    };
    if (options.mode === "status" && bound?.jobId) {
      const job = await boundJob();
      if (!job) return stale;
      binding.jobId = job.jobId;
      return attemptReply(deps, userId, job, target, week, range, existing.message, day, asOf);
    }
    const published = await deps.gateway.getWeeklyPlan(userId, weekFolder(week));
    const active = await rollingMasterForDay(deps.gateway, userId, day, week);
    if (active?.status !== "active") return { message: `目前没有覆盖本周的激活计划。请先启用赛季训练计划，再生成${target}课表。` };
    const masterId = rollingMasterIdOf(active.content, active.planId);
    if (
      options.mode === "generate" &&
      bound?.jobId &&
      bound.day === day &&
      bound.masterId === masterId &&
      bound.masterRowId === active.planId &&
      bound.revision === active.revision
    ) {
      const job = await boundJob();
      if (!job) return stale;
      if (job.idempotencyKey?.endsWith(":retry")) {
        Object.assign(binding, bound, { jobId: job.jobId });
        return attemptReply(deps, userId, job, target, week, range, existing.message, day, asOf);
      }
    }
    let retry: PlanJob | null = null;
    if (
      options.mode === "retry" ||
      options.mode === "carry_over" ||
      (options.mode === "status" && options.binding?.target === target && !options.binding.jobId)
    ) {
      if (
        binding.weekStart !== week ||
        binding.day !== day ||
        binding.masterRowId !== active.planId ||
        binding.masterId !== masterId ||
        binding.revision !== active.revision
      )
        return stale;
      if (options.mode === "retry") {
        retry = await boundJob();
        if (!retry?.idempotencyKey) return stale;
        binding.jobId = retry.jobId;
        if (retry.status === "queued" && retry.stage === "publishing" && retry.attempts === 0) {
          const restored = await deps.planJobs.enqueue({
            userId,
            jobType: "generate_rolling_block",
            inputJson: retry.inputJson,
            idempotencyKey: retry.idempotencyKey,
          });
          if (restored.jobId !== retry.jobId) return stale;
          return { message: "已核对原任务，请稍后查询排课进度。", job: { job_id: retry.jobId, week_start: week } };
        }
        if (retry.status === "running" || retry.status === "queued")
          return { message: "原排课任务仍在进行中。", job: { job_id: retry.jobId, week_start: week } };
        if (
          retry.status !== "failed" ||
          retry.idempotencyKey.endsWith(":retry") ||
          ![
            ...TRANSIENT_FAILURES,
            "rolling_dependency_pending",
            "rolling_evidence_missing",
            "rolling_fixed_session_conflict",
            "rolling_state_changed",
          ].includes(retry.errorCode ?? "")
        )
          return attemptReply(deps, userId, retry, target, week, range, existing.message, day, asOf);
        if (retry.errorCode === "rolling_evidence_missing" || retry.errorCode === "rolling_fixed_session_conflict") {
          const message = await repairedEvidence(deps, userId, retry, asOf, scopedRequestOf(retry)!.scope, masterId);
          if (message) return { message };
        }
      }
    }
    Object.assign(binding, { masterId, masterRowId: active.planId, revision: active.revision });
    if (typeof active.content.end_date === "string" && active.content.end_date < week) {
      return { message: `当前计划在 ${active.content.end_date} 结束，未覆盖${target}。可以一起制定下一阶段的计划。` };
    }
    if (target === "本周" && day === addDays(monday, 6)) return { message: "今天是周日，本周没有可补排的日期。可以发送「帮我生成下周的课表」。" };
    if (await deps.weeklyPlans.getInjuryState(userId)) return { message: "当前处于伤病模式，已暂停常规排课。请先在「训练」中更新恢复状态。" };
    const weeklyRows = await deps.weeklyPlans.listWeeklyPlanWeeks(userId, masterId);
    const row = weeklyRows.find((w) => w.week_start === week);
    if (published || row) {
      const index = typeof active.content.start_date === "string" ? (weekIndexAt(active.content.start_date, week) ?? 0) : 0;
      if (row?.materialized && row.plan_id && row.master_plan_id === masterId && hasUsableRun(published, week, index)) return existing;
      return { message: "已有课表记录，但无法核实有效跑课或计划版本，请在「训练」里检查后再调整。" };
    }
    if (options.mode === "status") return { message: range + " 暂未查到有效课表。" };
    const facts = planFactsOf(active.content, masterId, active.planId, active.revision, weeklyRows);
    if (facts === null) return { message: `当前计划内容无法用于${target}排课，请重新启用赛季训练计划。` };
    const currentWeek = currentWeekOf(facts.planStartMonday, asOf);
    const window = computeRollingWindow({
      skeleton: facts.master.skeleton,
      planStartMonday: facts.planStartMonday,
      asOf,
      lastGeneratedWeek: facts.master.lastGeneratedWeek,
    });
    const notCovered = { message: `当前计划可续排的范围没有覆盖 ${range}，这次没有生成新课表。` };

    if (hasPublicationHole(weeklyRows, facts.planStartMonday, currentWeek + 1))
      return { message: notCovered.message + "已有周课表中间存在未核实的缺周，请先在「训练」里确认并调整。" };
    const requestedWeek = target === "本周" ? currentWeek : currentWeek + 1;
    const continuesBlock = window !== null && window.startWeek <= requestedWeek && requestedWeek <= window.endWeek;
    let idempotencyKey: string;
    let scope: RollingScope;
    let targetOnly = false;
    let originalBlock = false;
    if (target === "下周" && window?.mode === "boundary" && facts.master.skeleton.blocks.some((b) => b.end_week === currentWeek)) {
      const original = await deps.planJobs.findByKey?.(userId, blockKeyOf(userId, masterId, currentWeek, day));
      const request = original && scopedRequestOf(original);
      originalBlock =
        !!request &&
        request.master_plan_id === masterId &&
        request.scope.kind === "block" &&
        request.scope.day === day &&
        request.scope.master_row_id === active.planId &&
        request.scope.master_revision === active.revision &&
        request.scope.targets.length === 1 &&
        request.scope.targets[0] === monday;
    }
    if (originalBlock) {
      scope = RollingScopeSchema.parse(targetScopeOf({ facts, day, targetWeek: requestedWeek }));
      idempotencyKey = targetKeyOf(userId, masterId, active.revision, week, day);
      targetOnly = true;
    } else if (continuesBlock && window !== null) {
      scope = RollingScopeSchema.parse(blockScopeOf({ facts, origin: "chat", day, window }));
      idempotencyKey = blockKeyOf(userId, masterId, window.startWeek, day);
    } else if (target === "下周" && window !== null) {
      const crossBlock = crossBlockTarget(facts, window, currentWeek, weeklyRows, asOf);
      if (crossBlock === null) return notCovered;
      const blocked = await dependencyMessage(deps, { asOf, userId, masterId, day, facts, window, currentWeek, weeklyRows });
      if (blocked !== null) return blocked;
      scope = RollingScopeSchema.parse(targetScopeOf({ facts, day, targetWeek: crossBlock }));
      idempotencyKey = targetKeyOf(userId, masterId, active.revision, addDays(facts.planStartMonday, (crossBlock - 1) * 7), day);
      targetOnly = true;
    } else {
      return notCovered;
    }

    const submit = async (key: string): Promise<PlanJob> => {
      const receipt = await deps.planJobs.enqueue({
        userId,
        jobType: "generate_rolling_block",
        inputJson: JSON.stringify({ request_id: randomUUID(), master_plan_id: masterId, as_of: asOf, scope }),
        idempotencyKey: key,
      });
      const job = await deps.planJobs.get(userId, receipt.jobId);
      if (!job || job.userId !== userId || job.idempotencyKey !== key || job.jobType !== "generate_rolling_block")
        throw new Error("rolling job is missing after enqueue");
      const stored = RollingJobRequest.parse(JSON.parse(job.inputJson));
      if (
        stored.master_plan_id !== masterId ||
        stored.scope === undefined ||
        stored.scope.day !== day ||
        stored.scope.master_row_id !== active.planId ||
        stored.scope.master_revision !== active.revision ||
        stored.scope.kind !== scope.kind ||
        (key !== idempotencyKey && !isDeepStrictEqual(stored.scope, scope)) ||
        !stored.scope.targets.includes(week)
      ) {
        throw new Error("rolling job does not match the request");
      }
      return job;
    };

    if (retry && retry.idempotencyKey !== idempotencyKey) return stale;
    let job = retry ?? (await latestAttempt(deps.planJobs, userId, await submit(idempotencyKey), binding));
    if (!job) return stale;
    const existingRetry = job.idempotencyKey === `${idempotencyKey}:retry`;
    if (
      job.idempotencyKey === idempotencyKey &&
      job.status === "failed" &&
      job.errorCode !== null &&
      (TRANSIENT_FAILURES.has(job.errorCode) ||
        (job.errorCode === "rolling_dependency_pending" && weeklyRows.some((r) => r.week_start === monday && r.materialized)) ||
        (retry &&
          (job.errorCode === "rolling_evidence_missing" || job.errorCode === "rolling_fixed_session_conflict" || job.errorCode === "rolling_state_changed")))
    ) {
      const original = scopedRequestOf(job)!;
      scope = original.scope;
      job = await submit(`${idempotencyKey}:retry`);
    }
    binding.jobId = job.jobId;
    if (job.status === "failed" || job.status === "done") return attemptReply(deps, userId, job, target, week, range, existing.message, day, asOf);
    if (job.stage === "publishing" && job.status === "queued")
      return { message: "原排课任务正在等待队列确认，请稍后查询进度。", job: { job_id: job.jobId, week_start: week } };
    const lead = targetOnly
      ? "系统会衔接本周的实际训练，单独排下一周。"
      : target === "本周"
        ? "本周仅从明天起排课，若没有剩余跑课，将跳过本周。"
        : "系统会按当前计划整批排课。";
    const progress = existingRetry ? `${target}课表（${range}）还在排课。` : `已提交 ${range} 的排课请求。`;
    return { message: `${progress}${lead}完成后可在「训练」里查看。`, job: { job_id: job.jobId, week_start: week } };
  } catch (error) {
    logger.warn({ err: error, week }, "could not confirm weekly schedule generation");
    return { message: `暂时无法确认${target}排课状态，请稍后再试。` };
  }
}
