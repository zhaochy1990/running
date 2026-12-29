import { DANIELS_VERSION, DanielsIntentSchema, danielsPhaseName } from "@stride/contract";
import type { PhaseEvidence } from "./evidence.js";
import { peakVolumeCapKm, reachabilitySeed } from "./gates.js";
import type { PhaseCanonical, PhaseDivisionIntent } from "./intent.js";
import { DEFAULT_PRIMARY_GOAL, EXPECTED_BLOCK_MODE } from "./intent.js";
import { envelopeReachedKm } from "./load/reachability.js";
import { seasonLayout } from "./periodization.js";

type PhaseWeeks = { canonical: PhaseCanonical; weeks: number };

/**
 * 峰值爬坡系数（按建设周数，三档）：N 周内安全可增体量随建设周数缩放——
 * 短跑道（≤6 周）+25%、中跑道（7-9 周）+30%、长跑道（≥10 周）+55%。
 * 中跑道另有判断层实证停位项（帽×0.88，见 conservativePeakAnchor）。
 */
function peakRampFactor(buildWeeks: number): number {
  if (buildWeeks <= 6) return 1.25;
  if (buildWeeks <= 9) return 1.3;
  return 1.55;
}

/**
 * 保守峰值锚（#810）：min(帽, max(habitual×1.25, avg8×爬坡, 中跑道帽停位))，
 * 伤退再夹伤前峰值 75%，帽触 30 护栏时锚骑护栏——帽是上限不是目标，兜底
 * 不得坐顶；兜底产物须与判断层保守判断同档（回放验收=兜底 vs 判断层峰值
 * 中位带差 ≤15%）。
 * 三项各自锚定判断层的一种保守停法（基线校准=#810 回放 12 切片×4 轮，
 * 0.15 温判断层峰值中位）：habitual 增长下限、avg8 增长（长短跑道主导项，
 * 判断层中位≈avg8×1.25/×1.55）、中跑道停位（判断层在帽 88% 位停车：
 * chaoyi 0.875/dingchentao 0.85/pan 0.89——avg8 乘数此时按运动员分化
 * ×1.2-1.6 无常数可覆盖，帽位反而三人一致）。判断层同切片抽样噪声
 * ±10-15%，回放门按多抽样中位判（phasingReplay.ts）。
 */
function conservativePeakAnchor(evidence: PhaseEvidence, buildWeeks: number): number {
  const peakCap = peakVolumeCapKm(evidence);
  const midRunwayCapShare = buildWeeks > 6 && buildWeeks <= 9 ? 0.88 : 0;
  let anchor = Math.min(
    peakCap,
    Math.max(evidence.habitual.week_km * 1.25, evidence.recent_volume.avg_8wk_km * peakRampFactor(buildWeeks), peakCap * midRunwayCapShare),
  );
  // 伤退：低温下判断层把「起量≤伤前 60-70%」读进峰值（回放实证 0.15 温
  // injury 峰=伤前 64-81%），锚同口径夹持；75% 取宽松端留判断层空间
  if (evidence.injury_return) anchor = Math.min(anchor, evidence.injury_return.pre_injury_peak_week_km * 0.75);
  // 零史/极低量跑者：锚骑峰值帽 30 护栏（gates.ts「计划永远给」——锚无下限
  // 会让兜底峰值塌到 habitual×1.25≈12，恰是 flash 最易落兜底的人群）
  return Math.max(anchor, Math.min(peakCap, 30));
}

/**
 * 体量带构造（#810 保守档对齐）：峰值锚见 conservativePeakAnchor；各阶段
 * 带按锚的 85/90/95/100% 保守系数排成不降阶梯（一律 ≤ 锚，证据下限只抬升
 * 不越锚），lo>hi 时收敛为 lo。
 */
function volumeBands(layout: PhaseWeeks[], evidence: PhaseEvidence, buildWeeks: number): PhaseDivisionIntent["volume_bands"] {
  const { avg_8wk_km, avg_4wk_km, recent_peak_week_km } = evidence.recent_volume;
  const peakCap = peakVolumeCapKm(evidence);
  const peakAnchor = conservativePeakAnchor(evidence, buildWeeks);
  const band = (phase: string, lo: number, hi: number) => {
    // hi 用 floor 且先与峰值帽取小：四舍五入的进位会越过 I8 帽（58.5→59 / 120→125）；
    // 低量跑者的 lo 也不硬压 8（recovery 帽可低至 18km），只保证 1≤lo≤hi
    const h = Math.max(1, Math.min(Math.floor(hi), Math.floor(peakCap)));
    const l = Math.min(Math.max(1, Math.round(lo)), h);
    return { phase, weekly_km_min: l, weekly_km_max: h };
  };
  // 阶梯 hi：锚分位与证据下限、前段 hi 三者取大再夹锚——保证 hi 不降且全表 ≤ 锚
  // （证据下限高于锚分位时只抬到 hi 本身，不会把带顶推过计划峰值）
  const ladderHi = (fraction: number, lo: number, prevHi: number) => Math.min(peakAnchor, Math.max(peakAnchor * fraction, lo, prevHi));
  let prevHi = 0;
  const out: PhaseDivisionIntent["volume_bands"] = [];
  for (const { canonical } of layout) {
    if (canonical === "recovery") out.push(band("recovery", recent_peak_week_km * 0.3, recent_peak_week_km * 0.55));
    else if (canonical === "foundation") {
      const lo = Math.max(avg_4wk_km * 0.9, 15);
      // 伤后另夹伤前峰值 70%（I8 伤后门），与阶梯 hi 取小
      const hi = evidence.injury_return
        ? Math.min(evidence.injury_return.pre_injury_peak_week_km * 0.7, ladderHi(0.85, lo, prevHi))
        : ladderHi(0.85, lo, prevHi);
      out.push(band("foundation", lo, hi));
      prevHi = hi;
    } else if (canonical === "early_quality") {
      const lo = avg_4wk_km;
      const hi = ladderHi(0.9, lo, prevHi);
      out.push(band("early_quality", lo, hi));
      prevHi = hi;
    } else if (canonical === "transition_quality") {
      const lo = avg_8wk_km * 1.1;
      const hi = ladderHi(0.95, lo, prevHi);
      out.push(band("transition_quality", lo, hi));
      prevHi = hi;
    } else out.push(band("final_quality", Math.max(avg_8wk_km * 1.1, evidence.habitual.week_km), peakAnchor));
  }
  return out;
}

