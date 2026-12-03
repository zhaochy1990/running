import assert from 'node:assert/strict';
import { calculate, decodeCalculation, encodeCalculation, type Calculation } from './paceCalculator.ts';
import { buildPaceWorkout, workoutPaceRanges } from './pace-workout.ts';

function resultFor(calculation: Calculation) {
  const outcome = calculate(calculation);
  assert.ok('result' in outcome, 'error' in outcome ? outcome.error : undefined);
  return outcome.result;
}

assert.equal(resultFor({ mode: 'pace', distance: '42.195', time: '3:30', pace: '' }).pace, '4:59/km');
assert.equal(resultFor({ mode: 'time', distance: '1.005', time: '', pace: '5:00' }).time, '05:02');
assert.equal(resultFor({ mode: 'time', distance: '0.001', time: '', pace: '3:00' }).time, '<1 秒');
assert.equal(resultFor({ mode: 'distance', distance: '', time: '15:00:00', pace: '6:00' }).distance, '150 km');
assert.equal(resultFor({ mode: 'time', distance: '10', time: '', pace: '5:00' }).time, '50:00');
assert.equal(resultFor({ mode: 'distance', distance: '', time: '1:00:00', pace: '5:00' }).distance, '12 km');
assert.equal(resultFor({ mode: 'time', distance: '1.609344', time: '', pace: '5:00' }).time, '08:03');
assert.ok('error' in calculate({ mode: 'time', distance: '10xyz', time: '', pace: '5:00' }));
assert.ok('error' in calculate({ mode: 'time', distance: '10', time: '', pace: '5:60' }));

const split: Calculation = {
  mode: 'segment',
  segments: [{ end: '0.5', pace: '4:00' }, { end: '2.195', pace: '5:00' }],
};
const segmented = resultFor(split);
assert.equal(segmented.kilometers[0].time, '04:30');
assert.equal(segmented.rows[1].label, '0.5–2.195 km');
assert.equal(segmented.kilometers.at(-1)?.end, 2.195);
assert.equal(segmented.kilometers.at(-1)?.cumulative, segmented.time);
assert.equal(segmented.rows.at(-1)?.cumulative, segmented.time);
assert.ok('error' in calculate({ mode: 'segment', segments: [{ end: '2', pace: '5:00' }, { end: '1', pace: '5:00' }] }));

for (const calc of [
  split,
  { mode: 'pace', distance: '0.8', time: '0:04:00', pace: '' },
  { mode: 'time', distance: '42.195', time: '', pace: '5:32' },
  { mode: 'distance', distance: '', time: '0:59:59', pace: '5:59' },
] satisfies Calculation[]) {
  const shared = decodeCalculation(encodeCalculation(calc));
  assert.ok(shared);
  assert.deepEqual(resultFor(shared), resultFor(calc));
}
assert.equal(decodeCalculation('2~pace~10~1234~'), null);
assert.equal(decodeCalculation('1~segment~10'), null);

const savedSplit = resultFor({
  mode: 'segment',
  segments: [{ end: '5', pace: '5:00', note: '从桥上经过', terrain: '上坡' }],
});
assert.equal(savedSplit.rows[0].note, '从桥上经过');
assert.equal(savedSplit.rows[0].terrain, '上坡');

const courseDate = '2026-12-06';
const ranges = workoutPaceRanges(segmented);
assert.deepEqual(ranges.map(({ distanceM, fast, slow }) => [distanceM, fast, slow]), [
  [500, '3:57', '4:03'], [1695, '4:57', '5:03'],
]);
ranges[1].fast = '4:50';
ranges[1].slow = '5:00';
const workout = buildPaceWorkout(ranges, courseDate, 'pace-check');
assert.ok('card' in workout);
assert.equal(workout.card.save_token, 'pace-check');
assert.equal(workout.card.date, courseDate);
assert.equal(workout.card.spec.date, courseDate);
assert.equal(workout.card.spec.schema, 'run-workout/v1');
assert.equal(workout.card.name, workout.card.spec.name);
const anotherWorkout = buildPaceWorkout(ranges, courseDate, 'pace-another');
assert.ok('card' in anotherWorkout);
assert.notEqual(anotherWorkout.card.name, workout.card.name);
assert.equal(workout.card.total_distance_m, 2195);
assert.equal(workout.card.total_duration_s, 620);
assert.deepEqual(workout.card.spec.blocks, [{
  repeat: 1,
  steps: [
    { step_kind: 'work', duration: { kind: 'distance_m', value: 500 }, target: { kind: 'pace_s_km', low: 243, high: 237 }, note: null, hr_cap_bpm: null },
    { step_kind: 'work', duration: { kind: 'distance_m', value: 1695 }, target: { kind: 'pace_s_km', low: 300, high: 290 }, note: null, hr_cap_bpm: null },
  ],
}]);
assert.ok('error' in buildPaceWorkout([{ ...ranges[0], fast: '5:60' }], courseDate, 'pace-check'));
assert.ok('error' in buildPaceWorkout([{ ...ranges[0], fast: '4:04' }], courseDate, 'pace-check'));
assert.ok('card' in buildPaceWorkout([{ ...ranges[0], fast: '4:03' }], courseDate, 'pace-check'));
assert.equal(workoutPaceRanges(savedSplit)[0].note, '从桥上经过');

const quickRanges = workoutPaceRanges(resultFor({ mode: 'pace', distance: '42.195', time: '3:30', pace: '' }));
assert.deepEqual(quickRanges, [{ label: '42.195 km', distanceM: 42195, fast: '4:56', slow: '5:02', note: null }]);
const halfRanges = workoutPaceRanges(resultFor({ mode: 'time', distance: '21.0975', time: '', pace: '5:00' }));
assert.equal(halfRanges[0].distanceM, 21097.5);
const fastExtreme = workoutPaceRanges(resultFor({ mode: 'pace', distance: '9999', time: '0:00:01', pace: '' }));
assert.deepEqual([fastExtreme[0].fast, fastExtreme[0].slow], ['0:01', '0:03']);
const slowExtreme = workoutPaceRanges(resultFor({ mode: 'pace', distance: '0.001', time: '0:01:00', pace: '' }));
assert.deepEqual([slowExtreme[0].fast, slowExtreme[0].slow], ['999:57', '1000:03']);
assert.ok('card' in buildPaceWorkout(slowExtreme, courseDate, 'pace-check'));
const quickDistance = workoutPaceRanges(resultFor({ mode: 'distance', distance: '', time: '0:00:01', pace: '7:00' }));
assert.equal(quickDistance[0].distanceM, 2.381);

console.log('paceCalculator.check: all assertions passed');
