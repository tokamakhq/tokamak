import { Fragment, type ReactNode, useCallback, useEffect, useRef, useState } from "react";
import { ChevronDown, ChevronRight, Loader2 } from "lucide-react";
import { Button } from "@tokamak/ui";
import type { AnalyticsQuery, AnalyticsSource, Generation, ModelRouteSummary, OutcomeFilter, RouteFilter } from "../types";
import { cn } from "../lib/cn";
import { agentIdentityLabel, formatCurrency, formatDateTime, formatDuration, formatInt, shortId } from "../lib/format";
import { routeReasonLabel } from "../lib/routing";
import { EmptyState, ErrorBanner, TableSkeleton } from "./states";

export const REQUESTS_PAGE_SIZE = 50;

function routeOf(routeKey: string): RouteFilter | undefined {
  return (JSON.parse(routeKey) as RouteFilter | null) ?? undefined;
}

export interface RequestsFeed {
  rows: Generation[];
  isLoading: boolean;
  isLoadingMore: boolean;
  hasMore: boolean;
  error: Error | null;
  loadMore: () => void;
  reload: () => void;
}

/**
 * Cursor-paginated feed of raw generations. The first page reloads whenever
 * the query changes; "load more" appends the next cursor. Kept outside the
 * shared cache on purpose — a feed of the newest rows should be fresh.
 */
