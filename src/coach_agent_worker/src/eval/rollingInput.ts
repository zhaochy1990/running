import { createHash, randomUUID } from "node:crypto";
import { fromStoredContent, type RunnerSnapshot, RunnerSnapshotSchema } from "@stride/coach-agent";
import {
  addDays,
  DanielsAuditSchema,
  GoalAssessmentSchema,
  LoadPlanSchema,
  type MasterPlan,
  MasterPlanAnchorSchema,
  MasterPlanGraphRequest,
  MasterPlanSchema,
  mondayOnOrBefore,
  PhaseDivisionIntentSchema,
  shanghaiDay,
  type WeeklyPlan,
  WeeklyPlanSchema,
} from "@stride/contract";
import { z } from "zod/v4";
import type { MasterKernelResult } from "../kernel/master/kernel.js";
import { assembleMasterPlanContent } from "../kernel/master/storedContent.js";

export const ROLLING_INPUT_SCHEMA_ID = "plan-eval-rolling-input/v1";

export const EVAL_SNAPSHOT_SCOPE = "plan-eval-snapshot";

const INSTANT = z.string().datetime({ offset: true });

export const RollingInputSchema = z.strictObject({
  schema: z.literal(ROLLING_INPUT_SCHEMA_ID),
  master_plan_id: z.uuid(),
  source: z.strictObject({ request_id: z.string().min(1), as_of: INSTANT }),
  availability: MasterPlanGraphRequest.shape.availability,
  policy: PhaseDivisionIntentSchema,
  skeleton: LoadPlanSchema,
  anchor: MasterPlanAnchorSchema,
  audit: DanielsAuditSchema,
  goal_assessment: GoalAssessmentSchema,
  warnings: z.array(z.string()),
});
export type RollingInput = z.infer<typeof RollingInputSchema>;

const MasterPlanArtifactEnvelopeSchema = z.object({
  type: z.literal("master_plan"),
  plan: MasterPlanSchema,
  weekly_docs: z.array(WeeklyPlanSchema),
});

const ROLLING_REQUIRED_FIELDS = [
  "rolling_input.policy",
  "rolling_input.skeleton",
  "rolling_input.anchor",
  "rolling_input.availability",
  "rolling_input.master_plan_id",
];

const CONTRACT_ISSUES_SHOWN = 5;

export class RollingInputError extends Error {
  constructor(
    readonly code: string,
    message: string,
    readonly fields: readonly string[] = [],
  ) {
    super(message);
    this.name = "RollingInputError";
  }
}

export function buildRollingInput(
  kernel: Pick<MasterKernelResult, "policy" | "skeleton" | "anchor" | "audit" | "goalAssessment" | "warnings">,
  request: MasterPlanGraphRequest,
  asOf: string,
  seasonId: string,
): RollingInput {
  return RollingInputSchema.parse({
    schema: ROLLING_INPUT_SCHEMA_ID,
    master_plan_id: seasonId,
    source: { request_id: request.request_id, as_of: asOf },
    availability: request.availability,
    policy: kernel.policy,
    skeleton: kernel.skeleton,
    anchor: kernel.anchor,
    audit: kernel.audit,
    goal_assessment: kernel.goalAssessment,
    warnings: kernel.warnings,
  });
}

