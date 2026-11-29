import { useMemo } from "react";
import { ArrowRight, ChevronLeft, ChevronRight } from "lucide-react";
import { Button, Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@tokamak/ui";
import type { BreakdownDimension, BreakdownPage, BreakdownRow, BreakdownSort, Metric } from "../types";
import { cn } from "../lib/cn";
import { GROUP_COLORS } from "../lib/colors";
import {
  formatCompact,
  formatCurrency,
  formatInt,
  formatRelative,
  parseNumber,
  share,
  tokensPerRequest,
} from "../lib/format";
import { DIMENSION_FILTER, DIMENSION_LABELS } from "../lib/state";
import { Donut } from "./donut";
import { AgentBadge, isAgentRow } from "./principal-badge";
import { EmptyState, ErrorBanner, TableSkeleton } from "./states";

export interface BreakdownWhole {
  requests: number;
  tokens: number;
  cost: number;
}

function metricOf(metric: Metric, row: BreakdownRow): number {
  switch (metric) {
    case "requests":
      return row.request_count;
    case "tokens":
      return row.total_tokens;
    case "cost":
      return parseNumber(row.estimated_cost_usd);
  }
}

function wholeOf(metric: Metric, whole: BreakdownWhole | undefined, rows: BreakdownRow[]): number {
  if (whole) {
    return metric === "requests" ? whole.requests : metric === "tokens" ? whole.tokens : whole.cost;
  }
  return rows.reduce((acc, r) => acc + metricOf(metric, r), 0);
}

const SORT_FOR_METRIC: Record<Metric, BreakdownSort> = {
  requests: "requests",
  tokens: "tokens",
  cost: "cost",
};

function ShareBar({ value, color }: { value: number; color: string }) {
  return (
    <div className="flex items-center gap-2">
      <div className="h-1.5 w-full min-w-[48px] overflow-hidden rounded-full bg-muted" aria-hidden>
        <div className="h-full rounded-full" style={{ width: `${Math.max(1, Math.min(100, value * 100))}%`, background: color }} />
      </div>
      <span className="w-12 shrink-0 text-right text-xs tabular-nums text-muted-foreground">
        {(value * 100).toFixed(1)}%
      </span>
    </div>
  );
}

export interface BreakdownTableProps {
  dimension: BreakdownDimension;
  page: BreakdownPage | undefined;
  metric: Metric;
  whole?: BreakdownWhole;
  sort: BreakdownSort;
  onSortChange?: (sort: BreakdownSort) => void;
  labelFor: (dimension: BreakdownDimension, key: string) => string;
  onDrill?: (dimension: BreakdownDimension, row: BreakdownRow) => void;
  onPage?: (offset: number) => void;
  loading?: boolean;
  error?: Error | null;
  onRetry?: () => void;
  /** Compact form for the overview cards: fewer columns, no paging. */
  compact?: boolean;
  className?: string;
}

/** The scope grouped by one dimension, with each row's share of the whole. */
export function BreakdownTable({
  dimension,
  page,
  metric,
  whole,
  sort,
  onSortChange,
  labelFor,
  onDrill,
  onPage,
  loading,
  error,
  onRetry,
  compact,
  className,
}: BreakdownTableProps) {
  const rows = page?.rows ?? [];
  const total = wholeOf(metric, whole, rows);
  const labels = DIMENSION_LABELS[dimension];

  if (error && !page) return <ErrorBanner message={`Could not load ${labels.plural.toLowerCase()}.`} onRetry={onRetry} />;
  if (loading && !page) return <TableSkeleton rows={compact ? 5 : 8} className={className} />;
  if (rows.length === 0) {
    return (
      <EmptyState
        className={cn("min-h-[120px]", className)}
        title={`No ${labels.plural.toLowerCase()} in this window`}
      />
    );
  }

  const sortable = (s: BreakdownSort, label: string, align = "right") => (
    <TableHead className={cn(align === "right" && "text-right")} aria-sort={sort === s ? "descending" : "none"}>
      {onSortChange ? (
        <button
          type="button"
          onClick={() => onSortChange(s)}
          className={cn(
            "inline-flex items-center gap-1 hover:text-foreground",
            sort === s && "text-foreground",
          )}
          aria-label={`Sort by ${label}`}
        >
          {label}
          {sort === s && <span aria-hidden>↓</span>}
        </button>
      ) : (
        label
      )}
    </TableHead>
  );

  const canPrev = (page?.offset ?? 0) > 0;
  const canNext = page ? page.offset + page.rows.length < page.total : false;

  return (
    <div className={cn("min-w-0 space-y-3", className)} data-testid={`analytics-breakdown-${dimension}`}>
      <Table>
        <TableHeader>
          <TableRow className="text-xs uppercase tracking-wide text-muted-foreground">
            <TableHead className="w-8">#</TableHead>
            <TableHead>{labels.singular}</TableHead>
            <TableHead className="min-w-[140px]">Share</TableHead>
            {!compact && sortable("requests", "Requests")}
            {(!compact || metric === "tokens") && sortable("tokens", "Tokens")}
            {(!compact || metric === "cost") && sortable("cost", "Usage cost")}
            {!compact && <TableHead className="text-right">Tokens / req</TableHead>}
            {!compact && <TableHead className="text-right">Last active</TableHead>}
          </TableRow>
        </TableHeader>
        <TableBody>
          {rows.map((row, i) => {
            const rank = (page?.offset ?? 0) + i + 1;
            const name = labelFor(dimension, row.key);
            // The raw key is worth a second line only when it says something the
            // name does not: a model's full id, a key's UUID. Member, team and
            // organization ids are internal numbers.
            const showKey =
              name !== row.key && (dimension === "model" || dimension === "api_key");
            const color = GROUP_COLORS[i % GROUP_COLORS.length];
            const clickable = Boolean(onDrill && DIMENSION_FILTER[dimension]);
            return (
              <TableRow
                key={row.key}
                className={cn(clickable && "cursor-pointer")}
                onClick={clickable ? () => onDrill?.(dimension, row) : undefined}
                tabIndex={clickable ? 0 : undefined}
                onKeyDown={
                  clickable
                    ? (e) => {
                        if (e.key === "Enter" || e.key === " ") {
                          e.preventDefault();
                          onDrill?.(dimension, row);
                        }
                      }
                    : undefined
                }
                aria-label={clickable ? `Filter by ${labels.singular.toLowerCase()} ${name}` : undefined}
              >
                <TableCell className="text-xs tabular-nums text-muted-foreground">{rank}</TableCell>
                <TableCell className="max-w-[280px]">
                  <div className="flex items-center gap-2">
                    <span aria-hidden className="inline-block size-2 shrink-0 rounded-sm" style={{ background: color }} />
                    <div className="min-w-0">
                      <div className="flex min-w-0 items-center gap-1.5">
                        <span className="truncate text-sm font-medium" title={name}>
                          {name}
                        </span>
                        {dimension === "user" && isAgentRow(row) && <AgentBadge />}
                      </div>
                      {showKey && (
                        <div className="truncate text-[11px] text-muted-foreground" title={row.key}>
                          {row.key}
                        </div>
                      )}
                    </div>
                    {clickable && <ArrowRight className="ml-auto size-3.5 shrink-0 text-muted-foreground opacity-0 transition-opacity group-hover:opacity-100" aria-hidden />}
                  </div>
                </TableCell>
                <TableCell>
                  <ShareBar value={share(metricOf(metric, row), total)} color={color} />
                </TableCell>
                {!compact && <TableCell className="text-right tabular-nums">{formatInt(row.request_count)}</TableCell>}
                {(!compact || metric === "tokens") && (
                  <TableCell
                    className="text-right tabular-nums"
                    title={`${formatInt(row.total_prompt_tokens)} prompt · ${formatInt(row.total_completion_tokens)} completion`}
                  >
                    {formatCompact(row.total_tokens)}
                  </TableCell>
                )}
                {(!compact || metric === "cost") && (
                  <TableCell className="text-right tabular-nums">{formatCurrency(row.estimated_cost_usd)}</TableCell>
                )}
                {!compact && (
                  <TableCell className="text-right tabular-nums text-muted-foreground">
                    {formatCompact(Math.round(tokensPerRequest(row.total_tokens, row.request_count)))}
                  </TableCell>
                )}
                {!compact && (
                  <TableCell className="text-right text-xs text-muted-foreground" title={row.last_active_at}>
                    {formatRelative(row.last_active_at)}
                  </TableCell>
                )}
              </TableRow>
            );
          })}
        </TableBody>
      </Table>
      {!compact && page && onPage && page.total > page.rows.length && (
        <div className="flex items-center justify-between text-xs text-muted-foreground">
          <span>
            {page.offset + 1}–{page.offset + page.rows.length} of {formatInt(page.total)}
          </span>
          <div className="flex gap-1">
            <Button variant="outline" size="icon-xs" disabled={!canPrev} onClick={() => onPage(Math.max(0, page.offset - page.limit))} aria-label="Previous page">
              <ChevronLeft className="size-3.5" aria-hidden />
            </Button>
            <Button variant="outline" size="icon-xs" disabled={!canNext} onClick={() => onPage(page.offset + page.limit)} aria-label="Next page">
              <ChevronRight className="size-3.5" aria-hidden />
            </Button>
          </div>
        </div>
      )}
    </div>
  );
}

export interface BreakdownDonutProps {
  page: BreakdownPage | undefined;
  metric: Metric;
  dimension: BreakdownDimension;
  labelFor: (dimension: BreakdownDimension, key: string) => string;
  whole?: BreakdownWhole;
  onSliceClick?: (key: string) => void;
  size?: number;
  /** Slices past this rank fold into "Other"; Donut's own default is 8. */
  top?: number;
}

/** The same page as a share donut, with the window total in the middle. */
export function BreakdownDonut({ page, metric, dimension, labelFor, whole, onSliceClick, size = 200, top }: BreakdownDonutProps) {
  const slices = useMemo(
    () =>
      (page?.rows ?? []).map((r) => ({
        key: r.key,
        label: labelFor(dimension, r.key),
        value: metricOf(metric, r),
      })),
    [page, metric, dimension, labelFor],
  );
  const total = wholeOf(metric, whole, page?.rows ?? []);
  const fmt = (v: number) => (metric === "cost" ? formatCurrency(v) : formatCompact(v));
  return (
    <Donut
      slices={slices}
      top={top}
      valueFormatter={fmt}
      centerValue={fmt(total)}
      centerLabel={metric === "requests" ? "requests" : metric === "tokens" ? "tokens" : "spend"}
      size={size}
      onSliceClick={onSliceClick}
    />
  );
}

export { SORT_FOR_METRIC, metricOf as breakdownMetricOf };
