export interface SegmentChartItem {
  label: string;
  paceSeconds: number | null;
  paceText: string;
  avgHr: number | null;
  kind: 'work' | 'recovery' | 'split';
}

export interface SegmentChartSpec {
  kind: 'segments';
  title: string;
  unit: string;
  subtitle?: string;
  items: SegmentChartItem[];
}

export interface SeriesChartLine {
  name: string;
  color: string;
  values: Array<number | null>;
}

export interface SeriesChartBand {
  low: number;
  high: number;
  label: string;
}

export interface SeriesChartSpec {
  kind: 'series';
  title: string;
  unit: string;
  subtitle?: string;
  dates: string[];
  lines: SeriesChartLine[];
  band?: SeriesChartBand | null;
}

export type CoachChartSpec = SegmentChartSpec | SeriesChartSpec;

export interface SegmentBarRect {
  label: string;
  paceText: string;
  hrText: string;
  kind: 'work' | 'recovery' | 'split';
  x: number;
  y: number;
  width: number;
  height: number;
  ratio: number;
}

export interface SegmentChartLayout {
  drawable: boolean;
  bars: SegmentBarRect[];
  fastPaceSeconds: number | null;
  slowPaceSeconds: number | null;
}

export interface SeriesPolyline {
  name: string;
  color: string;
  segments: Array<Array<{ x: number; y: number; value: number; date: string }>>;
}

export interface SeriesChartLayout {
  drawable: boolean;
  plot: { left: number; top: number; right: number; bottom: number; width: number; height: number };
  minValue: number;
  maxValue: number;
  yTicks: Array<{ value: number; label: string; y: number }>;
  xLabels: Array<{ text: string; x: number; align: 'left' | 'center' | 'right' }>;
  bandRect: { top: number; height: number; label: string } | null;
  polylines: SeriesPolyline[];
}

export function formatShortDateLabel(ymd: string): string {
  const parts = ymd.split('-');
  if (parts.length !== 3) return ymd;
  return `${Number(parts[1])}/${Number(parts[2])}`;
}

export function layoutSegmentChart(spec: SegmentChartSpec, width: number, height: number): SegmentChartLayout {
  const validPaces = spec.items.map((item) => item.paceSeconds).filter((v): v is number => v !== null && v > 0);
  if (spec.items.length < 2 || validPaces.length < 2 || width <= 0 || height <= 0) {
    return { drawable: false, bars: [], fastPaceSeconds: null, slowPaceSeconds: null };
  }
  const fastPace = Math.min(...validPaces);
  const slowPace = Math.max(...validPaces);
  const fastSpeed = 1000 / fastPace;
  const slowSpeed = 1000 / slowPace;
  const speedSpan = Math.max(fastSpeed - slowSpeed, 0.001);

  const visible = spec.items.slice(0, 12);
  const padTop = 8;
  const padBottom = 8;
  const labelWidth = 52;
  const valueWidth = 74;
  const barLeft = labelWidth;
  const maxBarWidth = Math.max(24, width - labelWidth - valueWidth);
  const rowGap = 6;
  const totalGap = rowGap * Math.max(0, visible.length - 1);
  const rowHeight = Math.max(12, Math.floor((height - padTop - padBottom - totalGap) / visible.length));

  const bars: SegmentBarRect[] = visible.map((item, idx) => {
    const speed = item.paceSeconds !== null && item.paceSeconds > 0 ? 1000 / item.paceSeconds : null;
    const rawRatio = speed === null ? 0 : fastPace === slowPace ? 0.85 : 0.35 + ((speed - slowSpeed) / speedSpan) * 0.65;
    const ratio = Math.max(0, Math.min(1, rawRatio));
    return {
      label: item.label,
      paceText: item.paceText,
      hrText: item.avgHr !== null ? `${Math.round(item.avgHr)} bpm` : '',
      kind: item.kind,
      x: barLeft,
      y: padTop + idx * (rowHeight + rowGap),
      width: Math.round(maxBarWidth * ratio),
      height: rowHeight,
      ratio,
    };
  });

  return { drawable: true, bars, fastPaceSeconds: fastPace, slowPaceSeconds: slowPace };
}

