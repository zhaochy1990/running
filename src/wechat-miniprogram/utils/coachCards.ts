// 教练结构化产物卡片注册表 —— 配套 utils/coachCards.check.mts 自检
// （`node --import ./utils/ts-resolve-hooks.mjs utils/coachCards.check.mts`）。
//
// 后端（coach_agent_api publicResponse）按本轮 intent 把结构化产物以
// `done.card = { $type, data }` 信封下发；这里把信封翻译成聊天气泡里的
// 通知卡片展示属性（标题/副标题/角标/CTA/目标页面），聊天页与卡片组件
// 不感知各产物类型的细节。已注册 race-strategy / master-plan，未来
// weekly-plan 再加一条（接入指南见 docs/coach_agent/structured-artifacts.md）。
//
// 历史自愈：后端防御解析上线前，弱模型曾把信封 JSON 当正文写进会话历史；
// parseLeakedEnvelope 用同一套形状校验把这类历史文本捞回成卡片信封。

import type { CoachHistoryMessage, CoachSessionTarget } from '../services/coach';
import type { MasterPlanCard, MasterPlanFormCard } from '../services/master-plan';
import type { RaceStrategy } from '../services/race-strategy';
import type { PlanJobPollResponse } from '../services/plan-jobs';
import { shanghaiShiftDays, shanghaiWeekdayLabel, weekFolderName } from './date';
import type { CustomWorkoutCard, WeeklyPlanContentStructured, WeeklyPlanDetail, WorkoutOpCard } from '../types/plan';
import type { CoachChartSpec, SegmentChartItem } from './coachChartLayout';
import { theme } from './theme';

export interface CoachCardMetric {
  label: string;
  value: string;
  unit?: string;
  tone?: 'default' | 'accent' | 'positive' | 'warning';
}

export interface RunReviewSegmentWire {
  index: number;
  label: string;
  distance_m: number | null;
  duration_s: number | null;
  pace_s_km: number | null;
  avg_hr: number | null;
  kind: 'work' | 'recovery' | 'split';
}

export interface SkillPackEvidenceWire {
  tool_id: string;
  version: number;
  status: 'satisfied' | 'failed' | 'missing';
  call_id?: string;
}

export interface RunReviewCardData {
  schema_version: 1;
  activity: {
    label_id: string;
    name: string;
    date: string;
    sport: string;
    distance_km: number | null;
    duration_s: number | null;
    avg_pace_s_km: number | null;
    avg_hr: number | null;
    max_hr: number | null;
    avg_cadence: number | null;
    ascent_m: number | null;
    stride_dose: number | null;
  };
  segments: RunReviewSegmentWire[];
  segment_source: 'laps' | 'kilometer_splits' | 'none';
  data_as_of: string;
  missing_notes: string[];
  evidence: SkillPackEvidenceWire[];
}

export interface TrainingStatusLoadPointWire {
  date: string;
  training_dose: number | null;
  acute_load: number | null;
  chronic_load: number | null;
  form: number | null;
}

export interface TrainingStatusRecoveryPointWire {
  date: string;
  hrv: number | null;
  rhr: number | null;
}

export interface TrainingStatusCardData {
  schema_version: 1;
  as_of: string;
  date_range: { from: string; to: string };
  load?: {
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
    series: TrainingStatusLoadPointWire[];
  };
  recovery?: {
    available: boolean;
    data_through: string | null;
    hrv_unit: string;
    rhr_unit: string;
    hrv_baseline: { low: number; high: number; provider: string; date: string } | null;
    latest: { date: string; hrv: number | null; rhr: number | null } | null;
    series: TrainingStatusRecoveryPointWire[];
  };
  coverage_note: string | null;
  missing_notes: string[];
  evidence: SkillPackEvidenceWire[];
}

export interface SkillPackResultItemWire {
  skill_id: string;
  name: string;
  version: number | null;
  digest: string;
  path: string[];
  outcome: 'ok' | 'evidence_incomplete';
  summary?: string;
  card?: CoachCardWire;
  evidence: SkillPackEvidenceWire[];
}

export interface SkillPackResultsCardData {
  packs: SkillPackResultItemWire[];
}

export interface CoachCardPackSummary {
  skill_id: string;
  name: string;
  versionLabel: string;
  pathLabel: string;
  outcome: 'ok' | 'evidence_incomplete';
  evidenceCount: number;
}

/** done.card 的 wire 形态镜像（$type = 双端约定的渲染器 key）。 */
export interface CoachCardWire {
  $type: string;
  data: unknown;
}

/** 聊天气泡里的通知卡片（展示属性全部由注册表产出，组件只管渲染）。 */
export interface CoachCardView {
  /** 渲染器 key（wxml 分发用），如 'race-strategy'。 */
  type: string;
  /** 卡片图标（assets 路径）。 */
  icon: string;
  title: string;
  subtitle: string;
  /** 角标（如「初稿」）；空则不显示。 */
  badge: string;
  /** CTA 按钮文案；空则不渲染按钮。 */
  buttonText: string;
  /** 次级动作按钮文案（如 master-plan 的「放弃」）；空则不渲染。 */
  secondaryButtonText: string;
  /** CTA 目标页面（含 query）；空则卡片不可跳转。 */
  url: string;
  /** 报告页与策略草稿使用同一个赛事 ID。 */
  raceId?: number;
  /** 产物本体：tap 时经 storage 交接给目标页（如报告页草稿模式）。 */
  data: unknown;
  /**
   * 摘要即卡片（master-plan 模式）：true 时聊天页在卡片头部下方继续渲染
   * markdown 正文摘要，卡片不替代正文——没有独立详情页的产物靠它把完整
   * 摘要留在会话里。
   */
  inlineBody: boolean;
  meta?: string;
  statusTone?: 'accent' | 'success' | 'warning' | 'neutral';
  metrics?: CoachCardMetric[];
  charts?: CoachChartSpec[];
  notes?: string[];
  emptyText?: string;
  packs?: CoachCardPackSummary[];
  subCards?: CoachCardView[];
  stackedActions?: boolean;
}

