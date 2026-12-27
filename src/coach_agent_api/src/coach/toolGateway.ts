import { AsyncLocalStorage } from "node:async_hooks";
import { createHash } from "node:crypto";
import {
  type ActiveSkillPack,
  type Activity,
  type ActivityFeelWriter,
  CalibrationSourceSchema,
  currentSkillPack,
  type DataProvider,
  deriveSyncCoverage,
  type PackToolGateway,
  type SkillPackCall,
  type SkillPackReader,
  type SkillSnapshot,
  type SkillTrialTool,
  skillSnapshotSchema,
} from "@stride/coach-agent";
import { getLogger } from "@stride/common";
import { addDays, shanghaiDay } from "@stride/contract";
import { z } from "zod";
import type { GatewayConfig } from "../dto/config.js";

const log = getLogger("coachApi:toolGateway");
const nullableNumber = z.number().nullable();
const nullableText = z.string().nullable();
const activityPageSize = 200;

const lap = z.object({
  lapIndex: z.number().int(),
  lapType: nullableText,
  distanceM: nullableNumber,
  durationS: nullableNumber,
  avgPace: nullableNumber,
  adjustedPace: nullableNumber,
  avgHr: nullableNumber,
  maxHr: nullableNumber,
  avgCadence: nullableNumber,
  avgPower: nullableNumber,
  ascentM: nullableNumber,
  descentM: nullableNumber,
  exerciseType: nullableNumber,
  exerciseNameKey: nullableText,
  mode: nullableNumber,
});

const activity = z.object({
  userId: z.string(),
  labelId: z.string(),
  name: nullableText,
  sportName: nullableText,
  sport: nullableText,
  date: z.iso.datetime({ offset: true }),
  distanceM: nullableNumber,
  durationS: nullableNumber,
  avgPaceSKm: nullableNumber,
  bestKmPace: nullableNumber,
  maxPace: nullableNumber,
  avgHr: nullableNumber,
  maxHr: nullableNumber,
  avgCadence: nullableNumber,
  maxCadence: nullableNumber,
  avgPower: nullableNumber,
  maxPower: nullableNumber,
  avgStepLenCm: nullableNumber,
  ascentM: nullableNumber,
  descentM: nullableNumber,
  strideDose: nullableNumber,
  strideSessionClass: nullableText,
  strideSessionSubtype: nullableText.exactOptional(),
  strideHasRitWork: z.boolean().exactOptional(),
  temperature: nullableNumber,
  humidity: nullableNumber,
  feelsLike: nullableNumber,
  windSpeed: nullableNumber,
  sportNote: nullableText,
  isStrength: z.literal(true).optional(),
  feel: nullableNumber,
  feelNote: nullableText,
  verticalOscillationMm: nullableNumber,
  groundContactTimeMs: nullableNumber,
  verticalRatioPct: nullableNumber,
  pauses: z.unknown(),
  provider: z.string(),
  laps: z.array(lap),
  kilometerSplits: z.array(lap),
});

const envelope = z.object({
  call_id: z.string(),
  tool_id: z.string(),
  tool_version: z.number().int(),
  outcome: z.enum(["ok", "empty"]),
  output_validation: z.literal("valid"),
  output: z.unknown(),
  data_source_id: z.string().optional(),
  data_source_version: z.number().int().optional(),
});

const failureEnvelope = z.object({ error: z.string().optional(), call_id: z.string().optional() });

const toolContract = z.object({
  tool_id: z.string(),
  version: z.number().int(),
  description: z.string(),
  access: z.string(),
  input_schema: z.looseObject({ type: z.literal("object") }),
});

interface ToolPin {
  tool_id: string;
  version: number;
}

const pinKey = (pin: ToolPin) => `${pin.tool_id}@${pin.version}`;

interface ToolTurn {
  userId: string;
  id: string;
  asof?: string | undefined;
}

