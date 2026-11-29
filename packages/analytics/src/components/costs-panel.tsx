import type { Reliability, Summary } from "../types";
import { formatCompact, formatCurrency, formatDelta, computeDelta, formatInt, parseNumber } from "../lib/format";
import { MAX_RELIABILITY_DAYS } from "../lib/ranges";
import { Panel } from "./states";

// The Costs tab: what was spent, what it bought in tokens, and what can and
// cannot be measured. Every figure here is a recorded usage cost — the price
// charged for requests — and is labelled as distinct from wallet debits and
// settlement. Cache savings, forecasts and ROI have no documented baseline in
// this deployment, so they are stated as not established rather than shown.

export interface CostsPanelProps {
  summary: Summary | undefined;
  reliability: Reliability | undefined;
  /** Whether reliability (and so cache tokens) is available for this window. */
  reliabilityAvailable: boolean;
  /** Advanced adds the previous-period comparison rows. */
  depth: "simple" | "advanced";
  loading?: boolean;
}

function Row({ label, value, note, emphasis }: { label: string; value: string; note?: string; emphasis?: boolean }) {
  return (
    <div className="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1 border-t border-border py-2 first:border-t-0">
      <div className="min-w-0">
        <p className={emphasis ? "text-sm font-medium" : "text-sm"}>{label}</p>
        {note ? <p className="text-xs text-muted-foreground">{note}</p> : null}
      </div>
      <span className={`tabular-nums ${emphasis ? "text-sm font-semibold" : "text-sm"}`}>{value}</span>
    </div>
  );
}

export function CostsPanel({ summary, reliability, reliabilityAvailable, depth, loading }: CostsPanelProps) {
  const cur = summary?.current;
  const prev = summary?.previous;
  const cost = cur ? parseNumber(cur.estimated_cost_usd) : null;
  const tokens = cur?.total_tokens ?? null;
  const perMillion = cost !== null && tokens ? (cost / tokens) * 1_000_000 : null;
  const cacheRead = reliabilityAvailable ? reliability?.cache_read_tokens : undefined;
  const cacheWrite = reliabilityAvailable ? reliability?.cache_creation_tokens : undefined;
  return (
    <div className="grid gap-4 lg:grid-cols-2" data-testid="costs-panel">
      <Panel title="Usage cost" description="Recorded cost of requests in the window · not wallet debits, credits or settlement">
        {loading && !cur ? (
          <p className="text-sm text-muted-foreground" aria-busy="true">Loading…</p>
        ) : cur ? (
          <div>
            <Row label="Usage cost" value={formatCurrency(cur.estimated_cost_usd)} emphasis />
            <Row label="Requests" value={formatInt(cur.request_count)} />
            <Row label="Cost per request" value={cur.request_count > 0 && cost !== null ? formatCurrency(cost / cur.request_count) : "—"} note="Descriptive; the model mix drives it" />
            <Row label="Blended cost per 1M tokens" value={perMillion === null ? "—" : formatCurrency(perMillion)} note="Not a catalog price; cache tokens are counted at their provider-reported weights" />
            {depth === "advanced" && prev ? (
              <>
                <Row label="Previous period" value={formatCurrency(prev.estimated_cost_usd)} note={`${formatInt(prev.request_count)} requests · equal-length window before this one`} />
                <Row label="Change" value={formatDelta(computeDelta(cost ?? 0, parseNumber(prev.estimated_cost_usd)))} note="A partial current window (Today, This week) compares against a complete one" />
              </>
            ) : null}
          </div>
        ) : (
          <p className="text-sm text-muted-foreground">No usage totals for this window.</p>
        )}
      </Panel>
      <Panel title="Token composition" description="Reported tokens by kind">
        {cur ? (
          <div>
            <Row label="Input (prompt)" value={formatCompact(cur.total_prompt_tokens)} />
            <Row label="Output (completion)" value={formatCompact(cur.total_completion_tokens)} />
            <Row label="Cache reads" value={cacheRead === undefined ? (reliabilityAvailable ? "…" : `Windows ≤ ${MAX_RELIABILITY_DAYS} days`) : formatCompact(cacheRead)} note="Provider prompt-cache reads; semantics differ by provider" />
            <Row label="Cache writes" value={cacheWrite === undefined ? (reliabilityAvailable ? "…" : `Windows ≤ ${MAX_RELIABILITY_DAYS} days`) : formatCompact(cacheWrite)} />
            <Row label="Total" value={formatCompact(cur.total_tokens)} emphasis />
          </div>
        ) : (
          <p className="text-sm text-muted-foreground">No token totals for this window.</p>
        )}
      </Panel>
      <Panel title="What can be measured" description="Evidence status for the value measures people ask for" className="lg:col-span-2">
        <div>
          <Row label="Cache savings" value="Not established" note="Needs an uncached baseline and cache-write costs; cache tokens above are a cost driver, not proof of savings" />
          <Row label="Cost per accepted outcome" value="Not established" note="Needs acceptance evidence and non-overlapping attribution; reported outcomes are on the Value tab where the surface supports it" />
          <Row label="ROI / hours saved" value="Not established" note="Needs a measured baseline and full operating cost" />
          <Row label="Forecast" value="Not established" note="No documented forecasting model in this deployment" />
        </div>
      </Panel>
    </div>
  );
}