interface MasterPlanArtifactSource {
  plan: MasterPlan;
  weeklyDocs: WeeklyPlan[];
  rollingInput: RollingInput;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function pathOf(path: readonly PropertyKey[]): string {
  let text = "";
  for (const segment of path) text += typeof segment === "number" ? `[${segment}]` : `${text ? "." : ""}${String(segment)}`;
  return text;
}

function contractError(code: string, subject: string, error: z.ZodError): RollingInputError {
  const fields = error.issues.map((issue) => `${subject}.${pathOf(issue.path)}`);
  const shown = error.issues
    .slice(0, CONTRACT_ISSUES_SHOWN)
    .map((issue) => `${subject}.${pathOf(issue.path)}: ${issue.message}`)
    .join("；");
  const remaining = error.issues.length > CONTRACT_ISSUES_SHOWN ? `；共 ${error.issues.length} 处` : "";
  return new RollingInputError(code, `${subject} 不符合契约：${shown}${remaining}`, fields);
}

function readRollingInput(artifact: { content: string; sha256: string }): MasterPlanArtifactSource {
  const actual = createHash("sha256").update(artifact.content).digest("hex");
  const registered = typeof artifact.sha256 === "string" ? artifact.sha256.trim().toLowerCase() : "";
  if (registered !== actual) {
    throw new RollingInputError(
      "artifact_sha256_mismatch",
      `Artifact 原文的 SHA-256 为 ${actual}，与登记值 ${JSON.stringify(artifact.sha256)} 不一致：请从 Artifact API 或任务报告重新读取，不要使用被改写或截断的副本`,
      ["sha256"],
    );
  }
  let raw: unknown;
  try {
    raw = JSON.parse(artifact.content);
  } catch (error) {
    throw new RollingInputError("artifact_invalid", `Artifact 不是合法 JSON：${error instanceof Error ? error.message : String(error)}`, ["content"]);
  }
  if (!isRecord(raw) || raw.type !== "master_plan") {
    throw new RollingInputError("artifact_invalid", `产物类型应为 master_plan，实际为 ${isRecord(raw) ? JSON.stringify(raw.type) : "非 JSON 对象"}`, ["type"]);
  }
  const envelope = MasterPlanArtifactEnvelopeSchema.safeParse(raw);
  if (!envelope.success) throw contractError("artifact_invalid", "Artifact", envelope.error);
  if (raw.rolling_input === undefined) {
    throw new RollingInputError(
      "rolling_input_missing",
      "缺少 rolling_input：该 Artifact 由不支持完整赛季产物的 Worker 版本生成，没有 policy、skeleton、anchor、availability 与测评赛季 ID；请用包含 plan-eval-rolling-input 契约的 Worker 重跑同一场景，生成新的执行项与 Artifact，原任务与原 Artifact 保留作血缘",
      ROLLING_REQUIRED_FIELDS,
    );
  }
  const version = isRecord(raw.rolling_input) ? raw.rolling_input.schema : undefined;
  if (version !== ROLLING_INPUT_SCHEMA_ID) {
    throw new RollingInputError(
      "rolling_input_version_unsupported",
      `rolling_input.schema 为 ${JSON.stringify(version) ?? "缺失"}，本工具只支持 ${JSON.stringify(ROLLING_INPUT_SCHEMA_ID)}`,
      ["rolling_input.schema"],
    );
  }
  const rollingInput = RollingInputSchema.safeParse(raw.rolling_input);
  if (!rollingInput.success) throw contractError("rolling_input_invalid", "rolling_input", rollingInput.error);
  return { plan: envelope.data.plan, weeklyDocs: envelope.data.weekly_docs, rollingInput: rollingInput.data };
}

export interface DeriveRollingSnapshotArgs {
  artifact: { id: string; content: string; sha256: string };
  request: unknown;
  snapshot: unknown;
  asOf: string;
  exportedAt: string;
  generationKind?: "rolling_continue" | "rolling_catch_up";
  expectedStartWeek?: number;
}

export function deriveRollingSnapshot(args: DeriveRollingSnapshotArgs): RunnerSnapshot {
  const { plan, weeklyDocs, rollingInput } = readRollingInput(args.artifact);
  const request = MasterPlanGraphRequest.safeParse(args.request);
  if (!request.success) throw contractError("execution_input_invalid", "request", request.error);
  const frozen = RunnerSnapshotSchema.safeParse(args.snapshot);
  if (!frozen.success) throw contractError("execution_input_invalid", "snapshot", frozen.error);
  const { expected_start_week: _sourceExpectation, records, provenance, ...sourceEnvelope } = frozen.data;
  if (sourceEnvelope.generation_kind !== "new_season") {
    throw new RollingInputError(
      "execution_input_invalid",
      `冻结快照 generation_kind 应为 new_season，实际为 ${sourceEnvelope.generation_kind}：完整赛季产物只能接续生成它的那次新建赛季执行`,
      ["generation_kind"],
    );
  }
  const raceTarget = records.race_target;
  if (raceTarget === null) {
    throw new RollingInputError("execution_input_invalid", "冻结快照缺少 records.race_target：新建赛季执行必须带比赛目标", ["records.race_target"]);
  }
  for (const [name, value] of [
    ["asOf", args.asOf],
    ["exportedAt", args.exportedAt],
  ] as const) {
    if (!INSTANT.safeParse(value).success) {
      throw new RollingInputError("execution_input_invalid", `${name} 须为带时区偏移的 ISO 8601 瞬时，实际为 ${JSON.stringify(value)}`, [name]);
    }
  }
  const cutoffDay = shanghaiDay(args.asOf);
  const { request_id: requestId, as_of: sourceAsOf } = rollingInput.source;
  if (requestId !== request.data.request_id || Date.parse(sourceAsOf) !== Date.parse(request.data.requested_as_of ?? sourceAsOf)) {
    throw new RollingInputError(
      "rolling_input_source_mismatch",
      `rolling_input.source（request_id=${requestId}，as_of=${sourceAsOf}）与冻结请求（request_id=${request.data.request_id}，requested_as_of=${request.data.requested_as_of ?? "未指定"}）不是同一次执行：请使用该执行项自己的 Artifact 与冻结输入`,
      ["rolling_input.source.request_id", "rolling_input.source.as_of"],
    );
  }
  if (Date.parse(args.asOf) < Date.parse(sourceAsOf)) {
    throw new RollingInputError("execution_input_invalid", `派生时点 ${args.asOf} 早于赛季生成时点 ${sourceAsOf}：不能在赛季生成之前接续`, ["asOf"]);
  }
  if (sourceEnvelope.as_of_day !== cutoffDay || (sourceEnvelope.as_of !== undefined && Date.parse(sourceEnvelope.as_of) !== Date.parse(args.asOf))) {
    throw new RollingInputError(
      "execution_input_invalid",
      `派生时点 ${args.asOf} 与快照截止日 ${sourceEnvelope.as_of_day} 不一致：请提供已冻结在滚动执行时点的快照，其记录须覆盖到该时点`,
      ["asOf", "snapshot.as_of_day"],
    );
  }
  if (plan.goal.distance !== raceTarget.race_distance) {
    throw new RollingInputError(
      "rolling_input_source_mismatch",
      `Artifact 的比赛目标为 ${plan.goal.distance}，冻结快照的 race_target 为 ${raceTarget.race_distance}：请使用同一次执行的 Artifact 与快照`,
      ["plan.goal.distance", "records.race_target.race_distance"],
    );
  }
  if (weeklyDocs.length === 0) {
    throw new RollingInputError("artifact_invalid", "Artifact 没有首批周课（weekly_docs 为空）：滚动接续需要已生成的周课确定赛季进度", ["weekly_docs"]);
  }
  if (mondayOnOrBefore(plan.start_date) !== plan.start_date) {
    throw new RollingInputError("artifact_invalid", `plan.start_date ${plan.start_date} 须为周一：赛季按周一起算`, ["plan.start_date"]);
  }
  weeklyDocs.forEach((doc, index) => {
    const expectedStart = addDays(plan.start_date, index * 7);
    const actualStart = doc.week_name.slice(0, 10);
    if (doc.week_index !== index + 1 || actualStart !== expectedStart) {
      throw new RollingInputError(
        "weekly_docs_mismatch_season",
        `weekly_docs[${index}]（week_index=${doc.week_index ?? "缺省"}，周起始日 ${actualStart}）与赛季第 ${index + 1} 周（${expectedStart} 起）不对应：周课须从赛季第 1 周起连续归属同一赛季`,
        [`weekly_docs[${index}].week_index`, `weekly_docs[${index}].week_name`],
      );
    }
  });
  if (cutoffDay < plan.start_date || cutoffDay > plan.end_date || cutoffDay >= plan.goal.race_date) {
    throw new RollingInputError(
      "derived_cutoff_outside_season",
      `派生时点 ${cutoffDay} 须在赛季 ${plan.start_date} 至 ${plan.end_date} 内且早于比赛日 ${plan.goal.race_date}：滚动接续要求赛季已开始且尚未结束`,
      ["asOf"],
    );
  }

  const seasonId = rollingInput.master_plan_id;
  const content = assembleMasterPlanContent(
    {
      plan,
      weeklyDocs,
      policy: rollingInput.policy,
      skeleton: rollingInput.skeleton,
      anchor: rollingInput.anchor,
      audit: rollingInput.audit,
      goalAssessment: rollingInput.goal_assessment,
      warnings: rollingInput.warnings,
    },
    raceTarget.goal_id,
    rollingInput.availability,
    { master_plan_id: seasonId },
  );
  content.effective_scope = EVAL_SNAPSHOT_SCOPE;
  try {
    fromStoredContent({ content, masterPlanId: seasonId, lastGeneratedWeek: weeklyDocs.length });
  } catch (error) {
    throw new RollingInputError("derived_content_invalid", `派生的赛季 content 未通过滚动存量契约：${error instanceof Error ? error.message : String(error)}`);
  }

  return RunnerSnapshotSchema.parse({
    ...sourceEnvelope,
    snapshot_id: randomUUID(),
    generation_kind: args.generationKind ?? "rolling_continue",
    as_of_day: cutoffDay,
    as_of: args.asOf,
    ...(args.expectedStartWeek === undefined ? {} : { expected_start_week: args.expectedStartWeek }),
    records: {
      ...records,
      active_master_plan: { planId: seasonId, revision: 1, status: "active", content },
      weekly_plan_weeks: weeklyDocs.map((doc) => ({ week_start: doc.week_name.slice(0, 10), master_plan_id: seasonId, revision: 1 })),
      weekly_plans: weeklyDocs.map((doc) => ({ week_start: doc.week_name.slice(0, 10), content: doc })),
    },
    provenance: {
      source: `${provenance.source}; rolling season derived from plan-eval artifact ${args.artifact.id} (sha256 ${args.artifact.sha256.trim().toLowerCase()})`,
      exported_at: args.exportedAt,
    },
  });
}