/** 策略内容的形状校验（RaceStrategySchema 的鸭子类型版；数值口径由后端 zod 把关）。
 * 注意与 services/race-strategy.ts 的 storage 守卫刻意各自独立：那边不能
 * runtime import utils（会把 enum 链拖进 node 自检的 strip-only 运行时）。 */
function isRaceStrategyLike(value: unknown): value is RaceStrategy & { race_event_id?: unknown } {
  if (value == null || typeof value !== 'object') return false;
  const v = value as Record<string, unknown>;
  return (
    typeof v.race_name === 'string' && v.race_name.length > 0 &&
    typeof v.item_type === 'string' && v.item_type.length > 0 &&
    typeof v.target_finish_time === 'string' &&
    Array.isArray(v.pace_segments) && v.pace_segments.length > 0
  );
}

/** 计划卡内容的形状校验（MasterPlanCardSchema 的鸭子类型版，同上口径）。 */
function isMasterPlanCardLike(value: unknown): value is MasterPlanCard {
  if (value == null || typeof value !== 'object') return false;
  const v = value as Record<string, unknown>;
  const goal = v.goal as Record<string, unknown> | undefined;
  return (
    goal != null && typeof goal === 'object' &&
    typeof goal.race_name === 'string' && goal.race_name.length > 0 &&
    typeof v.total_weeks === 'number' && v.total_weeks > 0
  );
}

/** 表单卡内容的形状校验（MasterPlanFormCardSchema 的鸭子类型版）：字段允许
 * 空串（待用户填写），只校验结构与枚举。 */
function isMasterPlanFormCardLike(value: unknown): value is MasterPlanFormCard {
  if (value == null || typeof value !== 'object') return false;
  const v = value as Record<string, unknown>;
  const goal = v.goal as Record<string, unknown> | undefined;
  const availability = v.availability as Record<string, unknown> | undefined;
  return (
    goal != null && typeof goal === 'object' &&
    typeof goal.race_name === 'string' &&
    (goal.distance === 'FM' || goal.distance === 'HM') &&
    typeof goal.race_date === 'string' &&
    typeof goal.target_time === 'string' &&
    availability != null && typeof availability === 'object' &&
    Array.isArray(availability.weekly_days) &&
    // preferred_long_run_day: weekday | null；未给出按 null 容忍（旧信封）。
    typeof v.base === 'string' &&
    typeof v.restriction === 'string'
  );
}

/** 自建课卡片内容的形状校验（CustomWorkoutCardSchema 的鸭子类型版，同上口径）。 */
function isCustomWorkoutCardLike(value: unknown): value is CustomWorkoutCard {
  if (value == null || typeof value !== 'object') return false;
  const v = value as Record<string, unknown>;
  const spec = v.spec as Record<string, unknown> | undefined;
  return (
    typeof v.save_token === 'string' && v.save_token.length > 0 &&
    typeof v.date === 'string' && /^\d{4}-\d{2}-\d{2}$/.test(v.date) &&
    typeof v.name === 'string' && v.name.length > 0 &&
    typeof v.summary === 'string' && v.summary.length > 0 &&
    spec != null && typeof spec === 'object' && Array.isArray(spec.blocks) && spec.blocks.length > 0
  );
}

/** workout-op 确认卡内容的形状校验（WorkoutOpCard 的鸭子类型版，同上口径）：
 * workout_id/date/name 必填，op ∈ delete|move，move 须 new_date。 */
function isWorkoutOpCardLike(value: unknown): value is WorkoutOpCard {
  if (value == null || typeof value !== 'object') return false;
  const v = value as Record<string, unknown>;
  const isYmd = (s: unknown): s is string => typeof s === 'string' && /^\d{4}-\d{2}-\d{2}$/.test(s);
  if (
    (v.op !== 'delete' && v.op !== 'move') ||
    typeof v.workout_id !== 'string' || v.workout_id.length === 0 ||
    !isYmd(v.date) ||
    typeof v.name !== 'string' || v.name.length === 0
  ) {
    return false;
  }
  if (v.op === 'move' && !isYmd(v.new_date)) return false;
  return true;
}

/** 「2026-10-20」→「10月20日」（卡片副标题/主 CTA/确认弹窗文案用）。 */
export function shanghaiMonthDayLabel(ymd: string): string {
  const [, m, d] = ymd.split('-');
  return `${Number(m)}月${Number(d)}日`;
}

function raceStrategyCard(strategy: RaceStrategy, raceId?: number): CoachCardView {
  return {
    type: 'race-strategy',
    icon: '/assets/icons/flag.svg',
    title: '比赛策略已生成',
    subtitle: `${strategy.race_name} · 目标 ${strategy.target_finish_time}，含 ${strategy.pace_segments.length} 段配速与补给计划`,
    badge: '初稿',
    buttonText: raceId ? '查看详情' : '',
    secondaryButtonText: '',
    url: raceId ? `/pages/race-center/strategy/strategy?id=${raceId}` : '',
    raceId,
    data: strategy,
    inlineBody: !raceId,
  };
}

