import type React from "react";
import { cn } from "../lib/cn";
import { formatCurrency, formatDateTime, formatDuration, formatInt, formatRelative } from "../lib/format";
import { TableSkeleton } from "../components/states";
import { matchesPerson } from "./filter-bar";
import type { InsightsLinkQuality, InsightsSession, InsightsSessionSource } from "./types";

/** Human client labels for the bounded client vocabulary. */
export const CLIENT_LABELS: Record<string, string> = {
  "claude-code": "Claude Code",
  "claude-cowork": "Claude Cowork",
  "codex-cli": "Codex CLI",
  "codex-app": "Codex app",
  opencode: "OpenCode",
  copilot: "Copilot CLI",
  droid: "Droid",
  "oh-my-pi": "Oh My Pi",
  pi: "Pi",
  "deepseek-harness": "DeepSeek Harness",
  "jan-agent": "Jan Agent",
  unknown: "Unknown client",
};

export function clientLabel(client: string): string {
  return CLIENT_LABELS[client] ?? client;
}

export function sessionDisplayName(s: Pick<InsightsSession, "user_name" | "user_email" | "user_id">): string {
  return s.user_name || s.user_email || `User ${s.user_id}`;
}

/** "anthropic/claude-opus-5[1m]" → "claude-opus-5[1m]" for chips. */
export function shortModel(model: string): string {
  return model.includes("/") ? model.slice(model.lastIndexOf("/") + 1) : model;
}

export function initials(name: string): string {
  const parts = name.trim().split(/\s+/).filter(Boolean);
  if (parts.length === 0) return "?";
  if (parts.length === 1) return parts[0].slice(0, 2).toUpperCase();
  return (parts[0][0] + parts[parts.length - 1][0]).toUpperCase();
}

/** Short names for the link tiers, for the tag beside a metered figure. */
export const LINK_QUALITY_LABELS: Record<InsightsLinkQuality, string> = {
  request: "metered",
  session: "metered",
  launch: "metered",
  window: "window",
  none: "client-reported",
};

/** The link tier of a session; falls back to the attribution method for an older server. */
export function linkQualityOf(s: Pick<InsightsSession, "link_quality" | "attribution">): InsightsLinkQuality {
  return s.link_quality ?? s.attribution?.method ?? "none";
}

/** One clause saying how metered requests were joined to the session. */
export function linkQualityExplanation(tier: InsightsLinkQuality, overlapping = false): string {
  switch (tier) {
    case "request":
      return "joined on the upstream request id";
    case "session":
      return "joined on the client session id the agent sent with its requests";
    case "launch":
      return "joined on the launch id from tokamak launch";
    case "window":
      return overlapping
        ? "matched by owner, key and time window; another session on the same key overlapped, so this is an upper bound"
        : "matched by owner, key and time window";
    default:
      return "no metered requests were found";
  }
}

/** The tag beside a cost figure: which side produced it, and whether it is an upper bound. */
export function costTag(s: Pick<InsightsSession, "link_quality" | "attribution">): string {
  const tier = linkQualityOf(s);
  return tier === "window" && s.attribution.overlapping ? "window*" : LINK_QUALITY_LABELS[tier];
}

/**
 * Marks a request-derived session: no client telemetry arrived for this work,
 * so the row was built from the gateway's metered requests alone. Sessions
 * with telemetry (otel, mixed) carry no badge.
 */
export function SourceBadge({ source, className }: { source: InsightsSessionSource | undefined; className?: string }) {
  if (source !== "api") return null;
  return (
    <span
      data-testid="insights-source-badge"
      title="Request-derived: no client telemetry was received for this work, so the session was built from the gateway's metered requests. A new session starts after 30 minutes without a request."
      className={cn("inline-flex items-center rounded border border-dashed border-border px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground", className)}
    >
      request-derived
    </span>
  );
}

/** The live pill: a pulsing dot beside the word. Reduced-motion users get a still dot. */
export function LivePill({ className, label = "live" }: { className?: string; label?: string }) {
  return (
    <span className={cn("inline-flex items-center gap-1.5 rounded-full bg-[var(--palette-green)]/15 px-2 py-0.5 text-[11px] font-semibold text-[var(--palette-green)]", className)}>
      <span className="size-1.5 rounded-full bg-current motion-safe:animate-pulse" aria-hidden />
      {label}
    </span>
  );
}

