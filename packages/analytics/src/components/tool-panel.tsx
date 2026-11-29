import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@tokamak/ui";
import type { ToolReport } from "../types";
import {
  formatCurrency,
  formatDuration,
  formatInt,
  formatPercent,
} from "../lib/format";
import { EmptyState, ErrorBanner, Panel, TableSkeleton } from "./states";
import { KpiGrid, KpiTile } from "./kpi-tiles";

const CLIENTS: Record<string, string> = {
  "claude-code": "Claude Code",
  "codex-cli": "Codex CLI",
  "codex-app": "Codex App",
  "claude-cowork": "Claude Cowork",
  opencode: "OpenCode",
  "deepseek-harness": "DeepSeek Harness",
  copilot: "Copilot CLI",
  droid: "Droid",
  "oh-my-pi": "Oh My Pi",
  pi: "Pi",
  "jan-agent": "Jan Agent",
  unknown: "Unknown",
};
export function clientLabel(client: string): string {
  return CLIENTS[client] ?? "Unknown";
}
export function coverage(known: number, total: number): number | null {
  return total > 0 ? known / total : null;
}

export function ToolPanel({
  report,
  loading,
  error,
  onRetry,
}: {
  report?: ToolReport;
  loading?: boolean;
  error?: Error | null;
  onRetry?: () => void;
}) {
  if (error)
    return (
      <ErrorBanner message="Could not load tool insights." onRetry={onRetry} />
    );
  if (loading || !report) return <TableSkeleton rows={5} />;
  const totals = report.totals;
  return (
    <div className="space-y-4" data-testid="tool-panel">
      <KpiGrid>
        <KpiTile
          label="Routed requests"
          value={formatInt(totals.requests)}
          hint="Server-recorded inference"
        />
        <KpiTile
          label="Tool attribution"
          value={formatPercent(report.attribution_coverage)}
          hint="Known tool requests / all requests"
        />
        <KpiTile
          label="Active owners"
          value={formatInt(totals.active_owners)}
          hint="Credential owners; shared keys can represent several people"
        />
        <KpiTile
          label="Usage cost"
          value={formatCurrency(totals.usage_cost_usd)}
          hint="Usage charges; wallet debits are separate"
        />
        <KpiTile
          label="Usage coverage"
          value={formatPercent(coverage(totals.known_usage, totals.requests))}
          hint="Requests with reported token usage"
        />
        <KpiTile
          label="Status coverage"
          value={formatPercent(coverage(totals.known_status, totals.requests))}
          hint="Requests with a recorded status or error"
        />
      </KpiGrid>
      <Panel
        title="Tool adoption and consumption"
        description="Shares use the same scope and time window, including unknown attribution. Owners may use several tools, so owner shares can overlap."
      >
        {report.tools.length === 0 ? (
          <EmptyState title="No routed tool usage in this window" />
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                {[
                  "Tool",
                  "Requests / share",
                  "Owners / share",
                  "Active keys",
                  "Requests/min",
                  "Tokens / share",
                  "Usage cost / share",
                  "Cost/request",
                  "Settled usage",
                  "Errors / coverage",
                  "Throttled",
                  "Mean / p95 latency",
                ].map((label) => (
                  <TableHead key={label}>{label}</TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {report.tools.map((row) => (
                <TableRow key={row.client}>
                  <TableCell className="font-medium">
                    {clientLabel(row.client)}
                  </TableCell>
                  <TableCell>
                    {formatInt(row.requests)} /{" "}
                    {formatPercent(row.request_share)}
                  </TableCell>
                  <TableCell>
                    {formatInt(row.active_owners)} /{" "}
                    {formatPercent(row.owner_adoption)}
                  </TableCell>
                  <TableCell>{formatInt(row.active_keys)}</TableCell>
                  <TableCell>
                    {row.requests_per_minute.toLocaleString(undefined, {
                      maximumFractionDigits: 3,
                    })}
                  </TableCell>
                  <TableCell>
                    {formatInt(row.tokens)} / {formatPercent(row.token_share)}
                  </TableCell>
                  <TableCell title={row.usage_cost_usd}>
                    {formatCurrency(row.usage_cost_usd)} /{" "}
                    {formatPercent(row.cost_share)}
                  </TableCell>
                  <TableCell title={row.cost_per_request ?? undefined}>
                    {row.cost_per_request == null
                      ? "—"
                      : formatCurrency(row.cost_per_request)}
                  </TableCell>
                  <TableCell title={row.settled_usage_cost_usd}>
                    {formatCurrency(row.settled_usage_cost_usd)}
                  </TableCell>
                  <TableCell>
                    {formatPercent(row.error_rate)} /{" "}
                    {formatPercent(coverage(row.known_status, row.requests))}
                  </TableCell>
                  <TableCell>{formatInt(row.throttled)}</TableCell>
                  <TableCell>
                    {formatDuration(row.mean_latency_ms)} /{" "}
                    {formatDuration(row.p95_latency_ms)}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </Panel>
      <Panel
        title="Reported client activity"
        description="Supplemental, potentially sampled activity. Counts do not increase metered tokens, costs or limits. Metric samples are not summed cumulative counters."
      >
        {!report.telemetry_available ? (
          <EmptyState
            title="Activity unavailable for this filter"
            description="Client telemetry carries neither the routed provider nor request tags. Clear the provider or tag filter to view activity."
          />
        ) : report.activity.length === 0 ? (
          <EmptyState
            title="No client activity received"
            description="This can mean unsupported or disabled telemetry, sampling, or export failure. It does not establish zero tool use."
          />
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                {[
                  "Tool",
                  "Logs",
                  "Metric samples",
                  "Spans",
                  "Reported tool executions",
                  "Failed executions",
                ].map((label) => (
                  <TableHead key={label}>{label}</TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {report.activity.map((row) => (
                <TableRow key={row.client}>
                  <TableCell>{clientLabel(row.client)}</TableCell>
                  <TableCell>{formatInt(row.logs)}</TableCell>
                  <TableCell>{formatInt(row.metric_samples)}</TableCell>
                  <TableCell>{formatInt(row.spans)}</TableCell>
                  <TableCell>
                    {formatInt(row.reported_tool_executions)}
                  </TableCell>
                  <TableCell>{formatInt(row.failed_tool_executions)}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </Panel>
      <Panel
        title="Governance and interpretation"
        description="Use these observations alongside existing organization, team, user and API-key limits and credit controls."
      >
        <ul className="list-disc space-y-2 pl-4 text-sm text-muted-foreground">
          {report.warnings.map((warning) => (
            <li key={warning}>{warning}</li>
          ))}
        </ul>
        <p className="mt-3 text-sm text-muted-foreground">
          Request volume is consumption, not productivity or installed-seat
          adoption. Review unknown attribution and coverage before comparing
          tools. Local shell, filesystem and MCP permissions remain controlled
          by the client.
        </p>
      </Panel>
    </div>
  );
}
