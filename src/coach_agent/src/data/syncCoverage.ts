import type { SyncCoverage, SyncReadiness, SyncStageCoverage, SyncStageGap } from "./dataProvider.js";

export interface SyncPipelineSnapshot {
  initial_run_id: string;
  provider: string;
  binding_revision: number;
  anchor_day: string;
  state: string;
  backfill_running: number | boolean;
  last_error: string | null;
  updated_at: Date | string;
}

/** onboarding_sync_stage_coverage 一行。 */
export interface SyncStageCoverageRow {
  stage: string;
  status: string;
  target_from: string;
  target_to: string;
  scanned_from: string | null;
  scanned_to: string | null;
  observed_from: string | null;
  observed_to: string | null;
  gaps_json: string | null;
  last_error: string | null;
}

export interface SyncPipelineStepRow {
  name: string;
  status: string;
  outcome?: string | undefined;
  retry_generation?: number | undefined;
  error_code?: string | undefined;
  error_message?: string | undefined;
}

/** onboarding_recent_analysis 一行。 */
export interface SyncRecentAnalysisRow {
  as_of_day: string;
  status: string;
  stale: number | boolean;
  domains_json: string | null;
  coverage_from: string | null;
  coverage_to: string | null;
  input_fingerprint: string;
  computed_at: Date | string;
}

const truthy = (v: number | boolean | null | undefined): boolean => v === 1 || v === true;

function parseGaps(raw: string | null): SyncStageGap[] {
  if (!raw) return [];
  try {
    const parsed: unknown = JSON.parse(raw);
    if (!Array.isArray(parsed)) return [];
    return parsed.filter(
      (g): g is SyncStageGap =>
        typeof g === "object" && g !== null && typeof (g as SyncStageGap).from === "string" && typeof (g as SyncStageGap).to === "string",
    );
  } catch {
    return [];
  }
}

function parseDomains(raw: string | null): Record<string, { status: string; reason?: string }> {
  if (!raw) return {};
  try {
    const parsed: unknown = JSON.parse(raw);
    if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) return {};
    const out: Record<string, { status: string; reason?: string }> = {};
    for (const [domain, value] of Object.entries(parsed as Record<string, unknown>)) {
      if (typeof value !== "object" || value === null) continue;
      const entry = value as { status?: unknown; reason?: unknown };
      if (typeof entry.status !== "string") continue;
      out[domain] = typeof entry.reason === "string" ? { status: entry.status, reason: entry.reason } : { status: entry.status };
    }
    return out;
  } catch {
    return {};
  }
}

function stageReadiness(stage: Pick<SyncStageCoverage, "status" | "observedFrom" | "observedTo" | "targetFrom" | "targetTo" | "gaps">): SyncReadiness {
  switch (stage.status) {
    case "completed":
      if (stage.gaps.length > 0) return "ready_with_gaps";
      if (stage.observedFrom == null || stage.observedTo == null) return "running";
      if (stage.observedFrom > stage.targetFrom || stage.observedTo < stage.targetTo) return "running";
      return "ready";
    case "completed_with_gaps":
      return "ready_with_gaps";
    case "failed":
      return "failed";
    case "running":
      return "running";
    default:
      return "pending"; // pending
  }
}

function analysisRowLevel(row: Pick<SyncRecentAnalysisRow, "status">): SyncReadiness {
  switch (row.status) {
    case "ready":
      return "ready";
    case "partial":
      return "partial";
    case "unavailable":
      return "unavailable";
    default:
      return "pending";
  }
}

/** analysisReadiness 的 Go 镜像：就绪级别显式来自已发布结果行，刷新中不收回已发布结论。 */
export function analysisReadiness(
  row: Pick<SyncStageCoverageRow, "status">,
  stepFailed: boolean,
  analysisRow: Pick<SyncRecentAnalysisRow, "status"> | null,
): SyncReadiness {
  if (stepFailed) return "failed";
  // 刷新进行中（coverage 回到 pending/running）不收回已发布结果：级别保持，详情带 stale/refreshing。
  if (analysisRow != null && (row.status === "pending" || row.status === "running")) {
    return analysisRowLevel(analysisRow);
  }
  switch (row.status) {
    case "pending":
      return "pending";
    case "running":
      return "running";
    case "failed":
      return "failed";
    case "completed":
    case "completed_with_gaps":
      if (analysisRow == null) return "pending"; // job 终态但发布行未落地：显式不算 ready
      return analysisRowLevel(analysisRow);
    default:
      return "pending";
  }
}

