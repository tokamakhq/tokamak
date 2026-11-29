import { type ReactNode, useMemo } from "react";
import { Bar, BarChart, CartesianGrid, Legend, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@tokamak/ui";
import type { DateWindow, RouteFilter, RoutingMetrics, RoutingReport, RoutingTierRow } from "../types";
import { CHART_CHROME, groupColor } from "../lib/colors";
import { formatCompact, formatCurrency, formatDateTime, formatDuration, formatInt, formatPercent, parseNumber } from "../lib/format";
import { bucketSequence, bucketStart, formatBucketLabel } from "../lib/ranges";
import { routeReasonLabel, routeReasonShort, routeRejectionLabel } from "../lib/routing";
import { BarList, Histogram } from "../insights/bars";
import { ChartTooltipContent } from "./chart-tooltip";
import { RoutingSessions } from "./routing-sessions";
import { RoutingTaskMatrix } from "./routing-task-matrix";
import { KpiGrid, KpiTile } from "./kpi-tiles";
import { EmptyState, ErrorBanner, Panel, TableSkeleton } from "./states";

export interface RoutingPanelProps {
  report?: RoutingReport;
  loading?: boolean;
  error?: Error | null;
  onRetry?: () => void;
  /** The window the report covers, for the series' bucket labels. */
  window: DateWindow;
  /**
   * Opens the request listing narrowed to a tier or a reason. Absent where the
   * surface has no listing (member and platform views): rows then do not link.
   */
  onOpenRequests?: (route: RouteFilter) => void;
}

/**
 * The `tokamak/auto` routing quality report: how much traffic the router
 * decides, what it saved against always using the strongest tier, how healthy
 * the classifier is, and how each tier and model fared.
 */
export function RoutingPanel({ report, loading, error, onRetry, window, onOpenRequests }: RoutingPanelProps) {
  if (error) return <ErrorBanner message="Could not load the routing report." onRetry={onRetry} />;
  if (loading || !report) return <TableSkeleton rows={5} />;
  const totals = report.totals;
  if (totals.requests === 0) {
    return (
      <EmptyState
        title="No auto-routed requests in this window"
        description="Requests that name the tokamak/auto model are classified by difficulty and served by a model tier your administrator configures. They appear here once there are some."
      />
    );
  }
  const c = totals.classifier;
  const savedHint =
    totals.baseline_requests < totals.requests
      ? `${formatPercent(totals.savings_pct, 0)} · ${formatInt(totals.baseline_requests)} of ${formatInt(totals.requests)} priced`
      : `${formatPercent(totals.savings_pct, 0)} of the strongest-tier cost`;
  return (
    <div className="space-y-4" data-testid="routing-panel">
      <KpiGrid>
        <KpiTile
          label="Auto-routed requests"
          value={formatCompact(totals.requests)}
          hint={`${formatPercent(totals.routed_share, 1)} of ${formatInt(totals.all_requests)} requests`}
          data-testid="routing-kpi-requests"
        />
        <KpiTile
          label="Saved vs strongest tier"
          value={formatCurrency(totals.savings_usd)}
          hint={savedHint}
          data-testid="routing-kpi-savings"
        />
        <KpiTile
          label="Auto-routed spend"
          value={formatCurrency(totals.spend_usd)}
          hint={totals.cost_per_request == null ? undefined : `${formatCurrency(totals.cost_per_request)} a request`}
        />
        <KpiTile
          label="Classifier"
          value={formatDuration(c.p50_ms)}
          hint={`p50 · ${formatPercent(c.fallback_rate, 1)} fell back`}
          data-testid="routing-kpi-classifier"
        />
        <KpiTile
          label="Escalated for low confidence"
          value={formatPercent(c.escalated_share, 1)}
          hint={`${formatInt(totals.escalated)} went one tier up`}
        />
        <KpiTile
          label="Errors"
          value={formatPercent(totals.error_rate, 1)}
          hint={`${formatPercent(totals.truncation_rate, 1)} truncated`}
        />
      </KpiGrid>

      <Panel
        title="Tier mix over time"
        description="Auto-routed requests per tier, cheapest at the bottom. Policy revisions in the window are listed below."
      >
        <TierMixChart report={report} window={window} />
      </Panel>

      <Panel title="By tier" description="Cheapest first. Saved compares each tier's cost with the same tokens priced at the strongest tier.">
        <MetricsTable
          rows={report.by_tier.map((t) => ({ key: t.tier, label: <TierLabel tier={t} />, m: t }))}
          first="Tier"
          onOpen={onOpenRequests ? (key) => onOpenRequests({ tier: key }) : undefined}
          showConfidence
        />
      </Panel>

      <Panel title="By model" description="The catalog models the router served.">
        <MetricsTable
          rows={[
            ...report.by_model.map((m) => ({ key: m.model, label: <span className="font-mono text-xs">{m.model}</span>, m })),
            ...(report.model_remainder ? [{ key: "__rest__", label: <span className="text-muted-foreground">{report.model_remainder.model}</span>, m: report.model_remainder }] : []),
          ]}
          first="Model"
        />
      </Panel>

      <RoutingTaskMatrix report={report} />

      <RoutingSessions report={report} onOpenRequests={onOpenRequests} />

      <div className="grid gap-4 lg:grid-cols-2">
        <Panel title="Why requests went where they did" description="The router's reason for each decision.">
          <BarList
            columns={2}
            rows={report.reasons.map((r) => ({
              key: r.key,
              label: <span title={routeReasonLabel(r.key)}>{routeReasonShort(r.key)}</span>,
              value: r.requests,
              figures: [formatInt(r.requests), formatPercent(r.share, 0)],
              onClick: onOpenRequests ? () => onOpenRequests({ reason: r.key }) : undefined,
            }))}
          />
        </Panel>
        <Panel title="Classifier confidence" description="How sure the classifier was of the tier it chose. Below the policy's floor, the next stronger tier serves.">
          <Histogram
            title="Requests by confidence"
            unit="requests"
            buckets={report.confidence.map((b) => ({ label: b.lower.toFixed(1), sessions: b.requests }))}
          />
          <dl className="mt-4 grid grid-cols-2 gap-x-6 gap-y-2 text-sm sm:grid-cols-3">
            <Stat label="Calls" value={formatInt(c.calls)} />
            <Stat label="Input tokens" value={formatCompact(c.input_tokens)} />
            <Stat label="p50 / p95" value={`${formatDuration(c.p50_ms)} / ${formatDuration(c.p95_ms)}`} />
            <Stat label="Reused in a turn" value={formatPercent(c.cached_share, 0)} />
            <Stat label="Cost" value={c.cost_usd == null ? "Unpriced" : formatCurrency(c.cost_usd)} />
          </dl>
        </Panel>
      </div>

      <Panel title="Passed-over candidates" description="Models a request skipped on its way to the one that served it. A frequent refusal usually means a policy lists a model its users cannot reach.">
        {report.rejections.length === 0 ? (
          <EmptyState title="Every first choice was servable" />
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                {["Model", "Tier", "Why", "Requests"].map((h) => (
                  <TableHead key={h}>{h}</TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {report.rejections.map((r) => (
                <TableRow key={`${r.model}|${r.tier}|${r.reason}`}>
                  <TableCell className="font-mono text-xs">{r.model}</TableCell>
                  <TableCell>{r.tier}</TableCell>
                  <TableCell>{routeRejectionLabel(r.reason)}</TableCell>
                  <TableCell className="tabular-nums">{formatInt(r.requests)}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </Panel>

      {report.policies.length > 0 && (
        <Panel title="Policy revisions in this window" description="A change of policy changes what the figures above measure.">
          <ul className="space-y-1.5 text-sm" data-testid="routing-policies">
            {report.policies.map((p) => (
              <li key={`${p.scope}:${p.version}`} className="flex flex-wrap items-baseline gap-x-2">
                <span className="font-medium">{p.scope === "organization" ? "Organization policy" : "Platform policy"} v{p.version}</span>
                <span className="text-muted-foreground">
                  {formatInt(p.requests)} requests · {formatDateTime(p.first_seen)} – {formatDateTime(p.last_seen)}
                </span>
              </li>
            ))}
          </ul>
        </Panel>
      )}
    </div>
  );
}

function TierLabel({ tier }: { tier: RoutingTierRow }) {
  return (
    <span className="inline-flex items-center gap-2">
      <span className="inline-block size-2.5 rounded-sm" style={{ background: groupColor(tier.rank) }} aria-hidden />
      <span className="font-medium">{tier.tier}</span>
    </span>
  );
}

function Stat({ label, value }: { label: string; value: string }) {
  return (
    <div className="min-w-0">
      <dt className="text-[11px] uppercase tracking-wide text-muted-foreground">{label}</dt>
      <dd className="truncate tabular-nums">{value}</dd>
    </div>
  );
}

function MetricsTable({
  rows,
  first,
  onOpen,
  showConfidence,
}: {
  rows: { key: string; label: ReactNode; m: RoutingMetrics }[];
  first: string;
  onOpen?: (key: string) => void;
  showConfidence?: boolean;
}) {
  if (rows.length === 0) return <EmptyState title="Nothing in this window" />;
  const heads = [first, "Requests", "Share", "Spend", "Per request", "Saved", "Errors", "Truncated", "p50 / p95", ...(showConfidence ? ["Confidence"] : [])];
  return (
    <Table>
      <TableHeader>
        <TableRow>
          {heads.map((h) => (
            <TableHead key={h}>{h}</TableHead>
          ))}
        </TableRow>
      </TableHeader>
      <TableBody>
        {rows.map(({ key, label, m }) => (
          <TableRow key={key}>
            <TableCell>
              {onOpen ? (
                <button
                  type="button"
                  className="rounded text-left underline-offset-2 hover:underline focus-visible:outline focus-visible:outline-2 focus-visible:outline-foreground"
                  onClick={() => onOpen(key)}
                  title="Show these requests"
                >
                  {label}
                </button>
              ) : (
                label
              )}
            </TableCell>
            <TableCell className="tabular-nums">{formatInt(m.requests)}</TableCell>
            <TableCell className="tabular-nums">{formatPercent(m.share, 0)}</TableCell>
            <TableCell className="tabular-nums" title={String(m.spend_usd)}>{formatCurrency(m.spend_usd)}</TableCell>
            <TableCell className="tabular-nums">{m.cost_per_request == null ? "—" : formatCurrency(m.cost_per_request)}</TableCell>
            <TableCell className="tabular-nums" title={m.baseline_requests < m.requests ? `${formatInt(m.baseline_requests)} of ${formatInt(m.requests)} requests priced at both` : undefined}>
              {m.baseline_requests === 0 ? "—" : formatCurrency(m.savings_usd)}
            </TableCell>
            <TableCell className="tabular-nums">{formatPercent(m.error_rate, 1)}</TableCell>
            <TableCell className="tabular-nums">{formatPercent(m.truncation_rate, 1)}</TableCell>
            <TableCell className="tabular-nums">
              {formatDuration(m.p50_latency_ms)} / {formatDuration(m.p95_latency_ms)}
            </TableCell>
            {showConfidence && <TableCell className="tabular-nums">{m.avg_confidence == null ? "—" : m.avg_confidence.toFixed(2)}</TableCell>}
          </TableRow>
        ))}
      </TableBody>
    </Table>
  );
}

function TierMixChart({ report, window }: { report: RoutingReport; window: DateWindow }) {
  const tiers = report.by_tier;
  // Every bucket of the window, empty ones included, so a quiet hour reads as
  // a gap rather than two busy hours drawn side by side.
  const rows = useMemo(() => {
    const g = report.granularity;
    const byTime = new Map<number, Record<string, number | string>>();
    for (const t of bucketSequence(window, g)) {
      const time = t.getTime();
      byTime.set(time, { time, label: formatBucketLabel(time, g, window) });
    }
    for (const p of report.series) {
      const time = bucketStart(new Date(p.bucket), g).getTime();
      const row = byTime.get(time) ?? { time, label: formatBucketLabel(time, g, window) };
      row[p.tier] = parseNumber(row[p.tier] as number | undefined) + p.requests;
      byTime.set(time, row);
    }
    return [...byTime.values()].sort((a, b) => (a.time as number) - (b.time as number));
  }, [report.series, report.granularity, window]);
  if (rows.length === 0) return <EmptyState className="min-h-[200px]" title="No buckets in this window" />;
  return (
    <div data-testid="routing-tier-chart">
      <ResponsiveContainer width="100%" height={220}>
        <BarChart data={rows} margin={{ top: 8, right: 8, bottom: 0, left: 0 }}>
          <CartesianGrid strokeDasharray="3 3" stroke={CHART_CHROME.grid} vertical={false} />
          <XAxis dataKey="label" {...CHART_CHROME.axis} minTickGap={28} interval="preserveStartEnd" />
          <YAxis {...CHART_CHROME.axis} tickFormatter={(v: number) => formatCompact(v)} width={40} allowDecimals={false} />
          <Tooltip cursor={{ fill: CHART_CHROME.cursor, opacity: 0.4 }} content={<ChartTooltipContent valueFormatter={(v) => formatInt(v)} showTotal hideZero />} />
          <Legend wrapperStyle={{ fontSize: 12 }} />
          {tiers.map((t, i) => (
            <Bar
              key={t.tier}
              dataKey={t.tier}
              name={t.tier}
              stackId="tiers"
              fill={groupColor(t.rank)}
              isAnimationActive={false}
              maxBarSize={36}
              radius={i === tiers.length - 1 ? [3, 3, 0, 0] : undefined}
            />
          ))}
        </BarChart>
      </ResponsiveContainer>
    </div>
  );
}
