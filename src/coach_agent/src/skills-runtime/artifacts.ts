import {
  addDays,
  RunReviewCardSchema,
  type RunReviewSegment,
  type SkillPackChildCard,
  type SkillPackEvidence,
  SkillPackResultsSchema,
  shanghaiDay,
  TrainingStatusCardSchema,
  type TrainingStatusLoadPoint,
  type TrainingStatusRecoveryPoint,
} from "@stride/contract";
import type { ActiveSkillPack, SkillPackCall } from "./activePack.js";

export interface SkillPackCardEnvelope {
  $type: "run-review" | "training-status" | "skill-pack-results";
  data: unknown;
}

export interface AssembledChainPack {
  skill_id: string;
  name: string;
  version?: number;
  draft_revision?: number;
  digest: string;
  path: string[];
  outcome: "ok" | "evidence_incomplete" | "needs_input" | "step_limit";
  reply: string;
  evidence: SkillPackEvidence[];
  card?: SkillPackChildCard;
}

function asRecord(value: unknown): Record<string, unknown> | null {
  return value !== null && typeof value === "object" && !Array.isArray(value) ? (value as Record<string, unknown>) : null;
}

function finiteNumber(value: unknown): number | null {
  return typeof value === "number" && Number.isFinite(value) ? value : null;
}

function positiveNumber(value: unknown): number | null {
  return typeof value === "number" && Number.isFinite(value) && value > 0 ? value : null;
}

function nonNegativeNumber(value: unknown): number | null {
  return typeof value === "number" && Number.isFinite(value) && value >= 0 ? value : null;
}

function roundTo(value: number | null, digits: number): number | null {
  if (value === null) return null;
  const factor = 10 ** digits;
  return Math.round(value * factor) / factor;
}

function nonEmptyString(value: unknown): string | null {
  return typeof value === "string" && value.trim().length > 0 ? value.trim() : null;
}

function isYmd(value: unknown): value is string {
  return typeof value === "string" && /^\d{4}-\d{2}-\d{2}$/.test(value);
}

function normalizeYmd(value: unknown): string | null {
  if (isYmd(value)) return value;
  if (typeof value === "string" && value.trim().length >= 10) {
    const parsed = new Date(value);
    if (!Number.isNaN(parsed.getTime())) return shanghaiDay(parsed);
  }
  return null;
}

function lastCall(pack: ActiveSkillPack, toolId: string, preferredOutcome?: "ok"): SkillPackCall | undefined {
  const pinned = pack.dependency(toolId)?.version;
  const matching = pack.calls.filter((call) => call.tool_id === toolId && (pinned === undefined || call.tool_version === pinned));
  if (preferredOutcome === "ok") {
    const ok = [...matching].reverse().find((call) => call.outcome === "ok" && pack.outputOf(call) !== undefined);
    if (ok) return ok;
  }
  return [...matching].reverse().find((call) => call.outcome !== "failed");
}

function buildEvidenceForTools(pack: ActiveSkillPack, toolIds: string[]): SkillPackEvidence[] {
  const seen = new Set<string>();
  const evidence: SkillPackEvidence[] = [];
  for (const toolId of toolIds) {
    if (seen.has(toolId)) continue;
    seen.add(toolId);
    const pinned = pack.dependency(toolId)?.version;
    const call = lastCall(pack, toolId, "ok");
    if (!call && !pack.snapshot.required_evidence.includes(toolId)) continue;
    if (call && call.call_id) {
      evidence.push({ tool_id: toolId, version: call.tool_version, status: "satisfied", call_id: call.call_id });
    } else if (pinned !== undefined) {
      const status = pack.evidenceStatus(toolId);
      const satisfiedCall = pack.calls.find(
        (entry) => entry.tool_id === toolId && entry.tool_version === pinned && entry.outcome !== "failed" && entry.call_id,
      );
      if (status === "satisfied" && satisfiedCall?.call_id) {
        evidence.push({ tool_id: toolId, version: pinned, status: "satisfied", call_id: satisfiedCall.call_id });
      } else {
        evidence.push({ tool_id: toolId, version: pinned, status: status === "failed" ? "failed" : "missing" });
      }
    }
  }
  return evidence;
}

