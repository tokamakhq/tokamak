import { cn } from "../lib/cn";
import type { BreakdownRow } from "../types";

/** True when a member row's principal is one of the organization's agents. */
export function isAgentRow(row: Pick<BreakdownRow, "principal_kind"> | undefined): boolean {
  return row?.principal_kind === "agent";
}

/**
 * Marks an organization's agent (a service account) wherever members are
 * listed, so its usage never reads as a person's.
 */
export function AgentBadge({ className }: { className?: string }) {
  return (
    <span
      data-testid="agent-badge"
      title="An agent of this organization: a service account that calls with its own keys, not a person."
      className={cn("inline-flex shrink-0 items-center rounded border border-border px-1.5 py-0.5 text-[10px] font-medium text-muted-foreground", className)}
    >
      Agent
    </span>
  );
}
