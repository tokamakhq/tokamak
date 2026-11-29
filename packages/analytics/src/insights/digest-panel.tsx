import { useMemo, useState } from "react";
import { AlertTriangle, CheckCircle2, ChevronDown, ChevronRight, Loader2, RefreshCw, Sparkles } from "lucide-react";
import { Button } from "@tokamak/ui";
import { cn } from "../lib/cn";
import { formatInt, formatRelative } from "../lib/format";
import { Panel } from "../components/states";
import { formatActive } from "./format";
import type { InsightsDayLine, InsightsDayStatus, InsightsDigest, InsightsHighlight, InsightsSummaryError, InsightsSummaryState } from "./types";

// Generated text is shown as generated text: where it came from, when, from
// how many sessions, and that the prompts are gone. Each of the three "no
// text" states gets its own sentence so an administrator knows whether to
// configure a model, ask a platform administrator, or simply wait.
//
// The digest has two layers and the panel mirrors them: the period (a
// headline and its main threads of work) on top, then one entry per day.
// Every day's counters are live; its text is cached, and a day that has ended
// keeps the text it was given, so the timeline reads the same tomorrow.

export function summaryStateOf(err: unknown): InsightsSummaryState | null {
  const state = (err as InsightsSummaryError | null)?.state;
  return state === "unavailable" || state === "disabled" || state === "pending" || state === "no_prompts" ? state : null;
}

export function SummaryStateNote({ state, className }: { state: InsightsSummaryState; className?: string }) {
  const copy: Record<InsightsSummaryState, { title: string; body: string }> = {
    unavailable: { title: "No summary model for this organization", body: "A platform administrator picks the organization's Internal model in the platform console (Organizations → Internal model); summaries then run through the router's own providers. TOKAMAK_INSIGHTS_SUMMARY_MODEL on the core service sets a deployment-wide default." },
    disabled: { title: "Prompt summaries are off for this organization", body: "A platform administrator can switch on “Insights prompt summaries” under the organization's features. Until then Insights shows counts and timing only." },
    pending: { title: "No summary yet", body: "Summaries are written a few minutes after a session goes quiet. Sessions that ran before the switch was turned on have nothing to summarise." },
    no_prompts: { title: "Nothing to summarise", body: "No prompts reached Tokamak for this session: it sent no telemetry, and no prompt could be read from a conversation it continued. Usage and cost are still metered." },
  };
  const c = copy[state];
  return (
    <div className={cn("rounded-lg border border-dashed border-border p-3 text-sm", className)} role="status" data-testid={`insights-summary-${state}`}>
      <p className="font-medium">{c.title}</p>
      <p className="mt-0.5 text-xs text-muted-foreground">{c.body}</p>
    </div>
  );
}

export function ThemeChips({ themes, onSelect, className }: { themes: { label: string; sessions?: number }[]; onSelect?: (label: string) => void; className?: string }) {
  if (themes.length === 0) return null;
  return (
    <div className={cn("flex flex-wrap gap-1.5", className)} data-testid="insights-themes">
      {themes.map((t) => {
        const label = t.sessions != null && t.sessions > 0 ? `${t.label} · ${t.sessions}` : t.label;
        return onSelect ? (
          <button key={t.label} type="button" onClick={() => onSelect(t.label)} className="rounded-full border border-border bg-muted/40 px-2 py-0.5 text-[11px] text-foreground/80 hover:bg-muted">{label}</button>
        ) : (
          <span key={t.label} className="rounded-full border border-border bg-muted/40 px-2 py-0.5 text-[11px] text-foreground/80">{label}</span>
        );
      })}
    </div>
  );
}

/** The generating state: a caption the reader can act on, over a text-shaped skeleton. */
function DigestGenerating({ regenerating }: { regenerating?: boolean }) {
  return (
    <div className="space-y-3" role="status" aria-live="polite" data-testid="insights-digest-loading">
      <p className="flex items-center gap-2 text-sm text-muted-foreground">
        <Loader2 className="size-4 animate-spin text-primary" aria-hidden />
        {regenerating ? "Rewriting today and the period summary…" : "Writing the digest for this period…"}
        <span className="text-xs">Each day is written once; later reads come from the cache.</span>
      </p>
      <div className="space-y-2" aria-hidden>
        <div className="h-4 w-3/4 animate-pulse rounded bg-muted" />
        <div className="grid gap-2 md:grid-cols-2">
          <div className="h-16 animate-pulse rounded-lg bg-muted" />
          <div className="h-16 animate-pulse rounded-lg bg-muted" />
        </div>
        <div className="h-3 w-full animate-pulse rounded bg-muted" />
        <div className="h-3 w-10/12 animate-pulse rounded bg-muted" />
      </div>
    </div>
  );
}