export class CoachToolGateway implements ActivityFeelWriter {
  private readonly turns = new AsyncLocalStorage<ToolTurn>();
  private readonly skillSnapshots = new Map<string, Promise<SkillSnapshot>>();
  private readonly toolContracts = new Map<string, Promise<SkillTrialTool>>();

  constructor(
    private readonly config: GatewayConfig,
    private readonly fetchImpl: typeof fetch = fetch,
  ) {}

  async getPublishedSkill(id: string, version: number, signal?: AbortSignal): Promise<SkillSnapshot> {
    const timeout = AbortSignal.timeout(8_000);
    const response = await this.fetchImpl(`${this.config.baseUrl.replace(/\/$/, "")}/internal/coach/skills/${encodeURIComponent(id)}/versions/${version}`, {
      headers: { "x-gateway-token": this.config.token },
      redirect: "error",
      signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
    });
    if (!response.ok) throw new Error(`Gateway could not read skill ${id} v${version} (${response.status})`);
    const snapshot = skillSnapshotSchema.parse(await response.json());
    if (snapshot.skill_id !== id || snapshot.version !== version) throw new Error("Gateway returned a different skill version");
    return snapshot;
  }

  runForTurn<T>(invocation: Record<string, unknown>, run: () => T): T {
    const turn = z
      .object({
        context: z.object({ userId: z.string().min(1), asof: z.iso.date().optional() }),
        configurable: z.object({ thread_id: z.string().min(1), client_turn_id: z.string().regex(/^[a-zA-Z0-9_-]{1,128}$/) }),
      })
      .parse(invocation);
    const thread = createHash("sha256").update(turn.configurable.thread_id).digest("hex").slice(0, 32);
    return this.turns.run({ userId: turn.context.userId, id: `${thread}:${turn.configurable.client_turn_id}`, asof: turn.context.asof }, run);
  }

  getActivityDetail: DataProvider["getActivityDetail"] = async (userId, labelId, options) => {
    const output = await this.execute("get_activity_details", { labelId }, userId);
    if (output === null) return null;
    const row = z.object({ coach: activity }).parse(output).coach;
    if (options?.excludeStrength && row.isStrength) return null;
    const { isStrength, date: rawDate, ...record } = row;
    const date = new Date(rawDate);
    const detail: Activity = {
      ...record,
      date,
      shanghaiDay: shanghaiDay(date),
      ...(isStrength ? { isStrength: true } : {}),
      kilometerSplits: options?.includeKilometerSplits === false ? [] : row.kilometerSplits,
    };
    return detail;
  };

  private getActivitySummariesByDateRange: DataProvider["getActivitySummariesByDateRange"] = async (user, dateFrom, dateTo, options) => {
    const activities: Activity[] = [];
    let cursor: { afterDate: string; afterLabelId: string } | undefined;
    for (;;) {
      const output = await this.execute(
        "get_activities_by_date_range",
        {
          dateFrom,
          dateTo,
          excludeStrength: options?.excludeStrength,
          ...cursor,
        },
        user,
      );
      const rows = z.array(activity).max(activityPageSize).parse(output);
      for (const { date: raw, isStrength, kilometerSplits: _splits, ...row } of rows) {
        const date = new Date(raw);
        activities.push({ ...row, date, shanghaiDay: shanghaiDay(date), ...(isStrength ? { isStrength: true } : {}) });
      }
      const last = rows.at(-1);
      if (rows.length !== activityPageSize || !last) return activities;
      if (cursor?.afterDate === last.date && cursor.afterLabelId === last.labelId) {
        throw new Error("Gateway activity page did not advance");
      }
      cursor = { afterDate: last.date, afterLabelId: last.labelId };
    }
  };

  private getManualStrengthSummaries: DataProvider["getManualStrengthSummaries"] = async (user, dateFrom, dateTo) => {
    const summary = z.object({ id: z.string(), name: nullableText, started_at: z.iso.datetime() });
    return z
      .array(summary)
      .parse(await this.execute("get_manual_strength_summaries", { dateFrom, dateTo }, user))
      .map((row) => ({ id: row.id, name: row.name, startedAt: new Date(row.started_at) }));
  };

