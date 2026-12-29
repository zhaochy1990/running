import type { LoadCheck, LoadWeek } from "@stride/contract";
import type { PhaseDivisionIntent } from "../intent.js";
import { HM_LONG_RUN_MAX_KM } from "../racePolicy.js";
import { LONG_RUN_MAX_KM } from "../sessionCaps.js";
import { ACTIVATION_MAX_KM, ACTIVATION_MIN_KM, bandOf, RACE_KM } from "./reachability.js";

/**
 * 载荷层六条验收门（devops#793 E 节，daniels-l3-load.md §4，38 案例实测沉淀）：
 * 1 三硬门（ACWR≤1.3 / 单周尖峰 / 块对块） 2 带贴合（爬坡豁免） 3 节奏（3+1）
 * 4 LR（峰值/份额/赛周 null/期内单调） 5 taper（赛周区间/峰后弧单调/削减深度，
 * 低量档加激活量右支 #809） 6 块内微阶梯存在性。两个实测陷阱已内化：块豁免
 * 查带必须用真实阶段行；taper 单调判据方向（削至赛周=递减）。
 */

/** 门结果单源在 `@stride/contract`（政策包 v3 skeleton.checks 原样落库，#855）。 */
export type { LoadCheck } from "@stride/contract";

/** 数值容差（km）：ACWR/尖峰/带比较留余量（1 位小数舍入 vs 浮点构造）。 */
const TOLERANCE_KM = 0.5;
/** LR 期内单调容差：合法抖动=微阶梯回卷（6%）+60km 份额档切换，按 LR≤34 计 ≈2.3。 */
const LR_MONO_TOLERANCE_KM = 2.5;
/** LR 下限低量档分界：计划峰 <58km 时下限随峰值下调（≈峰×0.36）。 */
const LR_LOW_VOLUME_PEAK_KM = 58;
const LR_LOW_VOLUME_FLOOR_RATIO = 0.36;

const r1 = (x: number) => Math.round(x * 10) / 10;
const mean = (xs: number[]) => (xs.length ? xs.reduce((a, b) => a + b, 0) / xs.length : 0);

