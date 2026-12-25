import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { useNavigate } from "react-router-dom";
import {
  Activity,
  GitMerge,
  Inbox,
  LayoutDashboard,
  ListOrdered,
  RefreshCw,
  TriangleAlert,
  type LucideIcon,
} from "lucide-react";
import { AttemptsCell } from "@/components/AttemptsCell";
import { LoopActionBar } from "@/components/LoopActionBar";
import { LoopTypeBadge } from "@/components/LoopTypeBadge";
import { MergeQueuePanel } from "@/components/MergeQueuePanel";
import { PanelError } from "@/components/PanelError";
import { PullRequestLink } from "@/components/PullRequestLink";
import { StatusChip } from "@/components/StatusChip";
import { TimeseriesChart } from "@/components/TimeseriesChart";
import { Card } from "@/components/ui/card";
import { Button } from "@/components/ui/button";
import {
  fetchDashboardTimeseries,
  fetchMergeQueue,
  fetchStatus,
  type ActiveRun,
  type LoopRoleCounts,
  type MergeQueueData,
  type Project,
  type StatusData,
  type TimeseriesData,
  type TimeseriesWindow,
} from "@/lib/api";
import { useDashboardData } from "@/lib/DashboardDataContext";
import {
  formatAge,
  pullRequestUrl,
  statusColor,
  truncateReason,
} from "@/lib/format";
import { usePolling } from "@/lib/usePolling";
import { useProjectFilter } from "@/lib/ProjectFilterContext";

const STATUS_SLOW_MS = 45_000;

function sumLoopCounts(loops: StatusData["loops"]): Record<string, number> {
  const totals: Record<string, number> = {
    queued: 0,
    running: 0,
    waiting: 0,
    paused: 0,
    failed: 0,
    terminated: 0,
    stopped: 0,
  };
  if (!loops) return totals;
  for (const role of Object.values(loops)) {
    const counts = role as LoopRoleCounts;
    for (const key of Object.keys(totals)) {
      const k = key as keyof LoopRoleCounts;
      totals[key] += counts[k] ?? 0;
    }
  }
  return totals;
}

function FullPageError({ message }: { message: string }) {
  return (
    <div className="mx-auto flex max-w-lg flex-col gap-3 py-10">
      <h1 className="m-0 text-[16px] font-semibold">Daemon unreachable</h1>
      <p className="m-0 text-[var(--text-muted)]">
        Could not reach <span className="mono">GET /api/v1/healthz</span>.
      </p>
      <pre className="m-0 overflow-auto rounded border border-[var(--border)] bg-[var(--bg-muted)] p-2 mono text-[12px] text-[var(--danger)]">
        {message}
      </pre>
      <div className="rounded border border-[var(--border)] bg-[var(--bg-elevated)] p-3 text-[12px]">
        <p className="m-0 mb-1 font-medium">Recovery</p>
        <ol className="m-0 list-decimal pl-4 text-[var(--text-muted)]">
          <li>
            Start the daemon:{" "}
            <code className="mono text-[var(--text)]">looper daemon start</code>
          </li>
          <li>
            Or open via CLI:{" "}
            <code className="mono text-[var(--text)]">looper dashboard</code>
          </li>
        </ol>
      </div>
    </div>
  );
}

function Kv({ label, value }: { label: string; value: ReactNode }) {
  return (
    <div className="grid grid-cols-[120px_1fr] gap-2 py-0.5 text-[12px]">
      <dt className="text-[var(--text-muted)]">{label}</dt>
      <dd className="m-0 mono">{value}</dd>
    </div>
  );
}

function activeTargetLabel(run: ActiveRun): string {
  const t = run.target;
  if (t?.label) return t.label;
  if (t?.repo && t.prNumber != null) return `${t.repo}#${t.prNumber}`;
  if (t?.repo) return t.repo;
  return t?.type || "—";
}