  private getManualStrengthDetail: DataProvider["getManualStrengthDetail"] = async (user, recordId) => {
    const actions = z.array(
      z.object({
        name: z.string(),
        sets: z.array(
          z.object({
            load: z.string(),
            load_unit: z.enum(["kg", "lb", "bodyweight"]),
            quantity: z.number().int().positive(),
            quantity_unit: z.enum(["reps", "seconds"]),
          }),
        ),
      }),
    );
    const row = z
      .object({
        id: z.string(),
        name: z.string(),
        note: z.string(),
        started_at: z.iso.datetime(),
        ended_at: z.iso.datetime(),
        actions,
      })
      .nullable()
      .parse(await this.execute("get_manual_strength_detail", { recordId }, user));
    if (!row) return null;
    if (row.id !== recordId) throw new Error("Gateway returned a different strength record than requested");
    const { started_at, ended_at, ...record } = row;
    return { ...record, startedAt: new Date(started_at), endedAt: new Date(ended_at) };
  };

  private getSyncCoverage: DataProvider["getSyncCoverage"] = async (user) => {
    const payload = z
      .object({
        pipeline: z.object({
          initial_run_id: z.string(),
          provider: z.string(),
          binding_revision: z.number().int(),
          anchor_day: z.string(),
          state: z.string(),
          backfill_running: z.boolean(),
          last_error: nullableText,
          updated_at: z.iso.datetime(),
        }),
        coverage: z.array(
          z.object({
            stage: z.string(),
            status: z.string(),
            target_from: z.string(),
            target_to: z.string(),
            scanned_from: nullableText,
            scanned_to: nullableText,
            observed_from: nullableText,
            observed_to: nullableText,
            gaps_json: nullableText,
            last_error: nullableText,
          }),
        ),
        steps: z.array(
          z.object({
            name: z.string(),
            status: z.string(),
            outcome: z.string().optional(),
            retry_generation: z.number().int().optional(),
            error_code: z.string().optional(),
            error_message: z.string().optional(),
          }),
        ),
        analysis: z
          .object({
            as_of_day: z.string(),
            status: z.string(),
            stale: z.boolean(),
            domains_json: nullableText,
            coverage_from: nullableText,
            coverage_to: nullableText,
            input_fingerprint: z.string(),
            computed_at: z.iso.datetime(),
          })
          .nullable(),
        historical: z
          .object({
            readiness: z.enum(["ready", "ready_with_gaps"]),
            recentEvidence: z.object({ activities: z.number(), loads: z.number(), zones: z.number(), ability: z.boolean() }).optional(),
          })
          .nullable(),
      })
      .nullable()
      .parse(await this.execute("get_sync_coverage", {}, user));
    if (!payload) return null;
    const evidence = payload.historical?.recentEvidence;
    const historical = payload.historical ? { readiness: payload.historical.readiness, ...(evidence ? { recentEvidence: evidence } : {}) } : undefined;
    return deriveSyncCoverage(payload.pipeline, payload.coverage, payload.steps, payload.analysis, historical);
  };

  skillReader(): SkillPackReader {
    return {
      read: (id, version) => {
        const key = `${id}@${version}`;
        let pending = this.skillSnapshots.get(key);
        if (!pending) {
          pending = this.getPublishedSkill(id, version).catch((error: unknown) => {
            this.skillSnapshots.delete(key);
            throw error;
          });
          this.skillSnapshots.set(key, pending);
        }
        return pending;
      },
    };
  }

  packGateway(): PackToolGateway {
    return { contracts: (pins) => this.packContracts(pins), call: (tool, input) => this.execute(tool, input) };
  }