function lapKind(lapType: string | null): "work" | "recovery" | "split" {
  if (!lapType) return "split";
  const lower = lapType.toLowerCase();
  if (lower === "autokm" || lower === "auto_km") return "split";
  if (lower.includes("rest") || lower.includes("recover") || lower.includes("warmup") || lower.includes("cooldown") || lower.includes("pause")) {
    return "recovery";
  }
  if (
    lower.includes("work") ||
    lower.includes("active") ||
    lower.includes("interval") ||
    lower.includes("run") ||
    lower.includes("lap") ||
    lower.startsWith("type")
  ) {
    return "work";
  }
  return "split";
}

function extractSegments(rawList: unknown, source: "laps" | "kilometer_splits"): RunReviewSegment[] {
  if (!Array.isArray(rawList)) return [];
  const segments: RunReviewSegment[] = [];
  for (let index = 0; index < rawList.length && segments.length < 64; index += 1) {
    const row = asRecord(rawList[index]);
    if (!row) continue;
    const pace = positiveNumber(row.avgPace);
    const hr = positiveNumber(row.avgHr);
    const distance = nonNegativeNumber(row.distanceM);
    const duration = nonNegativeNumber(row.durationS);
    if (pace === null && hr === null && distance === null && duration === null) continue;
    const seq = segments.length + 1;
    const rawType = nonEmptyString(row.lapType);
    const kind = source === "kilometer_splits" ? "split" : lapKind(rawType);
    const label = source === "kilometer_splits" ? `第${seq}公里` : `第${seq}段`;
    segments.push({
      index: seq,
      label,
      distance_m: roundTo(distance, 0),
      duration_s: roundTo(duration, 1),
      pace_s_km: roundTo(pace, 1),
      avg_hr: roundTo(hr, 0),
      kind,
    });
  }
  return segments;
}

function assembleRunReviewCard(pack: ActiveSkillPack, asOf: string): SkillPackChildCard | undefined {
  const detailCall = lastCall(pack, "get_activity_details", "ok");
  if (!detailCall || detailCall.outcome !== "ok" || !detailCall.call_id) return undefined;
  const output = asRecord(pack.outputOf(detailCall));
  const coach = asRecord(output?.coach) ?? output;
  if (!coach) return undefined;
  const labelId = nonEmptyString(coach.labelId) ?? nonEmptyString(coach.label_id);
  const date = normalizeYmd(coach.date);
  if (!labelId || !date) return undefined;

  const lapSegments = extractSegments(coach.laps, "laps");
  const kmSegments = extractSegments(coach.kilometerSplits, "kilometer_splits");
  const hasStructuredLaps = lapSegments.some((segment) => segment.kind === "recovery" || segment.kind === "work");
  const useLaps = lapSegments.length >= 2 && (kmSegments.length < 2 || hasStructuredLaps);
  const segments = useLaps ? lapSegments : kmSegments.length > 0 ? kmSegments : lapSegments;
  const segmentSource = useLaps ? "laps" : kmSegments.length > 0 ? "kilometer_splits" : lapSegments.length > 0 ? "laps" : "none";

  const distanceM = nonNegativeNumber(coach.distanceM);
  const avgHr = roundTo(positiveNumber(coach.avgHr), 0);
  const avgPace = roundTo(positiveNumber(coach.avgPaceSKm), 1);
  const missingNotes: string[] = [];
  if (avgHr === null) missingNotes.push("本次活动缺少心率记录");
  if (avgPace === null) missingNotes.push("本次活动缺少平均配速记录");
  if (segments.length < 2) missingNotes.push("分段记录不足，仅展示整体活动指标");

  const evidence = buildEvidenceForTools(pack, ["get_activity_details", "get_activities_by_date_range", "get_sync_coverage"]);
  const candidate = {
    schema_version: 1 as const,
    activity: {
      label_id: labelId,
      name: nonEmptyString(coach.name) ?? nonEmptyString(coach.sportName) ?? "跑步训练",
      date,
      sport: nonEmptyString(coach.sportName) ?? nonEmptyString(coach.sport) ?? "running",
      distance_km: distanceM === null ? null : roundTo(distanceM / 1000, 2),
      duration_s: roundTo(nonNegativeNumber(coach.durationS), 0),
      avg_pace_s_km: avgPace,
      avg_hr: avgHr,
      max_hr: roundTo(positiveNumber(coach.maxHr), 0),
      avg_cadence: roundTo(positiveNumber(coach.avgCadence), 0),
      ascent_m: roundTo(nonNegativeNumber(coach.ascentM), 0),
      stride_dose: roundTo(nonNegativeNumber(coach.strideDose), 1),
    },
    segments,
    segment_source: segmentSource,
    data_as_of: isYmd(asOf) ? asOf : date,
    missing_notes: missingNotes,
    evidence,
  };
  const parsed = RunReviewCardSchema.safeParse(candidate);
  if (!parsed.success) return undefined;
  return { $type: "run-review", data: parsed.data };
}

