import { useCallback, useEffect, useMemo, useState } from "react";
import { Gauge } from "lucide-react";
import { PageHeader, toast } from "@tokamak/ui";
import {
  UsageLimitClampError,
  type UsageLimitScopedService,
} from "@/services/usage-limits-service";
import { usageLimitService } from "@/services/admin-service";
import { userManagementService } from "@/services/admin-service";
import { clampViolationMessage } from "./policy-form-schema";
import { PolicyForm } from "./policy-form";
import { PolicyTable } from "./policy-table";
import { WindowsPanel } from "./windows-panel";
import {
  positiveIntegerString,
  userTargetOption,
  type ScopeLabelMap,
  type ScopeTargetLoader,
} from "./shared";

// Shared composition for the three usage-limit management surfaces. The
// service decides which API the CRUD goes through; the loader decides what
// the scope-target picker can see.

type UsageLimitsWorkspaceProps = {
  title: string;
  description: string;
  service: UsageLimitScopedService;
  loadScopeTargets: ScopeTargetLoader;
  initialScope?: { kind: UsageLimitScopeKind; id?: string };
  /** Hide the page chrome when embedded inside another dashboard. */
  embedded?: boolean;
};

export function UsageLimitsWorkspace({
  title,
  description,
  service,
  loadScopeTargets,
  initialScope,
  embedded,
}: UsageLimitsWorkspaceProps) {
  const [policies, setPolicies] = useState<UsageLimitPolicy[]>([]);
  const [status, setStatus] = useState<UsageLimitStatus | null>(null);
  const [scopeLabels, setScopeLabels] = useState<ScopeLabelMap>(
    () => new Map(),
  );
  const [isLoading, setIsLoading] = useState(true);
  const [mutatingPolicyID, setMutatingPolicyID] = useState<number | null>(null);

  const statusByPolicyID = useMemo(() => {
    const map = new Map<number, UsageLimitDecision>();
    for (const decision of status?.decisions ?? []) {
      map.set(decision.policy.id, decision);
    }
    return map;
  }, [status]);

  const [reloadKey, setReloadKey] = useState(0);
  const refresh = useCallback(() => setReloadKey((key) => key + 1), []);

  useEffect(() => {
    let cancelled = false;

    async function loadData() {
      setIsLoading(true);
      try {
        const [policyData, statusData] = await Promise.all([
          service.listPolicies(),
          // The caller's own live windows — matches policies that apply to
          // the caller, used for reset buttons and the windows panel.
          usageLimitService.getCurrentStatus().catch(() => null),
        ]);
        if (cancelled) return;
        setPolicies(policyData);
        setStatus(statusData);
      } catch (error) {
        if (cancelled) return;
        toast.error(
          error instanceof Error ? error.message : "Failed to load limits",
        );
      } finally {
        if (!cancelled) setIsLoading(false);
      }
    }

    loadData();
    return () => {
      cancelled = true;
    };
  }, [service, reloadKey]);

  // Resolve display labels for the policies' scope targets via the same
  // loader the picker uses (plus a user-id lookup for user scopes).
  useEffect(() => {
    const idsByScope: Record<
      Exclude<UsageLimitScopeKind, "platform">,
      Set<string>
    > = {
      organization: new Set(),
      team: new Set(),
      user: new Set(),
    };
    for (const policy of policies) {
      if (policy.scope_kind === "platform") continue;
      const id = positiveIntegerString(policy.scope_id);
      if (id) idsByScope[policy.scope_kind].add(id);
    }

    let cancelled = false;
    async function loadLabels() {
      const next: ScopeLabelMap = new Map();
      await Promise.all([
        ...(["organization"] as const).map(async (scopeKind) => {
          if (idsByScope[scopeKind].size === 0) return;
          try {
            const options = await loadScopeTargets(scopeKind, "");
            for (const option of options) {
              if (idsByScope[scopeKind].has(option.value)) {
                next.set(`${scopeKind}:${option.value}`, option.label);
              }
            }
          } catch {
            // Keep numeric fallback labels when metadata is unavailable.
          }
        }),
        (async () => {
          if (idsByScope.user.size === 0) return;
          try {
            const res = await userManagementService.listUsers({
              ids: Array.from(idsByScope.user, Number),
            });
            for (const user of res.data ?? []) {
              const option = userTargetOption(user);
              if (option) next.set(`user:${option.value}`, option.label);
            }
          } catch {
            // Scoped admins may not have the platform user API; fall back
            // to the picker loader for labels.
            try {
              const options = await loadScopeTargets("user", "");
              for (const option of options) {
                if (idsByScope.user.has(option.value)) {
                  next.set(`user:${option.value}`, option.label);
                }
              }
            } catch {
              // Numeric fallback labels.
            }
          }
        })(),
      ]);
      if (!cancelled) setScopeLabels(next);
    }
    loadLabels();
    return () => {
      cancelled = true;
    };
  }, [policies, loadScopeTargets]);

  async function updatePolicy(
    id: number,
    payload: Partial<UsageLimitPolicyPayload>,
  ) {
    setMutatingPolicyID(id);
    try {
      const result = await service.updatePolicy(id, payload);
      const exceeding = result.warnings?.children_exceeding?.length ?? 0;
      if (exceeding > 0) {
        toast.warning(
          `Updated — ${exceeding} child ${
            exceeding === 1 ? "policy" : "policies"
          } now exceed this limit and are capped by it`,
        );
      }
      refresh();
    } catch (error) {
      if (error instanceof UsageLimitClampError) {
        toast.error(clampViolationMessage(error.violations[0]));
      } else {
        toast.error(
          error instanceof Error ? error.message : "Failed to update limit",
        );
      }
    } finally {
      setMutatingPolicyID(null);
    }
  }

  async function deletePolicy(id: number) {
    setMutatingPolicyID(id);
    try {
      await service.deletePolicy(id);
      toast.success("Usage limit deleted");
      refresh();
    } catch (error) {
      toast.error(
        error instanceof Error ? error.message : "Failed to delete limit",
      );
    } finally {
      setMutatingPolicyID(null);
    }
  }

  async function resetWindow(windowID: number) {
    setMutatingPolicyID(windowID);
    try {
      await service.resetWindow(windowID);
      toast.success("Window reset");
      refresh();
    } catch (error) {
      toast.error(
        error instanceof Error ? error.message : "Failed to reset window",
      );
    } finally {
      setMutatingPolicyID(null);
    }
  }

  return (
    <div className="w-full space-y-6">
      {!embedded && (
        <PageHeader
          as="h1"
          icon={<Gauge />}
          title={title}
          description={description}
        />
      )}

      <div className="grid grid-cols-1 lg:grid-cols-[minmax(320px,420px)_1fr] gap-6">
        <PolicyForm
          service={service}
          loadScopeTargets={loadScopeTargets}
          scopeLabels={scopeLabels}
          onSaved={refresh}
          initialScope={initialScope}
        />

        <div className="space-y-6 min-w-0">
          <WindowsPanel
            status={status}
            scopeLabels={scopeLabels}
            isLoading={isLoading}
            onRefresh={refresh}
          />
          <PolicyTable
            policies={policies}
            statusByPolicyID={statusByPolicyID}
            scopeLabels={scopeLabels}
            isLoading={isLoading}
            mutatingPolicyID={mutatingPolicyID}
            onUpdate={updatePolicy}
            onDelete={deletePolicy}
            onResetWindow={resetWindow}
          />
        </div>
      </div>
    </div>
  );
}
