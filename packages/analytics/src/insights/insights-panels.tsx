import { useState } from "react";
import { Panel } from "../components/states";
import { formatCurrency, formatInt, formatPercent, shortModelName } from "../lib/format";
import { BarList, Histogram } from "./bars";
import { formatActive, formatShare } from "./format";
import type { InsightsInsights, InsightsMemberStats, InsightsTeamStat } from "./types";

// Advanced-depth panels. Every list is one series in one hue; the figures on
// the right carry the values, the bar carries the first.

export function ByTeamPanel({ teams, loading, onTeamClick, depth }: { teams: InsightsTeamStat[] | undefined; loading?: boolean; onTeamClick?: (team: InsightsTeamStat) => void; depth: "simple" | "advanced" }) {
  const rows = (teams ?? []).map((t) => ({
    key: t.team_id == null ? "none" : String(t.team_id),
    label: t.team_name || "No team",
    hint: `${formatInt(t.members_with_telemetry)} ${t.members_with_telemetry === 1 ? "member" : "members"}`,
    value: t.active_seconds,
    figures: depth === "advanced" ? [formatActive(t.active_seconds), formatCurrency(t.attributed_cost_usd)] : [formatActive(t.active_seconds)],
    onClick: onTeamClick && t.team_id != null ? () => onTeamClick(t) : undefined,
  }));
  return (
    <Panel title="By team" description={depth === "advanced" ? "Active hours · metered cost · members with telemetry" : "Active hours · members with telemetry"} data-testid="insights-by-team">
      {loading && !teams ? <div className="h-28 animate-pulse rounded-md bg-muted" aria-hidden /> : <BarList rows={rows} columns={depth === "advanced" ? 2 : 1} />}
    </Panel>
  );
}

/** How many people By member lists before "Show all". */
const BY_MEMBER_ROWS = 10;

/**
 * Active time per person, most active first — By team's bars one level down.
 * It reads the People table's rows (no extra request); a row opens the person
 * in the side panel.
 */
export function ByMemberPanel({ members, loading, onMemberClick, depth }: { members: InsightsMemberStats[] | undefined; loading?: boolean; onMemberClick?: (member: InsightsMemberStats) => void; depth: "simple" | "advanced" }) {
  const [all, setAll] = useState(false);
  const ranked = [...(members ?? [])].sort((a, b) => b.active_seconds - a.active_seconds || a.user_id - b.user_id);
  const shown = all ? ranked : ranked.slice(0, BY_MEMBER_ROWS);
  const rows = shown.map((m) => ({
    key: String(m.user_id),
    label: m.name || m.email || `User ${m.user_id}`,
    hint: m.team_name || "No team",
    value: m.active_seconds,
    figures: depth === "advanced" ? [formatActive(m.active_seconds), formatCurrency(m.attributed_cost_usd)] : [formatActive(m.active_seconds)],
    onClick: onMemberClick ? () => onMemberClick(m) : undefined,
  }));
  return (
    <Panel title="By member" description={depth === "advanced" ? "Active hours · metered cost · most active first" : "Active hours · most active first"} data-testid="insights-by-member">
      {loading && !members ? (
        <div className="h-28 animate-pulse rounded-md bg-muted" aria-hidden />
      ) : (
        <>
          <BarList rows={rows} columns={depth === "advanced" ? 2 : 1} emptyText="Nobody sent telemetry in this range." />
          {ranked.length > BY_MEMBER_ROWS ? (
            <button type="button" onClick={() => setAll((v) => !v)} className="mt-2 text-xs font-medium text-primary hover:underline" data-testid="insights-by-member-toggle">
              {all ? "Show the top 10" : `Show all ${formatInt(ranked.length)}`}
            </button>
          ) : null}
        </>
      )}
    </Panel>
  );
}

export function SessionShapePanel({ insights, loading }: { insights: InsightsInsights | undefined; loading?: boolean }) {
  const short = insights?.length_distribution.find((b) => b.label === "<1m")?.sessions ?? 0;
  const total = insights?.length_distribution.reduce((a, b) => a + b.sessions, 0) ?? 0;
  return (
    <Panel title="Session shape" description="How long sessions run, and how much they ask" data-testid="insights-session-shape">
      {loading && !insights ? (
        <div className="h-52 animate-pulse rounded-md bg-muted" aria-hidden />
      ) : insights ? (
        <div className="space-y-4">
          <Histogram title="Sessions by active length" buckets={insights.length_distribution} />
          <Histogram title="Prompts per session" buckets={insights.prompts_distribution} />
          {total > 0 && <p className="text-[11px] text-muted-foreground">{formatInt(short)} of {formatInt(total)} sessions ran under a minute (launch-and-exit).</p>}
        </div>
      ) : null}
    </Panel>
  );
}

export function ModelsToolsPanel({ insights, loading }: { insights: InsightsInsights | undefined; loading?: boolean }) {
  const modelTotal = insights?.by_model.reduce((a, b) => a + b.count, 0) ?? 0;
  const toolTotal = insights?.by_tool.reduce((a, b) => a + b.count, 0) ?? 0;
  const r = insights?.reliability;
  const apiCalls = modelTotal;
  return (
    <Panel title="Models, tools & reliability" description="Share of API calls and tool calls · the client's own reports" data-testid="insights-models-tools">
      {loading && !insights ? (
        <div className="h-52 animate-pulse rounded-md bg-muted" aria-hidden />
      ) : insights ? (
        <div className="space-y-4">
          <div>
            <p className="text-[11px] font-medium uppercase tracking-wide text-muted-foreground">Models</p>
            <BarList className="mt-2" rows={insights.by_model.slice(0, 6).map((m) => ({ key: m.key, label: <span title={m.key}>{shortModelName(m.key, 22)}</span>, value: m.count, figures: [formatShare(m.count, modelTotal)] }))} emptyText="No API calls reported." />
          </div>
          <div>
            <p className="text-[11px] font-medium uppercase tracking-wide text-muted-foreground">Tool calls</p>
            <BarList className="mt-2" rows={insights.by_tool.slice(0, 6).map((t) => ({ key: t.key, label: t.key, value: t.count, figures: [formatShare(t.count, toolTotal)] }))} emptyText="No tool calls reported." />
          </div>
          {r ? (
            <div>
              <p className="text-[11px] font-medium uppercase tracking-wide text-muted-foreground">Reliability</p>
              <dl className="mt-2 grid grid-cols-[1fr_auto] gap-x-4 gap-y-1 text-xs" data-testid="insights-reliability">
                <dt>API errors</dt><dd className="text-right tabular-nums">{formatInt(r.api_errors)}{apiCalls > 0 ? <span className="ml-1 text-muted-foreground">· {formatPercent(r.api_errors / apiCalls, 1)}</span> : null}</dd>
                <dt>Retries exhausted</dt><dd className="text-right tabular-nums">{formatInt(r.retries_exhausted)}</dd>
                <dt>Refusals</dt><dd className="text-right tabular-nums">{formatInt(r.refusals)}</dd>
                <dt>Compactions</dt><dd className="text-right tabular-nums">{formatInt(r.compactions)}</dd>
                <dt>Sub-agents completed</dt><dd className="text-right tabular-nums">{formatInt(r.subagents_completed)}</dd>
                <dt>Skills activated</dt><dd className="text-right tabular-nums">{formatInt(r.skill_activations)}</dd>
              </dl>
            </div>
          ) : null}
        </div>
      ) : null}
    </Panel>
  );
}