export function deriveSyncCoverage(
  pipeline: SyncPipelineSnapshot,
  coverageRows: SyncStageCoverageRow[],
  steps: SyncPipelineStepRow[],
  analysisRow: SyncRecentAnalysisRow | null,
  historical?: { readiness: SyncReadiness; recentEvidence?: { activities: number; loads: number; zones: number; ability: boolean } },
): SyncCoverage {
  const stepByStage = new Map(steps.map((step) => [step.name, step]));
  const stages: SyncStageCoverage[] = [];
  const readiness = {
    shellReady: true,
    recentData: "pending" as SyncReadiness,
    recentAnalysis: "not_started" as SyncReadiness,
    extendedData: "not_started" as SyncReadiness,
    historicalData: "not_started" as SyncReadiness,
    historicalAnalysis: "not_started" as SyncReadiness,
    auxiliary: "not_started" as SyncReadiness,
  };
  let recentAnalysisDetail: SyncCoverage["recentAnalysisDetail"] = null;
  for (const cov of coverageRows) {
    const step = stepByStage.get(cov.stage);
    const failed = step?.status === "failed";
    const stage: SyncStageCoverage = {
      stage: cov.stage,
      status: failed ? "failed" : cov.status,
      readiness: "pending",
      targetFrom: cov.target_from,
      targetTo: cov.target_to,
      scannedFrom: cov.scanned_from,
      scannedTo: cov.scanned_to,
      observedFrom: cov.observed_from,
      observedTo: cov.observed_to,
      gaps: parseGaps(cov.gaps_json),
      error: (failed && step.error_message) || cov.last_error,
    };
    switch (cov.stage) {
      case "recent_raw":
        stage.readiness = stageReadiness(stage);
        readiness.recentData = stage.readiness;
        break;
      case "recent_analysis": {
        stage.readiness = analysisReadiness(cov, failed, analysisRow);
        readiness.recentAnalysis = stage.readiness;
        if (analysisRow != null) {
          recentAnalysisDetail = {
            asOfDay: analysisRow.as_of_day,
            status: analysisRow.status,
            stale: truthy(analysisRow.stale),
            refreshing: step?.status === "running" || cov.status === "running" || (truthy(analysisRow.stale) && truthy(pipeline.backfill_running)),
            domains: parseDomains(analysisRow.domains_json),
            coverageFrom: analysisRow.coverage_from,
            coverageTo: analysisRow.coverage_to,
            inputFingerprint: analysisRow.input_fingerprint,
            computedAt: new Date(analysisRow.computed_at),
          };
        }
        break;
      }
      case "extended_raw":
        stage.readiness = stageReadiness(stage);
        readiness.extendedData = stage.readiness;
        if (readiness.historicalData === "not_started") readiness.historicalData = stage.readiness;
        break;
      case "historical_raw":
        stage.readiness = stageReadiness(stage);
        readiness.historicalData = stage.readiness;
        break;
      default:
        stage.readiness = stageReadiness(stage);
    }
    stages.push(stage);
  }
  const auxiliary = ["race_detection", "route_shapes"].map((name) => stepByStage.get(name));
  const settled = pipeline.state === "completed" || pipeline.state === "completed_with_gaps";
  const retryingAuxiliary = auxiliary.some((step) => (step?.status === "queued" || step?.status === "running") && (step.retry_generation ?? 0) > 0);
  if (auxiliary.some((step) => step?.status === "failed")) readiness.auxiliary = "failed";
  else if (auxiliary.some((step) => step?.status === "running")) readiness.auxiliary = "running";
  else if (auxiliary.every((step) => step?.status === "done")) {
    readiness.auxiliary = auxiliary.some((step) => step?.outcome === "completed_with_gaps") ? "ready_with_gaps" : "ready";
  }
  let historicalAnalysisReason: string | undefined;
  for (const name of ["historical_calibration", "historical_metrics"]) {
    const step = stepByStage.get(name);
    if (step?.outcome === "skipped") {
      readiness.historicalAnalysis = "not_started";
      historicalAnalysisReason = undefined;
    } else if (step?.status === "failed") {
      readiness.historicalAnalysis = "failed";
      historicalAnalysisReason = step.error_code;
    } else if (step?.status === "running") {
      readiness.historicalAnalysis = "running";
    } else if (name === "historical_metrics" && step?.status === "done" && historical) {
      readiness.historicalAnalysis = historical.readiness;
    }
  }
  if (historical?.recentEvidence && recentAnalysisDetail) {
    const evidence = historical.recentEvidence;
    const counts = [
      ["load", evidence.loads, evidence.activities],
      ["zones", evidence.zones, evidence.activities],
      ["ability", Number(evidence.ability), 1],
    ] as const;
    for (const [domain, available, total] of counts) {
      if (recentAnalysisDetail.domains[domain]?.reason !== "historical_calibration_missing") continue;
      recentAnalysisDetail.domains[domain] =
        available === 0
          ? { status: "unavailable", reason: "no_published_evidence" }
          : available < total
            ? { status: "partial", reason: "historical_recompute_coverage_gap" }
            : { status: "ready" };
    }
    const domains = Object.values(recentAnalysisDetail.domains);
    const allReady = domains.every((domain) => domain.status === "ready");
    const anyUsable = domains.some((domain) => domain.status === "ready" || domain.status === "partial");
    recentAnalysisDetail.status = allReady ? "ready" : anyUsable ? "partial" : "unavailable";
    if (readiness.recentAnalysis !== "failed" && readiness.recentAnalysis !== "not_started") {
      readiness.recentAnalysis = recentAnalysisDetail.status as SyncReadiness;
      const stage = stages.find((stage) => stage.stage === "recent_analysis");
      if (stage) stage.readiness = readiness.recentAnalysis;
    }
  }
  return {
    sessionId: pipeline.initial_run_id,
    state: settled && retryingAuxiliary ? "running" : pipeline.state,
    provider: pipeline.provider,
    bindingRevision: Number(pipeline.binding_revision),
    anchorDay: pipeline.anchor_day,
    error: pipeline.last_error,
    stages,
    readiness,
    ...(historicalAnalysisReason ? { historicalAnalysisReason } : {}),
    recentAnalysisDetail,
    updatedAt: new Date(pipeline.updated_at),
  };
}