  private async packContracts(pins: ToolPin[]): Promise<SkillTrialTool[]> {
    const unique = new Map(pins.map((pin) => [pinKey(pin), pin]));
    const missing = [...unique.values()].filter((pin) => !this.toolContracts.has(pinKey(pin)));
    if (missing.length) {
      const pending = this.fetchContracts(missing);
      for (const pin of missing) {
        const contract = pending
          .then((contracts) => contracts.find((entry) => entry.tool_id === pin.tool_id && entry.version === pin.version))
          .then((entry) => {
            if (!entry) throw new Error("Gateway returned different tool contracts");
            return entry;
          });
        this.toolContracts.set(pinKey(pin), contract);
        contract.catch(() => this.toolContracts.delete(pinKey(pin)));
      }
    }
    const contracts: SkillTrialTool[] = [];
    for (const pin of pins) {
      const contract = this.toolContracts.get(pinKey(pin));
      if (!contract) throw new Error("Gateway tool contract is unavailable");
      contracts.push(await contract);
    }
    return contracts;
  }

  private async fetchContracts(pins: ToolPin[]): Promise<SkillTrialTool[]> {
    const response = await this.fetchImpl(`${this.config.baseUrl.replace(/\/$/, "")}/internal/coach/tool-versions`, {
      method: "POST",
      headers: { "content-type": "application/json", "x-gateway-token": this.config.token },
      body: JSON.stringify(pins),
      redirect: "error",
      signal: AbortSignal.timeout(8_000),
    });
    if (!response.ok) throw new Error(`Gateway could not read tool contracts (${response.status})`);
    return z.array(toolContract).parse(await response.json()) as SkillTrialTool[];
  }

  bindDataProvider(provider: DataProvider): DataProvider {
    const methods = {
      getActivityDetail: ["get_activity_details", this.getActivityDetail],
      getActivitySummariesByDateRange: ["get_activities_by_date_range", this.getActivitySummariesByDateRange],
      getManualStrengthSummaries: ["get_manual_strength_summaries", this.getManualStrengthSummaries],
      getManualStrengthDetail: ["get_manual_strength_detail", this.getManualStrengthDetail],
      getSyncCoverage: ["get_sync_coverage", this.getSyncCoverage],
      getDailyTrainingLoadByDateRange: ["get_daily_training_load", this.getDailyTrainingLoadByDateRange],
      getDailyRecoveryByDateRange: ["get_daily_recovery", this.getDailyRecoveryByDateRange],
      getVendorHrvBaseline: ["get_vendor_hrv_baseline", this.getVendorHrvBaseline],
      getRaceHistory: ["get_race_history", this.getRaceHistory],
      getLatestRunningCalibration: ["get_running_calibration", this.getLatestRunningCalibration],
      getPlanSessions: ["get_day_plan_sessions", this.getPlanSessions],
      getMasterPlan: ["get_master_plan", this.getMasterPlan],
      getMasterPlanMetadataForDate: ["get_master_plan", this.getMasterPlanMetadataForDate],
      getUserProfile: ["get_athlete_profile", this.getUserProfile],
      getUserInjuries: ["get_athlete_injuries", this.getUserInjuries],
      getRaceTarget: ["get_athlete_race_target", this.getRaceTarget],
      getWeeklyPlan: ["get_weekly_plan", this.getWeeklyPlan],
      getPersonalBests: ["get_personal_bests", this.getPersonalBests],
      getRaceCalendarContext: ["get_race_calendar_detail", this.getRaceCalendarContext],
      searchRaceCalendar: ["search_race_calendar", this.searchRaceCalendar],
    } as const;
    return new Proxy(provider, {
      get: (target, key) => {
        const override = methods[key as keyof typeof methods];
        if (this.turns.getStore() && override && (this.config.versions[override[0]] || currentSkillPack()?.dependency(override[0]))) return override[1];
        const current: unknown = Reflect.get(target, key);
        return typeof current === "function" ? current.bind(target) : current;
      },
    });
  }

