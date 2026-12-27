import assert from "node:assert/strict";
import { test } from "node:test";
import { addDays } from "@stride/contract";
import type { PhasingActivityInput } from "./evidence.js";
import { allocateDaniels, recentTraining, seasonLayout } from "./periodization.js";
import { makeEvidence } from "./testSupport.js";

test("图10-2 与 STRIDE 扩展 1..30 周", () => {
  const expected = [
    "1000",
    "2000",
    "3000",
    "3001",
    "3002",
    "3003",
    "3103",
    "3203",
    "3303",
    "3313",
    "3323",
    "3333",
    "4333",
    "4343",
    "4353",
    "4363",
    "4364",
    "4464",
    "4564",
    "4664",
    "5664",
    "5665",
    "6665",
    "6666",
    "7666",
    "7667",
    "8667",
    "8668",
    "9668",
    "10668",
  ];
  for (const [i, entry] of expected.entries()) assert.equal(allocateDaniels(i + 1, 0).join(""), entry);
  assert.throws(() => allocateDaniels(31, 0));
  for (const skip of [1, 2] as const)
    for (let n = 1; n <= (skip === 1 ? 18 : 12); n++) {
      const sizes = allocateDaniels(n, skip);
      assert.equal(
        sizes.reduce((a, b) => a + b, 0),
        n,
      );
      assert.ok(sizes.every((x) => x <= 6));
      assert.ok(sizes.slice(0, skip).every((x) => !x));
    }
  assert.deepEqual(allocateDaniels(3, 1), [0, 0, 0, 3]);
  assert.deepEqual(allocateDaniels(12, 1), [0, 3, 6, 3]);
  assert.deepEqual(allocateDaniels(12, 2), [0, 0, 6, 6]);
});

function history(quality: number[], days = [4, 4, 4, 4, 4, 4]) {
  return days.flatMap((count, w) =>
    Array.from(
      { length: count },
      (_, d): PhasingActivityInput => ({
        shanghaiDay: addDays("2026-09-14", w * 7 + d),
        name: null,
        distanceM: 6000,
        sport: "run",
        strideSessionClass: d < (quality[w - 2] ?? 0) ? "quality" : "easy",
        strideSessionSubtype: d < (quality[w - 2] ?? 0) ? "T" : null,
      }),
    ),
  );
}
const credit = (rows: PhasingActivityInput[]) => recentTraining(rows, "2026-10-28");
test("按完整上海周去重跑步日、连续性与质量覆盖", () => {
  const rows = history([3, 1, 0, 2], [4, 3, 5, 6, 6, 4]);
  const result = credit([...rows, rows[4]!, { ...rows[0]!, sport: "cycling" }, { ...rows[0]!, shanghaiDay: "2026-10-27" }]);
  assert.deepEqual(result.weekly_run_days_last6, [4, 3, 5, 6, 6, 4]);
  assert.deepEqual(result.weekly_quality_sessions_last4, [3, 1, 0, 2]);
  assert.equal(result.early_quality_credit, true);
  for (const days of [
    [4, 4, 4, 4, 3, 3],
    [6, 6, 0, 6, 6, 6],
  ])
    assert.equal(credit(history([1, 1, 1, 1], days)).foundation_credit, false);
  assert.equal(credit(history([1, 1, 1, 0]).map((a) => ({ ...a, strideHasRitWork: false }))).early_quality_credit, false);
  const gap = history([0, 0, 0, 0], [4, 1, 4, 4, 4, 4]);
  gap[4]!.shanghaiDay = "2026-09-27";
  assert.equal(credit(gap).foundation_credit, false);
  gap[4]!.shanghaiDay = "2026-09-25";
  assert.equal(credit(gap).longest_running_gap_days_last6, 7);
  assert.equal(credit(gap).foundation_credit, true);
  assert.equal(credit(history([2, 2, 0, 0])).early_quality_credit, false);
  for (const type of ["M", null, "mixed", "ST", "E", "R", "I", "T"]) {
    const sessions = history([1, 1, 1, 0]).map((a) => ({ ...a, strideSessionSubtype: type }));
    assert.equal(credit(sessions).early_quality_credit, ["R", "I", "T"].includes(type ?? ""));
    if (type === "mixed") assert.equal(credit(sessions.map((a) => ({ ...a, strideHasRitWork: true }))).early_quality_credit, true);
  }
});
test("时间、恢复、伤病共同限定跳过资格", () => {
  const recent_training = credit(history([1, 1, 1, 0]));
  const e = makeEvidence({ recent_training });
  for (const [n, skip] of [
    [12, 2],
    [13, 1],
    [18, 1],
    [19, 0],
    [24, 0],
  ] as const)
    assert.equal(seasonLayout(e, n).skipped, skip);
  assert.equal(seasonLayout({ ...e, injuries: [{ body_area: "knee", status: "active" }] }, 12).skipped, 0);
  const recovered = seasonLayout({ ...e, last_race: { date: "2026-10-25", distance_km: 42, days_ago: 1 } }, 13);
  assert.equal(recovered.skipped, 2);
  assert.deepEqual(
    recovered.layout.map((x) => x.weeks),
    [1, 6, 6],
  );
});
