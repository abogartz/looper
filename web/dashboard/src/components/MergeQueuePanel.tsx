import { GitMerge, Inbox } from "lucide-react";
import type { MergeQueueData, MergeQueueItem, Project } from "@/lib/api";
import { formatAge, formatTs } from "@/lib/format";
import { PullRequestLink } from "./PullRequestLink";
import { PanelError } from "./PanelError";
import { Button } from "@/components/ui/button";

function phaseColor(phase: string, halted?: boolean): string {
  if (halted) return "var(--danger)";
  switch (phase) {
    case "settling":
      return "var(--accent)";
    case "checking":
      return "var(--ok)";
    case "queued":
      return "var(--warn)";
    case "done":
      return "var(--text-muted)";
    case "dropped":
      return "var(--danger)";
    default:
      return "var(--text-muted)";
  }
}

function checksChip(item: MergeQueueItem) {
  const color =
    item.checksState === "green"
      ? "var(--ok)"
      : item.checksState === "red"
        ? "var(--danger)"
        : item.checksState === "pending"
          ? "var(--warn)"
          : "var(--text-muted)";
  const label =
    item.checksState === "unknown"
      ? "checks ?"
      : `${item.checksState} ${item.checksPassed}/${item.checksTotal}`;
  return (
    <span
      className="mono inline-flex items-center gap-1 text-[11px]"
      style={{ color }}
      title={`passed ${item.checksPassed} · failed ${item.checksFailed} · pending ${item.checksPending}`}
    >
      <span
        className="inline-block h-1.5 w-1.5 rounded-full"
        style={{ background: color }}
        aria-hidden
      />
      {label}
    </span>
  );
}

function reviewChip(item: MergeQueueItem) {
  if (!item.reviewDecision) return null;
  const approved = item.reviewDecision.toUpperCase() === "APPROVED";
  return (
    <span
      className="mono text-[11px]"
      style={{ color: approved ? "var(--ok)" : "var(--warn)" }}
    >
      {approved ? "approved" : "review required"}
    </span>
  );
}

