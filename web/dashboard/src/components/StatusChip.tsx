import { statusColor } from "@/lib/format";

export function StatusChip({ status }: { status: string | null | undefined }) {
  const label = status?.trim() || "—";
  const live = label.toLowerCase() === "running";
  return (
    <span
      className={`inline-flex items-center rounded border border-[var(--border)] px-1.5 py-0 mono text-[12px] leading-tight ${live ? "looper-pulse" : ""}`}
      style={{ color: statusColor(label) }}
    >
      {label}
    </span>
  );
}