/** done.card → 卡片视图；无法渲染的信封降级走 markdown。 */
export function buildCoachCard(card: unknown, target: CoachSessionTarget | undefined): CoachCardView | null {
  if (card == null || typeof card !== 'object') return null;
  const wire = card as Partial<CoachCardWire>;
  if (typeof wire.$type !== 'string' || wire.$type.length === 0) return null;
  if (wire.$type === 'weekly-plan-job') {
    const data = wire.data as Partial<WeeklyJob> | null;
    if (!data || typeof data.job_id !== 'string' || !/^[a-zA-Z0-9_-]{1,128}$/.test(data.job_id)) return null;
    const start = data.week_start;
    if (typeof start !== 'string' || shanghaiWeekdayLabel(start) !== '周一' || shanghaiShiftDays(start, 0) !== start) return null;
    return {
      type: wire.$type,
      icon: '/assets/icons/calendar_month.svg',
      title: '周课表',
      meta: '按当前训练计划整批排课',
      subtitle: `${shanghaiMonthDayLabel(start)} — ${shanghaiMonthDayLabel(shanghaiShiftDays(start, 6))}`,
      badge: '已提交',
      buttonText: '查看排课进度',
      secondaryButtonText: '',
      url: '',
      data,
      inlineBody: false,
    };
  }
  if (wire.$type === 'race-strategy') {
    if (!isRaceStrategyLike(wire.data)) return null;
    const strategy = wire.data;
    const eventId = strategy.race_event_id;
    const raceId = typeof eventId === 'number' && Number.isSafeInteger(eventId) && eventId > 0
      ? eventId
      : target?.kind === 'race' ? target.race_event_id ?? undefined : undefined;
    return raceStrategyCard(strategy, raceId);
  }
  if (wire.$type === 'race-strategy-offer') {
    return {
      type: wire.$type,
      icon: '/assets/icons/flag.svg',
      title: '比赛策略',
      subtitle: '',
      badge: '',
      buttonText: '生成比赛策略',
      secondaryButtonText: '',
      url: '',
      data: wire.data,
      inlineBody: true,
    };
  }
  if (wire.$type === 'master-plan-form') {
    if (!isMasterPlanFormCardLike(wire.data)) return null;
    const form = wire.data;
    // 交互表单卡（#1024 R2）：卡头文案由注册表产出，表单本体与「生成我的
    // 训练计划」CTA 在 components/master-plan-form-card 内（提交不经
    // onCardCta），聊天页只按 type 换渲染器。
    return {
      type: wire.$type,
      icon: '',
      title: '你的下一程',
      subtitle: masterPlanFormSubtitle(form),
      badge: '',
      buttonText: '',
      secondaryButtonText: '',
      url: '',
      data: form,
      inlineBody: false,
    };
  }
  if (wire.$type === 'master-plan') {
    if (!isMasterPlanCardLike(wire.data)) return null;
    const plan = wire.data;
    // 摘要即卡片（#428：不做独立详情页）：卡片头部之下渲染 markdown 摘要正文。
    // #585 apply-from-content：带 content+apply_token 的卡片出「应用」单 CTA
    // （动作型，聊天页 onCardCta 直调用户端 apply 端点，不走 url 跳转）；降级
    // 卡片与 #585 之前的旧卡片（只带 plan_id）保持纯展示，旧卡片点不动。
    const applicable =
      typeof plan.apply_token === 'string' &&
      plan.apply_token.length > 0 &&
      plan.content != null && typeof plan.content === 'object';
    return {
      type: wire.$type,
      icon: '/assets/icons/calendar_month.svg',
      title: '赛季训练计划已生成',
      subtitle: masterPlanSubtitle(plan),
      badge: '初稿',
      buttonText: applicable ? '应用' : '',
      secondaryButtonText: '',
      url: '',
      data: plan,
      inlineBody: true,
    };
  }
  if (wire.$type === 'custom-workout') {
    if (!isCustomWorkoutCardLike(wire.data)) return null;
    const card = wire.data;
    const dayLabel = shanghaiMonthDayLabel(card.date);
    const notes = customWorkoutSegmentNotes(card);
    if (card.reissue === true) {
      return {
        type: wire.$type,
        icon: '/assets/icons/directions_run.svg',
        title: '训练课已调整',
        subtitle: `将更新 ${dayLabel} · ${card.name}`,
        badge: '待保存',
        ...(notes ? { notes } : {}),
        buttonText: `保存到${dayLabel}`,
        secondaryButtonText: '推送到手表',
        url: '',
        data: card,
        inlineBody: false,
      };
    }
    return {
      type: wire.$type,
      icon: '/assets/icons/directions_run.svg',
      title: '训练课已创建',
      subtitle: `${dayLabel} · ${card.summary}`,
      badge: '待保存',
      ...(notes ? { notes } : {}),
      buttonText: `保存到${dayLabel}`,
      secondaryButtonText: '推送到手表',
      url: '',
      data: card,
      inlineBody: false,
    };
  }
  if (wire.$type === 'workout-op') {
    if (!isWorkoutOpCardLike(wire.data)) return null;
    const op = wire.data;
    const dayLabel = shanghaiMonthDayLabel(op.date);
    // 单 CTA 确认卡（devops#698）：删除走双重确认（聊天页 modal）+ 现有软删
    // 端点；改期走 T1 move 端点。均无次级按钮、不可跳转（动作型卡片）。
    // inlineBody=false 卡片替代正文（10-23 用户拍板：确认卡信息自足，教练的
    // 文字确认冗余不显示；正文仍随 done.message 下发，供旧版 mp 降级）。
    if (op.op === 'delete') {
      return {
        type: wire.$type,
        icon: '/assets/icons/delete.svg',
        title: '删除训练课',
        // 已推送课（T2 pushed）：软删会 best-effort 清手表副本，提前告知。
        subtitle: op.pushed
          ? `${dayLabel} · ${op.name} · 删除将同步移除手表副本`
          : `${dayLabel} · ${op.name}`,
        badge: '待确认',
        buttonText: '确认删除',
        secondaryButtonText: '',
        url: '',
        data: op,
        inlineBody: false,
      };
    }
    return {
      type: wire.$type,
      icon: '/assets/icons/schedule.svg',
      title: '训练课改期',
      subtitle: `${dayLabel} → ${shanghaiMonthDayLabel(op.new_date)} · ${op.name}`,
      badge: '待确认',
      buttonText: '确认改期',
      secondaryButtonText: '',
      url: '',
      data: op,
      inlineBody: false,
    };
  }
  if (wire.$type === 'run-review') {
    if (!isRunReviewCardLike(wire.data)) return null;
    return buildRunReviewCardView(wire.data);
  }
  if (wire.$type === 'training-status') {
    if (!isTrainingStatusCardLike(wire.data)) return null;
    return buildTrainingStatusCardView(wire.data);
  }
  if (wire.$type === 'skill-pack-results') {
    if (!isSkillPackResultsCardLike(wire.data)) return null;
    return buildSkillPackResultsCardView(wire.data, target);
  }
  return null;
}