export function MergeQueuePanel({
  data,
  error,
  loading,
  projectId,
  projectsById,
  onRefresh,
  compact = false,
}: {
  data: MergeQueueData | null;
  error: string | null;
  loading: boolean;
  projectId: string;
  projectsById: Map<string, Project>;
  onRefresh?: () => void;
  compact?: boolean;
}) {
  const filtered =
    data?.items.filter((i) => !projectId || i.projectId === projectId) ?? [];
  const inFlight = filtered.filter(
    (i) => i.phase === "checking" || i.phase === "settling",
  ).length;

  return (
    <div>
      <div className="mb-2 flex flex-wrap items-center gap-2">
        <span className="inline-flex items-center gap-1.5 text-[12px] text-[var(--text-muted)]">
          <GitMerge size={13} aria-hidden />
          {data?.enabled
            ? `${filtered.length} labeled · ${inFlight} in flight · updated ${data.fetchedAt ? formatTs(data.fetchedAt) : "—"}`
            : "GitHub label + marker state"}
        </span>
        {data?.stale ? (
          <span className="mono text-[11px]" style={{ color: "var(--warn)" }}>
            stale — GitHub fetch failed, showing last good snapshot
          </span>
        ) : null}
        {onRefresh ? (
          <Button variant="ghost" size="sm" className="ml-auto" onClick={onRefresh}>
            Refresh
          </Button>
        ) : null}
      </div>

      {error && !data ? (
        <PanelError message={error} onRetry={onRefresh} />
      ) : loading && !data ? (
        <p className="m-0 text-[12px] text-[var(--text-muted)]">
          Loading merge queue…
        </p>
      ) : !data?.enabled ? (
        <p className="m-0 text-[12px] text-[var(--text-muted)]">
          Merge queue is not enabled in config (
          <span className="mono">roles.coordinator.mergeQueue</span>).
        </p>
      ) : filtered.length === 0 ? (
        <p className="m-0 inline-flex items-center gap-1.5 text-[12px] text-[var(--text-muted)]">
          <Inbox size={14} aria-hidden />
          {projectId
            ? "No PRs queued for merge in this project"
            : "No PRs queued for merge"}
        </p>
      ) : (
        <ul
          className={
            "m-0 flex list-none flex-col gap-1.5 p-0" +
            (compact ? " max-h-[340px] overflow-y-auto pr-1" : "")
          }
        >
          {filtered.map((item) => {
            const project = projectsById.get(item.projectId);
            const phaseLabel = item.halted ? "halted" : item.phase;
            return (
              <li
                key={`${item.projectId}-${item.prNumber}`}
                className="rounded border border-[var(--border)] bg-[var(--bg-muted)] px-2.5 py-2"
              >
                <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                  <span
                    className="inline-block h-2 w-2 shrink-0 rounded-full"
                    style={{ background: phaseColor(item.phase, item.halted) }}
                    aria-hidden
                  />
                  {item.url ? (
                    <PullRequestLink href={item.url}>
                      {item.repo}#{item.prNumber}
                    </PullRequestLink>
                  ) : (
                    <span className="mono text-[12px]">
                      {item.repo}#{item.prNumber}
                    </span>
                  )}
                  <span className="min-w-0 flex-1 truncate text-[12px]" title={item.title}>
                    {item.title || "—"}
                  </span>
                  <span
                    className="mono text-[11px] font-medium uppercase tracking-wide"
                    style={{ color: phaseColor(item.phase, item.halted) }}
                  >
                    {phaseLabel}
                  </span>
                </div>
                <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-0.5 text-[11px] text-[var(--text-muted)]">
                  <span title={item.projectId}>{project?.name ?? item.projectId}</span>
                  {item.state === "MERGED" ? (
                    <span className="mono" style={{ color: "var(--accent)" }}>
                      merged
                    </span>
                  ) : null}
                  {item.draft ? <span>draft</span> : null}
                  {item.hasConflicts ? (
                    <span style={{ color: "var(--danger)" }}>conflicts</span>
                  ) : null}
                  {reviewChip(item)}
                  {checksChip(item)}
                  {item.reruns > 0 ? <span>reruns {item.reruns}</span> : null}
                  {item.phase === "settling" && item.settlingAt ? (
                    <span title={item.settlingAt}>
                      settling for {formatAge(item.settlingAt)}
                    </span>
                  ) : null}
                  {item.updatedAt ? (
                    <span className="mono">updated {formatAge(item.updatedAt)} ago</span>
                  ) : null}
                </div>
                {item.requiredChecks &&
                item.requiredChecks.length > 0 &&
                (!compact || item.requiredChecks.some((c) => c.state !== "success")) ? (
                  <div className="mt-1 flex flex-wrap gap-1">
                    {item.requiredChecks.map((check) => (
                      <span
                        key={check.name}
                        className="mono rounded border border-[var(--border)] px-1 py-px text-[10px]"
                        style={{
                          color:
                            check.state === "success"
                              ? "var(--ok)"
                              : check.state === "failure"
                                ? "var(--danger)"
                                : "var(--warn)",
                        }}
                        title={`${check.name}: ${check.state}`}
                      >
                        {check.name}
                      </span>
                    ))}
                  </div>
                ) : null}
                {item.reason ? (
                  <p
                    className="m-0 mt-1 text-[11px]"
                    style={{ color: "var(--danger)" }}
                    title={item.reason}
                  >
                    {item.reason}
                  </p>
                ) : null}
              </li>
            );
          })}
        </ul>
      )}

      {data && data.errors.length > 0 ? (
        <div className="mt-2 flex flex-col gap-0.5">
          {data.errors.map((err, i) => (
            <p key={i} className="m-0 text-[11px]" style={{ color: "var(--danger)" }}>
              {projectsById.get(err.projectId)?.name ?? err.projectId}
              {err.prNumber ? `#${err.prNumber}` : ""}: {err.message}
            </p>
          ))}
        </div>
      ) : null}
    </div>
  );
}
