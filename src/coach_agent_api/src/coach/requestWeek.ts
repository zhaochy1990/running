import { randomUUID } from "node:crypto";
import {
  cannotCompleteWeek,
  computeRollingWindow,
  currentWeekOf,
  fromStoredContent,
  type RollingFacts,
  type RollingWindow,
  residualDays,
  schedulingAvailabilityOf,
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
import type { PlanJobKeyLookup, PlanJobsService } from "../routes/planJobs.js";
import { hasUsableRun, resolveRollingWeek, scopedRequestOf } from "./rollingAttribution.js";
import { blockKeyOf, blockScopeOf, hasPublicationHole, type ScopePlanFacts, targetKeyOf, targetScopeOf } from "./rollingScope.js";
import type { CoachToolGateway } from "./toolGateway.js";

const logger = getLogger("coachApi:requestWeek");

interface WeekDeps {
  latestCompute?: (userId: string, asOf: string) => Promise<"zero" | "running" | null>;
  loadFacts?: (userId: string, start: string, end: string) => Promise<RollingFacts>;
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

async function finishedReply(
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
  if (resolution.binding.state === "delivered") return { message: `${target}课表已生成（${range}）。可以在「训练」里查看。` };
  if (resolution.binding.state === "available") return { message: existingMessage };
  if (job.status === "failed")
    return {
      message: `${target}课表没有生成。${resolution.binding.missing_day ? resolution.binding.missing_day + " 的负荷待核实。" : ""}${job.errorCode === "rolling_evidence_missing" ? await evidenceHint(deps, userId, resolution.binding.missing_day, asOf) : failureMessageOf(job.errorCode)}`,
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
    const days = residualDays(currentMonday, args.day, schedulingAvailabilityOf(plan.availability.detail).availableWeekdays);
    if (
      facts.pmc &&
      plan.skeleton.weeks[args.currentWeek - 1]?.role !== "race" &&
      cannotCompleteWeek(facts.runs, days, plan.availability.weeklyRunDaysMax, 0, true, args.day)
    )
      return null;
  }
  return { message: `本周（${rangeOf(currentMonday)}）的排课进行中，完成后可再请求下周。` };
}

interface WeekEvaluation {
  message: string;
  job?: { job_id: string; week_start: string };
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
  const bound = options.mode !== "generate" && options.binding?.target === target ? options.binding : undefined;
  const binding: WeekRequestBinding = bound ? { ...bound } : { target, day, weekStart: week };
  const reply = await evaluateWeekRequest(deps, userId, day, target, now, options, binding);
  if (shanghaiDay(now().toISOString()) !== day) return reply;

  const jobId = reply.job?.job_id ?? bound?.jobId;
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
    if (options.mode === "status") {
      const bound = options.binding;
      const job = bound?.jobId === undefined || bound.target !== target || bound.weekStart !== week ? null : await deps.planJobs.get(userId, bound.jobId);
      if (job !== null && job.jobType === "generate_rolling_block") {
        if (!scopedRequestOf(job)?.scope.targets.includes(week)) return { message: FAILURE_HINTS.rolling_state_changed! };
        if (job.status === "queued" || job.status === "running") {
          const resolution = await resolveRollingWeek(deps, userId, job, week, day);
          if (resolution.kind !== "binding" || resolution.binding.state !== "pending") return { message: FAILURE_HINTS.rolling_state_changed! };
          return { message: `${target}课表（${range}）还在排课，完成后可在「训练」里查看。`, job: { job_id: job.jobId, week_start: week } };
        }

        return finishedReply(deps, userId, job, target, week, range, existing.message, day, asOf);
      }
    }
    const published = await deps.gateway.getWeeklyPlan(userId, weekFolder(week));
    const active = await deps.gateway.getMasterPlanMetadataForDate(userId, day);
    if (active?.status !== "active") return { message: `目前没有覆盖本周的激活计划。请先启用赛季训练计划，再生成${target}课表。` };
    const masterId = rollingMasterIdOf(active.content, active.planId);
    const stale = { message: FAILURE_HINTS.rolling_state_changed! };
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
        retry = binding.jobId ? await deps.planJobs.get(userId, binding.jobId) : null;
        const prior = retry && scopedRequestOf(retry);
        if (
          !retry ||
          !prior ||
          prior.scope.day !== day ||
          !prior.scope.targets.includes(week) ||
          prior.master_plan_id !== masterId ||
          prior.scope.master_row_id !== active.planId ||
          prior.scope.master_revision !== active.revision ||
          !retry.idempotencyKey
        )
          return stale;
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
        if (retry.status === "failed" && retry.errorCode === "rolling_evidence_missing") {
          const missing = retry.errorMessage?.match(/rolling_evidence_missing：(\d{4}-\d{2}-\d{2}) /)?.[1];
          const raw = missing && deps.loadFacts ? await deps.loadFacts(userId, addDays(monday, -28), day) : null;
          const newer = (t?: Date) => !!t && t > retry!.updatedAt && t.getTime() <= Date.parse(asOf);
          if (
            !raw ||
            !verifyRollingFacts(raw, asOf).pmc ||
            !(
              raw.loads.some((l) => l.date === missing && newer(l.computedAt)) ||
              raw.activities.some((a) => a.shanghaiDay === missing && (newer(a.computedAt) || newer(a.syncedAt)))
            )
          )
            return { message: await evidenceHint(deps, userId, missing, asOf, raw ?? undefined) };
        }
        if (retry.status === "running" || retry.status === "queued")
          return { message: "原排课任务仍在进行中。", job: { job_id: retry.jobId, week_start: week } };
        if (
          retry.status !== "failed" ||
          retry.idempotencyKey.endsWith(":retry") ||
          ![...TRANSIENT_FAILURES, "rolling_dependency_pending", "rolling_evidence_missing"].includes(retry.errorCode ?? "")
        )
          return finishedReply(deps, userId, retry, target, week, range, existing.message, day, asOf);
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

    if (hasPublicationHole(weeklyRows, facts.planStartMonday, currentWeek + 1)) return notCovered;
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
      if (!job || job.jobType !== "generate_rolling_block") throw new Error("rolling job is missing after enqueue");
      const stored = RollingJobRequest.parse(JSON.parse(job.inputJson));
      if (
        stored.master_plan_id !== masterId ||
        stored.scope === undefined ||
        stored.scope.day !== day ||
        stored.scope.master_row_id !== active.planId ||
        stored.scope.master_revision !== active.revision ||
        stored.scope.kind !== scope.kind ||
        !stored.scope.targets.includes(week)
      ) {
        throw new Error("rolling job does not match the request");
      }
      return job;
    };

    if (retry && retry.idempotencyKey !== idempotencyKey) return stale;
    let job = retry ?? (await submit(idempotencyKey));
    if (
      job.status === "failed" &&
      job.errorCode !== null &&
      (TRANSIENT_FAILURES.has(job.errorCode) ||
        (job.errorCode === "rolling_dependency_pending" && weeklyRows.some((r) => r.week_start === monday && r.materialized)) ||
        (retry && job.errorCode === "rolling_evidence_missing"))
    ) {
      const original = scopedRequestOf(job)!;
      scope = original.scope;
      job = await submit(`${idempotencyKey}:retry`);
    }
    binding.jobId = job.jobId;
    if (job.status === "failed" || job.status === "done") return finishedReply(deps, userId, job, target, week, range, existing.message, day, asOf);
    if (job.stage === "publishing" && job.status === "queued")
      return { message: "原排课任务正在等待队列确认，请稍后查询进度。", job: { job_id: job.jobId, week_start: week } };
    const lead = targetOnly
      ? "系统会衔接本周的实际训练，单独排下一周。"
      : target === "本周"
        ? "本周仅从明天起排课，若没有剩余跑课，将跳过本周。"
        : "系统会按当前计划整批排课。";
    return { message: `已提交 ${range} 的排课请求。${lead}完成后可在「训练」里查看。`, job: { job_id: job.jobId, week_start: week } };
  } catch (error) {
    logger.warn({ err: error, week }, "could not confirm weekly schedule generation");
    return { message: `暂时无法确认${target}排课状态，请稍后再试。` };
  }
}