function parseLoadRows(output: unknown): TrainingStatusLoadPoint[] {
  if (!Array.isArray(output)) return [];
  const byDate = new Map<string, TrainingStatusLoadPoint>();
  for (const item of output) {
    const row = asRecord(item);
    if (!row || !isYmd(row.date)) continue;
    const unknownCoverage = row.coverageStatus === "unknown";
    byDate.set(row.date, {
      date: row.date,
      training_dose: unknownCoverage ? null : roundTo(finiteNumber(row.trainingDose), 1),
      acute_load: unknownCoverage ? null : roundTo(finiteNumber(row.acuteLoad), 1),
      chronic_load: unknownCoverage ? null : roundTo(finiteNumber(row.chronicLoad), 1),
      form: unknownCoverage ? null : roundTo(finiteNumber(row.form), 1),
    });
  }
  return [...byDate.values()].sort((a, b) => a.date.localeCompare(b.date)).slice(-90);
}

function parseRecoveryRows(output: unknown): TrainingStatusRecoveryPoint[] {
  if (!Array.isArray(output)) return [];
  const byDate = new Map<string, TrainingStatusRecoveryPoint>();
  for (const item of output) {
    const row = asRecord(item);
    if (!row || !isYmd(row.date)) continue;
    const prev = byDate.get(row.date);
    const hrv = roundTo(finiteNumber(row.hrv), 1);
    const rhr = roundTo(finiteNumber(row.rhr), 0);
    byDate.set(row.date, {
      date: row.date,
      hrv: hrv ?? prev?.hrv ?? null,
      rhr: rhr ?? prev?.rhr ?? null,
    });
  }
  const sorted = [...byDate.values()].sort((a, b) => a.date.localeCompare(b.date));
  const first = sorted[0];
  const last = sorted.at(-1);
  if (!first || !last || sorted.length < 2) return sorted.slice(-90);
  const earliestAllowed = addDays(last.date, -89);
  const firstDate = first.date < earliestAllowed ? earliestAllowed : first.date;
  const filled: TrainingStatusRecoveryPoint[] = [];
  for (let day = firstDate; day <= last.date && filled.length < 90; day = addDays(day, 1)) {
    filled.push(byDate.get(day) ?? { date: day, hrv: null, rhr: null });
  }
  return filled;
}

function parseBaseline(output: unknown): { low: number; high: number; provider: string; date: string } | null {
  const row = asRecord(output);
  if (!row) return null;
  const low = finiteNumber(row.low);
  const high = finiteNumber(row.high);
  const provider = nonEmptyString(row.provider);
  const date = normalizeYmd(row.date);
  if (low === null || high === null || !provider || !date) return null;
  return { low: roundTo(low, 1) ?? low, high: roundTo(high, 1) ?? high, provider, date };
}