// ── dates ────────────────────────────────────────────────────────────────────

/** The reader's local date as YYYY-MM-DD. */
function localToday(now: Date = new Date()): string {
  const y = now.getFullYear();
  const m = String(now.getMonth() + 1).padStart(2, "0");
  const d = String(now.getDate()).padStart(2, "0");
  return `${y}-${m}-${d}`;
}

/** Day lines carry calendar dates, so they are formatted as UTC dates, not instants. */
function dayLabel(date: string, opts: Intl.DateTimeFormatOptions): string {
  return new Date(`${date}T00:00:00Z`).toLocaleDateString("en-US", { ...opts, timeZone: "UTC" });
}

/** "Mon 21" — weekday first, whatever the locale's part order. */
function shortDay(date: string): string {
  return `${dayLabel(date, { weekday: "short" })} ${dayLabel(date, { day: "numeric" })}`;
}

function relativeDay(date: string, today: string): string | null {
  if (date === today) return "Today";
  const diff = Math.round((Date.parse(`${today}T00:00:00Z`) - Date.parse(`${date}T00:00:00Z`)) / 86_400_000);
  return diff === 1 ? "Yesterday" : null;
}

function dayAnchor(date: string): string {
  return `insights-digest-day-${date}`;
}

// ── period ───────────────────────────────────────────────────────────────────

function HighlightItem({ h, onDay }: { h: InsightsHighlight; onDay: (date: string) => void }) {
  return (
    <li className="flex gap-2.5" data-testid="insights-digest-highlight">
      <span className="mt-[0.55rem] size-1.5 shrink-0 rounded-full bg-primary" aria-hidden />
      <div className="min-w-0 text-[13px] leading-relaxed">
        <span className="font-medium text-foreground">{h.title}</span>
        {h.detail ? <span className="text-foreground/75"> — {h.detail}</span> : null}
        {h.who.length > 0 || h.days.length > 0 ? (
          <span className="ml-1.5 inline-flex flex-wrap items-center gap-1 align-[1px]">
            {h.who.map((w) => (
              <span key={w} className="rounded bg-muted px-1.5 py-px text-[11px] text-foreground/80">{w}</span>
            ))}
            {h.days.map((d) => (
              <button key={d} type="button" onClick={() => onDay(d)} className="rounded px-1 py-px text-[11px] text-muted-foreground hover:bg-muted hover:text-foreground" title="Jump to this day">
                {shortDay(d)}
              </button>
            ))}
          </span>
        ) : null}
      </div>
    </li>
  );
}

/** The period's threads, always all of them: the server bounds them to six. */
function HighlightList({ highlights, onDay }: { highlights: InsightsHighlight[]; onDay: (date: string) => void }) {
  return (
    <ul className="space-y-1.5" data-testid="insights-digest-highlights">
      {highlights.map((h) => <HighlightItem key={h.title} h={h} onDay={onDay} />)}
    </ul>
  );
}

/** A plain note under the headline: what share of the period the text actually draws on. */
function CoverageNote({ digest }: { digest: InsightsDigest }) {
  if (!digest.sessions) return null;
  const share = digest.summarised_sessions / digest.sessions;
  if (share >= 0.5) return null;
  return (
    <p className="text-[11px] text-muted-foreground" data-testid="insights-digest-coverage">
      Written from {formatInt(digest.summarised_sessions)} of {formatInt(digest.sessions)} sessions ({Math.max(1, Math.round(share * 100))}%). Sessions launched without prompt capture, or before it was switched on, appear in the counts only.
    </p>
  );
}

// ── days ─────────────────────────────────────────────────────────────────────

function statusOf(d: InsightsDayLine): InsightsDayStatus {
  if (d.status) return d.status;
  return (d.headline || d.summary) ? "final" : "unsummarised";
}