function LinesBar({ added, removed }: { added: number; removed: number }) {
  const total = added + removed;
  const width = total === 0 ? 0 : Math.max(6, Math.min(72, Math.round(Math.log10(total + 1) * 24)));
  return (
    <span className="inline-flex items-center gap-2">
      <span className="inline-block h-3 w-[72px] overflow-hidden rounded-sm bg-muted" aria-hidden>
        <span className="block h-full rounded-sm bg-primary/60" style={{ width: `${width}px` }} />
      </span>
      <span className="font-mono text-xs text-muted-foreground tabular-nums">+{formatInt(added)} −{formatInt(removed)}</span>
    </span>
  );
}

export interface SessionsTableProps {
  sessions: InsightsSession[] | undefined;
  loading?: boolean;
  selectedId?: string | null;
  /** Opens the session's timeline. Behind the Details button, never the row. */
  onSelect?: (session: InsightsSession) => void;
  /** Opens the person's page from the member cell, when the caller has one. */
  onMemberSelect?: (session: InsightsSession) => void;
  /** Hide the member column when every row is the same person (the "me" and member pages). */
  hideMember?: boolean;
  /** Client-side name/email search; the page total is unchanged. */
  search?: string;
  className?: string;
}

/**
 * The sessions listing. A person's name opens their page; the session's own
 * timeline (the CLI detail) opens only from the row's Details button, so a
 * click on a person never lands on a session by accident.
 */
export function SessionsTable({ sessions, loading, selectedId, onSelect, onMemberSelect, hideMember, search, className }: SessionsTableProps) {
  if (loading && !sessions) return <TableSkeleton rows={6} className={className} />;
  const rows = (sessions ?? []).filter((s) => matchesPerson(search, { name: s.user_name, email: s.user_email }));
  return (
    <div className={cn("min-w-0 overflow-x-auto", className)} data-testid="insights-sessions-table">
      <table className="w-full text-sm tabular-nums">
        <thead>
          <tr className="border-b border-border text-left text-[11px] uppercase tracking-wider text-muted-foreground">
            {!hideMember && <th className="px-3 py-2 font-semibold">Member</th>}
            <th className="px-3 py-2 font-semibold">Client</th>
            <th className="px-3 py-2 font-semibold">Repository</th>
            <th className="px-3 py-2 font-semibold">Started</th>
            <th className="px-3 py-2 font-semibold">Duration</th>
            <th className="px-3 py-2 text-right font-semibold">Prompts</th>
            <th className="px-3 py-2 text-right font-semibold">API calls</th>
            <th className="px-3 py-2 font-semibold">Lines changed</th>
            <th className="px-3 py-2 text-right font-semibold">Commits</th>
            <th className="px-3 py-2 text-right font-semibold">Cost</th>
            {onSelect && <th className="px-3 py-2" aria-hidden />}
          </tr>
        </thead>
        <tbody>
          {rows.map((s) => {
            const name = sessionDisplayName(s);
            const selected = s.id === selectedId;
            return (
              <tr
                key={s.id}
                data-testid="insights-session-row"
                aria-selected={selected}
                className={cn("border-b border-border last:border-b-0", selected && "bg-muted")}
              >
                {!hideMember && (
                  <td className="px-3 py-2.5">
                    <MemberCell name={name} onClick={onMemberSelect ? () => onMemberSelect(s) : undefined}>
                      <span className="relative grid size-6 shrink-0 place-items-center rounded-full bg-muted font-mono text-[10px] font-semibold" aria-hidden>
                        {initials(name)}
                        {s.live && <span className="absolute -bottom-px -right-px size-2 rounded-full border-2 border-card bg-[var(--palette-green)]" />}
                      </span>
                      <span className="min-w-0">
                        <span className="block truncate font-medium">{name}</span>
                        {s.team_name ? <span className="block truncate text-[11px] text-muted-foreground">{s.team_name}</span> : null}
                      </span>
                    </MemberCell>
                  </td>
                )}
                <td className="px-3 py-2.5 whitespace-nowrap">
                  <span className="rounded border border-border px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground">{clientLabel(s.client)}</span>
                  <SourceBadge source={s.source} className="ml-1.5" />
                  {s.models.length > 0 ? <span className="ml-2 text-xs text-muted-foreground">{s.models.length === 1 ? s.models[0] : `${s.models.length} models`}</span> : null}
                </td>
                <td className="px-3 py-2.5 whitespace-nowrap text-muted-foreground">{s.repository || "—"}</td>
                <td className="px-3 py-2.5 whitespace-nowrap" title={formatDateTime(s.started_at)}>{formatRelative(s.started_at)}</td>
                <td className="px-3 py-2.5 whitespace-nowrap">
                  {formatDuration(s.duration_seconds * 1000)}
                  {s.live ? <LivePill className="ml-2" /> : null}
                </td>
                <td className="px-3 py-2.5 text-right">{formatInt(s.prompts)}</td>
                <td className="px-3 py-2.5 text-right">{formatInt(s.api_requests)}</td>
                <td className="px-3 py-2.5 whitespace-nowrap"><LinesBar added={s.lines_added} removed={s.lines_removed} /></td>
                <td className="px-3 py-2.5 text-right">{formatInt(s.commits)}</td>
                <td className="px-3 py-2.5 text-right whitespace-nowrap" title={attributionTitle(s)}>
                  {linkQualityOf(s) === "none" ? formatCurrency(s.reported_cost_usd) : formatCurrency(meteredCost(s))}
                  <span className="ml-1 text-[10px] text-muted-foreground">{costTag(s)}</span>
                </td>
                {onSelect && (
                  <td className="px-3 py-2.5 text-right">
                    <button
                      type="button"
                      data-testid="insights-session-details"
                      aria-pressed={selected}
                      onClick={() => onSelect(s)}
                      className={cn("rounded-md border border-border px-2 py-1 text-xs font-medium whitespace-nowrap hover:bg-muted/60 focus-visible:outline focus-visible:outline-2 focus-visible:outline-foreground", selected && "bg-foreground text-background hover:bg-foreground")}
                    >
                      {selected ? "Close" : "Details"}
                    </button>
                  </td>
                )}
              </tr>
            );
          })}
          {!loading && rows.length === 0 ? (
            <tr>
              <td colSpan={(hideMember ? 9 : 10) + (onSelect ? 1 : 0)} className="px-3 py-8 text-center text-sm text-muted-foreground">{search?.trim() ? `No sessions on this page match “${search.trim()}”.` : "No sessions in this range."}</td>
            </tr>
          ) : null}
        </tbody>
      </table>
    </div>
  );
}