function extractCoverageNote(output: unknown): string | null {
  const row = asRecord(output);
  const analysis = asRecord(row?.analysis);
  const through = normalizeYmd(analysis?.coverage_to) ?? normalizeYmd(analysis?.as_of_day);
  if (!through) return null;
  const stale = analysis?.stale === true;
  return stale ? `同步分析待更新，数据截止 ${through}` : `同步分析截止 ${through}`;
}

function assembleTrainingStatusCard(pack: ActiveSkillPack, asOf: string): SkillPackChildCard | undefined {
  const loadCall = lastCall(pack, "get_daily_training_load", "ok");
  const recoveryCall = lastCall(pack, "get_daily_recovery", "ok");
  const baselineCall = lastCall(pack, "get_vendor_hrv_baseline", "ok");
  const coverageCall = lastCall(pack, "get_sync_coverage", "ok");
  if (!loadCall && !recoveryCall) return undefined;

  const missingNotes: string[] = [];
  const activeDates: string[] = [];
  const fallbackDates: string[] = [];

  let load:
    | {
        available: boolean;
        data_through: string | null;
        unit: string;
        latest: {
          date: string;
          acute_load: number | null;
          chronic_load: number | null;
          form: number | null;
          load_ratio: number | null;
          training_dose: number | null;
        } | null;
        series: TrainingStatusLoadPoint[];
      }
    | undefined;

  if (loadCall) {
    const loadOutput = pack.outputOf(loadCall);
    const rawRows = Array.isArray(loadOutput) ? loadOutput : [];
    const series = parseLoadRows(loadOutput);
    const knownRows = series.filter((point) => point.acute_load !== null || point.chronic_load !== null || point.training_dose !== null);
    for (const point of series) {
      fallbackDates.push(point.date);
      if (knownRows.length > 0) activeDates.push(point.date);
    }
    const latestPoint = knownRows.at(-1) ?? null;
    const latestRaw = latestPoint ? asRecord(rawRows.find((entry) => asRecord(entry)?.date === latestPoint.date)) : null;
    const missingDays = series.length - knownRows.length;
    if (knownRows.length === 0) {
      missingNotes.push("当前窗口暂无已计算的训练负荷数据");
    } else if (missingDays > 0) {
      missingNotes.push(`训练负荷序列中有 ${missingDays} 天缺测`);
    }
    load = {
      available: knownRows.length > 0,
      data_through: latestPoint?.date ?? null,
      unit: "分",
      latest: latestPoint
        ? {
            date: latestPoint.date,
            acute_load: latestPoint.acute_load,
            chronic_load: latestPoint.chronic_load,
            form: latestPoint.form,
            load_ratio: roundTo(finiteNumber(latestRaw?.loadRatio), 2),
            training_dose: latestPoint.training_dose,
          }
        : null,
      series,
    };
  }

  let recovery:
    | {
        available: boolean;
        data_through: string | null;
        hrv_unit: string;
        rhr_unit: string;
        hrv_baseline: { low: number; high: number; provider: string; date: string } | null;
        latest: { date: string; hrv: number | null; rhr: number | null } | null;
        series: TrainingStatusRecoveryPoint[];
      }
    | undefined;

  if (recoveryCall) {
    const series = parseRecoveryRows(pack.outputOf(recoveryCall));
    const measured = series.filter((point) => point.hrv !== null || point.rhr !== null);
    for (const point of series) {
      fallbackDates.push(point.date);
      if (measured.length > 0) activeDates.push(point.date);
    }
    const latestMeasured = measured.at(-1) ?? null;
    const latestHrv = [...series].reverse().find((point) => point.hrv !== null) ?? null;
    const latestRhr = [...series].reverse().find((point) => point.rhr !== null) ?? null;
    const baseline = baselineCall?.outcome === "ok" ? parseBaseline(pack.outputOf(baselineCall)) : null;
    if (measured.length === 0) {
      missingNotes.push("当前窗口暂无 HRV 或静息心率记录");
    } else {
      const missingHrv = series.filter((point) => point.hrv === null).length;
      const missingRhr = series.filter((point) => point.rhr === null).length;
      if (missingHrv > 0 && missingHrv < series.length) missingNotes.push(`恢复窗口内有 ${missingHrv} 天缺少 HRV`);
      if (missingRhr > 0 && missingRhr < series.length) missingNotes.push(`恢复窗口内有 ${missingRhr} 天缺少静息心率`);
      if (missingHrv === series.length) missingNotes.push("恢复窗口内暂无 HRV 数据");
      if (missingRhr === series.length) missingNotes.push("恢复窗口内暂无静息心率数据");
    }
    recovery = {
      available: measured.length > 0,
      data_through: latestMeasured?.date ?? null,
      hrv_unit: "ms",
      rhr_unit: "bpm",
      hrv_baseline: baseline,
      latest: latestMeasured
        ? {
            date: latestMeasured.date,
            hrv: latestHrv?.hrv ?? null,
            rhr: latestRhr?.rhr ?? null,
          }
        : null,
      series,
    };
  }

  const rangePool = activeDates.length > 0 ? activeDates : fallbackDates;
  const sortedDates = [...rangePool].sort();
  const effectiveAsOf = isYmd(asOf) ? asOf : (sortedDates.at(-1) ?? shanghaiDay(new Date()));
  const dateRange = {
    from: sortedDates[0] ?? effectiveAsOf,
    to: sortedDates.at(-1) ?? effectiveAsOf,
  };
  const evidence = buildEvidenceForTools(pack, ["get_daily_training_load", "get_daily_recovery", "get_vendor_hrv_baseline", "get_sync_coverage"]);
  if (evidence.length === 0) return undefined;

  const candidate = {
    schema_version: 1 as const,
    as_of: effectiveAsOf,
    date_range: dateRange,
    ...(load ? { load } : {}),
    ...(recovery ? { recovery } : {}),
    coverage_note: coverageCall?.outcome === "ok" ? extractCoverageNote(pack.outputOf(coverageCall)) : null,
    missing_notes: missingNotes.slice(0, 8),
    evidence,
  };
  const parsed = TrainingStatusCardSchema.safeParse(candidate);
  if (!parsed.success) return undefined;
  return { $type: "training-status", data: parsed.data };
}