function DayStatusBadge({ status, isToday }: { status: InsightsDayStatus; isToday: boolean }) {
  switch (status) {
    case "live":
      return (
        <span className="inline-flex items-center gap-1 rounded-full bg-primary/10 px-1.5 py-0.5 text-[10px] font-medium uppercase tracking-wide text-primary">
          <span className="size-1.5 animate-pulse rounded-full bg-primary" aria-hidden />{isToday ? "Live" : "Settling"}
        </span>
      );
    case "pending":
      return <Loader2 className="size-3.5 animate-spin text-muted-foreground" aria-label="Being written" />;
    case "failed":
      return <AlertTriangle className="size-3.5 text-warning" aria-label="Not written" />;
    case "final":
      return <CheckCircle2 className="size-3.5 text-muted-foreground/60" aria-label="Final: this day has ended and its text is kept" />;
    default:
      return <span className="size-3.5" aria-hidden />;
  }
}

function plural(n: number, one: string, many = `${one}s`): string {
  return `${formatInt(n)} ${n === 1 ? one : many}`;
}

/** Every counter for a day, for the expanded row. */
function dayStats(d: InsightsDayLine): string {
  return [
    plural(d.sessions, "session"),
    d.people ? plural(d.people, "person", "people") : null,
    `${formatInt(d.prompts)} prompts`,
    d.commits ? plural(d.commits, "commit") : null,
    d.pull_requests ? plural(d.pull_requests, "PR") : null,
    d.active_seconds ? `${formatActive(d.active_seconds)} active` : null,
  ].filter(Boolean).join(" · ");
}

/** The two figures that fit on the collapsed row. */
function compactStats(d: InsightsDayLine): string {
  return [plural(d.sessions, "session"), d.commits ? plural(d.commits, "commit") : null].filter(Boolean).join(" · ");
}

function DayRow({ d, today, maxSessions, showPeople, open, onToggle }: { d: InsightsDayLine; today: string; maxSessions: number; showPeople: boolean; open: boolean; onToggle: () => void }) {
  const status = statusOf(d);
  const headline = d.headline || d.summary;
  const bullets = d.bullets ?? [];
  const rel = relativeDay(d.date, today);
  const people = d.top_people ?? [];
  const teams = d.teams ?? [];
  const placeholder = status === "pending" ? "Being written — reload in a moment" : status === "failed" ? "Could not be written; the counters are current" : "No prompt summaries — counters only";
  return (
    <li id={dayAnchor(d.date)} className="scroll-mt-24 border-b border-border last:border-b-0" data-testid="insights-digest-day" data-status={status}>
      <button
        type="button"
        onClick={onToggle}
        aria-expanded={open}
        data-testid="insights-digest-day-toggle"
        className="grid w-full grid-cols-[1rem_5.75rem_minmax(0,1fr)_auto] items-center gap-2 rounded-md px-1 py-2 text-left hover:bg-muted/40 focus-visible:outline focus-visible:outline-2 focus-visible:outline-foreground"
      >
        <ChevronRight className={cn("size-3.5 text-muted-foreground transition-transform", open && "rotate-90")} aria-hidden />
        <span className="min-w-0 leading-tight">
          <span className="block text-[13px] font-medium">{dayLabel(d.date, { weekday: "short", day: "numeric", month: "short" })}</span>
          {rel ? <span className="block text-[10px] text-muted-foreground">{rel}</span> : null}
        </span>
        <span className={cn("min-w-0 text-[13px]", !open && "truncate", headline ? "text-foreground" : "text-muted-foreground")}>{headline || placeholder}</span>
        <span className="flex items-center gap-2">
          <span className="hidden text-[11px] tabular-nums text-muted-foreground md:inline">{compactStats(d)}</span>
          {/* How busy the day was next to the busiest in view. */}
          <span className="hidden h-1 w-10 overflow-hidden rounded-full bg-muted sm:block" aria-hidden>
            <span className="block h-full rounded-full bg-primary/60" style={{ width: `${maxSessions ? Math.max(8, Math.round((d.sessions / maxSessions) * 100)) : 0}%` }} />
          </span>
          <DayStatusBadge status={status} isToday={d.date === today} />
        </span>
      </button>
      {open ? (
        <div className="space-y-1.5 pb-3 pl-7 pr-1 sm:pl-[7.75rem]" data-testid="insights-digest-day-body">
          <p className="text-[11px] tabular-nums text-muted-foreground">{dayStats(d)}</p>
          {bullets.length > 0 ? (
            <ul className="space-y-1 text-[13px] leading-relaxed text-foreground/85" data-testid="insights-digest-day-bullets">
              {bullets.map((b) => (
                <li key={b} className="flex gap-2"><span className="mt-2 size-1 shrink-0 rounded-full bg-muted-foreground/60" aria-hidden /><span className="min-w-0">{b}</span></li>
              ))}
            </ul>
          ) : null}
          {headline && d.summarised_sessions != null && d.summarised_sessions < d.sessions ? (
            <p className="text-[11px] text-muted-foreground">From {formatInt(d.summarised_sessions)} of {formatInt(d.sessions)} sessions with summaries.</p>
          ) : null}
          {showPeople && (people.length > 0 || teams.length > 0) ? (
            <p className="text-[11px] text-muted-foreground">
              {people.length > 0 ? <>Most active: {people.map((p) => (p.team ? `${p.name} (${p.team})` : p.name)).join(", ")}</> : null}
              {people.length > 0 && teams.length > 0 ? " · " : null}
              {teams.length > 0 ? <>Teams: {teams.join(", ")}</> : null}
            </p>
          ) : null}
        </div>
      ) : null}
    </li>
  );
}