function isYmdString(value: unknown): value is string {
  return typeof value === 'string' && /^\d{4}-\d{2}-\d{2}$/.test(value);
}

function isEvidenceListLike(value: unknown): value is SkillPackEvidenceWire[] {
  if (!Array.isArray(value)) return false;
  return value.every((entry) => {
    if (entry == null || typeof entry !== 'object') return false;
    const row = entry as Record<string, unknown>;
    return (
      typeof row.tool_id === 'string' &&
      row.tool_id.length > 0 &&
      typeof row.version === 'number' &&
      Number.isInteger(row.version) &&
      row.version > 0 &&
      (row.status === 'satisfied' || row.status === 'failed' || row.status === 'missing') &&
      (row.status !== 'satisfied' || (typeof row.call_id === 'string' && row.call_id.length > 0))
    );
  });
}

function isRunReviewCardLike(value: unknown): value is RunReviewCardData {
  if (value == null || typeof value !== 'object') return false;
  const v = value as Record<string, unknown>;
  const act = v.activity as Record<string, unknown> | undefined;
  return (
    v.schema_version === 1 &&
    act != null &&
    typeof act === 'object' &&
    typeof act.label_id === 'string' &&
    act.label_id.length > 0 &&
    typeof act.name === 'string' &&
    act.name.length > 0 &&
    isYmdString(act.date) &&
    Array.isArray(v.segments) &&
    isYmdString(v.data_as_of) &&
    Array.isArray(v.missing_notes) &&
    isEvidenceListLike(v.evidence) &&
    v.evidence.length > 0
  );
}

function isTrainingStatusCardLike(value: unknown): value is TrainingStatusCardData {
  if (value == null || typeof value !== 'object') return false;
  const v = value as Record<string, unknown>;
  const range = v.date_range as Record<string, unknown> | undefined;
  const load = v.load as Record<string, unknown> | undefined;
  const recovery = v.recovery as Record<string, unknown> | undefined;
  const hasLoad = load != null && typeof load === 'object' && typeof load.available === 'boolean' && Array.isArray(load.series);
  const hasRecovery = recovery != null && typeof recovery === 'object' && typeof recovery.available === 'boolean' && Array.isArray(recovery.series);
  return (
    v.schema_version === 1 &&
    isYmdString(v.as_of) &&
    range != null &&
    typeof range === 'object' &&
    isYmdString(range.from) &&
    isYmdString(range.to) &&
    range.from <= range.to &&
    (hasLoad || hasRecovery) &&
    Array.isArray(v.missing_notes) &&
    isEvidenceListLike(v.evidence) &&
    v.evidence.length > 0
  );
}

function isSkillPackResultsCardLike(value: unknown): value is SkillPackResultsCardData {
  if (value == null || typeof value !== 'object') return false;
  const v = value as Record<string, unknown>;
  if (!Array.isArray(v.packs) || v.packs.length === 0) return false;
  return v.packs.every((entry) => {
    if (entry == null || typeof entry !== 'object') return false;
    const row = entry as Record<string, unknown>;
    return (
      typeof row.skill_id === 'string' &&
      row.skill_id.length > 0 &&
      typeof row.name === 'string' &&
      row.name.length > 0 &&
      Array.isArray(row.path) &&
      row.path.length > 0 &&
      (row.outcome === 'ok' || row.outcome === 'evidence_incomplete') &&
      isEvidenceListLike(row.evidence)
    );
  });
}

function formatPaceSeconds(seconds: number | null): string {
  if (seconds == null || !Number.isFinite(seconds) || seconds <= 0) return '—';
  const rounded = Math.round(seconds);
  const mins = Math.floor(rounded / 60);
  const secs = rounded % 60;
  return `${mins}'${String(secs).padStart(2, '0')}"`;
}

function formatDurationCompact(seconds: number | null): string {
  if (seconds == null || !Number.isFinite(seconds) || seconds <= 0) return '—';
  const total = Math.round(seconds);
  const hours = Math.floor(total / 3600);
  const mins = Math.floor((total % 3600) / 60);
  const secs = total % 60;
  if (hours > 0) return `${hours}:${String(mins).padStart(2, '0')}:${String(secs).padStart(2, '0')}`;
  return `${mins}:${String(secs).padStart(2, '0')}`;
}

const SPORT_LABELS: Readonly<Record<string, string>> = {
  running: '跑步',
  run: '跑步',
  run_outdoor: '户外跑',
  outdoor_running: '户外跑',
  run_indoor: '室内跑',
  indoor_running: '室内跑',
  run_treadmill: '跑步机',
  treadmill: '室内跑',
  run_track: '场地跑',
  track_running: '场地跑',
  track: '场地跑',
  run_trail: '越野跑',
  trail_running: '越野跑',
  trail: '越野跑',
};

