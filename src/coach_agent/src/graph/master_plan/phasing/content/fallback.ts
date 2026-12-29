import { halfMarathonQualityType } from "../racePolicy.js";
import { allocateRaceWeek, allocateWeek } from "./allocate.js";
import { type ContentGeneratorInput, type ContentWeekRow, fmtPace } from "./doctrine.js";
import { effectiveDaysMaxOf } from "./schedule/availability.js";
import type { ESlotCourse, StructuredCourse, WeekBag } from "./schedule/scheduler.js";
import { M_GOAL_TOL_S } from "./validators.js";

/**
 * 简版模板兜底（devops#811，#799 改课包形态）：重试耗尽/调用失败时的确定性
 * 直出——M 课（热身/主体/放松）+ LR（纯 E 主体）+ E 槽位（interval/normal），
 * 无日期（落位归 L4b）；赛周=比赛课 + M 配速激活短课（#825 简版：主体 3-5km+
 * strides，赛前 2-3 天）+ 赛前短 E 激活槽位。量账=allocate.ts 的可行解分配
 * （C1×C9 联立带内构造，38 案例全量验证）；构造保证过课包校验+排位（兜底永远
 * 合法）；#798 课表库落地后替换为库直出（本模块即替换点，generate.ts 接入面不变）。
 */

type V1Step = StructuredCourse["blocks"][number]["steps"][number];
type V1Block = StructuredCourse["blocks"][number];

const step = (stepKind: V1Step["step_kind"], duration: V1Step["duration"], target: V1Step["target"]): V1Step => ({
  step_kind: stepKind,
  duration,
  target,
  note: null,
  hr_cap_bpm: null,
});
const pace = (band: readonly [number, number]): V1Step["target"] => ({ kind: "pace_s_km", low: band[0], high: band[1] });
const r1 = (x: number) => Math.round(x * 10) / 10;

const easyBand = (row: ContentWeekRow): [number, number] => {
  const [lo, hi] = row.zones.easy ?? [null, null];
  if (lo == null || hi == null) throw new Error(`templateFallback: 第${row.week}周 easy 带缺失`);
  return [lo, hi];
};
/**
 * M 主体窄带（#824/C12 宽度 + #837 分段专项锚，与教义/校验同口径）：
 * 爬坡期（非 final_quality）=max(M 带快端, goal_pace)±5s；final_quality 期
 * =goal_pace±5s（专项期收敛完成，撞帽计划也锚 goal）。兜底构造保证永远合法
 * （三重防护）：锚上夹 M 带慢端（维持路径 goal 慢于带时不产谱外处方，C5）；
 * 取整后复核 mid（round 可使 mid 漂 +0.5s——超 C13 容差时整体下调 1s）。
 */
const mNarrow = (row: ContentWeekRow, goalPaceSKm: number): [number, number] => {
  if (row.specificPaceSKm != null) return [Math.round(row.specificPaceSKm - 5), Math.round(row.specificPaceSKm + 5)];
  const [mFast, mSlow] = row.zones.m ?? [null, null];
  if (mFast == null || mSlow == null) throw new Error(`templateFallback: 第${row.week}周 m 带缺失`);
  let anchor = row.phase === "final_quality" ? goalPaceSKm : Math.max(mFast, goalPaceSKm);
  anchor = Math.min(anchor, mSlow);
  let band: [number, number] = [Math.round(anchor - 5), Math.round(anchor + 5)];
  if ((band[0] + band[1]) / 2 > goalPaceSKm + M_GOAL_TOL_S) band = [band[0] - 1, band[1] - 1];
  return band;
};

const course = (name: string, type: StructuredCourse["type"], purpose: string, note: string | null, blocks: V1Block[]): StructuredCourse => ({
  kind: "course",
  name,
  type,
  purpose,
  note,
  blocks,
});

/** R and I prescriptions include complete standing recovery between repetitions. */
function qualitySteps(type: StructuredCourse["type"], distanceM: number, band: [number, number], even = false): V1Step[] {
  if (type !== "R" && type !== "I") return [step("work", { kind: "distance_m", value: Math.round(distanceM) }, pace(band))];
  const repetitionM = type === "R" ? 400 : 1000;
  const count = Math.ceil(distanceM / repetitionM);
  return Array.from({ length: count }, (_, index) => {
    const work = step(
      "work",
      { kind: "distance_m", value: Math.round(even ? distanceM / count : Math.min(repetitionM, distanceM - index * repetitionM)) },
      pace(band),
    );
    return index === count - 1 ? [work] : [work, step("rest", { kind: "time_s", value: type === "R" ? 60 : 120 }, { kind: "open", low: null, high: null })];
  }).flat();
}

