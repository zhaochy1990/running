import assert from 'node:assert/strict';
import { calculate, decodeCalculation, encodeCalculation, type Calculation } from './paceCalculator.ts';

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

console.log('paceCalculator.check: all assertions passed');
