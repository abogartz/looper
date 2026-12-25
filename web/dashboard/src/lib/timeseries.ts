import type { TimeseriesData } from "./api";

/** Fixed role palette (EVO-style violet/cyan/green/blue, then amber/grey overflow). */
export const ROLE_COLORS: Record<string, string> = {
  reviewer: "#9b8cff",
  fixer: "#5eead4",
  triager: "#86efac",
  architect: "#7dd3fc",
  worker: "#fbbf24",
  planner: "#f472b6",
  flow: "#94a3b8",
};

const FALLBACK_COLORS = ["#9b8cff", "#5eead4", "#86efac", "#7dd3fc", "#fbbf24", "#f472b6"];

export function roleColor(label: string, _index = 0): string {
  const key = label.trim().toLowerCase();
  if (ROLE_COLORS[key]) return ROLE_COLORS[key];
  // Deterministic fallback (sum of char codes) so legend and line colors
  // agree even when zero-activity series are filtered out of the chart.
  let hash = 0;
  for (const ch of key) hash += ch.charCodeAt(0);
  return FALLBACK_COLORS[hash % FALLBACK_COLORS.length];
}

/** Smallest "nice" axis maximum >= value (1/1.5/2/3/5/8 × 10^n), at least 1. */
export function niceMaximum(value: number): number {
  if (!Number.isFinite(value) || value <= 0) return 1;
  const exponent = Math.floor(Math.log10(value));
  const base = 10 ** exponent;
  for (const step of [1, 1.5, 2, 3, 5, 8, 10]) {
    if (value <= step * base) return step * base;
  }
  return 10 * base;
}

export type ChartPoint = {
  x: number;
  y: number;
  ts: string;
  busyMinutes: number;
  runs: number;
};

export type ChartLine = {
  key: string;
  label: string;
  color: string;
  totalMinutes: number;
  points: ChartPoint[];
  /** SVG polyline points, e.g. "10,80 40,72". */
  polyline: string;
  /** SVG area path under the line. */
  area: string;
};

export type ChartGeometry = {
  width: number;
  height: number;
  left: number;
  top: number;
  plotWidth: number;
  plotHeight: number;
  max: number;
  /** Horizontal gridline values (0, max/2, max). */
  gridValues: number[];
  lines: ChartLine[];
};

export const CHART_WIDTH = 720;
export const CHART_HEIGHT = 230;

/**
 * Project timeseries data into SVG coordinates. Pure so the chart component
 * stays presentational and the scaling can be unit-tested.
 */
export function buildChartGeometry(data: TimeseriesData): ChartGeometry {
  const width = CHART_WIDTH;
  const height = CHART_HEIGHT;
  const left = 44;
  const right = 12;
  const top = 12;
  const bottom = 26;
  const plotWidth = width - left - right;
  const plotHeight = height - top - bottom;

  let rawMax = 0;
  for (const series of data.series) {
    for (const point of series.points) {
      if (point.busyMinutes > rawMax) rawMax = point.busyMinutes;
    }
  }
  const max = niceMaximum(rawMax);

  // Zero-activity roles stay in the legend (rendered from data.series by
  // the component) but get no drawn line — several flat lines on the axis
  // would just render as one thick baseline.
  const drawable = data.series.filter(
    (s) => s.totalMinutes > 0 || s.points.some((p) => p.busyMinutes > 0),
  );
  const lines: ChartLine[] = drawable.map((series, index) => {
    const color = roleColor(series.label, index);
    const points: ChartPoint[] = series.points.map((point, i) => {
      const x = left + (plotWidth * i) / Math.max(1, series.points.length - 1);
      const y = top + plotHeight - (plotHeight * point.busyMinutes) / max;
      return { x, y, ts: point.ts, busyMinutes: point.busyMinutes, runs: point.runs };
    });
    const polyline = points.map((p) => `${p.x.toFixed(1)},${p.y.toFixed(1)}`).join(" ");
    const area =
      points.length > 0
        ? `M${points[0].x.toFixed(1)},${(top + plotHeight).toFixed(1)} ` +
          points.map((p) => `L${p.x.toFixed(1)},${p.y.toFixed(1)}`).join(" ") +
          ` L${points[points.length - 1].x.toFixed(1)},${(top + plotHeight).toFixed(1)} Z`
        : "";
    return {
      key: series.key,
      label: series.label,
      color,
      totalMinutes: series.totalMinutes,
      points,
      polyline,
      area,
    };
  });

  return {
    width,
    height,
    left,
    top,
    plotWidth,
    plotHeight,
    max,
    gridValues: [0, max / 2, max],
    lines,
  };
}

/** "3h 20m" / "45m" / "0m" for axis totals and summary details. */
export function formatBusyMinutes(minutes: number): string {
  if (!Number.isFinite(minutes) || minutes <= 0) return "0m";
  const rounded = Math.round(minutes);
  if (rounded < 60) return `${rounded}m`;
  const hours = Math.floor(rounded / 60);
  const rest = rounded % 60;
  return rest > 0 ? `${hours}h ${rest}m` : `${hours}h`;
}

export function formatClockTime(iso: string): string {
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return "";
  return new Date(t).toLocaleTimeString(undefined, {
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  });
}