/** How many days show before "Show all". */
const SHOWN_DAYS = 7;
/** How many of the newest days start expanded. */
const OPEN_DAYS = 2;

function DayTimeline({ days, showPeople }: { days: InsightsDayLine[]; showPeople: boolean }) {
  const [showAll, setShowAll] = useState(false);
  const today = useMemo(() => localToday(), []);
  // The two newest days start open, and the newest day with text too when
  // neither of them has any; older days are one line each until clicked.
  const [open, setOpen] = useState<Set<string>>(() => {
    const initial = new Set(days.slice(0, OPEN_DAYS).map((d) => d.date));
    const firstWithText = days.find((d) => d.headline || d.summary)?.date;
    if (firstWithText) initial.add(firstWithText);
    return initial;
  });
  const maxSessions = Math.max(0, ...days.map((d) => d.sessions));
  const shown = showAll ? days : days.slice(0, SHOWN_DAYS);
  const toggle = (date: string) => setOpen((prev) => {
    const next = new Set(prev);
    if (next.has(date)) next.delete(date);
    else next.add(date);
    return next;
  });
  return (
    <section aria-label="Day by day" className="space-y-1">
      <div className="flex items-baseline justify-between gap-2">
        <h4 className="text-xs font-medium uppercase tracking-wide text-muted-foreground">Day by day</h4>
        <span className="hidden text-[11px] text-muted-foreground sm:inline">Finished days keep their text; today refreshes.</span>
      </div>
      <ol data-testid="insights-digest-days">
        {shown.map((d) => <DayRow key={d.date} d={d} today={today} maxSessions={maxSessions} showPeople={showPeople} open={open.has(d.date)} onToggle={() => toggle(d.date)} />)}
      </ol>
      {days.length > SHOWN_DAYS ? (
        <button type="button" onClick={() => setShowAll((v) => !v)} className="inline-flex items-center gap-1 pt-1 text-xs font-medium text-primary hover:underline" data-testid="insights-digest-days-toggle">
          <ChevronDown className={cn("size-3.5 transition-transform", showAll && "rotate-180")} aria-hidden />
          {showAll ? "Show fewer days" : `Show all ${days.length} days`}
        </button>
      ) : null}
    </section>
  );
}

// ── panel ────────────────────────────────────────────────────────────────────

