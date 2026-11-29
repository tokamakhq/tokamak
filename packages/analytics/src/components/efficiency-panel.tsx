import type { AnalyticsQuery, AnalyticsSource, AnalyticsViewState } from "../types";
import { Button } from "@tokamak/ui";
import { formatCompact, formatCurrency, formatDuration, formatPercent, parseNumber } from "../lib/format";
import { queryKey, useAnalyticsQuery } from "../lib/query";
import { reliabilityAvailable } from "../lib/ranges";
import { KpiGrid, KpiTile, deltaOf } from "./kpi-tiles";
import { ErrorBanner, Panel } from "./states";

export function EfficiencyPanel({ source, query, onNavigate }: { source: AnalyticsSource; query: AnalyticsQuery; onNavigate: (patch: Partial<AnalyticsViewState>) => void }) {
  const summary = useAnalyticsQuery(queryKey(source.key, "summary", query), (signal) => source.summary(query, signal), { keepPrevious: false });
  const allowed = reliabilityAvailable(query.window);
  const reliability = useAnalyticsQuery(queryKey(source.key, "reliability", query), (signal) => source.reliability(query, signal), { enabled: allowed, keepPrevious: false });
  const value = useAnalyticsQuery(source.value ? queryKey(source.key, "value", query) : null, (signal) => {
    if (!source.value) throw new Error("Reported outcomes unavailable");
    return source.value(query, signal);
  }, { enabled: Boolean(source.value), keepPrevious: false });
  const current = summary.error ? undefined : summary.data?.current;
  const previous = summary.error ? undefined : summary.data?.previous;
  const rel = reliability.error ? undefined : reliability.data;
  const costPerRequest = current?.request_count ? parseNumber(current.estimated_cost_usd) / current.request_count : null;
  const previousCost = previous?.request_count ? parseNumber(previous.estimated_cost_usd) / previous.request_count : null;
  const tokensPerRequest = current?.request_count ? current.total_tokens / current.request_count : null;
  const previousTokens = previous?.request_count ? previous.total_tokens / previous.request_count : null;
  const outcomes = value.error ? undefined : value.data?.outcomes;
  return <div className="space-y-6" data-testid="analytics-efficiency">
    <Panel title="Efficiency" description="Compare like workloads and models. These are consumption and reliability measures, not a score of human productivity.">
      {summary.error && <ErrorBanner message="Efficiency totals could not be loaded." onRetry={summary.refetch} />}
      <KpiGrid className="md:grid-cols-2 xl:grid-cols-4">
        <KpiTile label="Usage cost / request" value={costPerRequest === null ? "—" : formatCurrency(costPerRequest)} hint={current ? `${formatCompact(current.request_count)} recorded requests` : "Unavailable"} delta={costPerRequest !== null && previousCost !== null ? deltaOf(costPerRequest, previousCost) : undefined} polarity="neutral" />
        <KpiTile label="Tokens / request" value={tokensPerRequest === null ? "—" : formatCompact(tokensPerRequest)} hint="Includes the API's reported token total" delta={tokensPerRequest !== null && previousTokens !== null ? deltaOf(tokensPerRequest, previousTokens) : undefined} polarity="neutral" />
        <KpiTile label="Request error rate" value={rel ? formatPercent(rel.error_rate) : "—"} hint={rel ? `${formatCompact(rel.error_count)} recorded failures` : "Unavailable"} />
        <KpiTile label="p95 latency" value={rel ? formatDuration(rel.p95_duration_ms) : "—"} hint="Request latency, not task completion time" />
      </KpiGrid>
      {reliability.error && <ErrorBanner message="Reliability and cache figures could not be loaded." onRetry={reliability.refetch} />}
      {!allowed && <p className="mt-4 text-sm text-muted-foreground">Choose a window of 92 days or fewer for reliability and cache analysis.</p>}
    </Panel>
    <div className="grid gap-6 lg:grid-cols-2">
      <Panel title="Token composition" description="Reported counters may overlap: cache reads and writes are not additional tokens to add to the total.">
        <dl className="space-y-3 text-sm">{[
          ["Input tokens", current?.total_prompt_tokens], ["Output tokens", current?.total_completion_tokens], ["Cache read tokens", rel?.cache_read_tokens], ["Cache write tokens", rel?.cache_creation_tokens], ["Reported total tokens", current?.total_tokens],
        ].map(([label, number]) => <div key={String(label)} className="flex justify-between gap-4"><dt className="text-muted-foreground">{label}</dt><dd className="font-medium tabular-nums">{typeof number === "number" ? formatCompact(number) : "Unavailable"}</dd></div>)}</dl>
        <p className="mt-4 text-xs text-muted-foreground">A reliable cache-hit percentage requires provider-specific counter definitions. No savings estimate is inferred from these counters alone.</p>
      </Panel>
      <Panel title="Reported results" description="Cost per outcome is meaningful only when the application reports comparable outcomes and their attribution.">
        {value.error ? <ErrorBanner message="Reported results could not be loaded." onRetry={value.refetch} /> : <dl className="space-y-3 text-sm">
          <div className="flex justify-between gap-4"><dt>Reported outcomes</dt><dd>{outcomes ? formatCompact(outcomes.count) : "Unavailable"}</dd></div>
          <div className="flex justify-between gap-4"><dt>Outcomes with attribution</dt><dd>{outcomes ? `${formatCompact(outcomes.attributed)} / ${formatCompact(outcomes.count)}` : "Unavailable"}</dd></div>
          <div className="flex justify-between gap-4"><dt>Attributed cost / attributed outcome</dt><dd>{outcomes?.attributed ? formatCurrency(parseNumber(outcomes.attributed_cost_usd) / outcomes.attributed) : "—"}</dd></div>
        </dl>}
        <p className="mt-4 text-xs text-muted-foreground">Attribution may use execution IDs or a reported time window. HTTP success does not prove a successful business outcome.</p>
        {source.supportsValue && <Button variant="link" onClick={() => onNavigate({ tab: "value" })}>Inspect reported outcomes</Button>}
      </Panel>
    </div>
    <Panel title="Investigate the drivers" description="Follow the evidence before deciding whether higher usage is wasteful.">
      <div className="flex flex-wrap gap-3"><Button variant="outline" onClick={() => onNavigate({ tab: "breakdown", by: "model", metric: "cost", sort: "cost" })}>Compare model costs</Button><Button variant="outline" onClick={() => onNavigate({ tab: "requests", outcome: "error" })}>Inspect failed requests</Button>{source.tools && <Button variant="outline" onClick={() => onNavigate({ tab: "tools" })}>Compare coding clients</Button>}</div>
      <p className="mt-4 text-xs text-muted-foreground">Failed-request rows expose their reported costs. An aggregate cost of failures and intermediate provider retry costs are not supplied by this summary. Client activity stays separate from routed usage.</p>
    </Panel>
  </div>;
}
