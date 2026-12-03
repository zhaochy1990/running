import assert from 'node:assert/strict';
import { calculate, decodeCalculation, encodeCalculation, type Calculation } from './paceCalculator.ts';
import { buildPaceWorkout, paceWorkoutRangeLabel, workoutPaceRanges } from './pace-workout.ts';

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
assert.deepEqual(ranges.map(({ distanceM, targetPace, marginSeconds }) => [distanceM, targetPace, marginSeconds]), [
  [500, '4:00/km', '3'], [1695, '5:00/km', '3'],
]);
assert.deepEqual(ranges.map(({ rangeLabel }) => rangeLabel), ['3:57–4:03/km', '4:57–5:03/km']);
ranges[1].marginSeconds = '4';
assert.equal(paceWorkoutRangeLabel(ranges[1].targetPace, ranges[1].marginSeconds), '4:56–5:04/km');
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
assert.equal(workout.card.total_duration_s, 629);
assert.deepEqual(workout.card.spec.blocks, [{
  repeat: 1,
  steps: [
    { step_kind: 'work', duration: { kind: 'distance_m', value: 500 }, target: { kind: 'pace_s_km', low: 243, high: 237 }, note: null, hr_cap_bpm: null },
    { step_kind: 'work', duration: { kind: 'distance_m', value: 1695 }, target: { kind: 'pace_s_km', low: 304, high: 296 }, note: null, hr_cap_bpm: null },
  ],
}]);
for (const marginSeconds of ['', '-1', '1.5', '9007199254740991']) {
  assert.ok('error' in buildPaceWorkout([{ ...ranges[0], marginSeconds }], courseDate, 'pace-check'));
  assert.equal(paceWorkoutRangeLabel(ranges[0].targetPace, marginSeconds), '');
}
const exact = buildPaceWorkout([{ ...ranges[0], marginSeconds: '0' }], courseDate, 'pace-check');
assert.ok('card' in exact);
assert.deepEqual(exact.card.spec.blocks[0].steps[0].target, { kind: 'pace_s_km', low: 240, high: 240 });
assert.equal(workoutPaceRanges(savedSplit)[0].note, '从桥上经过');

const restored = workoutPaceRanges(segmented, [{ marginSeconds: '6' }, { fast: '4:50', slow: '5:05' }]);
assert.deepEqual(restored.map(({ marginSeconds }) => marginSeconds), ['6', '10']);
assert.deepEqual(restored.map(({ legacyDraftAdjusted }) => legacyDraftAdjusted), [undefined, true]);
assert.equal(restored[1].rangeLabel, '4:50–5:10/km');
assert.equal(workoutPaceRanges(segmented, [{ fast: '', slow: '4:03' }])[0].legacyDraftAdjusted, true);
assert.deepEqual(workoutPaceRanges(segmented, restored), restored);
const legacySaved = workoutPaceRanges(segmented, [{ fast: '3:57', slow: '4:03' }, { fast: '4:50', slow: '5:05' }], true);
assert.deepEqual(legacySaved.map(({ legacySavedRange }) => legacySavedRange), [undefined, '4:50–5:05/km']);
assert.equal(legacySaved[1].rangeLabel, '4:50–5:05/km');
const storedSaved = workoutPaceRanges(segmented, legacySaved, true);
assert.deepEqual(storedSaved, legacySaved);

const quickRanges = workoutPaceRanges(resultFor({ mode: 'pace', distance: '42.195', time: '3:30', pace: '' }));
assert.deepEqual(quickRanges, [{
  label: '42.195 km', distanceM: 42195, targetPace: '4:59/km', marginSeconds: '3',
  rangeLabel: '4:56–5:02/km', note: null,
}]);
const halfRanges = workoutPaceRanges(resultFor({ mode: 'time', distance: '21.0975', time: '', pace: '5:00' }));
assert.equal(halfRanges[0].distanceM, 21097.5);
const fastExtreme = workoutPaceRanges(resultFor({ mode: 'pace', distance: '9999', time: '0:00:01', pace: '' }));
const fastExtremeWorkout = buildPaceWorkout(fastExtreme, courseDate, 'pace-check');
assert.ok('card' in fastExtremeWorkout);
assert.deepEqual(fastExtremeWorkout.card.spec.blocks[0].steps[0].target, { kind: 'pace_s_km', low: 3, high: 1 });
const slowExtreme = workoutPaceRanges(resultFor({ mode: 'pace', distance: '0.001', time: '0:01:00', pace: '' }));
assert.equal(slowExtreme[0].targetPace, '1000:00/km');
const slowExtremeWorkout = buildPaceWorkout(slowExtreme, courseDate, 'pace-check');
assert.ok('card' in slowExtremeWorkout);
assert.deepEqual(slowExtremeWorkout.card.spec.blocks[0].steps[0].target, { kind: 'pace_s_km', low: 60003, high: 59997 });
const quickDistance = workoutPaceRanges(resultFor({ mode: 'distance', distance: '', time: '0:00:01', pace: '7:00' }));
assert.equal(quickDistance[0].distanceM, 2.381);

console.log('paceCalculator.check: all assertions passed');