function ActiveTargetCell({
  run,
  project,
}: {
  run: ActiveRun;
  project?: Project;
}) {
  const label = activeTargetLabel(run);
  const href = pullRequestUrl(run.target?.repo, run.target?.prNumber, {
    repoUrl: project?.repoUrl,
    provider: project?.provider,
  });
  if (!href) {
    return (
      <span className="mono" title={label}>
        {label}
      </span>
    );
  }
  return <PullRequestLink href={href}>{label}</PullRequestLink>;
}

/** Seat/step doing the work: seat (triager/architect/fixer) → flow step → run step → type. */
function runStepLabel(run: ActiveRun): string {
  return (
    run.seat?.trim() ||
    run.flowStep?.trim() ||
    run.currentStep?.trim() ||
    run.type ||
    "—"
  );
}

/**
 * Liveness from the agent heartbeat. A run with a heartbeat in the last
 * 90s reads healthy; older (or missing) reads as a warning, never green.
 */
function runHealth(run: ActiveRun): { label: string; color: string } {
  const heartbeat = run.agent?.lastHeartbeatAt;
  if (!heartbeat) {
    return { label: "no agent heartbeat", color: "var(--warn)" };
  }
  const ageMs = Date.now() - Date.parse(heartbeat);
  if (Number.isNaN(ageMs)) {
    return { label: "heartbeat unknown", color: "var(--warn)" };
  }
  if (ageMs <= 90_000) {
    return { label: "healthy", color: "var(--ok)" };
  }
  return {
    label: `stale heartbeat ${formatAge(heartbeat)}`,
    color: "var(--warn)",
  };
}

function scrollToPanel(id: string) {
  document
    .getElementById(id)
    ?.scrollIntoView({ behavior: "smooth", block: "start" });
}

function SummaryCard({
  icon: Icon,
  tint,
  label,
  value,
  detail,
  onClick,
}: {
  icon: LucideIcon;
  tint: string;
  label: string;
  value: ReactNode;
  detail: ReactNode;
  onClick?: () => void;
}) {
  const className =
    "flex items-start gap-3 rounded-[14px] border border-[var(--border)] bg-[var(--bg-elevated)] px-4 py-3.5" +
    (onClick ? " w-full text-left transition-colors hover:border-[var(--accent)]" : "");
  const body = (
    <>
      <span
        className="mt-0.5 grid h-8 w-8 shrink-0 place-items-center rounded-lg"
        style={{ color: tint, background: "var(--bg-muted)" }}
        aria-hidden
      >
        <Icon size={17} />
      </span>
      <div className="min-w-0">
        <p className="m-0 text-[12px] text-[var(--text-muted)]">{label}</p>
        <p className="m-0 truncate text-[24px] font-semibold leading-tight tracking-tight">
          {value}
        </p>
        <p
          className="m-0 truncate text-[12px] text-[var(--text-muted)]"
          title={typeof detail === "string" ? detail : undefined}
        >
          {detail}
        </p>
      </div>
    </>
  );
  if (onClick) {
    return (
      <button type="button" className={className} onClick={onClick}>
        {body}
      </button>
    );
  }
  return <div className={className}>{body}</div>;
}