/** 历史指标（多年 PMC / 历史 PB / 历史能力）的可解释状态。 */
export type HistoricalAnalysisStatus =
  | "pending_explicit_recompute"
  | "pending"
  | "running"
  | "partial"
  | "ready"
  | "ready_with_gaps"
  | "unavailable"
  | "failed";

/**
 * 教练视角的覆盖解释（devops#1013）：
 * - 近期结论只引用已获得的证据窗口；
 * - 长期结论明确受限：历史补齐未完成、或历史指标还待显式重算（T07/T08 未交付时
 *   固定 pending_explicit_recompute）时，longTermComplete=false——活动可读不等于
 *   长期趋势/PB 完整；
 * - 后台失败必须给出具体原因与出路，不能无限描述为「整理中」。
 */
export interface SyncCoverageExplanation {
  /** 近期已获得证据窗口（recent_raw 观测窗）；null = 尚无观测数据。 */
  recentEvidenceFrom: string | null;
  recentEvidenceTo: string | null;
  recentDataReadiness: SyncReadiness;
  recentAnalysis: {
    asOfDay: string | null;
    status: string | null;
    /** as-of 早于今天 = 跨日：结论基于旧数据，刷新中不收回。 */
    stale: boolean;
    refreshing: boolean;
    unavailableDomains: Array<{ domain: string; reason?: string }>;
    inputFingerprint: string | null;
  };
  historicalDataReadiness: SyncReadiness;
  historicalAnalysisStatus: HistoricalAnalysisStatus;
  /** Whether broad multi-year conclusions have complete evidence. */
  longTermComplete: boolean;
  /** 面向运动员的中文说明（教练原样可引用）。 */
  notes: string[];
}

