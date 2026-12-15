import { layoutSegmentChart, layoutSeriesChart } from './coachChartLayout.ts';

function eq(actual: unknown, expected: unknown, what: string): void {
  const a = JSON.stringify(actual);
  const e = JSON.stringify(expected);
  if (a !== e) throw new Error(`${what}: got ${a}, want ${e}`);
}

{
  const layout = layoutSegmentChart(
    {
      kind: 'segments',
      title: '工作段对比',
      unit: 'min/km',
      items: [
        { label: '第1段', paceSeconds: 240, paceText: `4'00"`, avgHr: 172, kind: 'work' },
        { label: '第2段', paceSeconds: 360, paceText: `6'00"`, avgHr: 145, kind: 'recovery' },
        { label: '第3段', paceSeconds: 245, paceText: `4'05"`, avgHr: 175, kind: 'work' },
      ],
    },
    300,
    120,
  );
  eq(layout.drawable, true, 'segment chart drawable');
  eq(layout.bars.length, 3, 'segment bar count');
  if (!(layout.bars[0].width > layout.bars[1].width)) {
    throw new Error('faster pace must produce wider bar than slower pace');
  }
  eq(layout.bars[0].hrText, '172 bpm', 'hr label');
}

{
  const single = layoutSegmentChart(
    {
      kind: 'segments',
      title: '工作段对比',
      unit: 'min/km',
      items: [{ label: '第1段', paceSeconds: 300, paceText: `5'00"`, avgHr: 160, kind: 'split' }],
    },
    300,
    120,
  );
  eq(single.drawable, false, 'single segment falls back');
}

{
  const layout = layoutSeriesChart(
    {
      kind: 'series',
      title: 'HRV 趋势',
      unit: 'ms',
      dates: ['2026-11-13', '2026-11-14', '2026-11-15', '2026-11-16', '2026-11-17'],
      lines: [{ name: 'HRV', color: '#ff6363', values: [52, 54, null, 58, 60] }],
      band: { low: 48, high: 62, label: '正常区间 48–62 ms' },
    },
    300,
    140,
  );
  eq(layout.drawable, true, 'series chart drawable');
  eq(layout.polylines[0].segments.length, 2, 'null gap splits polyline into 2 contiguous segments');
  eq(layout.polylines[0].segments[0].length, 2, 'first segment before null');
  eq(layout.polylines[0].segments[1].length, 2, 'second segment after null');
  if (!layout.bandRect || layout.bandRect.height <= 0) throw new Error('expected vendor normal band rect');
  eq(layout.xLabels.map((l) => l.text), ['11/13', '11/15', '11/17'], 'x axis date labels');
}

{
  const sparse = layoutSeriesChart(
    {
      kind: 'series',
      title: 'HRV 趋势',
      unit: 'ms',
      dates: ['2026-11-16', '2026-11-17'],
      lines: [{ name: 'HRV', color: '#ff6363', values: [null, 54] }],
    },
    300,
    140,
  );
  eq(sparse.drawable, false, 'fewer than 2 measured points falls back');
}

console.log('coachChartLayout.check: all assertions passed');
