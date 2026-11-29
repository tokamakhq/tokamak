import { useMemo } from "react";
import { organizationBudgetService } from "@/services/usage-limits-service";
import { agentService } from "@/services/agent-service";
import { useOrganizationStore } from "@/stores/organization-store";
import { useAuth } from "@/stores/auth-store";
import { UsageLimitsWorkspace } from "./usage-limits-workspace";
import { makeScopeTargetOption, type ScopeTargetLoader } from "./shared";

export function OrgUsageLimits({ embedded }: { embedded?: boolean }) {
  const organizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const userId = useAuth((s) => s.user?.id);
  if (!organizationId)
    return <p>Select an organization to manage its budgets.</p>;
  return (
    <OrganizationBudgets
      key={`${userId}:${organizationId}`}
      organizationId={organizationId}
      embedded={embedded}
    />
  );
}
function OrganizationBudgets({
  organizationId,
  embedded,
}: {
  organizationId: number;
  embedded?: boolean;
}) {
  const service = useMemo(
    () => organizationBudgetService(organizationId),
    [organizationId],
  );
  const loadScopeTargets = useMemo<ScopeTargetLoader>(
    () => async (kind, query) => {
      if (kind === "agent") {
        // Agents have no membership row in core, so the workspace only names
        // the ones already budgeted; the full list comes from auth. A budget
        // targets the agent's backing principal.
        const list = await agentService.list();
        if (list.organization_id !== organizationId)
          throw new Error("Organization changed. Reload budgets.");
        return list.agents
          .filter((a) => a.name.toLowerCase().includes(query.toLowerCase()))
          .flatMap((a) => {
            const option = makeScopeTargetOption(a.principal_user_id, a.name);
            return option ? [option] : [];
          });
      }
      const data = await service.getWorkspace!();
      return data.targets
        .filter(
          (t) =>
            t.scope_kind === kind &&
            t.name.toLowerCase().includes(query.toLowerCase()),
        )
        .flatMap((t) => {
          const option = makeScopeTargetOption(t.id, t.name);
          return option ? [option] : [];
        });
    },
    [service, organizationId],
  );
  return (
    <UsageLimitsWorkspace
      title="Budgets"
      description="Control usage for this organization, its teams, members and agents. Budgets do not purchase credit."
      service={service}
      loadScopeTargets={loadScopeTargets}
      initialScope={{ kind: "organization", id: String(organizationId) }}
      embedded={embedded}
    />
  );
}