function sportDisplayName(sport: string): string {
  const key = sport.trim().toLowerCase();
  return SPORT_LABELS[key] ?? sport;
}

function sampleSegmentItems(items: SegmentChartItem[], limit: number): SegmentChartItem[] {
  if (items.length <= limit) return items;
  const picked: SegmentChartItem[] = [];
  for (let i = 0; i < limit; i += 1) {
    const idx = Math.round((i * (items.length - 1)) / (limit - 1));
    picked.push(items[idx]);
  }
  return picked;
}

function buildRunReviewCardView(data: RunReviewCardData): CoachCardView {
  const act = data.activity;
  const metrics: CoachCardMetric[] = [
    { label: '距离', value: act.distance_km != null ? act.distance_km.toFixed(2) : '—', unit: act.distance_km != null ? 'km' : undefined },
    { label: '用时', value: formatDurationCompact(act.duration_s) },
    { label: '均配速', value: formatPaceSeconds(act.avg_pace_s_km), unit: act.avg_pace_s_km != null ? '/km' : undefined, tone: 'accent' },
    { label: '均心率', value: act.avg_hr != null ? String(Math.round(act.avg_hr)) : '—', unit: act.avg_hr != null ? 'bpm' : undefined },
  ];
  if (act.stride_dose != null && act.avg_cadence != null) {
    metrics.push(
      { label: '训练负荷', value: String(Math.round(act.stride_dose)), unit: '分' },
      { label: '均步频', value: String(Math.round(act.avg_cadence)), unit: 'spm' },
    );
  } else if (act.stride_dose != null && act.ascent_m != null) {
    metrics.push(
      { label: '训练负荷', value: String(Math.round(act.stride_dose)), unit: '分' },
      { label: '累计爬升', value: String(Math.round(act.ascent_m)), unit: 'm' },
    );
  }
  const allSegmentItems: SegmentChartItem[] = data.segments
    .filter((segment) => segment.pace_s_km != null && segment.pace_s_km > 0)
    .map((segment) => ({
      label: segment.label,
      paceSeconds: segment.pace_s_km,
      paceText: formatPaceSeconds(segment.pace_s_km),
      avgHr: segment.avg_hr,
      kind: segment.kind,
    }));
  const displayItems = sampleSegmentItems(allSegmentItems, 8);
  const charts: CoachChartSpec[] =
    displayItems.length >= 2
      ? [
          {
            kind: 'segments',
            title: data.segment_source === 'laps' ? '工作段对比' : '逐公里配速对比',
            unit: 'min/km',
            subtitle: allSegmentItems.length > displayItems.length ? `抽样 ${displayItems.length} / 共 ${data.segments.length} 段` : `共 ${data.segments.length} 段`,
            items: displayItems,
          },
        ]
      : [];
  const labelId = encodeURIComponent(act.label_id);
  return {
    type: 'run-review',
    icon: '/assets/icons/directions_run.svg',
    title: act.name,
    subtitle: `${act.date} · ${sportDisplayName(act.sport)}`,
    badge: '跑步复盘',
    meta: `数据截止 ${data.data_as_of}`,
    statusTone: 'accent',
    metrics,
    charts,
    notes: data.missing_notes,
    buttonText: '查看活动详情',
    secondaryButtonText: '',
    url: `/pages/activity-detail/activity-detail?labelId=${labelId}`,
    data,
    inlineBody: true,
    stackedActions: true,
  };
}