export function layoutSeriesChart(spec: SeriesChartSpec, width: number, height: number): SeriesChartLayout {
  const emptyPlot = { left: 0, top: 0, right: 0, bottom: 0, width: 0, height: 0 };
  if (spec.dates.length < 2 || spec.lines.length === 0 || width <= 0 || height <= 0) {
    return { drawable: false, plot: emptyPlot, minValue: 0, maxValue: 0, yTicks: [], xLabels: [], bandRect: null, polylines: [] };
  }

  const allValues: number[] = [];
  for (const line of spec.lines) {
    for (const value of line.values) {
      if (value !== null && Number.isFinite(value)) allValues.push(value);
    }
  }
  if (allValues.length < 2) {
    return { drawable: false, plot: emptyPlot, minValue: 0, maxValue: 0, yTicks: [], xLabels: [], bandRect: null, polylines: [] };
  }

  let minValue = Math.min(...allValues);
  let maxValue = Math.max(...allValues);
  if (spec.band) {
    minValue = Math.min(minValue, spec.band.low);
    maxValue = Math.max(maxValue, spec.band.high);
  }
  const span = maxValue - minValue;
  const pad = span > 0 ? span * 0.14 : Math.max(1, Math.abs(maxValue) * 0.15);
  minValue = Math.floor((minValue - pad) * 10) / 10;
  maxValue = Math.ceil((maxValue + pad) * 10) / 10;
  if (minValue === maxValue) {
    minValue -= 1;
    maxValue += 1;
  }

  const order = spec.dates.map((date, idx) => ({ date, idx })).sort((a, b) => a.date.localeCompare(b.date));
  const sortedDates = order.map((entry) => entry.date);
  const sortedLines = spec.lines.map((line) => ({
    ...line,
    values: order.map((entry) => (entry.idx < line.values.length ? line.values[entry.idx] : null)),
  }));

  const left = 36;
  const right = width - 10;
  const top = 12;
  const bottom = height - 22;
  const plotWidth = Math.max(10, right - left);
  const plotHeight = Math.max(10, bottom - top);
  const count = sortedDates.length;
  const xAt = (index: number) => left + (count === 1 ? plotWidth / 2 : (index / (count - 1)) * plotWidth);
  const yAt = (value: number) => bottom - ((value - minValue) / (maxValue - minValue)) * plotHeight;

  const midValue = Math.round(((minValue + maxValue) / 2) * 10) / 10;
  const yTicks = [
    { value: maxValue, label: formatTick(maxValue), y: yAt(maxValue) },
    { value: midValue, label: formatTick(midValue), y: yAt(midValue) },
    { value: minValue, label: formatTick(minValue), y: yAt(minValue) },
  ];

  const xLabels: SeriesChartLayout['xLabels'] = [];
  xLabels.push({ text: formatShortDateLabel(sortedDates[0]), x: left, align: 'left' });
  if (count >= 5) {
    const midIdx = Math.floor((count - 1) / 2);
    xLabels.push({ text: formatShortDateLabel(sortedDates[midIdx]), x: xAt(midIdx), align: 'center' });
  }
  xLabels.push({ text: formatShortDateLabel(sortedDates[count - 1]), x: right, align: 'right' });

  const bandRect = spec.band
    ? {
        top: yAt(spec.band.high),
        height: Math.max(2, yAt(spec.band.low) - yAt(spec.band.high)),
        label: spec.band.label,
      }
    : null;

  const polylines: SeriesPolyline[] = sortedLines.map((line) => {
    const segments: SeriesPolyline['segments'] = [];
    let current: Array<{ x: number; y: number; value: number; date: string }> = [];
    for (let index = 0; index < count; index += 1) {
      const value = index < line.values.length ? line.values[index] : null;
      if (value === null || !Number.isFinite(value)) {
        if (current.length > 0) {
          segments.push(current);
          current = [];
        }
        continue;
      }
      current.push({ x: xAt(index), y: yAt(value), value, date: sortedDates[index] });
    }
    if (current.length > 0) segments.push(current);
    return { name: line.name, color: line.color, segments };
  });

  return {
    drawable: true,
    plot: { left, top, right, bottom, width: plotWidth, height: plotHeight },
    minValue,
    maxValue,
    yTicks,
    xLabels,
    bandRect,
    polylines,
  };
}

function formatTick(value: number): string {
  return Math.abs(value - Math.round(value)) < 0.05 ? String(Math.round(value)) : value.toFixed(1);
}
