import {
  layoutSegmentChart,
  layoutSeriesChart,
  type CoachChartSpec,
  type SegmentChartSpec,
  type SeriesChartSpec,
} from '../../utils/coachChartLayout';
import { theme, themeRgba } from '../../utils/theme';

interface Canvas2dContext {
  scale(x: number, y: number): void;
  clearRect(x: number, y: number, w: number, h: number): void;
  fillRect(x: number, y: number, w: number, h: number): void;
  beginPath(): void;
  moveTo(x: number, y: number): void;
  lineTo(x: number, y: number): void;
  arc(x: number, y: number, r: number, start: number, end: number): void;
  closePath(): void;
  stroke(): void;
  fill(): void;
  fillText(text: string, x: number, y: number): void;
  setLineDash(segments: number[]): void;
  fillStyle: string;
  strokeStyle: string;
  lineWidth: number;
  font: string;
  textAlign: 'left' | 'center' | 'right';
  textBaseline: 'top' | 'middle' | 'bottom';
}

interface CanvasNode {
  width: number;
  height: number;
  getContext(type: '2d'): Canvas2dContext | null;
}

interface LegendItem {
  name: string;
  color: string;
}

interface SegmentRowVM {
  label: string;
  widthPct: number;
  valueText: string;
  kind: 'work' | 'recovery' | 'split';
}

const SERIES_HEIGHT_PX = 148;

function pixelRatio(): number {
  try {
    return wx.getWindowInfo().pixelRatio || 2;
  } catch {
    return 2;
  }
}

function legendOf(spec: CoachChartSpec | null): LegendItem[] {
  if (!spec) return [];
  if (spec.kind === 'segments') {
    const hasRecovery = spec.items.some((i) => i.kind === 'recovery');
    return hasRecovery
      ? [
          { name: '工作段', color: theme.accent },
          { name: '恢复段', color: theme.textTertiary },
        ]
      : [{ name: '分段配速', color: theme.accent }];
  }
  const items: LegendItem[] = spec.lines.map((line) => ({ name: line.name, color: line.color }));
  if (spec.band) items.push({ name: spec.band.label, color: themeRgba(theme.successRgb, 0.28) });
  return items;
}

function buildSegmentRows(spec: SegmentChartSpec): SegmentRowVM[] {
  const layout = layoutSegmentChart(spec, 300, 200);
  if (!layout.drawable) return [];
  return layout.bars.map((bar) => ({
    label: bar.label,
    widthPct: Math.max(12, Math.round(bar.ratio * 100)),
    valueText: bar.hrText ? `${bar.paceText} · ${bar.hrText.replace(' bpm', '')}` : bar.paceText,
    kind: bar.kind,
  }));
}

function drawSeries(ctx: Canvas2dContext, spec: SeriesChartSpec, width: number, height: number): boolean {
  const layout = layoutSeriesChart(spec, width, height);
  if (!layout.drawable) return false;
  ctx.clearRect(0, 0, width, height);
  ctx.fillStyle = theme.bg;
  ctx.fillRect(0, 0, width, height);

  if (layout.bandRect) {
    ctx.fillStyle = themeRgba(theme.successRgb, 0.14);
    ctx.fillRect(layout.plot.left, layout.bandRect.top, layout.plot.width, layout.bandRect.height);
  }

  ctx.strokeStyle = theme.hairline;
  ctx.lineWidth = 1;
  ctx.setLineDash([3, 3]);
  for (const tick of layout.yTicks) {
    ctx.beginPath();
    ctx.moveTo(layout.plot.left, tick.y);
    ctx.lineTo(layout.plot.right, tick.y);
    ctx.stroke();

    ctx.fillStyle = theme.textSecondary;
    ctx.font = '10px sans-serif';
    ctx.textAlign = 'right';
    ctx.textBaseline = 'middle';
    ctx.fillText(tick.label, layout.plot.left - 6, tick.y);
  }
  ctx.setLineDash([]);

  for (const polyline of layout.polylines) {
    ctx.strokeStyle = polyline.color;
    ctx.fillStyle = polyline.color;
    ctx.lineWidth = 2;
    for (const seg of polyline.segments) {
      if (seg.length >= 2) {
        ctx.beginPath();
        ctx.moveTo(seg[0].x, seg[0].y);
        for (let i = 1; i < seg.length; i += 1) {
          ctx.lineTo(seg[i].x, seg[i].y);
        }
        ctx.stroke();
      }
      for (const pt of seg) {
        ctx.beginPath();
        ctx.arc(pt.x, pt.y, 2.5, 0, Math.PI * 2);
        ctx.fill();
      }
    }
  }

  ctx.fillStyle = theme.textSecondary;
  ctx.font = '10px sans-serif';
  ctx.textBaseline = 'bottom';
  for (const label of layout.xLabels) {
    ctx.textAlign = label.align;
    ctx.fillText(label.text, label.x, height - 2);
  }
  return true;
}