function buildTrainingStatusCardView(data: TrainingStatusCardData): CoachCardView {
  const hasLoad = data.load != null;
  const hasRecovery = data.recovery != null;
  const title = hasLoad && hasRecovery ? '训练状态与恢复' : hasRecovery ? '恢复趋势分析' : '训练负荷趋势';
  const metrics: CoachCardMetric[] = [];
  const charts: CoachChartSpec[] = [];

  if (data.load && data.load.available) {
    const latest = data.load.latest;
    metrics.push(
      { label: '急性负荷', value: latest?.acute_load != null ? String(Math.round(latest.acute_load)) : '—', unit: latest?.acute_load != null ? data.load.unit : undefined },
      { label: '慢性负荷', value: latest?.chronic_load != null ? String(Math.round(latest.chronic_load)) : '—', unit: latest?.chronic_load != null ? data.load.unit : undefined },
      {
        label: '状态 Form',
        value: latest?.form != null ? (latest.form > 0 ? `+${Math.round(latest.form)}` : String(Math.round(latest.form))) : '—',
        unit: latest?.form != null ? data.load.unit : undefined,
        tone: latest?.form != null ? (latest.form >= 0 ? 'positive' : latest.form < -20 ? 'warning' : 'default') : 'default',
      },
    );
    if (data.load.series.length >= 2) {
      charts.push({
        kind: 'series',
        title: '训练负荷趋势（急性 / 慢性）',
        unit: data.load.unit,
        subtitle: data.load.data_through ? `截止 ${data.load.data_through}` : undefined,
        dates: data.load.series.map((p) => p.date),
        lines: [
          { name: '急性', color: theme.accent, values: data.load.series.map((p) => p.acute_load) },
          { name: '慢性', color: theme.info, values: data.load.series.map((p) => p.chronic_load) },
        ],
      });
    }
  }

  if (data.recovery && data.recovery.available) {
    const latest = data.recovery.latest;
    const base = data.recovery.hrv_baseline;
    metrics.push(
      { label: '最新 HRV', value: latest?.hrv != null ? String(Math.round(latest.hrv)) : '—', unit: latest?.hrv != null ? data.recovery.hrv_unit : undefined, tone: 'accent' },
      { label: '静息心率', value: latest?.rhr != null ? String(Math.round(latest.rhr)) : '—', unit: latest?.rhr != null ? data.recovery.rhr_unit : undefined },
    );
    if (base) {
      metrics.push({ label: 'HRV 基线', value: `${Math.round(base.low)}–${Math.round(base.high)}`, unit: data.recovery.hrv_unit });
    }
    if (data.recovery.series.length >= 2) {
      const hrvCount = data.recovery.series.filter((p) => p.hrv != null).length;
      if (hrvCount >= 2) {
        charts.push({
          kind: 'series',
          title: 'HRV 夜间趋势',
          unit: data.recovery.hrv_unit,
          subtitle: base ? `基线 ${Math.round(base.low)}–${Math.round(base.high)} ${data.recovery.hrv_unit}` : undefined,
          dates: data.recovery.series.map((p) => p.date),
          lines: [{ name: 'HRV', color: theme.success, values: data.recovery.series.map((p) => p.hrv) }],
          band: base ? { low: base.low, high: base.high, label: `正常区间 ${Math.round(base.low)}–${Math.round(base.high)} ${data.recovery.hrv_unit}` } : null,
        });
      }
      const rhrCount = data.recovery.series.filter((p) => p.rhr != null).length;
      if (rhrCount >= 2) {
        charts.push({
          kind: 'series',
          title: '静息心率趋势',
          unit: data.recovery.rhr_unit,
          subtitle: data.recovery.data_through ? `截止 ${data.recovery.data_through}` : undefined,
          dates: data.recovery.series.map((p) => p.date),
          lines: [{ name: '静息心率', color: theme.warning, values: data.recovery.series.map((p) => p.rhr) }],
        });
      }
    }
  }

  const throughDates = [data.load?.data_through, data.recovery?.data_through].filter((d): d is string => Boolean(d)).sort();
  const dataThrough = throughDates.length > 0 ? throughDates[throughDates.length - 1] : null;
  const anyAvailable = Boolean(data.load?.available || data.recovery?.available);
  const notes = [...(data.coverage_note ? [data.coverage_note] : []), ...data.missing_notes];

  return {
    type: 'training-status',
    icon: '/assets/icons/calendar_month.svg',
    title,
    subtitle: `${data.date_range.from} 至 ${data.date_range.to}`,
    badge: '训练状态',
    meta: dataThrough ? `数据截止 ${dataThrough}` : `查询基准 ${data.as_of}`,
    statusTone: anyAvailable ? 'success' : 'warning',
    metrics,
    charts,
    emptyText: anyAvailable ? undefined : '所查窗口内暂无可用的负荷或恢复数据',
    notes,
    buttonText: '查看训练状态',
    secondaryButtonText: '',
    url: '/pages/training-status/training-status',
    data,
    inlineBody: true,
    stackedActions: true,
  };
}

function buildSkillPackResultsCardView(data: SkillPackResultsCardData, target: CoachSessionTarget | undefined): CoachCardView {
  const root = data.packs[0];
  const subPacks = data.packs.slice(1);
  const subCards: CoachCardView[] = [];
  for (const pack of subPacks) {
    if (pack.card) {
      const built = buildCoachCard(pack.card, target);
      if (built) subCards.push(built);
    }
  }
  const packs: CoachCardPackSummary[] = data.packs.map((pack) => ({
    skill_id: pack.skill_id,
    name: pack.name,
    versionLabel: pack.version != null ? `v${pack.version}` : '草稿',
    pathLabel: pack.path.join(' › '),
    outcome: pack.outcome,
    evidenceCount: pack.evidence.filter((e) => e.status === 'satisfied').length,
  }));
  return {
    type: 'skill-pack-results',
    icon: '/assets/icons/calendar_month.svg',
    title: root.name,
    subtitle: subPacks.length > 0 ? `已综合 ${subPacks.map((p) => p.name).join('、')}` : root.skill_id,
    badge: '组合分析',
    statusTone: 'accent',
    packs,
    subCards,
    buttonText: '',
    secondaryButtonText: '',
    url: '',
    data,
    inlineBody: true,
  };
}

const STEP_KIND_LABELS: Readonly<Record<string, string>> = {
  warmup: '热身',
  work: '主课',
  recovery: '恢复',
  cooldown: '放松',
  rest: '休息',
};

function formatWorkoutDuration(duration: { kind?: string; value?: number | null } | null | undefined): string {
  if (!duration || typeof duration.value !== 'number' || !Number.isFinite(duration.value) || duration.value <= 0) return '';
  if (duration.kind === 'distance_m') {
    return duration.value >= 1000 ? `${Math.round((duration.value / 1000) * 100) / 100}km` : `${Math.round(duration.value)}m`;
  }
  if (duration.kind === 'time_s') {
    const mins = Math.floor(duration.value / 60);
    const secs = Math.round(duration.value % 60);
    if (mins > 0 && secs > 0) return `${mins}分${secs}秒`;
    if (mins > 0) return `${mins}分钟`;
    return `${secs}秒`;
  }
  return '';
}

function formatWorkoutTarget(target: { kind?: string; low?: number | null; high?: number | null } | null | undefined): string {
  if (!target || typeof target.low !== 'number' || typeof target.high !== 'number') return '';
  if (target.kind === 'pace_s_km') {
    const low = formatPaceSeconds(target.low);
    const high = formatPaceSeconds(target.high);
    return low === high ? `${low}/km` : `${low}–${high}/km`;
  }
  if (target.kind === 'hr_bpm') {
    return `${Math.round(target.low)}–${Math.round(target.high)} bpm`;
  }
  if (target.kind === 'power_w') {
    return `${Math.round(target.low)}–${Math.round(target.high)} W`;
  }
  return '';
}