  private getDailyTrainingLoadByDateRange: DataProvider["getDailyTrainingLoadByDateRange"] = async (user, dateFrom, dateTo) => {
    return z
      .array(
        z.object({
          date: z.iso.date(),
          trainingDose: z.number(),
          acuteLoad: nullableNumber,
          chronicLoad: nullableNumber,
          form: nullableNumber,
          loadRatio: nullableNumber,
          coverageStatus: z.string(),
        }),
      )
      .parse(await this.execute("get_daily_training_load", { dateFrom, dateTo }, user));
  };

  private getDailyRecoveryByDateRange: DataProvider["getDailyRecoveryByDateRange"] = async (user, dateFrom, dateTo) => {
    return z
      .array(z.object({ date: z.iso.date(), rhr: nullableNumber, hrv: nullableNumber }))
      .parse(await this.execute("get_daily_recovery", { dateFrom, dateTo }, user));
  };

  private getVendorHrvBaseline: DataProvider["getVendorHrvBaseline"] = async (user, asof) => {
    return z
      .object({ date: z.iso.date(), low: nullableNumber, high: nullableNumber, provider: z.string() })
      .nullable()
      .parse(await this.execute("get_vendor_hrv_baseline", { asof }, user));
  };

  private getRaceHistory: DataProvider["getRaceHistory"] = async (user, options) => {
    return z
      .array(
        z.object({
          date: z.iso.date(),
          labelId: z.string(),
          name: nullableText,
          sport: nullableText,
          distanceKm: nullableNumber,
          durationMin: nullableNumber,
          durationS: nullableNumber,
          avgPaceSKm: nullableNumber,
          avgHr: nullableNumber,
          maxHr: nullableNumber,
          feel: nullableNumber,
          source: z.object({ races: z.boolean(), sessionClass: z.boolean() }),
        }),
      )
      .parse(
        await this.execute(
          "get_race_history",
          {
            asof: options.asOfDate,
            limit: options.limit,
            minDistanceKm: options.minDistanceKm,
          },
          user,
        ),
      );
  };

  private getLatestRunningCalibration: DataProvider["getLatestRunningCalibration"] = async (user, asof) => {
    const row = z
      .object({
        calibrationId: z.number().int(),
        algorithmVersion: z.number().int(),
        computedAt: z.iso.datetime(),
        asOfDate: z.iso.date(),
        thresholdHr: nullableNumber,
        thresholdSpeedMps: nullableNumber,
        rhrBaseline: nullableNumber,
        thresholdHrConfidence: z.string(),
        thresholdSpeedConfidence: z.string(),
        paceZones: z.array(z.object({ name: z.string(), minPaceSPerKm: nullableNumber, maxPaceSPerKm: nullableNumber })),
        heartRateZones: z.array(z.object({ name: z.string(), minBpm: nullableNumber, maxBpm: nullableNumber })),
        selection: z.object({
          mode: z.literal("active"),
          policy_revision: z.number().int(),
          requested_version: z.number().int().nullable(),
          effective_version: z.number().int().nullable(),
          state: z.enum(["selected", "fallback", "unavailable"]),
          reason: z.string().optional(),
          override: z.object({ revision: z.number().int(), algorithm_version: z.number().int(), algorithm_revision: z.string() }).optional(),
        }),
        source: CalibrationSourceSchema,
        fingerprint: z.string().optional(),
      })
      .nullable()
      .parse(await this.execute("get_running_calibration", { asof: shanghaiDay(asof) }, user));
    if (!row) return null;
    const { fingerprint, ...record } = row;
    return { ...record, ...(fingerprint ? { fingerprint } : {}) };
  };

  private getPlanSessions: DataProvider["getPlanSessions"] = async (user, dateFrom, dateTo) => {
    return z
      .array(
        z.object({
          workout_id: z.string(),
          date: z.iso.date(),
          source: z.enum(["weekly", "custom", "watch"]),
          kind: z.string(),
          name: z.string(),
          summary: nullableText,
          spec_json: nullableText,
          save_token: nullableText,
          pushed: z.boolean(),
        }),
      )
      .parse(await this.execute("get_day_plan_sessions", { dateFrom, dateTo }, user));
  };