/** 比赛周课包：比赛课（锚 goal_pace）+ 赛前 2-3 天 M 配速激活短课（#825 简版）+ 赛前 1-3 天短 E 激活槽位。 */
function raceWeekCourses(row: ContentWeekRow, input: ContentGeneratorInput): WeekBag["courses"] {
  const race = input.race;
  const goal = race.goalPaceSKm;
  const goalBand: [number, number] = [Math.max(1, Math.round(goal - 5)), Math.round(goal + 5)];
  const alloc = allocateRaceWeek(row, race, input.availability);
  const courses: WeekBag["courses"] = [
    course(
      `${race.name} ${race.distance === "HM" ? "21.1" : "42.2"}km`,
      "M",
      `比赛课：${race.name}按目标 ${race.targetTime}（配速 ${fmtPace(goal)}/km）执行，前半程克制兴奋按计划补给，后半程专注动作放松。`,
      "起跑不冲，按配速带下沿跟进；补给按赛前演练节奏执行。",
      [{ repeat: 1, steps: [step("work", { kind: "distance_m", value: race.distance === "HM" ? 21097.5 : 42195 }, pace(goalBand))] }],
    ),
  ];
  if (alloc.activation != null) {
    // 三块结构（主体/strides×4/放松）——C7 看首末块，strides 走 repeat 块展开
    courses.push(
      course(
        `赛前激活 ${race.distance === "HM" ? "半马配速" : "M"} ${r1(alloc.activation.bodyKm)}km${race.distance === "HM" || row.daniels ? "" : "+strides"}`,
        "M",
        row.daniels
          ? "赛前短课，保持比赛节奏。"
          : race.distance === "HM"
            ? `赛前激活：${r1(alloc.activation.bodyKm)}km 半马专项段保持节奏触感，为${race.name}保留状态。`
            : `赛前激活：M 配速主体 ${r1(alloc.activation.bodyKm)}km 保持比赛节奏触感（减量期保强度即可维持），加 4×100m strides 唤醒神经肌肉，为${race.name}保持兴奋性。`,
        race.distance === "HM"
          ? "主体按当周半马专项配速执行，保留热身与放松。"
          : row.daniels
            ? "主体按 M 带执行，保留热身与放松。"
            : "主体按 M 带执行不追强度；每组 strides 后充分恢复再起下一组。",
        [
          {
            repeat: 1,
            steps: [
              step("warmup", { kind: "time_s", value: 15 * 60 }, pace(easyBand(row))),
              step("work", { kind: "distance_m", value: Math.round(alloc.activation.bodyKm * 1000) }, pace(mNarrow(row, race.goalPaceSKm))),
            ],
          },
          ...(race.distance === "HM" || row.daniels
            ? []
            : [{ repeat: 4, steps: [step("work", { kind: "distance_m", value: 100 }, { kind: "open", low: null, high: null })] }]),
          { repeat: 1, steps: [step("cooldown", { kind: "time_s", value: 10 * 60 }, pace(easyBand(row)))] },
        ],
      ),
    );
  }
  const slots: ESlotCourse[] = alloc.shakes.map(() => ({ kind: "e-slot", band: "interval", strides: false, purpose: null }));
  return [...courses, ...slots];
}