function formatWorkoutRest(rest: { kind?: string; value?: number | null } | null | undefined): string {
  if (!rest) return '';
  if (rest.kind === 'time_s') return formatWorkoutDuration(rest);
  if (rest.kind === 'hr_bpm' && typeof rest.value === 'number' && rest.value > 0) return `心率降至 ${Math.round(rest.value)}`;
  if (rest.kind === 'manual') return '手动按圈';
  return '';
}

function customWorkoutSegmentNotes(card: CustomWorkoutCard): string[] | undefined {
  const blocks = Array.isArray(card.spec?.blocks) ? card.spec.blocks : [];
  const multiSegment = blocks.length > 1 || blocks.some((block) => (block.repeat ?? 1) > 1 || (Array.isArray(block.steps) && block.steps.length > 1));
  if (!multiSegment) return undefined;
  const lines: string[] = [];
  for (const block of blocks) {
    const steps = Array.isArray(block.steps) ? block.steps : [];
    const repeat = typeof block.repeat === 'number' && block.repeat > 1 ? block.repeat : 1;
    const stepTexts = steps
      .map((step) => {
        const prefix = step.step_kind && step.step_kind !== 'work' ? `${STEP_KIND_LABELS[step.step_kind] ?? ''}：` : '';
        const dur = step.duration?.kind === 'open' ? '不定时长' : formatWorkoutDuration(step.duration);
        const tgt = formatWorkoutTarget(step.target);
        const rest = formatWorkoutRest(step.rest);
        const core = [dur, tgt ? `@ ${tgt}` : ''].filter(Boolean).join(' ');
        if (!core) return '';
        return `${prefix}${core}${rest ? `（组休 ${rest}）` : ''}`;
      })
      .filter(Boolean);
    if (stepTexts.length > 0) {
      const text = stepTexts.join(' + ');
      const group = stepTexts.length > 1 ? `（${text}）` : text;
      lines.push(repeat > 1 ? `${repeat}组 × ${group}` : text);
    }
  }
  return lines.length > 0 ? lines : undefined;
}

function masterPlanSubtitle(plan: MasterPlanCard): string {
  const distance = plan.goal.distance === 'FM' ? '全马' : '半马';
  const target = plan.goal.target_time ? `，目标 ${plan.goal.target_time}` : '';
  return `${plan.goal.race_name}（${distance}） · ${plan.total_weeks} 周备赛${target}`;
}

/** 表单卡副标题 = 预填摘要；空字段按「待填写」跳过，全空时给出确认提示。 */
function masterPlanFormSubtitle(form: MasterPlanFormCard): string {
  const parts: string[] = [];
  if (form.goal.race_name.trim()) parts.push(form.goal.race_name.trim());
  parts.push(form.goal.distance === 'FM' ? '全马' : '半马');
  if (form.goal.race_date.trim()) parts.push(form.goal.race_date.trim());
  if (form.goal.target_time.trim()) parts.push(`目标 ${form.goal.target_time.trim()}`);
  const weekly = form.availability.weekly_days.length;
  if (weekly > 0) parts.push(`每周 ${weekly} 练`);
  if (parts.length <= 1) return '按对话预填，请确认比赛与训练安排';
  return parts.join(' · ');
}

const STRUCTURED_RESPONSE_PREFIX = 'Returning structured response:';

export function parseLeakedRaceStrategyEnvelope(content: string): CoachCardWire | null {
  const trimmed = content.trim();
  const json = trimmed.startsWith(STRUCTURED_RESPONSE_PREFIX)
    ? trimmed.slice(STRUCTURED_RESPONSE_PREFIX.length).trimStart()
    : trimmed;
  const fence = /^```(?:json)?\s*\n([\s\S]*?)\n?```\s*$/.exec(json);
  const text = (fence?.[1] ?? json).trim();
  if (!text.startsWith('{')) return null;
  try {
    const parsed = JSON.parse(text) as Record<string, unknown>;
    if (parsed != null && typeof parsed === 'object') {
      if (parsed.disposition === 'return_direct' && parsed.content != null) {
        return { $type: 'race-strategy', data: parsed.content };
      }
      return { $type: 'race-strategy', data: parsed };
    }
  } catch {
    /* 非整段 JSON：按普通文本处理 */
  }
  return null;
}

function strategyLine(...fields: unknown[]): string {
  return fields.filter((value): value is string => typeof value === 'string' && value.trim().length > 0).join('｜');
}

function strategySection(title: string, items: readonly string[]): string {
  const lines = items.filter(item => typeof item === 'string' && item.trim()).map(item => `- ${item}`);
  return lines.length ? [`**${title}**`, ...lines].join('\n') : '';
}

function legacyStrategyMarkdown(strategy: RaceStrategy): string {
  const pace = strategy.pace_segments.map(row => strategyLine(
    row?.segment,
    row?.pace,
    typeof row?.segment_time === 'string' && row.segment_time.trim() ? `本段 ${row.segment_time}` : '',
    typeof row?.cumulative_time === 'string' && row.cumulative_time.trim() ? `累计 ${row.cumulative_time}` : '',
    row?.note,
  ));
  const fueling = Array.isArray(strategy.fueling_plan)
    ? strategy.fueling_plan.map(item => strategyLine(item?.time_point, item?.content))
    : [];
  const checklist = Array.isArray(strategy.fueling_checklist)
    ? strategy.fueling_checklist.map(item => strategyLine(
      typeof item?.item === 'string' && item.item.trim() && Number.isFinite(item.count)
        ? `${item.item} ×${item.count}`
        : item?.item,
      item?.note,
    ))
    : [];
  return [
    strategyLine(strategy.summary),
    strategySection('分段配速', pace),
    strategySection('补给计划', fueling),
    strategySection('补给打包清单', checklist),
    strategySection('赛道提示', Array.isArray(strategy.course_tips) ? strategy.course_tips : []),
    strategySection('天气提示', Array.isArray(strategy.weather_tips) ? strategy.weather_tips : []),
    strategyLine(strategy.basis_note),
  ].filter(Boolean).join('\n\n');
}