export function OverviewPage({
  onHealthChange,
}: {
  onHealthChange?: (healthy: boolean | null, version?: string) => void;
}) {
  const navigate = useNavigate();
  const { projectId } = useProjectFilter();
  const {
    health,
    healthy: sharedHealthy,
    activeRuns,
    projects,
  } = useDashboardData();
  const projectsById = useMemo(() => {
    const map = new Map<string, Project>();
    for (const p of projects.data?.items ?? []) {
      map.set(p.id, p);
    }
    return map;
  }, [projects.data]);

  const [status, setStatus] = useState<StatusData | null>(null);
  const [statusError, setStatusError] = useState<string | null>(null);
  const statusAbort = useRef<AbortController | null>(null);
  const statusInFlight = useRef(false);

  const loadStatus = useCallback(async () => {
    if (statusInFlight.current) return;
    if (
      typeof document !== "undefined" &&
      document.visibilityState === "hidden"
    ) {
      return;
    }
    statusInFlight.current = true;
    statusAbort.current?.abort();
    const controller = new AbortController();
    statusAbort.current = controller;
    try {
      const next = await fetchStatus(controller.signal);
      if (controller.signal.aborted) return;
      setStatus(next);
      setStatusError(null);
      if (next?.service?.version) {
        // Prefer shared healthz; never default missing healthy to true.
        const fromStatus =
          next.service.healthy === true
            ? true
            : next.service.healthy === false
              ? false
              : null;
        onHealthChange?.(
          sharedHealthy !== null ? sharedHealthy : fromStatus,
          next.service.version,
        );
      }
    } catch (err) {
      if (controller.signal.aborted) return;
      if (err instanceof Error && err.name === "AbortError") return;
      if (err instanceof DOMException && err.name === "AbortError") return;
      setStatusError(err instanceof Error ? err.message : String(err));
      // Clear status on error so UI does not present stale scheduler totals as fresh.
      setStatus(null);
    } finally {
      if (statusAbort.current === controller) {
        statusInFlight.current = false;
      }
    }
  }, [onHealthChange, sharedHealthy]);

  // Status: on mount + slow poll + immediate refresh when tab becomes visible.
  useEffect(() => {
    void loadStatus();
    const id = window.setInterval(() => {
      void loadStatus();
    }, STATUS_SLOW_MS);

    const onVisibility = () => {
      if (document.visibilityState === "visible") {
        void loadStatus();
      } else {
        statusAbort.current?.abort();
        statusAbort.current = null;
        statusInFlight.current = false;
      }
    };
    document.addEventListener("visibilitychange", onVisibility);
    return () => {
      window.clearInterval(id);
      document.removeEventListener("visibilitychange", onVisibility);
      statusAbort.current?.abort();
    };
  }, [loadStatus]);

  useEffect(() => {
    onHealthChange?.(sharedHealthy, status?.service?.version);
  }, [sharedHealthy, onHealthChange, status?.service?.version]);

  // Default to 24h: at 1h the chart usually shows reviewer only, since
  // triager/architect/fixer runs are sporadic compared to the review lane.
  const [timeseriesWindow, setTimeseriesWindow] =
    useState<TimeseriesWindow>("24h");
  const timeseriesFetcher = useCallback(
    (signal: AbortSignal) =>
      fetchDashboardTimeseries(timeseriesWindow, {
        projectId: projectId || null,
        signal,
      }),
    [timeseriesWindow, projectId],
  );
  const timeseries = usePolling<TimeseriesData>({
    intervalMs: 30_000,
    fetcher: timeseriesFetcher,
    key: `${timeseriesWindow}:${projectId}`,
  });

  // The daemon caches GitHub reads for 60s; polling at the same cadence
  // keeps the panel fresh without extra gh calls.
  const mergeQueueFetcher = useCallback(
    (signal: AbortSignal) => fetchMergeQueue({ signal }),
    [],
  );
  const mergeQueue = usePolling<MergeQueueData>({
    intervalMs: 60_000,
    fetcher: mergeQueueFetcher,
  });

  const runningRows = useMemo(() => {
    const items = activeRuns.data?.items ?? [];
    if (!projectId) return items;
    return items.filter((r) => r.projectId === projectId);
  }, [activeRuns.data, projectId]);

  const runningNowRows = useMemo(() => {
    const running = runningRows.filter(
      (r) => r.status === "running" || r.loopStatus === "running",
    );
    return [...running].sort((a, b) => {
      const at = a.startedAt ? Date.parse(a.startedAt) : Number.POSITIVE_INFINITY;
      const bt = b.startedAt ? Date.parse(b.startedAt) : Number.POSITIVE_INFINITY;
      return at - bt;
    });
  }, [runningRows]);
  const primaryRun = runningNowRows[0] ?? null;

  const manualRows = useMemo(
    () =>
      (activeRuns.data?.items ?? []).filter(
        (r) => r.displayStatus === "manual_intervention",
      ),
    [activeRuns.data],
  );

  // Loops parked for a human, filtered by the selected project. This is
  // the actionable count for the summary card — not parked queue items,
  // which can outnumber loops and double-count the same problem.
  const attentionRows = useMemo(
    () =>
      manualRows.filter((r) => !projectId || r.projectId === projectId),
    [manualRows, projectId],
  );

  // The front page lists only loops that are actually running. Queued,
  // paused, and manual-intervention loops are noise here; the
  // Needs-attention panel and the Loops page still cover them.
  const activeSortedRows = useMemo(() => {
    const startedMs = (run: ActiveRun) =>
      run.startedAt ? Date.parse(run.startedAt) : Number.POSITIVE_INFINITY;
    return runningRows
      .filter((run) => run.status === "running" || run.loopStatus === "running")
      .sort((a, b) => startedMs(a) - startedMs(b));
  }, [runningRows]);

  const mergeQueueItems = useMemo(() => {
    const items = mergeQueue.data?.items ?? [];
    if (!projectId) return items;
    return items.filter((i) => i.projectId === projectId);
  }, [mergeQueue.data, projectId]);
  const mergeInFlight = mergeQueueItems.find(
    (i) => i.phase === "settling",
  ) ?? mergeQueueItems.find((i) => i.phase === "checking");

  // Banner above "Run time by role": what the merge queue is working on now
  // and what is next. Rendered only while the queue has at least one item.
  const mergeBanner = useMemo(() => {
    if (mergeQueueItems.length === 0) return null;
    return {
      current: mergeInFlight?.title ?? null,
      next: mergeQueueItems.find((i) => i.phase === "queued")?.title ?? null,
    };
  }, [mergeQueueItems, mergeInFlight]);

  const onRunningMutated = useCallback(async () => {
    await activeRuns.forceRefresh();
  }, [activeRuns]);

  if (health.loading && !health.data && !health.error) {
    return (
      <p className="m-0 text-[var(--text-muted)] text-[12px]">
        Loading overview…
      </p>
    );
  }

  if (health.error && !health.data) {
    return (
      <div>
        <FullPageError message={health.error} />
        <div className="mt-3 flex justify-center">
          <Button variant="ghost" onClick={health.refresh}>
            Retry
          </Button>
        </div>
      </div>
    );
  }

  const healthData = health.data;
  const loopTotals = sumLoopCounts(status?.loops);
  // Never default missing healthy to true / green.
  const serviceHealthy =
    status?.service?.healthy === true
      ? true
      : status?.service?.healthy === false
        ? false
        : sharedHealthy === true
          ? true
          : sharedHealthy === false
            ? false
            : undefined;
  const storageHealthy = (() => {
    if (healthData?.storage?.ok === false || status?.storage?.healthy === false) {
      return false;
    }
    if (healthData?.storage?.ok === true || status?.storage?.healthy === true) {
      return true;
    }
    return undefined;
  })();

  return (
    <div className="flex flex-col gap-3">
      <div className="flex items-center justify-between gap-2">
        <h1 className="m-0 inline-flex items-center gap-1.5 text-[15px] font-semibold">
          <LayoutDashboard
            size={15}
            className="shrink-0 text-[var(--text-muted)]"
            aria-hidden
          />
          Overview
        </h1>
        <Button
          variant="ghost"
          className="gap-1.5"
          onClick={() => {
            health.refresh();
            void loadStatus();
            timeseries.refresh();
            void mergeQueue.forceRefresh();
          }}
        >
          <RefreshCw size={13} className="shrink-0" aria-hidden />
          Refresh
        </Button>
      </div>

      <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
        <SummaryCard
          icon={Activity}
          tint="var(--ok)"
          label="Running now"
          onClick={() => scrollToPanel("panel-active-loops")}
          value={activeRuns.data ? runningNowRows.length : "—"}
          detail={
            primaryRun
              ? `${projectsById.get(primaryRun.projectId)?.name ?? primaryRun.projectId} · ${runStepLabel(primaryRun)} · ${primaryRun.startedAt ? formatAge(primaryRun.startedAt) : "—"}`
              : "Nothing in flight"
          }
        />
        <SummaryCard
          icon={ListOrdered}
          tint="var(--accent)"
          label="Queued"
          onClick={() => scrollToPanel("panel-active-loops")}
          value={status?.scheduler?.queuedItems ?? "—"}
          detail={`${loopTotals.waiting} waiting loops${
            status?.scheduler?.runningItems != null
              ? ` · ${status.scheduler.runningItems} running items`
              : ""
          }`}
        />
        <SummaryCard
          icon={TriangleAlert}
          tint={attentionRows.length > 0 ? "var(--danger)" : "var(--ok)"}
          label="Needs attention"
          onClick={() => scrollToPanel("panel-attention")}
          value={activeRuns.data ? attentionRows.length : "—"}
          detail={
            attentionRows.length > 0
              ? "manual intervention — click for reasons"
              : "nothing parked for a human"
          }
        />
        <SummaryCard
          icon={GitMerge}
          tint="var(--accent)"
          label="Merge queue"
          onClick={() => scrollToPanel("panel-merge-queue")}
          value={mergeQueue.data ? mergeQueueItems.length : "—"}
          detail={
            !mergeQueue.data
              ? "loading…"
              : !mergeQueue.data.enabled
                ? "not enabled"
                : mergeInFlight
                  ? `#${mergeInFlight.prNumber} ${mergeInFlight.phase}`
                  : "nothing in flight"
          }
        />
      </div>

      {mergeBanner && (
        <div className="looper-enter grid gap-x-8 gap-y-1 rounded border border-[var(--border)] bg-[var(--bg-elevated)] px-4 py-2.5 sm:grid-cols-2">
          <div className="min-w-0 truncate text-[15px]">
            <span className="text-[var(--text-muted)]">Currently merging: </span>
            <span className="font-semibold">{mergeBanner.current ?? "—"}</span>
          </div>
          <div className="min-w-0 truncate text-[15px]">
            <span className="text-[var(--text-muted)]">Next merge: </span>
            <span className="font-semibold">{mergeBanner.next ?? "—"}</span>
          </div>
        </div>
      )}

      <div className="grid items-start gap-3 xl:grid-cols-3">
        <div className="min-w-0 xl:col-span-2">
          <Card title="Run time by role">
            <TimeseriesChart
              data={timeseries.data}
              error={timeseries.error}
              loading={timeseries.loading}
              window={timeseriesWindow}
              onWindowChange={setTimeseriesWindow}
              onRetry={timeseries.refresh}
            />
          </Card>
        </div>
        <div id="panel-merge-queue" className="min-w-0 scroll-mt-16">
          <Card title="Merge queue">
            <MergeQueuePanel
              compact
              data={mergeQueue.data}
              error={mergeQueue.error}
              loading={mergeQueue.loading}
              projectId={projectId}
              projectsById={projectsById}
              onRefresh={() => void mergeQueue.forceRefresh()}
            />
          </Card>
        </div>
      </div>

      <div className="grid items-start gap-3 xl:grid-cols-3">
        <div id="panel-active-loops" className="min-w-0 scroll-mt-16 xl:col-span-2">
          <Card
            title={
              projectId ? `Active loops · project ${projectId}` : "Active loops"
            }
            actions={
              <span className="mono text-[12px] text-[var(--text-muted)]">
                {activeSortedRows.length} running
              </span>
            }
          >
            {activeRuns.error && !activeRuns.data ? (
              <PanelError message={activeRuns.error} onRetry={activeRuns.refresh} />
            ) : activeSortedRows.length === 0 ? (
              <p className="m-0 inline-flex items-center gap-1.5 py-1 text-[12px] text-[var(--text-muted)]">
                <Inbox size={14} aria-hidden />
                {projectId ? "No active loops for this project" : "No active loops"}
              </p>
            ) : (
              <ul className="m-0 flex max-h-[420px] list-none flex-col gap-1.5 overflow-y-auto p-0 pr-1">
                {activeSortedRows.map((run) => {
                  const project = projectsById.get(run.projectId);
                  const isRunning =
                    run.status === "running" || run.loopStatus === "running";
                  const healthNow = isRunning ? runHealth(run) : null;
                  return (
                    <li key={run.loopId}>
                      <div
                        className="flex cursor-pointer flex-wrap items-center gap-x-2.5 gap-y-1 rounded border border-[var(--border)] bg-[var(--bg-muted)] px-2.5 py-1.5 hover:border-[var(--accent)]"
                        onClick={() => navigate(`/loops/${run.seq}`)}
                        title={`Open loop ${run.seq}`}
                      >
                        <span
                          className="inline-block h-2 w-2 shrink-0 rounded-full"
                          style={{
                            background: statusColor(
                              run.displayStatus || run.status,
                            ),
                          }}
                          aria-hidden
                        />
                        <span className="mono text-[12px] text-[var(--accent)]">
                          {run.seq}
                        </span>
                        <LoopTypeBadge type={run.type} size="sm" />
                        <span className="text-[12px] font-medium">
                          {runStepLabel(run)}
                        </span>
                        <span
                          className="min-w-0 truncate text-[12px] text-[var(--text-muted)]"
                          title={run.projectId}
                        >
                          {project?.name ?? run.projectId}
                        </span>
                        <span onClick={(e) => e.stopPropagation()}>
                          <ActiveTargetCell run={run} project={project} />
                        </span>
                        <StatusChip
                          status={run.displayStatus || run.loopStatus || run.status}
                        />
                        {run.startedAt ? (
                          <span
                            className="mono text-[12px] text-[var(--text-muted)]"
                            title={`started ${run.startedAt}`}
                          >
                            {formatAge(run.startedAt)}
                          </span>
                        ) : null}
                        {healthNow ? (
                          <span
                            className="mono text-[12px]"
                            style={{ color: healthNow.color }}
                            title={
                              run.agent?.lastHeartbeatAt
                                ? `last heartbeat ${run.agent.lastHeartbeatAt}`
                                : undefined
                            }
                          >
                            {healthNow.label}
                          </span>
                        ) : null}
                        <AttemptsCell
                          attempts={run.attempts}
                          maxAttempts={run.maxAttempts}
                        />
                        <span
                          className="ml-auto"
                          onClick={(e) => e.stopPropagation()}
                        >
                          <LoopActionBar
                            selector={String(run.seq)}
                            status={run.loopStatus || run.status}
                            hasActiveRun={isRunning}
                            onMutated={onRunningMutated}
                            mode="compact"
                          />
                        </span>
                        {run.lastFailureReason?.trim() ? (
                          <span
                            className="w-full truncate text-[12px]"
                            style={{ color: "var(--warn)" }}
                            title={run.lastFailureReason}
                          >
                            {truncateReason(run.lastFailureReason, 120)}
                          </span>
                        ) : null}
                      </div>
                    </li>
                  );
                })}
              </ul>
            )}
          </Card>
        </div>

        <div id="panel-attention" className="min-w-0 scroll-mt-16">
          <Card
            title="Needs attention"
            actions={
              <span
                className="mono text-[12px] font-medium"
                style={{
                  color: attentionRows.length > 0 ? "var(--danger)" : "var(--ok)",
                }}
              >
                {activeRuns.data ? attentionRows.length : "—"}
              </span>
            }
          >
            {!activeRuns.data ? (
              <p className="m-0 text-[12px] text-[var(--text-muted)]">Loading…</p>
            ) : attentionRows.length === 0 ? (
              <p className="m-0 text-[12px] text-[var(--text-muted)]">
                Nothing is parked for manual intervention.
              </p>
            ) : (
              <ul className="m-0 flex list-none flex-col gap-1.5 p-0">
                {attentionRows.map((run) => {
                  const project = projectsById.get(run.projectId);
                  return (
                    <li key={run.loopId}>
                      <div
                        className="cursor-pointer rounded border border-[var(--border)] bg-[var(--bg-muted)] px-2.5 py-1.5 hover:border-[var(--danger)]"
                        onClick={() => navigate(`/loops/${run.seq}`)}
                        title={`Open loop ${run.seq}`}
                      >
                        <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
                          <span className="mono text-[12px] text-[var(--accent)]">
                            {run.seq}
                          </span>
                          <LoopTypeBadge type={run.type} size="sm" />
                          <span className="text-[12px] font-medium">
                            {runStepLabel(run)}
                          </span>
                          <span className="text-[12px] text-[var(--text-muted)]">
                            {project?.name ?? run.projectId}
                          </span>
                          <span onClick={(e) => e.stopPropagation()}>
                            <ActiveTargetCell run={run} project={project} />
                          </span>
                        </div>
                        {run.lastFailureReason?.trim() ? (
                          <p
                            className="m-0 mt-1 text-[12px] leading-snug"
                            style={{ color: "var(--danger)" }}
                            title={run.lastFailureReason}
                          >
                            {truncateReason(run.lastFailureReason, 160)}
                          </p>
                        ) : (
                          <p className="m-0 mt-1 text-[12px] text-[var(--text-muted)]">
                            manual intervention (no reason recorded)
                          </p>
                        )}
                      </div>
                    </li>
                  );
                })}
              </ul>
            )}
            {status?.scheduler?.failedItems != null ? (
              <p className="m-0 mt-2 text-[12px] text-[var(--text-muted)]">
                {status.scheduler.failedItems} queue item(s) parked in
                manual_intervention across the loops above.
              </p>
            ) : null}
          </Card>
        </div>
      </div>

      <div className="grid gap-3 md:grid-cols-2">
        <Card title="Service">
          <dl className="m-0">
            <Kv
              label="Healthy"
              value={
                serviceHealthy === undefined ? (
                  "—"
                ) : (
                  <span
                    style={{
                      color: serviceHealthy ? "var(--ok)" : "var(--danger)",
                    }}
                  >
                    {serviceHealthy ? "yes" : "no"}
                  </span>
                )
              }
            />
            <Kv label="Version" value={status?.service?.version ?? "—"} />
            <Kv label="Mode" value={status?.service?.daemonMode ?? "—"} />
            <Kv
              label="Started"
              value={status?.service?.startedAt ?? healthData?.startedAt ?? "—"}
            />
            <Kv label="Agent" value={status?.agent?.vendor ?? "—"} />
          </dl>
        </Card>

        <Card title="Loops">
          {statusError && !status ? (
            <p className="m-0 text-[12px] text-[var(--danger)]">
              Unavailable (status failed)
            </p>
          ) : (
            <dl className="m-0">
              {Object.entries(loopTotals).map(([key, value]) => (
                <Kv key={key} label={key} value={value} />
              ))}
            </dl>
          )}
        </Card>

        <Card title="Storage">
          <dl className="m-0">
            <Kv
              label="Healthy"
              value={
                storageHealthy === undefined ? (
                  "—"
                ) : (
                  <span
                    style={{
                      color: storageHealthy ? "var(--ok)" : "var(--danger)",
                    }}
                  >
                    {storageHealthy ? "yes" : "no"}
                  </span>
                )
              }
            />
            <Kv
              label="Mode"
              value={status?.storage?.mode ?? healthData?.storage?.mode ?? "—"}
            />
            <Kv
              label="DB"
              value={
                status?.storage?.dbPath ?? healthData?.storage?.dbPath ?? "—"
              }
            />
          </dl>
        </Card>
      </div>

    </div>
  );
}
