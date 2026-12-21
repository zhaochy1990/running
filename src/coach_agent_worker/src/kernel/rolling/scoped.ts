import { type RollingOutcome, rollingMasterForDay } from "@stride/coach-agent";
import { getLogger } from "@stride/common";
import {
  addDays,
  ROLLING_SCOPE_VERSION,
  type RollingJobRequest,
  type RollingMasterInput,
  type RollingScope,
  shanghaiDay,
  type WeeklyPlan,
} from "@stride/contract";
import {
  type RollingPublishChannel,
  type RollingPublishInput,
  type RollingPublishOutcome,
  RollingPublishRejectedError,
  type WeeklyPlanAppliedWeek,
  type WeeklyPlanWeekRow,
} from "../../goClient/weeklyPlanClient.js";
import { ERROR_CODES, type HandlerResult, newPermanentError } from "../../job/errors.js";
import type { PlanJob } from "../../job/model.js";
import type { Heartbeat } from "../../job/ports.js";
import { type RollingHandlerDeps, STAGE_OUTPUT, STAGE_READING, StageHeartbeats } from "./handler.js";
import { observedRollingDeps, rollingMasterIdOf, rollingRunOf, storedRollingMaster } from "./runtime.js";

export interface RollingJobOwnership {
  get(jobId: string): Promise<PlanJob | null>;
}

type ScopedRollingRequest = RollingJobRequest & { scope: RollingScope };

interface ReceiptWeek {
  week_start: string;
  plan_id: string | null;
  revision: number;
  replaced?: boolean;
}

const logger = getLogger("plan-job/rolling-scoped");

function stateChanged(detail: string): never {
  throw newPermanentError(ERROR_CODES.ROLLING_STATE_CHANGED, new Error(detail));
}

function mondayOf(doc: WeeklyPlan): string {
  return doc.week_name.slice(0, 10);
}

function activeMondaysOf(rows: WeeklyPlanWeekRow[], mondays: readonly string[]): string[] {
  return mondays.filter((monday) => rows.some((row) => row.week_start === monday));
}

function sameMondays(left: readonly string[], right: readonly string[]): boolean {
  return left.length === right.length && left.every((monday, index) => monday === right[index]);
}

function readBackWeeks(rows: WeeklyPlanWeekRow[], mondays: readonly string[]): ReceiptWeek[] {
  return rows
    .filter((row) => mondays.includes(row.week_start))
    .map((row) => ({ week_start: row.week_start, plan_id: row.plan_id ?? null, revision: row.revision }))
    .sort((left, right) => left.week_start.localeCompare(right.week_start));
}

function resultOf(body: Record<string, unknown>): HandlerResult {
  return { result: JSON.stringify(body) };
}

function rejectInfeasible(outcome: RollingOutcome): void {
  if (outcome.decision !== "infeasible") return;
  const first = outcome.failedChecks[0]?.id ?? "";
  const detail = `${outcome.reason}；failedChecks=${JSON.stringify(outcome.failedChecks)}`;
  if (first === "context_unavailable") throw new Error(`rolling evidence is temporarily unavailable: ${detail}`);
  const code =
    first === "rolling_fixed_session_conflict"
      ? ERROR_CODES.ROLLING_FIXED_SESSION_CONFLICT
      : first === "rolling_dependency_pending"
        ? ERROR_CODES.ROLLING_DEPENDENCY_PENDING
        : ["rolling_evidence_missing", "no_current_capability_vdot", "phase_evidence_invalid"].includes(first)
          ? ERROR_CODES.ROLLING_EVIDENCE_MISSING
          : ["rolling_day_changed", "rolling_scope_violation"].includes(first)
            ? ERROR_CODES.ROLLING_STATE_CHANGED
            : ERROR_CODES.ROLLING_SCHEDULE_CONFLICT;
  throw newPermanentError(code, new Error(detail));
}

async function readActiveMaster(deps: RollingHandlerDeps, userId: string, day: string, expectedMasterPlanId: string | undefined, start?: string) {
  const active = await rollingMasterForDay(deps.masterPlans, userId, day, start);
  if (active === null) {
    throw newPermanentError("kernel_rolling_no_master_plan", new Error(`user ${userId} has no master plan covering ${day}`));
  }
  if (active.status !== "active") {
    throw newPermanentError(
      "kernel_rolling_master_plan_not_active",
      new Error(`master plan ${active.planId} is ${active.status}, rolling needs the active plan`),
    );
  }
  const rollingMasterId = rollingMasterIdOf(active.content, active.planId);
  if (expectedMasterPlanId !== rollingMasterId) {
    throw newPermanentError(
      "kernel_rolling_master_plan_mismatch",
      new Error(`request expects master plan ${expectedMasterPlanId} but the active plan is ${active.planId}`),
    );
  }
  return { active, rollingMasterId };
}