export function assemblePackCard(pack: ActiveSkillPack, asOf: string): SkillPackChildCard | undefined {
  const allowed = pack.snapshot.output_cards ?? [];
  if (allowed.includes("run-review")) {
    const card = assembleRunReviewCard(pack, asOf);
    if (card) return card;
  }
  if (allowed.includes("training-status")) {
    const card = assembleTrainingStatusCard(pack, asOf);
    if (card) return card;
  }
  return undefined;
}

export function assembleChainCard(outcome: string, packs: AssembledChainPack[]): SkillPackCardEnvelope | undefined {
  if (outcome !== "ok" || packs.length === 0) return undefined;
  if (packs.length > 1) {
    const parsed = SkillPackResultsSchema.safeParse({
      packs: packs.map((pack) => ({
        skill_id: pack.skill_id,
        name: pack.name,
        version: pack.version ?? null,
        digest: pack.digest,
        path: pack.path,
        outcome: pack.outcome === "ok" ? "ok" : "evidence_incomplete",
        ...(pack.path.length > 1 ? { summary: pack.reply.slice(0, 8000) } : {}),
        ...(pack.card ? { card: pack.card } : {}),
        evidence: pack.evidence,
      })),
    });
    if (!parsed.success) return undefined;
    return { $type: "skill-pack-results", data: parsed.data };
  }
  const single = packs[0]?.card;
  return single ? { $type: single.$type, data: single.data } : undefined;
}