  private getMasterPlan: DataProvider["getMasterPlan"] = async (user, asof) => (await this.getMasterPlanMetadataForDate(user, asof))?.content ?? null;

  readonly getMasterPlanMetadataForDate: DataProvider["getMasterPlanMetadataForDate"] = async (user, asof) => {
    const row = z
      .object({ planId: z.string(), revision: z.number().int().nullable(), status: z.string(), content: z.record(z.string(), z.unknown()) })
      .nullable()
      .parse(await this.execute("get_master_plan", { asof }, user));
    return row ? { ...row, revision: row.revision ?? 0 } : null;
  };

  private getUserProfile: DataProvider["getUserProfile"] = async (user) => {
    const row = z
      .object({
        userId: z.string(),
        displayName: nullableText,
        dob: nullableText,
        sex: nullableText,
        heightCm: nullableNumber,
        weightKg: nullableNumber,
        runningAgeRange: nullableText,
      })
      .nullable()
      .parse(await this.execute("get_athlete_profile", {}, user));
    if (row && row.userId !== user) throw new Error("Gateway returned another athlete's profile");
    return row;
  };

  private getUserInjuries: DataProvider["getUserInjuries"] = async (user) =>
    z
      .array(z.object({ description: z.string(), recoveryStatus: z.string(), runningRestriction: z.string() }))
      .parse(await this.execute("get_athlete_injuries", {}, user));

  private getRaceTarget: DataProvider["getRaceTarget"] = async (user) => {
    const row = z
      .object({
        goal_id: z.string(),
        user_id: z.string(),
        status: z.string(),
        race_date: z.iso.date(),
        race_distance: z.string(),
        race_name: nullableText,
        target_finish_time: nullableText,
        weekly_training_days: z.number().int(),
      })
      .nullable()
      .parse(await this.execute("get_athlete_race_target", {}, user));
    if (row && row.user_id !== user) throw new Error("Gateway returned another athlete's race target");
    if (!row) return null;
    return { ...row, race_name: row.race_name ?? "", target_finish_time: row.target_finish_time ?? "" };
  };

  readonly getWeeklyPlan: DataProvider["getWeeklyPlan"] = async (user, weekName) => {
    return z
      .record(z.string(), z.unknown())
      .nullable()
      .parse(await this.execute("get_weekly_plan", { weekName }, user));
  };

  private getPersonalBests: DataProvider["getPersonalBests"] = async (user, asof) => {
    return z
      .array(
        z.object({
          distance: z.string(),
          timeSec: z.number(),
          achievedAt: nullableText,
          activityLabelId: z.string().min(1),
        }),
      )
      .parse(await this.execute("get_personal_bests", { asof }, user));
  };

  private getRaceCalendarContext: DataProvider["getRaceCalendarContext"] = async (raceId) => {
    const output = await this.execute("get_race_calendar_detail", { raceId });
    const response = z
      .looseObject({ race_event_id: z.number().int(), items: z.array(z.unknown()) })
      .nullable()
      .parse(output);
    if (response !== null && response.race_event_id !== raceId) throw new Error("Gateway returned a different race than requested");
    return response as Awaited<ReturnType<DataProvider["getRaceCalendarContext"]>>;
  };

  private searchRaceCalendar: DataProvider["searchRaceCalendar"] = async (options) => {
    const dateFrom = options.dateFrom ?? options.asofDate;
    const dateTo = options.dateTo ?? addDays(dateFrom, 90);
    return z
      .array(
        z.object({
          race_event_id: z.number().int().positive(),
          name: z.string(),
          name_cn: nullableText,
          race_date: z.iso.date(),
          province: nullableText,
          city: nullableText,
          items: z.array(z.object({ item_type: z.string(), distance_km: nullableNumber })),
        }),
      )
      .parse(
        await this.execute("search_race_calendar", {
          dateFrom,
          dateTo,
          keyword: options.keyword,
          city: options.city,
          itemType: options.itemType,
          limit: options.limit,
        }),
      );
  };