/** 常规周课包：LR + q 节 M 课 + E 槽位（分配器出可行解：槽数与带型，分钟归 L4b）。 */
function normalWeekCourses(row: ContentWeekRow, input: ContentGeneratorInput, regeneration: boolean): WeekBag["courses"] {
  const eBand = easyBand(row);
  // 按有效训练日构造（devops#1054）：声明上限与可跑日数取小——模板课包装不进可跑日
  // 时排位段不再剪课（固定课包守恒），槽数得在这里就给对
  const alloc = allocateWeek(row, effectiveDaysMaxOf(input.athlete.weeklyRunDaysMax, input.availability), regeneration);
  // #837+C14：final_quality 进展周长跑须含 goal_pace 段（专项化周期原则）——
  // 模板简版=前 70% E + 后 30% goal_pace±5s（渐加速形态；P7 遗留实现 2026-11-01 补齐）
  const goalSeg = !row.daniels && input.race.distance !== "HM" && row.phase === "final_quality" && row.role === "progress";
  const frontKm = Math.round(alloc.lr * 1000 * (goalSeg ? 0.7 : 1));
  const backKm = Math.round(alloc.lr * 1000) - frontKm;
  const goalBand: readonly [number, number] = [input.race.goalPaceSKm - 5, input.race.goalPaceSKm + 5];
  const courses: WeekBag["courses"] =
    row.longRunKm == null
      ? []
      : [
          course(
            `长跑 ${r1(alloc.lr)}km${goalSeg ? "（渐加速）" : ""}`,
            "LR",
            goalSeg
              ? `渐加速长跑课：前 ${r1(frontKm / 1000)}km E 配速积累耐力，后 ${r1(backKm / 1000)}km 提到比赛配速——专项期长跑带专项段。`
              : `长跑课：${r1(alloc.lr)}km E 配速积累耐力，全程可交谈配速，注意补给节奏。`,
            goalSeg ? "前段可交谈；后段按 goal 配速执行，不追不冒。" : "每 5km 少量补水；后半程配速不快于 E 带上沿。",
            backKm > 0
              ? [
                  { repeat: 1, steps: [step("work", { kind: "distance_m", value: frontKm }, pace(eBand))] },
                  { repeat: 1, steps: [step("work", { kind: "distance_m", value: backKm }, pace(goalBand))] },
                ]
              : [{ repeat: 1, steps: [step("work", { kind: "distance_m", value: frontKm }, pace(eBand))] }],
          ),
        ];
  for (let i = 0; i < alloc.qualitySessions; i++) {
    const type = row.daniels
      ? row.phase === "early_quality"
        ? "R"
        : row.phase === "transition_quality"
          ? i === 0
            ? "I"
            : "T"
          : i === 0
            ? "T"
            : "M"
      : input.race.distance === "HM"
        ? halfMarathonQualityType(row.phase, row.week, i)
        : "M";
    const targetBand = row.zones[type.toLowerCase() as "t" | "i" | "r"];
    const midpoint = targetBand?.[0] != null && targetBand[1] != null ? (targetBand[0] + targetBand[1]) / 2 : (targetBand?.[1] ?? 250) - 5;
    const m = type === "M" ? mNarrow(row, input.race.goalPaceSKm) : ([Math.round(midpoint - 5), Math.round(midpoint + 5)] as [number, number]);
    courses.push(
      course(
        `${type === "M" && input.race.distance === "HM" ? "半马配速" : type} ${r1(alloc.mBodyKm)}km`,
        type,
        row.daniels
          ? `${type} 训练，主体 ${r1(alloc.mBodyKm)}km，按本阶段主次刺激完成。`
          : `${input.race.distance === "HM" ? (type === "M" ? "半马专项课：半马配速" : `${type} 配速课：`) : "马配专项课：M 配速"}主体 ${r1(alloc.mBodyKm)}km 演练比赛节奏${row.role === "taper" ? "，减量期保持强度触感（维持原则）" : "，专项耐力核心刺激"}。`,
        row.daniels && type !== "M"
          ? `按当周 ${type} 配速带完成，分段之间充分恢复。`
          : input.race.distance === "HM"
            ? `主体按当周${type === "M" ? "半马专项配速" : `${type}训练带`}执行，状态下降时减量。`
            : "主体按 M 带执行，心率漂移超上限即放 5s/km。",
        [
          {
            repeat: 1,
            steps: [
              step("warmup", { kind: "time_s", value: (alloc.warmupMin + alloc.warmupCooldownExtraMin / 2) * 60 }, pace(eBand)),
              ...qualitySteps(type, alloc.mBodyKm * 1000, m, row.daniels),
              step("cooldown", { kind: "time_s", value: (alloc.cooldownMin + alloc.warmupCooldownExtraMin / 2) * 60 }, pace(eBand)),
            ],
          },
        ],
      ),
    );
  }
  for (const e of alloc.eSessions) {
    // purpose 一律 null（#824 拍板）：说明由 L4b ePurpose 按实际落位生成——构造
    // 侧的 lrEve/regeneration 提示与排位结果可能错位，不自写
    // taper 周 E 全 interval 短带（2026-11-01 原书校准，与 C9/调度器同口径）
    courses.push({
      kind: "e-slot",
      band: e.intervalDay || e.lrEve || regeneration || row.role === "taper" ? "interval" : "normal",
      strides: false,
      purpose: null,
    });
  }
  return courses;
}

/** 兜底入口：逐周确定性构造课包（L3 行 → 最小合法课包，落位归 L4b）。 */
export function templateFallback(input: ContentGeneratorInput): WeekBag[] {
  return input.rows.map((row) => ({
    week: row.week,
    courses: row.role === "race" ? raceWeekCourses(row, input) : normalWeekCourses(row, input, row.phase === "recovery"),
  }));
}