const STAGE_LABEL: Record<string, string> = {
  recent_raw: "近期数据（近 90 天活动 / 28 天健康）",
  recent_analysis: "近期分析（校准 / 负荷 / 心率区间 / 能力）",
  extended_raw: "扩展数据（近 180 天活动 / 90 天健康）",
  historical_raw: "全部历史活动",
  auxiliary: "辅助任务（比赛识别 / 路线形状）",
};

function gapNotes(stage: SyncStageCoverage): string[] {
  const label = STAGE_LABEL[stage.stage] ?? stage.stage;
  const format = (gaps: SyncStageGap[]) => gaps.map((g) => `${g.from}~${g.to}${g.reason ? `（${g.reason}）` : ""}`).join("、");
  const empty = stage.gaps.filter((gap) => gap.kind === "empty");
  const transient = stage.gaps.filter((gap) => gap.kind === "transient");
  const unavailable = stage.gaps.filter((gap) => gap.kind == null || gap.kind === "unavailable");
  const notes: string[] = [];
  if (empty.length) notes.push(`${label}在以下区间没有记录：${format(empty)}。结论以已有记录为限。`);
  if (transient.length) notes.push(`${label}在以下区间暂时读取失败：${format(transient)}。`);
  if (unavailable.length) notes.push(`${label}有 ${unavailable.length} 段永久缺口：${format(unavailable)}。结论要避开这些区间。`);
  return notes;
}

/**
 * 生成覆盖解释。`today` 是上海自然日（YYYY-MM-DD），用于跨日 stale 判定。
 */
