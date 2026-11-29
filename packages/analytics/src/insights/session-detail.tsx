import { useMemo } from "react";
import { X } from "lucide-react";
import { Button } from "@tokamak/ui";
import { cn } from "../lib/cn";
import { formatCurrency, formatDateTime, formatDuration, formatInt } from "../lib/format";
import { LoadingBlock } from "../components/states";
import { BarList } from "./bars";
import { SummaryStateNote, ThemeChips, summaryStateOf } from "./digest-panel";
import { formatActive, formatLines } from "./format";
import { collapseBuckets } from "./session-timeline";
import { LINK_QUALITY_LABELS, LivePill, SourceBadge, attributionTitle, clientLabel, linkQualityOf, meteredCost, sessionDisplayName } from "./sessions-table";
import type { InsightsSession, InsightsSessionSummary, InsightsTimeline } from "./types";

function Meta({ label, value }: { label: string; value: string }) {
  return (
    <span className="text-xs text-muted-foreground">
      {label} <b className="font-mono font-medium text-foreground">{value}</b>
    </span>
  );
}

/**
 * The two token ledgers side by side: what the gateway metered (usage and
 * billing show this) and what the client reported about itself. The labels
 * name the side so the two are never read as one figure.
 */
function TokenLedgers({ s }: { s: InsightsSession }) {
  const tier = linkQualityOf(s);
  const rows = [
    {
      key: "metered",
      label: "Metered by the gateway",
      hint: tier === "none" ? "no metered requests linked" : `${formatInt(s.metered_requests ?? s.attribution.requests)} requests · ${tier === "window" ? (s.attribution.overlapping ? "window match, upper bound" : "window match") : `linked by ${tier} id`}`,
      values: [s.metered_input_tokens ?? 0, s.metered_output_tokens ?? 0, s.metered_cache_read_tokens ?? 0, s.metered_cache_creation_tokens ?? 0],
      cost: meteredCost(s),
    },
    {
      key: "reported",
      label: "Client-reported",
      hint: `${formatInt(s.api_requests)} API calls the client counted`,
      values: [s.reported_input_tokens, s.reported_output_tokens, s.reported_cache_read_tokens, s.reported_cache_creation_tokens],
      cost: s.reported_cost_usd,
    },
  ];
  const columns = ["Input", "Output", "Cache read", "Cache creation", "Cost"];
  return (
    <div className="mt-3 overflow-x-auto">
    <table className="w-full text-xs tabular-nums" data-testid="insights-session-tokens">
      <caption className="sr-only">Tokens and cost: metered by the gateway beside client-reported</caption>
      <thead>
        <tr className="text-[10px] uppercase tracking-wider text-muted-foreground">
          <th scope="col" className="py-1 pr-3 text-left font-semibold">Tokens</th>
          {columns.map((c) => <th key={c} scope="col" className="py-1 pl-3 text-right font-semibold">{c}</th>)}
        </tr>
      </thead>
      <tbody>
        {rows.map((r) => (
          <tr key={r.key} className="border-t border-border" data-testid={`insights-session-tokens-${r.key}`}>
            <th scope="row" className="py-1 pr-3 text-left font-medium">
              {r.label}
              <span className="ml-1.5 font-normal text-muted-foreground">{r.hint}</span>
            </th>
            {r.values.map((v, i) => <td key={columns[i]} className="py-1 pl-3 text-right font-mono">{formatInt(v)}</td>)}
            <td className="py-1 pl-3 text-right font-mono">{formatCurrency(r.cost)}</td>
          </tr>
        ))}
      </tbody>
    </table>
    </div>
  );
}

function timeOfDay(iso: string): string {
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleTimeString("en-US", { hour: "2-digit", minute: "2-digit", hour12: false });
}

/**
 * One session, expanded: its facts, the per-minute timeline, and — when the
 * organization opted in — the generated summary with one line per request.
 * Replaces SessionTimeline where summaries exist; the per-minute bars and
 * the "counts only" footnote are unchanged from it. The `sheet` variant drops
 * the card chrome and the person's name (the sheet's title carries it) and
 * stacks into one column for the panel's width.
 */
