import { useState } from "react";
import { Button, Select, SelectContent, SelectItem, SelectTrigger, SelectValue, Table, TableBody, TableCell, TableHead, TableHeader, TableRow, ToggleGroup, ToggleGroupItem } from "@tokamak/ui";
import type { AnalyticsQuery, AnalyticsSource, BreakdownDimension, BreakdownRow, Metric } from "../types";
import { queryKey, useAnalyticsQuery } from "../lib/query";
import { DIMENSION_LABELS } from "../lib/state";
import { formatCompact, formatCurrency, formatInt, parseNumber } from "../lib/format";
import { breakdownMetricOf } from "./breakdown-panel";
import { AgentBadge, isAgentRow } from "./principal-badge";
import { EmptyState, ErrorBanner, Panel } from "./states";

const PAGE = 25;
const METRICS = [{ value: "cost", label: "Usage cost" }, { value: "requests", label: "Requests" }, { value: "tokens", label: "Tokens" }] as const;

export interface LeaderboardPanelProps {
  source: AnalyticsSource;
  query: AnalyticsQuery;
  metric: Metric;
  dimension: BreakdownDimension;
  members?: { id: number; name: string }[];
  onMetric: (metric: Metric) => void;
  onDimension: (dimension: BreakdownDimension) => void;
  onDrill: (dimension: BreakdownDimension, row: BreakdownRow) => void;
}

export function LeaderboardPanel(props: LeaderboardPanelProps) {
  // A changed filter or sort must never retain a page offset or another member's rows.
  return <LeaderboardBody key={queryKey(props.source.key, props.query, props.metric, props.dimension)} {...props} />;
}