function publishableDocsOf(docs: WeeklyPlan[], scope: RollingScope, fixedWeeks: readonly string[]): WeeklyPlan[] {
  const publishable = new Map<string, WeeklyPlan>();
  for (const doc of docs) {
    const monday = mondayOf(doc);
    if (fixedWeeks.includes(monday) || !scope.targets.includes(monday)) continue;
    const lastDay = addDays(monday, 6);
    const inside = doc.sessions.every((session) => session.date >= scope.earliest_date && session.date >= monday && session.date <= lastDay);
    if (!inside || !doc.sessions.some((session) => session.kind === "run")) {
      stateChanged(`week ${monday} carries sessions outside its authorized dates`);
    }
    publishable.set(monday, doc);
  }
  const mandatory = scope.targets.filter((monday) => !scope.omittable.includes(monday) && !fixedWeeks.includes(monday));
  const missing = mandatory.filter((monday) => !publishable.has(monday));
  if (missing.length > 0) {
    throw newPermanentError(ERROR_CODES.ROLLING_SCHEDULE_CONFLICT, new Error(`no publishable schedule for mandatory week ${missing.join(",")}`));
  }
  return [...publishable.entries()].sort(([left], [right]) => left.localeCompare(right)).map(([, doc]) => doc);
}

function boundaryExpectations(rows: WeeklyPlanWeekRow[], docs: WeeklyPlan[], scope: RollingScope): RollingPublishInput["boundary"] {
  const firstMonday = docs.map(mondayOf).sort()[0];
  if (firstMonday === undefined) return [];
  return [...new Set([addDays(firstMonday, -7), ...activeMondaysOf(rows, scope.targets)])].flatMap((monday) => {
    const row = rows.find((candidate) => candidate.week_start === monday);
    if (row === undefined) return [{ week_start: monday, plan_id: "", revision: 0 }];
    const planId = row.plan_id;
    return typeof planId === "string" && planId !== "" ? [{ week_start: monday, plan_id: planId, revision: row.revision }] : [];
  });
}

function noOpBody(masterPlanId: string, scope: RollingScope, reason: string, weeks: ReceiptWeek[]): Record<string, unknown> {
  return {
    decision: "no_op",
    master_plan_id: masterPlanId,
    master_revision: scope.master_revision,
    scope_version: ROLLING_SCOPE_VERSION,
    reason,
    weekly_weeks: weeks,
  };
}

function completedBody(
  masterPlanId: string,
  scope: RollingScope,
  outcome: Extract<RollingOutcome, { decision: "completed" }>,
  weeks: ReceiptWeek[],
  verified: boolean,
): Record<string, unknown> {
  return {
    decision: "completed",
    master_plan_id: masterPlanId,
    master_revision: scope.master_revision,
    scope_version: ROLLING_SCOPE_VERSION,
    window: { start_week: outcome.window.startWeek, end_week: outcome.window.endWeek, mode: outcome.window.mode },
    reason: outcome.window.reason,
    weekly_weeks: weeks.map((week) => ({ week_start: week.week_start, plan_id: week.plan_id, revision: week.revision, replaced: week.replaced ?? false })),
    ...(outcome.omittedWeeks !== undefined ? { omitted_weeks: outcome.omittedWeeks } : {}),
    publish_verified: verified,
    audit_summary: outcome.audit.summary,
    source: outcome.scheduled.source,
    generated_by: "plan-job",
  };
}

async function expireAcrossDays(publish: RollingPublishChannel, request: ScopedRollingRequest, userId: string, today: string): Promise<HandlerResult> {
  const { scope } = request;
  if (request.master_plan_id === undefined) {
    stateChanged("a scoped request must name its master plan to be read back after the frozen day");
  }
  const rows = await publish.listWeeklyPlanWeeks(userId, request.master_plan_id);
  const missing = scope.targets.filter((monday) => !rows.some((row) => row.week_start === monday));
  if (missing.length === 0) {
    return resultOf(noOpBody(request.master_plan_id, scope, `任务冻结于 ${scope.day}，执行于 ${today}，目标周已生效`, readBackWeeks(rows, scope.targets)));
  }
  return stateChanged(`the request was frozen on ${scope.day} and expired on ${today} without publishing ${missing.join(",")}`);
}

async function ownsJob(deps: RollingHandlerDeps, job: PlanJob): Promise<boolean> {
  if (deps.jobs === undefined) return true;
  const current = await deps.jobs.get(job.jobId).catch(() => null);
  return current !== null && current.status === "running" && current.attempts === job.attempts;
}