export function restoreCoachCard(message: Pick<CoachHistoryMessage, 'card' | 'content'>): {
  card: CoachCardView;
  content: string;
} | null {
  const { content } = message;
  const card = buildCoachCard(message.card, undefined);
  if (card) {
    if (card.type === 'race-strategy' && card.inlineBody && isRaceStrategyLike(card.data)
      && (!content.trim() || isRaceStrategyLike(parseLeakedRaceStrategyEnvelope(content)?.data))) {
      return { card, content: legacyStrategyMarkdown(card.data) };
    }
    return { card, content };
  }
  const strategy = parseLeakedRaceStrategyEnvelope(content)?.data;
  if (!isRaceStrategyLike(strategy)) return null;
  return { card: raceStrategyCard(strategy), content: legacyStrategyMarkdown(strategy) };
}

/** 流式正文是否「形似 JSON 泄漏」（旧后端防御）：呈现层换成占位文案。 */
export function looksLikeJsonText(text: string): boolean {
  const trimmed = text.trimStart();
  if (trimmed.startsWith('{')) return true;
  if (trimmed.startsWith(STRUCTURED_RESPONSE_PREFIX)) return true;
  return trimmed.slice(0, 120).includes('"disposition"');
}

export interface WeeklyJob {
  job_id: string;
  week_start: string;
}

const WEEKLY_FAILURE_NOTES: Record<string, string> = {
  rolling_fixed_session_conflict: '请在「训练」核对已有课程，调整冲突日期后再试。',
  rolling_evidence_missing: '训练负荷、分段或课程关联待核实，请向教练查询本次排课状态。',
  rolling_schedule_conflict: '按当前的可用训练日，这次排不出安全的课表，请检查可用训练日后再试。',
  rolling_dependency_pending: '请先核实或生成本周课表，再请求下周。',
  rolling_state_changed: '计划在排课期间发生了变化，请刷新训练计划后重新发送排课请求。',
  rolling_queue_unclaimed: '排课请求没能被处理，请重新发送排课请求。',
  publish_failed: '排课请求没能进入队列，请重新发送排课请求。',
};

function weeklySessionNotes(content: WeeklyPlanContentStructured): string[] {
  return [...content.sessions]
    .sort((a, b) => a.date.localeCompare(b.date) || a.session_index - b.session_index)
    .map((session) => `${shanghaiWeekdayLabel(session.date)}  ${session.kind === 'rest' ? '休息' : session.summary}`);
}

export function weeklyJobView(card: CoachCardView, job: PlanJobPollResponse, week?: WeeklyPlanDetail): CoachCardView {
  const request = card.data as WeeklyJob;
  if (job.job_id !== request.job_id || job.job_type !== 'generate_rolling_block') throw new Error('unexpected weekly job');
  const rolling = job.rolling;
  if (rolling !== undefined && rolling.week_start !== request.week_start) {
    return { ...card, badge: '暂无课表', statusTone: 'warning', notes: ['返回的周与请求不一致，请在「训练」里核实。'], buttonText: '' };
  }
  if (rolling?.state === 'stale') {
    return { ...card, badge: '计划已更新', statusTone: 'warning', notes: ['排课时的计划已经变化，请在「训练」里查看当前计划。'], buttonText: '查看训练计划', url: '/pages/training-plan/training-plan' };
  }
  if (job.status === 'queued' || job.status === 'running' || rolling?.state === 'pending') {
    return { ...card, badge: job.status === 'queued' ? '排队中' : `生成中 ${job.progress_pct}%`, buttonText: '刷新进度' };
  }
  if ((job.status === 'failed' && rolling?.state !== 'available') || rolling?.state === 'failed') {
    const code = job.error_code ?? '';
    return { ...card, badge: '未完成', statusTone: 'warning', notes: [(rolling?.missing_day ? rolling.missing_day + ' ' : '') + (WEEKLY_FAILURE_NOTES[code] ?? '本次排课失败，请重新发送排课请求。')], buttonText: '' };
  }
  if (rolling?.state === 'unverified') {
    return { ...card, badge: '待核实', statusTone: 'warning', notes: ['还没查到这一周的有效课表，请在「训练」里核实。'], buttonText: '' };
  }
  if (!rolling || rolling.scope_version !== 'rolling-scope/1' || !week || !rolling.plan_id ||
      (rolling.state !== 'available' && (rolling.state !== 'delivered' || job.status !== 'done')) ||
      rolling.master_plan_id !== week.master_plan_id || rolling.plan_id !== week.plan_id || rolling.revision !== week.revision ||
      week.week_name !== weekFolderName(request.week_start) || week.status !== 'active' || week.content_version !== 2 ||
      !week.content || typeof week.content !== 'object' || !week.content.sessions?.some(s => s.kind === 'run' && s.spec?.date === s.date &&
        s.date >= week.date_from && s.date <= week.date_to && 'blocks' in s.spec && s.spec.blocks.some(b => b.steps.length > 0))) {
    return { ...card, badge: '暂无课表', statusTone: 'warning', notes: ['未查到该计划的有效周课表，请核对当前训练计划。'] };
  }
  const notes = weeklySessionNotes(week.content);
  if (rolling?.state === 'available') {
    return { ...card, badge: '已有课表', statusTone: 'success', notes: ['这一周已有可用安排（不是本次任务生成的）。', ...notes], buttonText: '查看训练计划', url: '/pages/training-plan/training-plan' };
  }
  return { ...card, badge: '已排课', statusTone: 'success', notes, buttonText: '查看训练计划', url: '/pages/training-plan/training-plan' };
}