export function SessionDetail({ timeline, summary, summaryError, summaryLoading, loading, error, depth = "simple", onClose, variant = "card", className }: {
  timeline: InsightsTimeline | undefined;
  summary?: InsightsSessionSummary;
  summaryError?: unknown;
  summaryLoading?: boolean;
  loading?: boolean;
  error?: string | null;
  depth?: "simple" | "advanced";
  onClose?: () => void;
  variant?: "card" | "sheet";
  className?: string;
}) {
  const sheet = variant === "sheet";
  const bars = useMemo(() => (timeline ? collapseBuckets(timeline.buckets, timeline.session.started_at, timeline.session.last_seen_at) : []), [timeline]);
  const peak = useMemo(() => Math.max(1, ...bars.map((b) => b.api_requests + b.tool_results)), [bars]);
  const tools = useMemo(() => {
    const counts = new Map<string, number>();
    for (const r of summary?.requests ?? []) for (const [tool, n] of Object.entries(r.tools ?? {})) counts.set(tool, (counts.get(tool) ?? 0) + n);
    return [...counts.entries()].sort((a, b) => b[1] - a[1]);
  }, [summary]);
  if (loading && !timeline) return <LoadingBlock className={className} />;
  if (error) return <p role="alert" className={cn("text-sm text-destructive", className)}>{error}</p>;
  if (!timeline) return null;
  const s = timeline.session;
  const name = sessionDisplayName(s);
  const summaryState = summaryStateOf(summaryError);
  const toolTotal = tools.reduce((a, [, n]) => a + n, 0);
  const tier = linkQualityOf(s);
  return (
    <section className={cn(!sheet && "rounded-xl border border-border bg-card p-4 text-card-foreground", className)} aria-label={`Details of ${name}'s session`} data-testid="insights-session-detail">
      <header className="flex flex-wrap items-start justify-between gap-2">
        <div className="min-w-0">
          <h3 className="text-sm font-semibold">
            {sheet ? null : <>{name} · </>}{clientLabel(s.client)}
            {s.models.length ? <span className="font-normal text-muted-foreground"> · {s.models.join(", ")}</span> : null}
            <SourceBadge source={s.source} className="ml-2 align-[1px]" />
            {s.live ? <LivePill className="ml-2" /> : null}
          </h3>
          <p className="mt-0.5 text-xs text-muted-foreground">
            session {s.session_ref}… {s.terminal_type ? `· ${s.terminal_type}` : ""} {s.start_type ? `· ${s.start_type} start` : ""} {s.app_version ? `· v${s.app_version}` : ""} {s.repository ? `· ${s.repository}` : ""}
          </p>
        </div>
        {onClose && !sheet ? <Button variant="ghost" size="xs" onClick={onClose} aria-label="Close session details"><X className="size-3.5" aria-hidden /></Button> : null}
      </header>

      <div className="mt-3 flex flex-wrap gap-x-5 gap-y-1">
        <Meta label="Started" value={formatDateTime(s.started_at)} />
        <Meta label="Active" value={formatActive(s.active_seconds)} />
        <Meta label="Wall" value={formatDuration(s.duration_seconds * 1000)} />
        <Meta label="Prompts" value={formatInt(s.prompts)} />
        <Meta label="API calls" value={formatInt(s.api_requests)} />
        {s.api_errors > 0 && <Meta label="Errors" value={formatInt(s.api_errors)} />}
        <Meta label="Lines" value={formatLines(s.lines_added, s.lines_removed)} />
        <Meta label="Commits" value={formatInt(s.commits)} />
        {s.pull_requests > 0 && <Meta label="PRs" value={formatInt(s.pull_requests)} />}
        <span title={attributionTitle(s)} data-testid="insights-session-cost">
          <Meta
            label={tier === "none" ? "Cost" : tier === "window" && s.attribution.overlapping ? "Metered cost (upper bound)" : "Metered cost"}
            value={tier === "none" ? `${formatCurrency(s.reported_cost_usd)} ${LINK_QUALITY_LABELS.none}` : formatCurrency(meteredCost(s))}
          />
        </span>
      </div>
      <TokenLedgers s={s} />

      <div className="mt-4 grid h-[64px] items-end gap-[2px]" style={{ gridTemplateColumns: `repeat(${Math.max(bars.length, 1)}, minmax(0, 1fr))` }} role="img" aria-label="Per-minute prompts and API calls">
        {bars.map((b) => {
          const height = Math.max(2, Math.round(((b.api_requests + b.tool_results) / peak) * 100));
          const label = `${formatDateTime(new Date(b.at).toISOString())}${b.minutes > 1 ? ` +${b.minutes} min` : ""}: ${b.prompts} prompts, ${b.api_requests} API calls, ${b.tool_results} tool results${b.api_errors ? `, ${b.api_errors} errors` : ""}`;
          return (
            <span key={b.at} title={label} className="flex h-full flex-col justify-end">
              <span className={cn("block w-full rounded-t-[2px]", b.prompts > 0 ? "bg-primary" : b.api_errors > 0 ? "bg-destructive/70" : "bg-primary/35")} style={{ height: `${b.prompts > 0 ? Math.max(height, 60) : height}%` }} />
            </span>
          );
        })}
      </div>
      <div className="mt-1 flex justify-between font-mono text-[10px] text-muted-foreground" aria-hidden>
        <span>{formatDateTime(s.started_at).split(", ").pop()}</span>
        <span>{formatDateTime(s.last_seen_at).split(", ").pop()}</span>
      </div>
      <div className="mt-2 flex flex-wrap items-center gap-4 text-xs text-muted-foreground">
        <span><i className="mr-1.5 inline-block size-2.5 rounded-[2px] bg-primary align-[-1px]" />Prompt minute</span>
        <span><i className="mr-1.5 inline-block size-2.5 rounded-[2px] bg-primary/35 align-[-1px]" />API calls and tool results</span>
        <span><i className="mr-1.5 inline-block size-2.5 rounded-[2px] bg-destructive/70 align-[-1px]" />API errors</span>
      </div>

      <div className={cn("mt-4 grid gap-4", !sheet && depth === "advanced" && tools.length > 0 && "lg:grid-cols-[1fr_16rem]")} data-testid="insights-session-summary">
        <div className="min-w-0">
          <h4 className="text-xs font-semibold uppercase tracking-wide text-muted-foreground">Summary</h4>
          {summaryState ? (
            <SummaryStateNote state={summaryState} className="mt-2" />
          ) : summaryLoading && !summary ? (
            <div className="mt-2 space-y-2" aria-hidden><div className="h-3 w-10/12 animate-pulse rounded bg-muted" /><div className="h-3 w-full animate-pulse rounded bg-muted" /></div>
          ) : summary ? (
            <>
              <p className="mt-1.5 text-sm leading-relaxed">{summary.summary}</p>
              <ThemeChips themes={summary.themes.map((t) => ({ label: t }))} className="mt-2" />
              {summary.requests.length > 0 ? (
                <>
                  <h4 className="mt-4 text-xs font-semibold uppercase tracking-wide text-muted-foreground">Requests <span className="font-normal">· {summary.requests.length}</span> <span className="ml-2 font-normal normal-case tracking-normal">one sentence each — not the prompt</span></h4>
                  <ol className="mt-1 divide-y divide-border text-sm" data-testid="insights-session-requests">
                    {summary.requests.map((r, i) => (
                      <li key={`${r.at}-${i}`} className="grid grid-cols-[3rem_1fr] gap-3 py-2">
                        <time className="pt-0.5 font-mono text-[11px] text-muted-foreground" dateTime={r.at}>{timeOfDay(r.at)}</time>
                        <div className="min-w-0">
                          <p>{r.summary}</p>
                          {(r.tools && Object.keys(r.tools).length > 0) || r.outcome ? (
                            <p className="mt-0.5 flex flex-wrap gap-x-2 gap-y-0.5 text-[11px] text-muted-foreground">
                              {r.tools ? Object.entries(r.tools).sort((a, b) => b[1] - a[1]).map(([tool, n]) => <span key={tool} className="rounded border border-border px-1 font-mono">{tool} ×{n}</span>) : null}
                              {r.outcome ? <span>{r.outcome}</span> : null}
                            </p>
                          ) : null}
                        </div>
                      </li>
                    ))}
                  </ol>
                </>
              ) : null}
              <p className="mt-3 text-[11px] text-muted-foreground">Generated by {summary.model || "the configured model"} {summary.generated_at ? `· ${formatDateTime(summary.generated_at)}` : ""}{summary.prompts_pending > 0 ? ` · ${summary.prompts_pending} newer prompts not yet summarised` : ""}. Prompt text was read once to produce this and then discarded.</p>
            </>
          ) : (
            <p className="mt-1.5 text-xs text-muted-foreground">Per-minute counts only. Prompt text and tool arguments are never stored.</p>
          )}
        </div>
        {depth === "advanced" && tools.length > 0 ? (
          <div>
            <h4 className="text-xs font-semibold uppercase tracking-wide text-muted-foreground">Tools</h4>
            <BarList className="mt-2" rows={tools.slice(0, 8).map(([tool, n]) => ({ key: tool, label: tool, value: n, figures: [`${Math.round((n / toolTotal) * 100)}%`] }))} />
          </div>
        ) : null}
      </div>
    </section>
  );
}