function rejectedPublish(job: PlanJob, error: RollingPublishRejectedError, owned: boolean): HandlerResult {
  if (error.code === "rolling_job_mismatch" && !owned) return { result: "", abandoned: true };
  const code = error.code === "rolling_guard_unsupported" ? ERROR_CODES.ROLLING_PUBLISH_UNSUPPORTED : ERROR_CODES.ROLLING_STATE_CHANGED;
  throw newPermanentError(code, new Error(`${error.code} while publishing job ${job.jobId}`));
}

function receiptMatchesRows(receipt: WeeklyPlanAppliedWeek[], docs: WeeklyPlan[], rows: WeeklyPlanWeekRow[]): boolean {
  return (
    receipt.length === docs.length &&
    docs.every((doc) => receipt.some((w) => w.week_start === mondayOf(doc) && w.plan_id && w.revision > 0 && !w.replaced)) &&
    receipt.every((week) =>
      rows.some((row) => row.week_start === week.week_start && row.revision === week.revision && row.plan_id === week.plan_id && row.materialized !== false),
    )
  );
}

export async function runScopedRollingJob(
  deps: RollingHandlerDeps,
  request: ScopedRollingRequest,
  job: PlanJob,
  hb: Heartbeat,
  now: () => Date,
  retryOnConflict = true,
): Promise<HandlerResult> {
  const { scope } = request;
  const publish = deps.publish;
  if (publish === undefined) {
    throw newPermanentError(ERROR_CODES.ROLLING_PUBLISH_UNSUPPORTED, new Error("the insert-only rolling publish channel is not wired"));
  }
  const serviceDay = () => shanghaiDay(now().toISOString());
  if (serviceDay() !== scope.day) return expireAcrossDays(publish, request, job.userId, serviceDay());

  const stages = new StageHeartbeats(hb);
  await stages.report(STAGE_READING);
  const { active, rollingMasterId } = await readActiveMaster(
    deps,
    job.userId,
    scope.day,
    request.master_plan_id,
    scope.start_week === 1 ? scope.week_starts[0] : undefined,
  );
  if (active.planId !== scope.master_row_id || active.revision !== scope.master_revision) {
    stateChanged(`master plan revision is ${active.revision}, the request was frozen at ${scope.master_revision}`);
  }

  const prior = scope.start_week === 1 && scope.day < scope.week_starts[0]! ? addDays(scope.week_starts[0]!, -7) : undefined;
  const readRows = () => publish.listWeeklyPlanWeeks(job.userId, rollingMasterId, prior);
  const readInputs = () => publish.rollingInputs(job.userId, rollingMasterId, job.jobId, scope);
  const expectedInputs = await readInputs();
  const rowsBefore = await readRows();
  if (rowsBefore.some((r) => r.broken_predecessor && r.master_plan_id === rollingMasterId && r.week_start <= scope.day))
    stateChanged("catch-up predecessor changed");
  if (
    rowsBefore.some(
      (r) =>
        (!r.materialized || !r.plan_id || (r.week_start !== prior && r.master_plan_id !== rollingMasterId)) &&
        (scope.targets.includes(r.week_start) || (r.week_start <= scope.day && addDays(r.week_start, 6) >= scope.day)),
    )
  )
    stateChanged("the materialized calendar differs from the active weekly plan");
  if (!expectedInputs) {
    throw newPermanentError(ERROR_CODES.ROLLING_PUBLISH_UNSUPPORTED, new Error("the plan store does not advertise insert-only rolling publish"));
  }
  let master: RollingMasterInput;
  try {
    master = storedRollingMaster(
      active,
      rollingMasterId,
      rowsBefore.map((row) => row.week_start),
    );
  } catch (error) {
    throw newPermanentError("kernel_rolling_content_invalid", error);
  }

  const run = rollingRunOf(deps);
  const rollingDeps = observedRollingDeps(deps, stages, job.userId, true);
  const fixedWeeks = activeMondaysOf(rowsBefore, scope.targets);
  const rowsAtGeneration = rowsBefore;
  const historicalWeeks = rowsBefore.flatMap((row) => {
    if (
      !row.materialized ||
      row.revision !== 1 ||
      row.master_plan_id !== rollingMasterId ||
      !row.created_at ||
      !active.createdAt ||
      row.week_start >= scope.day
    )
      return [];
    const since = Date.parse(row.created_at);
    return since >= active.createdAt.getTime() ? [{ monday: row.week_start, since }] : [];
  });
  const projectionScope = {
    ...(active.createdAt ? { activeSince: active.createdAt.getTime() } : {}),
    ...(rowsBefore.some((r) => r.week_start <= scope.day && addDays(r.week_start, 6) >= scope.day) ? { currentPublished: true } : {}),
    ...(historicalWeeks.length ? { historicalWeeks } : {}),
    kind: scope.kind,
    day: scope.day,
    earliestDate: scope.earliest_date,
    ...(scope.origin === "scan" && scope.earliest_date === scope.day ? { scan: true } : {}),
    weekStarts: scope.week_starts,
    targets: scope.targets,
    omittable: scope.omittable,
    fixedWeeks,
  };
  const outcome = await run(rollingDeps, { userId: job.userId, master, asOf: now().toISOString(), scope: projectionScope });
  const rowsNow = await readRows();
  if (!sameMondays(activeMondaysOf(rowsNow, scope.targets), fixedWeeks) || (await readInputs()) !== expectedInputs) {
    if (retryOnConflict && serviceDay() === scope.day) return runScopedRollingJob(deps, request, job, hb, now, false);
    stateChanged("published weeks or training inputs kept changing during this run");
  }
  rejectInfeasible(outcome);

  const openMondays = scope.targets.filter((monday) => !fixedWeeks.includes(monday));
  if (outcome.decision === "no_op") return resultOf(noOpBody(rollingMasterId, scope, outcome.reason, readBackWeeks(rowsAtGeneration, scope.targets)));
  if (outcome.decision !== "completed") return stateChanged(`projection did not produce a schedule: ${outcome.reason}`);
  const docs = publishableDocsOf(outcome.weeklyDocs, scope, fixedWeeks);
  if (docs.length === 0) return resultOf(noOpBody(rollingMasterId, scope, "冻结范围内没有需要发布的周", readBackWeeks(rowsAtGeneration, scope.targets)));
  if (serviceDay() !== scope.day) stateChanged(`the Shanghai day became ${serviceDay()} before publication`);

  await stages.report(STAGE_OUTPUT);
  let published: RollingPublishOutcome;
  try {
    published = await publish.publishRollingWeeks(job.userId, {
      masterPlanId: rollingMasterId,
      jobId: job.jobId,
      claimAttempt: job.attempts,
      expectedDay: scope.day,
      expectedInputs,
      ...(outcome.fixedWorkoutIds ? { fixedWorkoutIds: outcome.fixedWorkoutIds } : {}),
      ...(outcome.omittedWeeks?.[0] ? { omittedWeek: outcome.omittedWeeks[0] } : {}),
      expectedMasterRevision: scope.master_revision,
      boundary: boundaryExpectations(rowsAtGeneration, docs, scope),
      weeks: docs,
    });
  } catch (error) {
    if (!(error instanceof RollingPublishRejectedError)) {
      if (!(await ownsJob(deps, job))) return { result: "", abandoned: true };
      const found = await readRows().catch(() => null);
      if (!found || !docs.every((doc) => found.some((r) => r.week_start === mondayOf(doc) && r.plan_id && r.materialized === true)))
        stateChanged("rolling publish acknowledgement lost; check the stored calendar");
      return resultOf(noOpBody(rollingMasterId, scope, "写入回执未确认，已回读现有课表。", readBackWeeks(found, openMondays)));
    }
    const owned = await ownsJob(deps, job);
    if (error.code === "rolling_state_changed" && owned && retryOnConflict && serviceDay() === scope.day) {
      logger.warn({ jobId: job.jobId }, "rolling publish met a changed plan state; recomputing once on the same day and scope");
      return runScopedRollingJob(deps, request, job, hb, now, false);
    }
    return rejectedPublish(job, error, owned);
  }

  const rowsFinal = await readRows().catch(() => stateChanged("rolling publish result cannot be read back"));
  const mandatory = openMondays.filter((monday) => !scope.omittable.includes(monday));
  const missing = mandatory.filter((monday) => !rowsFinal.some((row) => row.week_start === monday));
  if (published.kind === "exists" && missing.length) {
    const confirmed = openMondays.filter((day) =>
      rowsFinal.some((r) => r.week_start === day && r.plan_id && r.master_plan_id === rollingMasterId && r.materialized === true),
    );
    if (confirmed.length && !sameMondays(confirmed, openMondays.slice(0, confirmed.length)))
      return resultOf(noOpBody(rollingMasterId, scope, "并发任务已排后续周，不回填断档", readBackWeeks(rowsFinal, confirmed)));
    if (confirmed.length && retryOnConflict && serviceDay() === scope.day && (await ownsJob(deps, job)))
      return runScopedRollingJob(deps, request, job, hb, now, false);
  }
  if (missing.length > 0) stateChanged(`mandatory weeks are still unpublished after the write: ${missing.join(",")}`);
  const finalWeeks = readBackWeeks(rowsFinal, openMondays);
  if (published.kind === "exists") return resultOf(noOpBody(rollingMasterId, scope, "目标周已由并发任务发布", finalWeeks));
  if (published.kind === "unverified") return resultOf(completedBody(rollingMasterId, scope, outcome, finalWeeks, false));
  if (!receiptMatchesRows(published.weeks, docs, rowsFinal)) {
    stateChanged("the publish receipt does not match the stored weeks");
  }
  return resultOf(completedBody(rollingMasterId, scope, outcome, published.weeks, true));
}
