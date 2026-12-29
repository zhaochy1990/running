import assert from "node:assert/strict";
import test from "node:test";
import type { RaceTarget } from "@stride/coach-agent";
import { isCompleteRaceTarget } from "../../src/eval/raceTarget.js";

const complete: RaceTarget = {
  goal_id: "goal-1",
  user_id: "user-1",
  status: "active",
  race_date: "2027-03-21",
  race_distance: "FM",
  race_name: "冬训①全马目标赛",
  target_finish_time: "2:55:00",
  weekly_training_days: 7,
};

test("a race target with every field present is complete and no target is not", () => {
  assert.equal(isCompleteRaceTarget(complete), true);
  assert.equal(isCompleteRaceTarget(null), false);
});

test("a production race goal whose name or another text field is missing is treated as absent", () => {
  for (const field of ["goal_id", "user_id", "status", "race_date", "race_distance", "race_name", "target_finish_time"]) {
    for (const missing of [null, undefined, "", "   "]) {
      const target = { ...complete, [field]: missing } as unknown as RaceTarget;
      assert.equal(isCompleteRaceTarget(target), false, `${field}=${JSON.stringify(missing)}`);
    }
  }
});

test("a race goal without a usable weekly training day count is treated as absent", () => {
  for (const days of [null, undefined, 0, -1, 2.5, Number.NaN]) {
    const target = { ...complete, weekly_training_days: days } as unknown as RaceTarget;
    assert.equal(isCompleteRaceTarget(target), false, `weekly_training_days=${String(days)}`);
  }
  assert.equal(isCompleteRaceTarget({ ...complete, weekly_training_days: 1 }), true);
});