/**
 * I12 自愈夹持（#813）：declining 形态（avg4 ≪ avg8）下 transition 的 avg8×1.1
 * 口径从当前状态 ACWR 爬不到（短跑道 N=7-10 尤甚），兜底契约=构造保证合法——
 * 建设阶段 lo 夹到包络内该阶段最高位。种子与 I12 门共用 reachabilitySeed
 * （gates.ts，单一真源）。夹持只降不升，lo ≤ 包络位的形态零扰动；有意不留
 * I12 的 2km 容差、直接夹到包络位，让门余量恢复满额。final_quality 不夹
 * （lo 是平台目标语义，I12 豁免、L3 爬坡豁免兜底）。
 *
 * 夹后包络模拟结果稳定的三条前提：建设周读 hi 不读 lo；recovery 构造位与
 * taper 周（km=lo×0.7）读的是不参与夹持的 recovery/final 带 lo。
 */
function clampBuildLoToEnvelope(intent: PhaseDivisionIntent, evidence: PhaseEvidence): void {
  const reached = envelopeReachedKm(intent, reachabilitySeed(evidence));
  for (const band of intent.volume_bands) {
    if (band.phase !== "foundation" && band.phase !== "early_quality" && band.phase !== "transition_quality") continue;
    const ceiling = reached.get(band.phase);
    if (ceiling !== undefined && band.weekly_km_min > ceiling) band.weekly_km_min = Math.max(1, Math.round(ceiling));
  }
}

const goals: Record<PhaseCanonical, string> = {
  recovery: "卸疲劳、回基线，不引入强度刺激",
  foundation: "轻松跑与轻松长距离建立有氧基础，按能力加入少量加速跑",
  early_quality: "以 R 重复跑提高跑步经济性和速度",
  transition_quality: "以 I 间歇发展有氧能力，辅以 T 和少量 R",
  final_quality: "以 T 和马拉松配速专项训练巩固比赛能力",
};
export function tableFallback(evidence: PhaseEvidence, runwayWeeks: number) {
  const { layout, skipped, effective, limitToEasy } = seasonLayout(evidence, runwayWeeks);
  const recent = evidence.recent_training;
  const reason =
    skipped === 0
      ? "按图 10-2 分配训练周"
      : "最近6周有" +
        recent!.regular_running_weeks_last6 +
        "周跑步至少4天，最近4周有" +
        recent!.quality_weeks_last4 +
        "周完成 R/I/T 质量课，跳过" +
        (skipped === 2 ? "第一、第二阶段" : "第一阶段");
  let start = 1;
  const phases = layout.map(({ canonical, weeks }) => {
    const start_week = start;
    start += weeks;
    const goal =
      canonical === "final_quality"
        ? limitToEasy
          ? "延续已适应的轻松跑，准备比赛"
          : evidence.target.distance === "HM"
            ? "T 巡航与半马配速分段，轻松长跑积累耐力"
            : goals.final_quality
        : goals[canonical];
    return {
      canonical,
      start_week,
      end_week: start - 1,
      name: danielsPhaseName(canonical),
      primary_goal: DEFAULT_PRIMARY_GOAL[canonical],
      block_mode: EXPECTED_BLOCK_MODE[canonical],
      training_goal: goal,
      rationale:
        canonical === "recovery"
          ? `距上场比赛 ${evidence.last_race?.days_ago} 天，先卸疲劳，纯 E 跑`
          : `${reason}。有效备赛 ${effective} 周，近 4 周平均 ${evidence.recent_volume.avg_4wk_km}km/周。${goal}`,
    };
  });
  const milestones = phases.map((p) => ({
    phase: p.canonical,
    signal: p.canonical === "recovery" ? "HRV" : p.canonical === "foundation" || limitToEasy ? "E 份额" : "质量课计数",
    criterion:
      p.canonical === "recovery"
        ? "HRV 回基线 ±5%、无残留酸痛、主观疲劳 ≤3"
        : p.start_week === runwayWeeks
          ? "按能力完成目标比赛"
          : `按计划完成本阶段训练：${p.training_goal}`,
  }));
  const gates = milestones
    .slice(0, -1)
    .map((m) => ({ ...m, action_if_missed: m.phase === "recovery" ? "延长恢复 3-5 天，保持纯 E 跑" : "复核恢复状态，下调下一训练块的负荷" }));
  const intent = DanielsIntentSchema.parse({
    periodization_version: DANIELS_VERSION,
    limit_to_easy: limitToEasy,
    phases,
    milestones,
    gates,
    volume_bands: volumeBands(layout, evidence, effective),
  });
  clampBuildLoToEnvelope(intent, evidence);
  return intent;
}