export function useRequestsFeed(
  source: AnalyticsSource,
  query: AnalyticsQuery,
  outcome: OutcomeFilter,
  enabled: boolean,
  route?: RouteFilter,
): RequestsFeed {
  const [rows, setRows] = useState<Generation[]>([]);
  const [cursor, setCursor] = useState<string | undefined>();
  const [isLoading, setLoading] = useState(false);
  const [isLoadingMore, setLoadingMore] = useState(false);
  const [error, setError] = useState<Error | null>(null);
  const [generation, setGeneration] = useState(0);
  // The route narrowing is compared by value: the view re-parses it from the
  // URL, so its identity changes where its content does not.
  const routeKey = JSON.stringify(route ?? null);
  const key = JSON.stringify([source.key, query, outcome, routeKey]);
  const latest = useRef(key);
  latest.current = key;

  // biome-ignore lint/correctness/useExhaustiveDependencies: `generation` is the manual reload trigger; bumping it must re-run the first-page fetch even though nothing inside reads it.
  useEffect(() => {
    const requests = source.requests;
    if (!enabled || !requests) return;
    let cancelled = false;
    setLoading(true);
    setError(null);
    requests(query, { status: outcome === "all" ? undefined : outcome, limit: REQUESTS_PAGE_SIZE, route: routeOf(routeKey) })
      .then((page) => {
        if (cancelled) return;
        setRows(page.data);
        setCursor(page.next_cursor);
      })
      .catch((err: unknown) => {
        if (cancelled) return;
        setError(err instanceof Error ? err : new Error(String(err)));
        setRows([]);
        setCursor(undefined);
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [source.requests, query, outcome, enabled, generation, routeKey]);

  const loadMore = useCallback(() => {
    if (!cursor || !source.requests || isLoadingMore) return;
    const startedFor = latest.current;
    setLoadingMore(true);
    source
      .requests(query, { status: outcome === "all" ? undefined : outcome, limit: REQUESTS_PAGE_SIZE, cursor, route: routeOf(routeKey) })
      .then((page) => {
        if (latest.current !== startedFor) return;
        setRows((prev) => [...prev, ...page.data]);
        setCursor(page.next_cursor);
      })
      .catch((err: unknown) => {
        if (latest.current !== startedFor) return;
        setError(err instanceof Error ? err : new Error(String(err)));
      })
      .finally(() => setLoadingMore(false));
  }, [cursor, source, query, outcome, isLoadingMore, routeKey]);

  return {
    rows,
    isLoading,
    isLoadingMore,
    hasMore: Boolean(cursor),
    error,
    loadMore,
    reload: () => setGeneration((g) => g + 1),
  };
}

function OutcomeBadge({ row }: { row: Generation }) {
  if (row.error_class || (row.status != null && row.status >= 400)) {
    return (
      <span
        className="inline-flex items-center rounded-full bg-destructive/10 px-2 py-0.5 text-xs font-medium text-destructive"
        title={row.upstream_status ? `upstream ${row.upstream_status}` : undefined}
      >
        {row.error_class || `HTTP ${row.status}`}
      </span>
    );
  }
  if (row.status == null || row.status < 200 || row.status >= 300) return <span className="text-xs text-muted-foreground">{row.status == null ? "Unknown" : `HTTP ${row.status}`}</span>;
  return (
    <span className="inline-flex items-center rounded-full bg-success/10 px-2 py-0.5 text-xs font-medium text-success">
      {row.status}
    </span>
  );
}

/** modelRouteLabel reads an auto-routing decision as one line: what was asked, the tier, and why. */
function modelRouteLabel(route: ModelRouteSummary): string {
  const parts = [`${route.requested} → ${route.tier} tier`, routeReasonLabel(route.reason)];
  if (route.task) parts.push(route.task);
  if (route.picked_by === "strength") parts.push("strong model");
  if (route.picked_by === "native_api") parts.push("native API");
  if (route.correction && route.reason !== "correction_escalated") parts.push("corrects the previous answer");
  if (route.sticky) parts.push("kept on the previous model for its cache");
  if (route.confidence !== undefined) parts.push(`confidence ${route.confidence.toFixed(2)}`);
  if (route.cached) parts.push("same turn as an earlier request");
  return parts.join(" · ");
}

function Field({ label, value, className }: { label: string; value: string; className?: string }) {
  return (
    <div className={cn("min-w-0", className)}>
      <dt className="text-[11px] uppercase tracking-wide text-muted-foreground">{label}</dt>
      <dd className="truncate text-sm" title={value}>
        {value}
      </dd>
    </div>
  );
}

export interface RequestsTableProps {
  feed: RequestsFeed;
  /** Names an API key id; falls back to a shortened id. */
  keyLabel?: (id: string) => string | undefined;
  /** Shows the organization column (platform view). */
  showOrganization?: boolean;
  renderEvidence?: (row: Generation) => ReactNode;
  className?: string;
}

/** Newest-first generations with an expandable per-row detail. */
export function RequestsTable({ feed, keyLabel, showOrganization, renderEvidence, className }: RequestsTableProps) {
  const [expanded, setExpanded] = useState<number | null>(null);
  const [search, setSearch] = useState("");
  const term = search.trim().toLowerCase();
  const matching = term ? feed.rows.filter((row) => [row.model, row.provider, row.api_key_id, row.execution_id, row.request_id, row.error_class, ...(row.tags ?? [])].some((value) => value?.toLowerCase().includes(term))) : feed.rows;

  if (feed.error && feed.rows.length === 0) {
    return <ErrorBanner message="Could not load requests." onRetry={feed.reload} className={className} />;
  }
  if (feed.isLoading && feed.rows.length === 0) return <TableSkeleton rows={8} className={className} />;
  if (feed.rows.length === 0) {
    return <EmptyState className={className} title="No requests match" description="Widen the window or clear a filter." />;
  }

  const cols = 11 + (showOrganization ? 1 : 0);

  return (
    <div className={cn("space-y-3", className)} data-testid="analytics-requests">
      <label className="block max-w-lg space-y-2 text-sm"><span>Search loaded requests</span><input className="w-full rounded-md border bg-background px-3 py-2" value={search} onChange={(event) => setSearch(event.target.value)} placeholder="Model, provider, API key, tag, execution ID or error" /></label>
      {term && <p role="status" className="text-xs text-muted-foreground">{matching.length} matches in {feed.rows.length} loaded requests. Load more below to search older records in this window.</p>}
      <div className="overflow-x-auto rounded-lg border border-border">
        <table className="w-full min-w-[880px] text-sm">
          <thead>
            <tr className="border-b border-border bg-muted/40 text-left text-xs uppercase tracking-wide text-muted-foreground">
              <th className="w-8 p-2.5" aria-label="Expand" />
              <th className="p-2.5">Time</th>
              <th className="p-2.5">Model</th>
              <th className="p-2.5">Provider</th>
              <th className="p-2.5">API key</th>
              <th className="p-2.5">Tags</th>
              {showOrganization && <th className="p-2.5">Org</th>}
              <th className="p-2.5 text-right">Tokens</th>
              <th className="p-2.5 text-right">Usage cost</th>
              <th className="p-2.5 text-right">Duration</th>
              <th className="p-2.5 text-right">TTFT</th>
              <th className="p-2.5">Outcome</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-border">
            {matching.map((row) => {
              const open = expanded === row.id;
              const usageUnknown = row.usage_reported !== true || row.finish_reason === "usage_not_reported";
              const toggle = () => setExpanded(open ? null : row.id);
              return (
                <Fragment key={row.id}>
                  <tr className="cursor-pointer transition-colors hover:bg-muted/40" onClick={toggle}>
                    <td className="p-2.5 text-muted-foreground">
                      <button
                        type="button"
                        className="flex size-6 items-center justify-center rounded hover:bg-muted focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                        aria-expanded={open}
                        aria-label={open ? "Hide request details" : "Show request details"}
                        onClick={(e) => {
                          e.stopPropagation();
                          toggle();
                        }}
                      >
                        {open ? <ChevronDown className="size-4" aria-hidden /> : <ChevronRight className="size-4" aria-hidden />}
                      </button>
                    </td>
                    <td className="whitespace-nowrap p-2.5 text-muted-foreground">{formatDateTime(row.created_at)}</td>
                    <td className="max-w-[240px] truncate p-2.5 font-medium" title={row.model_route ? `${row.model_route.requested} → ${row.model}` : row.model}>
                      {row.model}
                      {row.model_route && <span className="ml-1.5 rounded bg-muted px-1 py-0.5 text-[10px] font-normal uppercase tracking-wide text-muted-foreground">auto</span>}
                    </td>
                    <td className="max-w-[140px] truncate p-2.5 text-muted-foreground">{row.provider}</td>
                    <td className="max-w-[160px] truncate p-2.5 text-muted-foreground" title={row.api_key_id || undefined}>{row.api_key_id ? keyLabel?.(row.api_key_id) ?? shortId(row.api_key_id) : "Unattributed"}</td>
                    <td className="p-2.5" data-testid="request-tags">
                      <TagPills tags={row.tags} />
                    </td>
                    {showOrganization && (
                      <td className="p-2.5 text-muted-foreground tabular-nums">{row.organization_id ?? "—"}</td>
                    )}
                    <td
                      className="whitespace-nowrap p-2.5 text-right tabular-nums"
                      title={usageUnknown ? "Usage unknown" : `${formatInt(row.prompt_tokens)} prompt · ${formatInt(row.completion_tokens)} completion · ${formatInt(row.cache_read_tokens)} cache read`}
                    >
                      {usageUnknown ? "Unknown" : formatInt(row.total_tokens)}
                    </td>
                    <td className="whitespace-nowrap p-2.5 text-right tabular-nums">{usageUnknown ? "Unknown" : formatCurrency(row.estimated_cost_usd)}</td>
                    <td className="whitespace-nowrap p-2.5 text-right tabular-nums text-muted-foreground">{formatDuration(row.duration_ms)}</td>
                    <td className="whitespace-nowrap p-2.5 text-right tabular-nums text-muted-foreground">
                      {formatDuration(row.time_to_first_token_ms)}
                    </td>
                    <td className="p-2.5">
                      <OutcomeBadge row={row} />
                    </td>
                  </tr>
                  {open && (
                    <tr className="bg-muted/20">
                      <td colSpan={cols} className="p-0">
                        <dl className="grid grid-cols-2 gap-x-6 gap-y-3 p-4 md:grid-cols-4">
                          <Field label="Request id" value={row.request_id ?? "—"} />
                          <Field label="Execution ID" value={row.execution_id || "Not recorded"} />
                          <Field label="Settlement status" value={row.billing_status || "Unknown"} />
                          <Field label="Source" value={row.source} />
                          <Field label="Routing target" value={row.routing_target || row.model} />
                          {row.model_route && <Field label="Auto routing" value={modelRouteLabel(row.model_route)} className="col-span-2" />}
                          {row.model_route?.baseline_model && row.model_route.baseline_model !== row.model && row.model_route.baseline_cost_usd != null && (
                            <Field label="On the strongest tier" value={`${row.model_route.baseline_model} · ${formatCurrency(row.model_route.baseline_cost_usd)}`} />
                          )}
                          {row.model_route?.previous_model && (
                            <Field
                              label={row.model_route.correction ? "Corrected answer from" : "Previous turn"}
                              value={row.model_route.previous_tier ? `${row.model_route.previous_model} · ${row.model_route.previous_tier}` : row.model_route.previous_model}
                            />
                          )}
                          <Field label="Stream" value={row.stream ? "yes" : "no"} />
                          <Field label="Prompt tokens" value={usageUnknown ? "Unknown" : formatInt(row.prompt_tokens)} />
                          <Field label="Completion tokens" value={usageUnknown ? "Unknown" : formatInt(row.completion_tokens)} />
                          <Field label="Cache read / write" value={usageUnknown ? "Unknown" : `${formatInt(row.cache_read_tokens)} / ${formatInt(row.cache_creation_tokens)}`} />
                          <Field label="Tags" value={row.tags?.length ? row.tags.join(", ") : "Untagged"} />
                          <Field label="Agent at request time" value={row.agent_id ? `${agentIdentityLabel(row.agent_id)}${row.agent_revision ? ` · revision ${row.agent_revision}` : ""}` : "Unassigned"} />
                          <Field label="Finish reason" value={row.finish_reason ?? "—"} />
                          <Field label="Status / upstream" value={`${row.status ?? "—"} / ${row.upstream_status ?? "—"}`} />
                          <Field label="API key" value={row.api_key_id ? keyLabel?.(row.api_key_id) ?? shortId(row.api_key_id) : "Unattributed"} />
                          <Field label="Organization" value={row.organization_id != null ? String(row.organization_id) : "—"} />
                          <Field label="Row id" value={String(row.id)} />
                        </dl>
                        {renderEvidence?.(row)}
                      </td>
                    </tr>
                  )}
                </Fragment>
              );
            })}
          </tbody>
        </table>
      </div>
      {feed.error && <ErrorBanner message="Loading more failed." onRetry={feed.loadMore} />}
      {feed.hasMore && (
        <div className="flex justify-center">
          <Button variant="outline" size="sm" onClick={feed.loadMore} disabled={feed.isLoadingMore}>
            {feed.isLoadingMore && <Loader2 className="size-4 animate-spin" aria-hidden />}
            Load more
          </Button>
        </div>
      )}
    </div>
  );
}

// The request's own tags, up to two inline; the rest are counted and listed
// in the title and the expanded details.
function TagPills({ tags }: { tags?: string[] }) {
  if (!tags?.length) return <span className="text-muted-foreground">—</span>;
  const shown = tags.slice(0, 2);
  return (
    <span className="flex max-w-[200px] flex-wrap gap-1" title={tags.join(", ")}>
      {shown.map((tag) => (
        <span key={tag} className="max-w-[140px] truncate rounded-full border border-border bg-muted/60 px-1.5 py-px font-mono text-[11px]">
          {tag}
        </span>
      ))}
      {tags.length > shown.length && <span className="text-[11px] text-muted-foreground">+{tags.length - shown.length}</span>}
    </span>
  );
}