export function validateLoad(
  intent: PhaseDivisionIntent,
  weeks: LoadWeek[],
  recentWeeksKm: number[],
  historyWeeks = 0,
  distance: "FM" | "HM" = "FM",
  /** 按能力换算的长跑公里上限（devops#1054）；缺省=只受距离封顶。 */
  longRunMaxKm?: number,
  returnSeed = false,
  confirmedLongRunKm = 0,
  written?: ReadonlySet<number>,
): LoadCheck[] {
  const modern = "periodization_version" in intent;
  const hm = distance === "HM";
  const checks: LoadCheck[] = [];
  const km = weeks.map((w) => w.km);
  const actual4 = recentWeeksKm.slice(-4);
  const phases = [...intent.phases].sort((a, b) => a.start_week - b.start_week);
  const phaseAt = (w: number) => phases.find((p) => p.start_week <= w && w <= p.end_week) ?? phases.at(-1)!;
  // 门只审计划周（#858）：w ≤ historyWeeks 的周是已发生的**事实**（historyKm 实际
  // 完成值），没有 planner 决策可否决——超带/尖峰/不单调的过去不是门的对象，
  // 仍进 roll4/块均值作上下文（自适应爬坡的基准）。阈值一个不改，只是把违规
  // 对象限定在构造周；缺省 historyWeeks=0（master 首生成）逐位等价原实现。
  const isPlan = (week: number) => week > historyWeeks;
  const factNote = historyWeeks > 0 ? `；历史${historyWeeks}周为事实只作上下文` : "";

  // 门 1a/1b：ACWR ≤1.3 与单周尖峰 ≤1.5×4 周均值（滚动含赛前实际周）
  const roll4 = (i: number) => [...actual4, ...km.slice(returnSeed ? historyWeeks : 0, i)].slice(-4);
  const acwrBad: number[] = [];
  const spikeBad: number[] = [];
  for (let i = 0; i < km.length; i++) {
    const m = mean(roll4(i));
    if (isPlan(i + 1) && km[i]! > 1.3 * m + TOLERANCE_KM) acwrBad.push(i + 1);
    if (isPlan(i + 1) && km[i]! > 1.5 * m + TOLERANCE_KM) spikeBad.push(i + 1);
  }
  checks.push({ id: "H1 ACWR≤1.3", pass: acwrBad.length === 0, detail: (acwrBad.length ? `W${acwrBad.join(",")} 超限` : "全过") + factNote });
  checks.push({ id: "H2 单周尖峰≤1.5×滚动均值", pass: spikeBad.length === 0, detail: (spikeBad.length ? `W${spikeBad.join(",")} 超限` : "全过") + factNote });

  // 门 1c：块对块 ≤+25%（块均值；吸收周除外、不跨 recovery 边界——卸载回弹归
  // ACWR 管；豁免「跨阶段进更高带」段——查带必须用真实阶段行，canonical 假行
  // 永远匹配不上中文显示名引用，spike 实测陷阱）。含历史周的块：均值只取计划
  // 周（事实混均值会把「从实际位重建」的合法自适应跳变误判为块暴冲），任一
  // 侧无计划周则跳过该对比。
  const blocks = new Map<number, LoadWeek[]>();
  const recoveryBlocks = new Set(weeks.filter((w) => w.canonical === "recovery").map((w) => w.block));
  for (const w of weeks) {
    if ((w.role === "progress" || w.role === "taper") && !recoveryBlocks.has(w.block)) blocks.set(w.block, [...(blocks.get(w.block) ?? []), w]);
  }
  const blockIds = [...blocks.keys()].sort((a, b) => a - b);
  const planOfWeeks = (ws: LoadWeek[]) => ws.filter((w) => isPlan(w.week));
  const means = blockIds.map((id) => mean(planOfWeeks(blocks.get(id)!).map((w) => w.km)));
  const hasPlanWeeks = blockIds.map((id) => planOfWeeks(blocks.get(id)!).length > 0);
  const blockCanonical = new Map<number, string>();
  for (const id of blockIds) blockCanonical.set(id, blocks.get(id)![0]!.canonical);
  const blockBad: string[] = [];
  for (let i = 1; i < blockIds.length; i++) {
    if (!hasPlanWeeks[i - 1]! || !hasPlanWeeks[i]!) continue; // 任一侧纯历史块：无计划均值可比
    const pa = blockCanonical.get(blockIds[i - 1]!)!;
    const pb = blockCanonical.get(blockIds[i]!)!;
    const phaseB = phases.find((x) => x.canonical === pb);
    const bandB = phaseB ? bandOf(intent, phaseB) : null;
    const enteringHigherBand = pa !== pb && bandB != null && means[i - 1]! < bandB.weekly_km_min - 2;
    if (means[i]! > means[i - 1]! * 1.25 + 2 && !enteringHigherBand) blockBad.push(`${i}→${i + 1}(${r1(means[i - 1]!)}→${r1(means[i]!)})`);
  }
  checks.push({ id: "H3 块对块≤+25%", pass: blockBad.length === 0, detail: (blockBad.join(";") || "全过") + factNote });

  // 门 2：带贴合——建设周（progress）落带内；爬坡期豁免（低于 lo 但逐周递增、
  // 或被 ACWR 帽压制，两种合法形态）；taper/吸收周豁免（带管建设周）
  const outBand: string[] = [];
  for (let i = 0; i < weeks.length; i++) {
    const w = weeks[i]!;
    if (w.role !== "progress" || !isPlan(w.week)) continue;
    const phase = phaseAt(w.week);
    const band = bandOf(intent, phase);
    if (!band) continue;
    const rollMean = mean([...actual4, ...km.slice(returnSeed ? historyWeeks : 0, i)].slice(-4));
    const capSuppressed = w.km <= 1.3 * rollMean + TOLERANCE_KM;
    const rampingIn = i > 0 && w.km >= km[i - 1]! - TOLERANCE_KM;
    if (w.km > band.weekly_km_max + 2 || (w.km < band.weekly_km_min - 2 && !rampingIn && !capSuppressed)) {
      outBand.push(`W${w.week}=${w.km}(${band.weekly_km_min}-${band.weekly_km_max})`);
    }
  }
  checks.push({ id: "L1 带贴合", pass: outBand.length === 0, detail: (outBand.slice(0, 4).join(";") || "全过") + factNote });

  // 门 3：节奏——建设周 ≥8 才要求 3+1 吸收周；短跑道/final-only 豁免。
  // 建设计数与展开器同口径（recovery 不计入），否则 rec2+F5 布局会被误判欠吸收
  const build = weeks.filter((w) => w.role === "progress" && w.canonical !== "recovery").length;
  const absorbs = weeks.filter((w) => w.role === "absorb").length;
  const rhythmNeeded = build >= 8;
  checks.push({
    id: "L2 节奏3+1",
    pass: !rhythmNeeded || absorbs >= Math.floor(build / 4),
    detail: rhythmNeeded ? `${absorbs}吸收/${build}建设` : `${build} 建设周（豁免）`,
  });

  // 门 4：LR——峰值区间（低量档随计划峰下调）、份额、赛周 null、期内单调
  // （形式化=相位出口 LR 处于相位内峰值：阶段内递进无倒挂；相位起点的
  // ACWR washout 凹陷是帽强制的合法形态，不算倒挂；阶梯抖动容忍 2.5km）
  const peak = Math.max(...km);
  const lrPeak = Math.max(0, ...weeks.filter((w) => !written || written.has(w.week)).map((w) => w.km));
  const lrs = weeks.filter((w) => w.lr != null && w.role !== "taper" && w.role !== "race");
  const lrMax = Math.max(0, ...lrs.filter((w) => !written || written.has(w.week)).map((w) => w.lr ?? 0));
  const shareOk = lrs.every((w) => (w.lr ?? 0) <= w.km * (w.km < 60 ? 0.42 : 0.36) + TOLERANCE_KM);
  // 短跑道（≤4 周，2026-11-10 用户拍板）：跳过 LR 递进下限——不是在建长跑能力，
  // 而是在维持状态去比赛；构造器的 LR 天花板（TAPER_LR_MAX_KM=25）已兜住上限
  let lrFloor = hm ? 0 : weeks.length <= 4 ? 0 : lrPeak >= LR_LOW_VOLUME_PEAK_KM ? 22 : lrPeak * LR_LOW_VOLUME_FLOOR_RATIO;
  // 封顶低于常规下限时下限随之下调（devops#1054）：那是能力的硬边界，不是构造缺陷
  const lrCeiling = Math.min(hm ? HM_LONG_RUN_MAX_KM : LONG_RUN_MAX_KM, longRunMaxKm ?? Infinity);
  lrFloor = Math.min(lrFloor, lrCeiling);
  const monoOk = (() => {
    let seg: number[] = [];
    let prevCanonical = "";
    for (const w of weeks) {
      if (w.role !== "progress" || w.canonical === "recovery" || w.lr == null || !isPlan(w.week)) continue;
      if (w.canonical !== prevCanonical) {
        if (seg.length >= 2 && Math.max(...seg) - seg.at(-1)! > LR_MONO_TOLERANCE_KM) return false;
        seg = [];
        prevCanonical = w.canonical;
      }
      seg.push(w.lr);
    }
    return !(seg.length >= 2 && Math.max(...seg) - seg.at(-1)! > LR_MONO_TOLERANCE_KM);
  })();
  checks.push({
    id: "L3 LR曲线",
    pass: Math.max(lrMax, confirmedLongRunKm) >= lrFloor - TOLERANCE_KM && lrMax <= lrCeiling + TOLERANCE_KM && shareOk && weeks.at(-1)?.lr == null && monoOk,
    detail:
      (confirmedLongRunKm > 0 ? `实绩峰${r1(confirmedLongRunKm)}；` : "") +
      `峰${lrMax}/下限${r1(lrFloor)}-上限${r1(lrCeiling)} 份额${shareOk ? "✓" : "✗"} 单调${monoOk ? "✓" : "✗"}${factNote}`,
  });

  // 门 5：taper——赛周物理下限（≥比赛里程）+ 赛周 0.35-0.72×峰 OR 激活量合规、
  // 峰后弧单调、削减深度 30-50%。
  // 激活量右支（#809 低量档）：峰 <~72.5km 时赛周 ≥52.2 必然越过 0.72×峰比值
  // 带、<~74.6km 时必然越过削减深度上界——低量马拉松跑者的比赛必然主导整周，
  // 非比赛日里程（=赛周−42.195）落激活带 [10,15] 即合法 taper，两个子判据同挂
  // 此右支。物理下限（#809 评审）：赛周含比赛本身，总里程 <42.2 即物理不可能
  // （#806 夹持回归的兜底——构造器侧公式之外，门侧也钉死）。
  // 峰后弧单调（#806，原「taper 段单调降」扩展）：末段平台顶（最后一个
  // final_quality progress 周）起至赛周前一训练周单调不升——吸收落进弧内被
  // taper 平台位重算反超的锯齿在此判；中段吸收-回弹（峰值再临）在弧外，3+1
  // 节奏合法。赛周本身不进弧：量值由比值/削减深度/激活量判据专管（低量档
  // 赛周必然高于 taper 曲线，与回退分支只看 taperKms 的口径一致）。
  // 无平台参照的全程 taper 布局退回 taper 段内单调。削减深度（平台参照=
  // final_quality 非赛周最大 km；N=1 单周跑道与无平台参照的衰退跑道豁免子判据
  // ——赛周即全计划，无 taper 结构可验）
  if (modern) {
    const last = weeks.at(-1)!;
    checks.push({
      id: "L4 比赛周",
      pass:
        last.role === "race" &&
        last.lr === null &&
        last.km >= (hm ? 21.0975 : RACE_KM) - TOLERANCE_KM &&
        weeks.slice(0, -1).every((w) => w.role !== "race" && w.role !== "taper"),
      detail: "目标比赛独立计入最后一周",
    });
  } else {
    const raceKm = km.at(-1)!;
    const nonRaceKm = raceKm - (hm ? 21.0975 : RACE_KM);
    const activationOk = hm
      ? nonRaceKm >= -TOLERANCE_KM && nonRaceKm <= peak * 0.25 + TOLERANCE_KM
      : nonRaceKm >= ACTIVATION_MIN_KM - TOLERANCE_KM && nonRaceKm <= ACTIVATION_MAX_KM + TOLERANCE_KM;
    const arcStart = weeks.findLastIndex((w) => w.canonical === "final_quality" && w.role === "progress");
    const taperKms = weeks.filter((w) => w.role === "taper").map((w) => w.km);
    const monoDown =
      arcStart >= 0
        ? weeks
            .slice(arcStart, -1)
            .filter((w) => isPlan(w.week))
            .every((x, i, arr) => i === 0 || x.km <= arr[i - 1]!.km + TOLERANCE_KM)
        : taperKms.every((x, i) => i === 0 || x <= taperKms[i - 1]! + TOLERANCE_KM);
    const plateauRef = Math.max(0, ...weeks.filter((w) => w.canonical === "final_quality" && w.role !== "race").map((w) => w.km));
    const singleWeek = weeks.length < 2;
    const cutDepthOk =
      singleWeek || plateauRef <= 0 || (raceKm >= plateauRef * 0.5 - TOLERANCE_KM && raceKm <= plateauRef * 0.7 + TOLERANCE_KM) || activationOk;
    const bandOk = singleWeek || (raceKm >= (hm ? 21.0975 : RACE_KM) - TOLERANCE_KM && ((raceKm <= peak * 0.72 && raceKm >= peak * 0.35) || activationOk));
    checks.push({
      id: "L4 taper",
      pass: bandOk && monoDown && cutDepthOk,
      detail: singleWeek
        ? "单周跑道豁免"
        : `赛周${raceKm}/峰${r1(peak)}=${r1(raceKm / peak)} 弧单调${monoDown ? "✓" : "✗"} 削减${plateauRef > 0 ? r1((1 - raceKm / plateauRef) * 100) : "?"}%`,
    });
  }
  // 门 6：块内微阶梯存在性——至少一块 ≥3 个建设周呈 0.97/1/1.03 微递进
  // （非平台直排；全帽压制/短跑道无 3 周块时豁免）；历史周是平的事实，只数计划周
  const stairBlocks = [...blocks.values()]
    .filter((ws) => {
      if (!modern) return true;
      const band = bandOf(intent, phaseAt(ws[0]!.week));
      return !band || band.weekly_km_max - band.weekly_km_min >= TOLERANCE_KM;
    })
    .filter((ws) => ws.filter((w) => w.role === "progress" && isPlan(w.week)).length >= 3);
  const stairOk =
    stairBlocks.length === 0 ||
    stairBlocks.some((ws) => {
      const xs = ws.filter((w) => w.role === "progress" && isPlan(w.week)).map((w) => w.km);
      return Math.max(...xs) - Math.min(...xs) >= TOLERANCE_KM;
    });
  checks.push({ id: "L5 块内微阶梯", pass: stairOk, detail: (stairBlocks.length === 0 ? "无 ≥3 周块（豁免）" : stairOk ? "存在" : "全平台直排") + factNote });

  return checks;
}