export function DigestPanel({ title, digest, loading, fetching, error, onRegenerate, regenerating, depth = "simple", onThemeClick, note, compact = false, className }: {
  title: string;
  digest: InsightsDigest | undefined;
  /** No digest to show yet (first read). */
  loading?: boolean;
  /** A read is in flight while an earlier digest is still shown (range change, refresh). */
  fetching?: boolean;
  error?: unknown;
  onRegenerate?: () => void;
  regenerating?: boolean;
  depth?: "simple" | "advanced";
  /** A theme chip was clicked; the caller turns it into a filter or search. */
  onThemeClick?: (theme: string) => void;
  /** One line under the description, e.g. that active filters do not narrow the digest. */
  note?: string;
  /** Headline, highlights and themes only; no day-by-day list (Home's one-day digest). */
  compact?: boolean;
  className?: string;
}) {
  const state = summaryStateOf(error);
  const busy = Boolean(fetching || regenerating);
  const headline = digest ? (digest.headline || digest.summary) : "";
  const highlights = digest?.highlights ?? [];
  const days = digest?.by_day ?? [];
  const hasText = Boolean(headline) || days.some((d) => d.headline || d.summary);
  const description = digest
    ? [
        "AI digest",
        digest.summarised_sessions > 0 ? `${formatInt(digest.summarised_sessions)} of ${formatInt(digest.sessions)} sessions summarised` : "nothing summarised yet",
        digest.model || null,
        headline ? `updated ${formatRelative(digest.generated_at)}` : null,
      ].filter(Boolean).join(" · ")
    : "AI digest of the sessions in this range";
  const jumpTo = (date: string) => {
    const row = document.getElementById(dayAnchor(date));
    row?.scrollIntoView({ behavior: "smooth", block: "start" });
    // Open the day it jumped to, so the reader lands on its bullets.
    const toggle = row?.querySelector<HTMLButtonElement>('[data-testid="insights-digest-day-toggle"]');
    if (toggle?.getAttribute("aria-expanded") === "false") toggle.click();
  };
  return (
    <Panel
      title={<span className="flex items-center gap-2"><Sparkles className="size-4 text-primary" aria-hidden />{title}</span>}
      description={note ? <>{description}<br /><span className="text-primary/80">{note}</span></> : description}
      actions={onRegenerate && digest ? (
        <Button variant="outline" size="xs" onClick={onRegenerate} disabled={busy} title="Rewrites today and the period summary. Finished days keep their text.">
          <RefreshCw className={cn("size-3", regenerating && "animate-spin")} aria-hidden />Refresh today
        </Button>
      ) : undefined}
      className={className}
      data-testid="insights-digest"
    >
      {state ? (
        <SummaryStateNote state={state} />
      ) : error && !digest ? (
        <p role="alert" className="text-sm text-destructive">The digest could not be loaded.</p>
      ) : (loading || busy) && !digest ? (
        <DigestGenerating regenerating={regenerating} />
      ) : digest ? (
        digest.summarised_sessions > 0 || hasText || digest.error ? (
          <div className="space-y-4" aria-busy={busy || undefined}>
            {busy ? (
              <p className="flex items-center gap-2 text-xs text-muted-foreground" role="status" aria-live="polite" data-testid="insights-digest-refreshing">
                <Loader2 className="size-3.5 animate-spin text-primary" aria-hidden />
                {regenerating ? "Rewriting today and the period summary… the current text stays until the new one lands." : "Updating the digest for this period…"}
              </p>
            ) : null}
            {digest.error ? (
              <p role="status" className="flex items-start gap-2 rounded-lg border border-warning/40 bg-warning/5 p-2.5 text-xs text-foreground/90" data-testid="insights-digest-error">
                <AlertTriangle className="mt-0.5 size-3.5 shrink-0 text-warning" aria-hidden />{digest.error}
              </p>
            ) : digest.stale ? (
              <p role="status" className="flex items-center gap-2 text-xs text-warning" data-testid="insights-digest-stale">
                <AlertTriangle className="size-3.5" aria-hidden />Showing the last text written — refreshing it failed. The counters are current.
              </p>
            ) : null}
            <div className={cn("space-y-4 transition-opacity", busy && "opacity-60")} data-depth={depth}>
              {headline ? (
                <div className="space-y-3">
                  <p className="text-[15px] font-medium leading-snug" data-testid="insights-digest-headline">{headline}</p>
                  {highlights.length > 0 ? <HighlightList highlights={highlights} onDay={jumpTo} /> : null}
                  <ThemeChips themes={digest.themes} onSelect={onThemeClick} />
                  <CoverageNote digest={digest} />
                </div>
              ) : null}
              {days.length > 0 && !compact ? (
                <div className={cn(headline && "border-t border-border pt-4")}>
                  <DayTimeline days={days} showPeople={digest.scope_kind !== "member"} />
                </div>
              ) : null}
            </div>
            <p className="text-[11px] text-muted-foreground">Generated text — describes what was asked and what the client reported, and can be wrong. Prompt text is discarded once summarised.</p>
          </div>
        ) : (
          <SummaryStateNote state="pending" />
        )
      ) : null}
    </Panel>
  );
}