  async setActivityFeelNote(userId: string, labelId: string, feelNote: string): Promise<void> {
    const output = await this.execute("set_activity_feel", { labelId, feelNote }, userId);
    z.null().parse(output);
  }

  async execute(tool: string, input: Record<string, unknown>, userId?: string): Promise<unknown> {
    const turn = this.turns.getStore();
    const pack = currentSkillPack();
    const pinned = pack?.dependency(tool);
    const throughPack = Boolean(pack && pinned?.available && pinned.access === "read");
    const version = throughPack ? pinned?.version : this.config.versions[tool];
    if (!turn || !version || (userId !== undefined && userId !== turn.userId)) {
      throw new Error(`Gateway call lacks a grant or trusted turn for ${tool}`);
    }
    const attempt: SkillPackCall = { tool_id: tool, tool_version: version, outcome: "failed" };
    let verifiedOutput: unknown;
    try {
      const output = await this.call(tool, version, throughPack ? pack : undefined, input, turn, attempt);
      verifiedOutput = output;
      return output;
    } finally {
      if (throughPack) pack?.record(attempt, verifiedOutput);
    }
  }

  private async call(
    tool: string,
    version: number,
    pack: ActiveSkillPack | undefined,
    input: Record<string, unknown>,
    turn: ToolTurn,
    attempt: SkillPackCall,
  ): Promise<unknown> {
    const response = await this.fetchImpl(`${this.config.baseUrl.replace(/\/$/, "")}/internal/coach/tool-calls`, {
      method: "POST",
      headers: { "content-type": "application/json", "x-gateway-token": this.config.token },
      body: JSON.stringify({
        tool_id: tool,
        tool_version: version,
        ...(pack ? { skill_id: pack.snapshot.skill_id, skill_version: pack.snapshot.version } : {}),
        context_ref: { user_id: turn.userId, asof: turn.asof },
        turn_id: turn.id,
        input,
      }),
      redirect: "error",
      signal: AbortSignal.timeout(12_000),
    });
    const payload: unknown = await response.json();
    if (!response.ok) {
      const failure = failureEnvelope.safeParse(payload);
      if (failure.data?.call_id !== undefined) attempt.call_id = failure.data.call_id;
      log.warn({ status: response.status, tool, callId: failure.data?.call_id, turnId: turn.id, code: failure.data?.error }, "Gateway tool call failed");
      throw new Error(`Gateway tool ${tool} failed (${response.status}, ${failure.data?.error ?? "unknown_error"})`);
    }
    const result = envelope.parse(payload);
    if (result.tool_id !== tool || result.tool_version !== version || result.output === undefined) {
      throw new Error(`Gateway returned a different tool contract for ${tool}`);
    }
    attempt.call_id = result.call_id;
    if (tool === "get_activity_details" && result.output !== null) {
      const { coach } = z.object({ coach: activity.pick({ userId: true, labelId: true }) }).parse(result.output);
      if (coach.userId !== turn.userId || coach.labelId !== input.labelId) throw new Error("Gateway returned a different activity than requested");
    }
    if (tool === "get_activities_by_date_range") {
      const rows = z
        .array(activity.pick({ userId: true }))
        .max(activityPageSize)
        .parse(result.output);
      if (rows.some((row) => row.userId !== turn.userId)) throw new Error("Gateway returned another athlete's activity");
    }
    attempt.outcome = result.outcome;
    if (result.data_source_id !== undefined) attempt.data_source_id = result.data_source_id;
    if (result.data_source_version !== undefined) attempt.data_source_version = result.data_source_version;
    log.info(
      { tool, callId: result.call_id, turnId: turn.id, version, ...(pack ? { skill: pack.snapshot.skill_id, skillVersion: pack.snapshot.version } : {}) },
      "Gateway tool call completed",
    );
    return result.output;
  }
}