export function explainSyncCoverage(coverage: SyncCoverage, today: string): SyncCoverageExplanation {
  const byStage = new Map(coverage.stages.map((s) => [s.stage, s]));
  const recentRaw = byStage.get("recent_raw") ?? null;
  const detail = coverage.recentAnalysisDetail;
  const analysisStale = detail != null && detail.asOfDay < today;
  const unavailableDomains = detail
    ? Object.entries(detail.domains)
        .filter(([, v]) => v.status !== "ready")
        .map(([domain, v]) => (v.reason ? { domain, reason: v.reason } : { domain }))
    : [];

  const historicalAnalysisStatus: HistoricalAnalysisStatus =
    coverage.readiness.historicalAnalysis === "not_started" ? "pending_explicit_recompute" : coverage.readiness.historicalAnalysis;

  const notes: string[] = [];
  if (recentRaw?.observedFrom != null && recentRaw.observedTo != null) {
    notes.push(
      `已获得证据窗口：${recentRaw.observedFrom} ~ ${recentRaw.observedTo}（目标 ${recentRaw.targetFrom} ~ ${recentRaw.targetTo}）。近期问答只依据这个窗口内的数据。`,
    );
  } else if (recentRaw?.readiness === "ready_with_gaps") {
    notes.push("近期数据扫描已完成，当前没有可用于近期训练结论的观测窗口。");
  } else {
    notes.push("近期数据还没有已确认的观测窗口，先不要对近期训练下结论，等同步出结果。");
  }
  for (const stage of coverage.stages) {
    notes.push(...gapNotes(stage));
  }
  if (detail != null) {
    const asOf = `近期分析基于 ${detail.asOfDay}（计算于 ${detail.computedAt.toISOString().slice(0, 10)}）`;
    if (detail.status === "unavailable") {
      notes.push(
        `${asOf}：近期分析不可用${unavailableDomains.length > 0 ? `（${unavailableDomains.map((d) => `${d.domain}${d.reason ? `：${d.reason}` : ""}`).join("；")}）` : ""}。这些指标缺证据就是不可用，不要用今天的数据顶替，也不要留空话。`,
      );
    } else if (detail.status === "partial" || unavailableDomains.length > 0) {
      notes.push(
        `${asOf}：近期分析部分可用——${Object.entries(detail.domains)
          .map(([k, v]) => `${k}=${v.status}`)
          .join("、")}。不可用的域明确说明，不要声称分析完整。`,
      );
    } else if (detail.status === "ready") {
      notes.push(`${asOf}：近期分析（校准/负荷/心率区间/能力）就绪。`);
    }
    if (analysisStale || detail.stale) {
      notes.push(
        `分析 as-of（${detail.asOfDay}）早于今天（${today}）${detail.stale ? "且输入已有更新" : ""}：跨日结论要注明基于该 as-of；${detail.refreshing ? "刷新正在进行，旧结论在刷新完成前仍然有效。" : "刷新尚未完成，不要把旧 as-of 的结论说成今天的状态。"}`,
      );
    }
  } else {
    notes.push("近期分析尚未发布：负荷/心率区间/能力等分析指标还没出结果，只能说「分析进行中」，不能编造数值。");
  }

  const historical = coverage.readiness.historicalData;
  if (historical === "running" || historical === "pending") {
    notes.push(
      "更早的历史还在后台补齐，尚未完成：长期训练趋势、历史 PB、多年负荷链都不完整，长期结论必须明确受限（例如「更早的历史仍在导入，当前长期结论只基于已导入区间」）。",
    );
  } else if (historical === "failed") {
    const err = coverage.stages.find((s) => s.stage === "historical_raw" || s.stage === "extended_raw")?.error;
    notes.push(`历史补齐失败${err ? `（原因：${err}）` : ""}：这不是「还在整理」，需要运动员在同步设置里重试或反馈问题；在此之前长期结论只能基于已导入区间。`);
  } else if (historical === "ready_with_gaps") {
    notes.push("历史活动同步已完成，部分区间没有可用记录。长期结论以已获得的证据为限。");
  }
  if (historicalAnalysisStatus === "pending_explicit_recompute") {
    notes.push(
      historical === "ready" || historical === "ready_with_gaps"
        ? "历史分析尚未运行，长期结论以已获得的证据为限。"
        : "历史指标（多年负荷链、历史 PB、历史能力）仍待历史补齐及重算：长期结论以已获得的证据为限。",
    );
  }
  if (historicalAnalysisStatus === "pending") {
    const reason = coverage.historicalAnalysisReason;
    notes.push(
      reason === "interruption_limit"
        ? "历史重算多次被数据更新打断，等待人工处理。"
        : reason === "recompute_failed"
          ? "历史重算失败，等待人工处理。"
          : "历史分析待处理，长期结论以已获得的证据为限。",
    );
  } else if (historicalAnalysisStatus === "running") {
    notes.push("历史分析正在重算，长期结论以已发布的证据为限。");
  } else if (historicalAnalysisStatus === "ready" || historicalAnalysisStatus === "ready_with_gaps") {
    notes.push(
      historicalAnalysisStatus === "ready"
        ? "历史分析已发布（负荷/心率区间覆盖重算的 365 天窗口，PB 按已导入历史计算）。"
        : "历史分析已发布但有证据缺项（负荷/心率区间最多覆盖重算的 365 天窗口）。",
    );
  }
  if (coverage.state === "failed") {
    notes.push(`同步 session 已失败${coverage.error ? `（原因：${coverage.error}）` : ""}：如实说明失败，不要描述成整理中。`);
  }

  return {
    recentEvidenceFrom: recentRaw?.observedFrom ?? null,
    recentEvidenceTo: recentRaw?.observedTo ?? null,
    recentDataReadiness: coverage.readiness.recentData,
    recentAnalysis: {
      asOfDay: detail?.asOfDay ?? null,
      status: detail?.status ?? null,
      stale: analysisStale || (detail?.stale ?? false),
      refreshing: detail?.refreshing ?? false,
      unavailableDomains,
      inputFingerprint: detail?.inputFingerprint ?? null,
    },
    historicalDataReadiness: historical,
    historicalAnalysisStatus,
    // The recompute covers 365 days for load/zones and one day for ability.
    longTermComplete: false,
    notes,
  };
}
