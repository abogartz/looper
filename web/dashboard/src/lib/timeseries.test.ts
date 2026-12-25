import { describe, expect, it } from "vitest";
import type { TimeseriesData } from "./api";
import { buildChartGeometry, formatBusyMinutes, niceMaximum } from "./timeseries";

function sampleData(): TimeseriesData {
  return {
    window: "1h",
    from: "2026-04-11T11:00:00.000Z",
    to: "2026-04-11T12:00:00.000Z",
    bucketSeconds: 180,
    series: [
      {
        key: "reviewer",
        label: "reviewer",
        role: "reviewer",
        totalMinutes: 40,
        points: [
          { ts: "2026-04-11T11:00:00.000Z", busyMinutes: 0, runs: 0 },
          { ts: "2026-04-11T11:03:00.000Z", busyMinutes: 3, runs: 1 },
          { ts: "2026-04-11T11:06:00.000Z", busyMinutes: 1.5, runs: 1 },
        ],
      },
    ],
  };
}

describe("niceMaximum", () => {
  it("rounds up to a 1/1.5/2/3/5/8 step", () => {
    expect(niceMaximum(0)).toBe(1);
    expect(niceMaximum(0.4)).toBe(0.5);
    expect(niceMaximum(3)).toBe(3);
    expect(niceMaximum(4)).toBe(5);
    expect(niceMaximum(11)).toBe(15);
    expect(niceMaximum(90)).toBe(100);
  });
});

describe("formatBusyMinutes", () => {
  it("formats minutes and hours", () => {
    expect(formatBusyMinutes(0)).toBe("0m");
    expect(formatBusyMinutes(45)).toBe("45m");
    expect(formatBusyMinutes(60)).toBe("1h");
    expect(formatBusyMinutes(200)).toBe("3h 20m");
  });
});

describe("buildChartGeometry", () => {
  it("scales points into the plot area and builds line + area paths", () => {
    const geometry = buildChartGeometry(sampleData());

    expect(geometry.max).toBe(3);
    expect(geometry.gridValues).toEqual([0, 1.5, 3]);
    expect(geometry.lines).toHaveLength(1);

    const line = geometry.lines[0];
    expect(line.label).toBe("reviewer");
    expect(line.color).toBe("#9b8cff");
    expect(line.points).toHaveLength(3);

    // First point: busyMinutes 0 -> baseline; second: at max -> top.
    const baseline = geometry.top + geometry.plotHeight;
    expect(line.points[0].y).toBeCloseTo(baseline);
    expect(line.points[1].y).toBeCloseTo(geometry.top);
    expect(line.points[0].x).toBeCloseTo(geometry.left);
    expect(line.points[2].x).toBeCloseTo(geometry.left + geometry.plotWidth);

    expect(line.polyline.split(" ")).toHaveLength(3);
    expect(line.area.startsWith("M")).toBe(true);
    expect(line.area.endsWith("Z")).toBe(true);
  });

  it("excludes zero-activity series from drawn lines", () => {
    const data = sampleData();
    data.series.push({
      key: "fixer",
      label: "fixer",
      role: "fixer",
      totalMinutes: 0,
      points: data.series[0].points.map((p) => ({ ...p, busyMinutes: 0, runs: 0 })),
    });
    const geometry = buildChartGeometry(data);
    expect(geometry.lines.map((l) => l.label)).toEqual(["reviewer"]);
  });

  it("handles empty series without dividing by zero", () => {
    const geometry = buildChartGeometry({
      window: "30m",
      from: "2026-04-11T11:30:00.000Z",
      to: "2026-04-11T12:00:00.000Z",
      bucketSeconds: 90,
      series: [],
    });
    expect(geometry.max).toBe(1);
    expect(geometry.lines).toEqual([]);
  });
});