function LeaderboardBody({ source, query, metric, dimension, members, onMetric, onDimension, onDrill }: LeaderboardPanelProps) {
  const [offset, setOffset] = useState(0);
  const current = useAnalyticsQuery(queryKey(source.key, "ranking", query, dimension, metric, offset),
    (signal) => source.breakdown(query, dimension, { sort: metric, limit: PAGE, offset }, signal), { keepPrevious: false });
  const summary = useAnalyticsQuery(queryKey(source.key, "summary", query), (signal) => source.summary(query, signal), { keepPrevious: false });
  const previousWindow = summary.data?.previous_period;
  const previous = useAnalyticsQuery(previousWindow ? queryKey(source.key, "ranking-previous", query.filters, previousWindow, dimension, metric) : null,
    (signal) => {
      if (!previousWindow) throw new Error("Previous period unavailable");
      return source.breakdown({ ...query, window: { start: previousWindow.start_date, end: previousWindow.end_date } }, dimension, { sort: metric, limit: 100, offset: 0 }, signal);
    }, { enabled: Boolean(previousWindow), keepPrevious: false });
  const rows = current.data?.rows ?? [];
  const names = (row: BreakdownRow) => source.labelFor?.(dimension, row.key) || row.label || row.key;
  const total = summary.error ? undefined : summary.data?.current;
  const whole = total ? metric === "cost" ? parseNumber(total.estimated_cost_usd) : metric === "requests" ? total.request_count : total.total_tokens : undefined;
  const format = (value: number) => metric === "cost" ? formatCurrency(value) : formatCompact(value);
  const metricLabel = METRICS.find((item) => item.value === metric)?.label ?? metric;
  const previousRows = new Map(previous.data?.rows.map((row) => [row.key, row]));
  const previousComplete = previous.data && previous.data.rows.length >= previous.data.total;
  const noUsage = dimension === "user" && members && current.data && !current.error && offset === 0 && rows.length >= current.data.total
    ? members.filter((member) => (!query.filters.userId || query.filters.userId === String(member.id)) && !rows.some((row) => row.key === String(member.id))) : [];
  const change = (row: BreakdownRow) => {
    if (!previous.data || previous.error) return "Unavailable";
    const old = previousRows.get(row.key);
    if (!old && !previousComplete) return "Outside prior top 100";
    const before = old ? breakdownMetricOf(metric, old) : 0;
    const now = breakdownMetricOf(metric, row);
    if (!before) return now ? "No prior usage" : "—";
    const percent = ((now - before) / before) * 100;
    return `${percent > 0 ? "+" : ""}${percent.toFixed(1)}%`;
  };
  return <div className="space-y-6" data-testid="analytics-leaderboard">
    <Panel title="Leaderboard" description="Compare consumption, then open a member to investigate cost, requests and recorded results. High usage is not a productivity score."
      actions={<>
        <Select value={dimension} onValueChange={(value) => onDimension(value as BreakdownDimension)}>
          <SelectTrigger aria-label="Rank entities" className="w-44"><SelectValue /></SelectTrigger>
          <SelectContent>{source.dimensions.map((item) => <SelectItem key={item} value={item}>{DIMENSION_LABELS[item].plural}</SelectItem>)}</SelectContent>
        </Select>
        <ToggleGroup type="single" variant="segmented" value={metric} aria-label="Rank by" onValueChange={(value) => { if (value) onMetric(value as Metric); }}>
          {METRICS.map((item) => <ToggleGroupItem key={item.value} value={item.value}>{item.label}</ToggleGroupItem>)}
        </ToggleGroup>
      </>}>
      {summary.error && <ErrorBanner message="Totals and shares are unavailable." onRetry={summary.refetch} />}
      {current.error ? <ErrorBanner message="Rankings could not be loaded. This is not zero usage." onRetry={current.refetch} /> : current.isLoading && !current.data ? <p role="status">Loading rankings…</p> : <>
        {rows.length > 0 && <section className="space-y-4" aria-label={`Leading ${DIMENSION_LABELS[dimension].plural.toLowerCase()} by ${metricLabel.toLowerCase()}`}>
          <p className="text-sm text-muted-foreground">{offset ? "Leading entries on this page" : "Top 10"} · {metricLabel} · {whole === undefined ? "Total unavailable" : `${format(whole)} in this view`}</p>
          {rows.slice(0, 10).map((row) => {
            const value = breakdownMetricOf(metric, row);
            const maximum = breakdownMetricOf(metric, rows[0]);
            return <div key={row.key} className="grid grid-cols-[minmax(80px,1fr)_minmax(60px,3fr)_auto] items-center gap-3 text-sm">
              <span className="flex min-w-0 items-center gap-1.5"><span className="truncate" title={names(row)}>{names(row)}</span>{isAgentRow(row) && <AgentBadge />}</span>
              <div className="h-5 overflow-hidden rounded bg-muted" aria-hidden><div className="h-full rounded bg-primary/75" style={{ width: `${maximum > 0 ? Math.max(1, value / maximum * 100) : 0}%` }} /></div>
              <span className="tabular-nums">{format(value)}</span>
            </div>;
          })}
        </section>}
        {!rows.length && <EmptyState title="No usage in this view" description="Try a longer period or open a member below to inspect their current controls." />}
      </>}
    </Panel>
    {!current.error && current.data && <Panel title={`${DIMENSION_LABELS[dimension].plural} ranked by ${metricLabel.toLowerCase()}`} description="Share uses the filtered total. Change compares the same metric with the preceding period; unmatched entries outside the prior top 100 remain unknown.">
      {previous.error && <ErrorBanner message="Previous-period comparisons could not be loaded." onRetry={previous.refetch} />}
      <Table><TableHeader><TableRow>
        <TableHead>Rank</TableHead><TableHead>{DIMENSION_LABELS[dimension].singular}</TableHead><TableHead>Usage cost</TableHead><TableHead>Requests</TableHead><TableHead>Tokens</TableHead><TableHead>Share</TableHead><TableHead>Change</TableHead><TableHead>Tokens / request</TableHead>
      </TableRow></TableHeader><TableBody>
        {rows.map((row, index) => <TableRow key={row.key}>
          <TableCell>{offset + index + 1}</TableCell>
          <TableCell><span className="flex min-w-0 items-center gap-1.5">{dimension !== "workload_class" && row.key !== "none" ? <button type="button" className="max-w-64 truncate text-left font-medium text-primary underline-offset-4 hover:underline" onClick={() => onDrill(dimension, row)} aria-label={dimension === "user" ? `Open ${isAgentRow(row) ? "agent" : "member"} ${names(row)}` : `Investigate ${names(row)}`}>{names(row)}</button> : names(row)}{dimension === "user" && isAgentRow(row) && <AgentBadge />}</span></TableCell>
          <TableCell className="tabular-nums">{formatCurrency(row.estimated_cost_usd)}</TableCell><TableCell>{formatInt(row.request_count)}</TableCell><TableCell>{formatCompact(row.total_tokens)}</TableCell>
          <TableCell>{whole === undefined ? "Unavailable" : whole > 0 ? `${(breakdownMetricOf(metric, row) / whole * 100).toFixed(1)}%` : "—"}</TableCell><TableCell>{change(row)}</TableCell><TableCell>{row.request_count ? formatCompact(row.total_tokens / row.request_count) : "—"}</TableCell>
        </TableRow>)}
      </TableBody></Table>
      {current.data.total > PAGE && <div className="mt-4 flex items-center justify-between gap-2 text-sm"><span>{offset + 1}–{offset + rows.length} of {formatInt(current.data.total)}</span><div className="flex gap-2"><Button variant="outline" disabled={!offset} onClick={() => setOffset(Math.max(0, offset - PAGE))}>Previous</Button><Button variant="outline" disabled={offset + rows.length >= current.data.total} onClick={() => setOffset(offset + PAGE)}>Next</Button></div></div>}
      {noUsage.length > 0 && <details className="mt-5 border-t pt-4"><summary className="cursor-pointer text-sm font-medium">No usage in this view · {noUsage.length} members</summary><ul className="mt-3 space-y-2">{noUsage.map((member) => <li key={member.id}><button type="button" className="text-sm text-primary hover:underline" onClick={() => onDrill("user", { key: String(member.id), label: member.name, request_count: 0, total_tokens: 0, total_prompt_tokens: 0, total_completion_tokens: 0, estimated_cost_usd: "0", last_active_at: "" })}>Open member {member.name}</button></li>)}</ul></details>}
      <p className="mt-4 text-xs text-muted-foreground">Use the member picker to find any member, including people outside this page. Workload classes are reported categories; they cannot filter the rollup-backed request view.</p>
    </Panel>}
  </div>;
}