Component({
  properties: {
    spec: { type: Object, value: null as CoachChartSpec | null },
  },
  data: {
    kind: '' as '' | 'segments' | 'series',
    legend: [] as LegendItem[],
    segmentRows: [] as SegmentRowVM[],
    chartImage: '',
    heightPx: SERIES_HEIGHT_PX,
    fallback: false,
  },
  observers: {
    spec(next: CoachChartSpec | null) {
      this.syncSpec(next);
    },
  },
  lifetimes: {
    ready() {
      this.syncSpec(this.properties.spec as CoachChartSpec | null);
    },
  },
  methods: {
    syncSpec(spec: CoachChartSpec | null) {
      if (!spec) {
        this.setData({ kind: '', legend: [], segmentRows: [], chartImage: '', fallback: false });
        return;
      }
      if (spec.kind === 'segments') {
        const rows = buildSegmentRows(spec);
        this.setData({
          kind: 'segments',
          legend: legendOf(spec),
          segmentRows: rows,
          chartImage: '',
          fallback: rows.length < 2,
        });
        return;
      }
      this.setData(
        {
          kind: 'series',
          legend: legendOf(spec),
          segmentRows: [],
          chartImage: '',
          heightPx: SERIES_HEIGHT_PX,
          fallback: false,
        },
        () => this.renderSeriesSnapshot(spec),
      );
    },
    renderSeriesSnapshot(spec: SeriesChartSpec) {
      const query = this.createSelectorQuery();
      query.select('.cch-stage').boundingClientRect();
      query.select('#chart-canvas').fields({ node: true, size: true });
      query.exec((res) => {
        const stage = Array.isArray(res) ? (res[0] as { width?: number } | null) : null;
        const item = Array.isArray(res) ? (res[1] as { node?: CanvasNode } | null) : null;
        const node = item?.node;
        const width = Math.max(240, Math.round(stage?.width || 300));
        const height = SERIES_HEIGHT_PX;
        if (!node) {
          this.setData({ fallback: true });
          return;
        }
        const dpr = pixelRatio();
        node.width = Math.round(width * dpr);
        node.height = Math.round(height * dpr);
        const ctx = node.getContext('2d');
        if (!ctx) {
          this.setData({ fallback: true });
          return;
        }
        ctx.scale(dpr, dpr);
        const drawn = drawSeries(ctx, spec, width, height);
        if (!drawn) {
          this.setData({ fallback: true });
          return;
        }
        wx.canvasToTempFilePath({
          canvas: node as unknown as WechatMiniprogram.Canvas,
          width,
          height,
          destWidth: Math.round(width * dpr),
          destHeight: Math.round(height * dpr),
          fileType: 'png',
          success: (fileRes) => {
            this.setData({ chartImage: fileRes.tempFilePath });
          },
          fail: () => {
            this.setData({ fallback: true });
          },
        });
      });
    },
  },
});
