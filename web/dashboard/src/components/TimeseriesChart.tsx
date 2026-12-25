import { useId, useMemo } from "react";
import type { TimeseriesData, TimeseriesWindow } from "@/lib/api";
import {
  buildChartGeometry,
  formatBusyMinutes,
  formatClockTime,
  roleColor,
} from "@/lib/timeseries";
import { PanelError } from "./PanelError";

const WINDOWS: TimeseriesWindow[] = ["30m", "1h", "6h", "24h"];

export function TimeseriesChart({
  data,
  error,
  loading,
  window,
  onWindowChange,
  onRetry,
}: {
  data: TimeseriesData | null;
  error: string | null;
  loading: boolean;
  window: TimeseriesWindow;
  onWindowChange: (window: TimeseriesWindow) => void;
  onRetry?: () => void;
}) {
  const geometry = useMemo(() => (data ? buildChartGeometry(data) : null), [data]);
  const rawId = useId().replace(/[^a-zA-Z0-9]/g, "");
  const totalRuns = useMemo(
    () =>
      (data?.series ?? []).reduce(
        (sum, s) => sum + s.points.reduce((n, p) => n + p.runs, 0),
        0,
      ),
    [data],
  );

  const hasActivity = (data?.series.length ?? 0) > 0 && totalRuns > 0;

  return (
    <div>
      <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
        <p className="m-0 text-[12px] text-[var(--text-muted)]">
          Busy run-minutes per bucket by role. A run counts in every bucket it
          overlaps.
        </p>
        <div
          className="inline-flex rounded border border-[var(--border)] bg-[var(--bg-muted)] p-0.5"
          role="group"
          aria-label="Chart time range"
        >
          {WINDOWS.map((w) => (
            <button
              key={w}
              type="button"
              onClick={() => onWindowChange(w)}
              className={
                "rounded px-2 py-0.5 text-[12px] font-medium " +
                (w === window
                  ? "bg-[var(--bg-elevated)] text-[var(--text)]"
                  : "text-[var(--text-muted)] hover:text-[var(--text)]")
              }
              aria-pressed={w === window}
            >
              {w}
            </button>
          ))}
        </div>
      </div>

      {error && !data ? (
        <PanelError message={error} onRetry={onRetry} />
      ) : loading && !data ? (
        <p className="m-0 py-6 text-center text-[12px] text-[var(--text-muted)]">
          Loading run times…
        </p>
      ) : !hasActivity || !geometry ? (
        <p className="m-0 py-6 text-center text-[12px] text-[var(--text-muted)]">
          No runs in this window
        </p>
      ) : (
        <>
          <div className="mb-2 flex flex-wrap gap-x-4 gap-y-1">
            {(data?.series ?? []).map((series, index) => {
              const idle = series.totalMinutes <= 0;
              return (
                <span
                  key={series.key}
                  className="inline-flex items-center gap-1.5 text-[12px]"
                  style={idle ? { opacity: 0.55 } : undefined}
                  title={
                    idle
                      ? `${series.label}: no runs in the last ${window}`
                      : undefined
                  }
                >
                  <span
                    className="inline-block h-2 w-2 rounded-full"
                    style={{ background: roleColor(series.label, index) }}
                    aria-hidden
                  />
                  <span className="font-medium">{series.label}</span>
                  <span className="mono text-[var(--text-muted)]">
                    {formatBusyMinutes(series.totalMinutes)}
                  </span>
                </span>
              );
            })}
          </div>
          <svg
            viewBox={`0 0 ${geometry.width} ${geometry.height}`}
            className="h-auto w-full"
            role="img"
            aria-label={`Busy minutes by role over the last ${window}`}
          >
            <defs>
              {geometry.lines.map((line, i) => (
                <linearGradient
                  key={line.key}
                  id={`${rawId}-${i}`}
                  x1="0"
                  y1="0"
                  x2="0"
                  y2="1"
                >
                  <stop offset="0%" stopColor={line.color} stopOpacity={0.28} />
                  <stop offset="100%" stopColor={line.color} stopOpacity={0} />
                </linearGradient>
              ))}
            </defs>
            {geometry.gridValues.map((value) => {
              const y =
                geometry.top +
                geometry.plotHeight -
                (geometry.plotHeight * value) / geometry.max;
              return (
                <g key={value}>
                  <line
                    x1={geometry.left}
                    y1={y}
                    x2={geometry.left + geometry.plotWidth}
                    y2={y}
                    stroke="var(--border)"
                    strokeOpacity={0.5}
                  />
                  <text
                    x={geometry.left - 8}
                    y={y + 3}
                    textAnchor="end"
                    fontSize={10}
                    fill="var(--text-muted)"
                  >
                    {Math.round(value)}m
                  </text>
                </g>
              );
            })}
            {geometry.lines.map((line, i) => (
              <g key={line.key}>
                <path d={line.area} fill={`url(#${rawId}-${i})`} />
                <polyline
                  points={line.polyline}
                  fill="none"
                  stroke={line.color}
                  strokeWidth={2}
                />
                {line.points.map((point, pointIndex) =>
                  pointIndex === line.points.length - 1 ||
                  point.busyMinutes > 0 ? (
                    <circle
                      key={pointIndex}
                      cx={point.x}
                      cy={point.y}
                      r={pointIndex === line.points.length - 1 ? 4 : 2}
                      fill={line.color}
                    >
                      <title>
                        {`${line.label}: ${point.busyMinutes}m busy · ${point.runs} run(s) · ${formatClockTime(point.ts)}`}
                      </title>
                    </circle>
                  ) : null,
                )}
              </g>
            ))}
            {data && data.series[0] ? (
              <>
                {[0, Math.floor(data.series[0].points.length / 2), data.series[0].points.length - 1].map(
                  (pointIndex, labelIndex) => {
                    const point = data.series[0].points[pointIndex];
                    if (!point) return null;
                    const x =
                      geometry.left +
                      (geometry.plotWidth * pointIndex) /
                        Math.max(1, data.series[0].points.length - 1);
                    return (
                      <text
                        key={labelIndex}
                        x={x}
                        y={geometry.height - 6}
                        textAnchor={
                          labelIndex === 0
                            ? "start"
                            : labelIndex === 2
                              ? "end"
                              : "middle"
                        }
                        fontSize={10}
                        fill="var(--text-muted)"
                      >
                        {formatClockTime(point.ts)}
                      </text>
                    );
                  },
                )}
              </>
            ) : null}
          </svg>
        </>
      )}
      {error && data ? (
        <p className="m-0 mt-1 text-[12px] text-[var(--danger)]">
          Refresh failed: {error}
        </p>
      ) : null}
    </div>
  );
}