/** The member cell: a button to the person's page when the caller has one. */
function MemberCell({ name, onClick, children }: { name: string; onClick?: () => void; children: React.ReactNode }) {
  const cls = "flex items-center gap-2 text-left";
  if (!onClick) return <span className={cls}>{children}</span>;
  return (
    <button type="button" onClick={onClick} title={`Open ${name}'s page`} data-testid="insights-session-member" className={cn(cls, "rounded-md -mx-1 px-1 py-0.5 hover:bg-muted/60 focus-visible:outline focus-visible:outline-2 focus-visible:outline-foreground [&_.member-name]:hover:underline")}>
      {children}
    </button>
  );
}

/** The gateway-metered cost of the session (the attribution figure on an older server). */
export function meteredCost(s: Pick<InsightsSession, "metered_cost_usd" | "attribution">): string | number {
  return s.metered_cost_usd ?? s.attribution.usage_cost_usd;
}

/** Metered tokens of every kind, summed. */
export function meteredTokens(s: InsightsSession): number {
  if (s.metered_input_tokens == null) return s.attribution.tokens;
  return s.metered_input_tokens + s.metered_output_tokens + s.metered_cache_read_tokens + s.metered_cache_creation_tokens;
}

/**
 * The tooltip on a session's cost: which figure is shown, how the metered
 * requests were joined to the session, and what the client reported beside it.
 */
export function attributionTitle(s: InsightsSession): string {
  const tier = linkQualityOf(s);
  const reported = `Client reported ${formatCurrency(s.reported_cost_usd)}.`;
  if (tier === "none") {
    return `${reported} No metered requests were found for this session, so the client-reported figure is shown.`;
  }
  const requests = s.metered_requests ?? s.attribution.requests;
  return `Metered by the gateway between ${formatDateTime(s.started_at)} and ${formatDateTime(s.last_seen_at)}: ${formatInt(requests)} requests, ${formatInt(meteredTokens(s))} tokens, ${formatCurrency(meteredCost(s))}. Requests were ${linkQualityExplanation(tier, s.attribution.overlapping)}. ${reported}`;
}
