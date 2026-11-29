import type { ReactNode } from "react";
import { Skeleton } from "@tokamak/ui";
import { formatCompact, formatCount, formatCurrency, formatRelative } from "@tokamak/analytics";
import { type UsageFigures, formatUnitCost } from "./people-data";

// Cells shared by the People tables. Every state is spelled out: a usage cell
// is loading, restricted, failed, empty or a figure — never a blank that reads
// as zero — and work progress is an explicit Not reported until a reporting
// source exists (Release B).

export function ProgressCell({ compact }: { compact?: boolean }) {
  return (
    <div className="min-w-0">
      <strong className="text-sm font-medium">Not reported</strong>
      {!compact ? <div className="text-xs text-muted-foreground">No work-report source is connected</div> : null}
    </div>
  );
}

export function Sparkline({ values, className, label }: { values: number[]; className?: string; label?: string }) {
  if (values.length < 2 || values.every((v) => v === 0)) return null;
  const width = 96;
  const height = 24;
  const max = Math.max(...values);
  const step = width / (values.length - 1);
  const points = values.map((v, i) => `${(i * step).toFixed(1)},${(height - 2 - (max > 0 ? (v / max) * (height - 4) : 0)).toFixed(1)}`).join(" ");
  return (
    <svg viewBox={`0 0 ${width} ${height}`} width={width} height={height} className={className} role="img" aria-label={label ?? "Cost trend over the selected period"}>
      <polyline fill="none" stroke="currentColor" strokeWidth="1.5" points={points} />
    </svg>
  );
}

export function UsageCell({
  figures,
  loading,
  restricted,
  error,
  spark,
  emptyText = "No requests in this period",
}: {
  figures: UsageFigures | null;
  loading?: boolean;
  restricted?: boolean;
  error?: boolean;
  spark?: number[];
  emptyText?: string;
}) {
  if (restricted) return <span className="text-sm text-muted-foreground">Usage restricted</span>;
  if (error) return <span className="text-sm text-destructive">Usage could not be loaded</span>;
  if (loading && !figures) return <Skeleton className="h-9 w-28" aria-busy="true" />;
  if (!figures || figures.requests === 0) {
    return (
      <div className="min-w-0">
        <strong className="text-sm font-medium">{formatCurrency(0)}</strong>
        <div className="text-xs text-muted-foreground">{emptyText}</div>
      </div>
    );
  }
  return (
    <div className="flex min-w-0 items-center gap-3">
      <div className="min-w-0">
        <strong className="text-sm font-medium tabular-nums">{formatCurrency(figures.cost)}</strong>
        <div className="text-xs text-muted-foreground tabular-nums">{formatCount(figures.requests, "request")}</div>
      </div>
      {spark ? <Sparkline values={spark} className="text-primary" /> : null}
    </div>
  );
}

export function InsightCell({ text, muted }: { text: string; muted?: boolean }) {
  return <span className={`text-sm ${muted ? "text-muted-foreground" : ""}`}>{text}</span>;
}

/** The Advanced-only columns: cost per request, tokens, share and last activity. */
export function AdvancedUsageCells({ figures, share, restricted }: { figures: UsageFigures | null; share: number | null; restricted?: boolean }) {
  if (restricted || !figures) {
    return (
      <>
        <td className="p-3 text-sm text-muted-foreground">—</td>
        <td className="p-3 text-sm text-muted-foreground">—</td>
        <td className="p-3 text-sm text-muted-foreground">—</td>
        <td className="p-3 text-sm text-muted-foreground">—</td>
      </>
    );
  }
  return (
    <>
      <td className="p-3 text-sm tabular-nums">{formatUnitCost(figures)}</td>
      <td className="p-3 text-sm tabular-nums">{formatCompact(figures.tokens)}</td>
      <td className="p-3 text-sm tabular-nums">{share === null ? "—" : `${(share * 100).toFixed(1)}%`}</td>
      <td className="p-3 text-sm text-muted-foreground">{figures.lastActiveAt && figures.requests > 0 ? formatRelative(figures.lastActiveAt) : "—"}</td>
    </>
  );
}

export function TableShell({ children, caption }: { children: ReactNode; caption?: string }) {
  return (
    <div className="overflow-x-auto rounded-xl border border-border bg-card">
      <table className="w-full min-w-[720px] text-left">
        {caption ? <caption className="sr-only">{caption}</caption> : null}
        {children}
      </table>
    </div>
  );
}

export const HEADER_CELL = "p-3 text-xs font-medium uppercase tracking-wide text-muted-foreground";

/**
 * A column header that sorts the table.
 *
 * `aria-sort` goes on the <th> and the control inside it is a real button, which
 * is what lets a screen reader announce both the current order and that the
 * header can change it. The arrow is decorative — the state is already in
 * aria-sort, so repeating it in the accessible name would say it twice.
 */
export function SortableHeader({
  label,
  active,
  direction,
  onSort,
  align = "left",
}: {
  label: string;
  active: boolean;
  direction: "asc" | "desc";
  onSort: () => void;
  align?: "left" | "right";
}) {
  return (
    <th
      scope="col"
      className={`${HEADER_CELL} ${align === "right" ? "text-right" : ""}`}
      aria-sort={active ? (direction === "asc" ? "ascending" : "descending") : "none"}
    >
      <button
        type="button"
        onClick={onSort}
        className={`inline-flex items-center gap-1 rounded uppercase tracking-wide hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring ${active ? "text-foreground" : ""}`}
      >
        {label}
        {/* The inactive hint stays faintly visible rather than appearing on
            hover: a sortable column a pointer has not found yet is
            indistinguishable from one that cannot sort at all. */}
        <span aria-hidden className={active ? "" : "opacity-40"}>
          {active ? (direction === "asc" ? "▲" : "▼") : "↕"}
        </span>
      </button>
    </th>
  );
}
