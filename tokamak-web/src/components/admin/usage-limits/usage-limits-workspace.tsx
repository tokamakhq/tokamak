import { useEffect, useRef, useState } from "react";
import { useLocation, useNavigate } from "@tanstack/react-router";
import { Gauge, Plus, RefreshCw } from "lucide-react";
import {
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  PageHeader,
  toast,
} from "@tokamak/ui";
import {
  type BudgetWorkspace,
  type UsageLimitScopedService,
} from "@/services/usage-limits-service";
import { usageLimitService } from "@/services/admin-service";
import { useByokAccess } from "@/components/providers/byok-hooks";
import { byokService, type BudgetSplit } from "@/services/byok-service";
import { PolicyForm } from "./policy-form";
import { BudgetTable } from "./budget-table";
import { BudgetTimeZoneControl } from "./budget-time-zone";
import {
  filterLabel,
  formatPeriod,
  limitLabel,
  policyScope,
  type ScopeLabelMap,
  targetLabels,
  type ScopeTargetLoader,
} from "./shared";

type Props = {
  title: string;
  description: string;
  service: UsageLimitScopedService;
  loadScopeTargets: ScopeTargetLoader;
  initialScope?: { kind: UsageLimitScopeKind; id?: string };
  embedded?: boolean;
};
type Action = { kind: "delete" | "reset"; id: number; name: string };
export function UsageLimitsWorkspace({
  title,
  description,
  service,
  loadScopeTargets,
  initialScope,
  embedded,
}: Props) {
  const [data, setData] = useState<BudgetWorkspace | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [revision, setRevision] = useState(0);
  const location = useLocation();
  const navigate = useNavigate();
  const [localEditor, setEditor] = useState<UsageLimitPolicy | "new" | null>(
    null,
  );
  const editor = localEditor ?? (location.hash === "set-budget" ? "new" : null);
  const [action, setAction] = useState<Action | null>(null);
  // Bring your own key: how much of each shared budget's usage the
  // organization's own keys served (mock 11). Only for an organization's budgets.
  const byok = useByokAccess();
  const [splits, setSplits] = useState<Map<number, BudgetSplit>>(new Map());
  const [pending, setPending] = useState(false);
  const [actionError, setActionError] = useState<string | null>(null);
  const alive = useRef(true);
  const pendingRef = useRef(false);
  const createButton = useRef<HTMLButtonElement>(null);
  const editorContainer = useRef<HTMLDivElement>(null);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);
  useEffect(() => {
    if (editor)
      editorContainer.current
        ?.querySelector<
          HTMLButtonElement | HTMLInputElement | HTMLSelectElement
        >("select, input, button")
        ?.focus();
  }, [editor]);
  useEffect(() => {
    let cancelled = false;
    async function load() {
      setLoading(true);
      setError(null);
      try {
        let workspace: BudgetWorkspace;
        if (service.getWorkspace) workspace = await service.getWorkspace();
        else {
          const [policies, status] = await Promise.all([
            service.listPolicies(),
            usageLimitService.getCurrentStatus(),
          ]);
          workspace = {
            organization_id: 0,
            policies,
            targets: [],
            windows: (status.decisions ?? [])
              .filter((d) => d.window.id > 0)
              .map((d) => d.window),
            inherited: [],
          };
        }
        if (!cancelled) setData(workspace);
      } catch (e) {
        if (!cancelled)
          setError(
            e instanceof Error ? e.message : "Budgets could not be loaded",
          );
      } finally {
        if (!cancelled) setLoading(false);
      }
    }
    void load();
    return () => {
      cancelled = true;
    };
  }, [service, revision]);
  const labels: ScopeLabelMap = targetLabels(data?.targets ?? []);
  function closeEditor() {
    setEditor(null);
    if (location.hash === "set-budget")
      void navigate({ hash: "", replace: true });
    window.setTimeout(() => createButton.current?.focus(), 0);
  }
  function saved() {
    closeEditor();
    setRevision((v) => v + 1);
  }
  async function confirmAction() {
    if (!action || pendingRef.current) return;
    pendingRef.current = true;
    setPending(true);
    setActionError(null);
    try {
      if (action.kind === "delete") await service.deletePolicy(action.id);
      else await service.resetWindow(action.id);
      if (!alive.current) return;
      toast.success(
        action.kind === "delete" ? "Budget deleted" : "Budget window reset",
      );
      setAction(null);
      setRevision((v) => v + 1);
    } catch (e) {
      if (alive.current)
        setActionError(
          e instanceof Error ? e.message : "Change failed. Try again.",
        );
    } finally {
      pendingRef.current = false;
      if (alive.current) setPending(false);
    }
  }
  const orgName = data?.targets.find(
    (t) => t.scope_kind === "organization" && t.id === data.organization_id,
  )?.name;
  useEffect(() => {
    if (!orgName || !byok.enabled) return;
    let cancelled = false;
    byokService
      .budgetUsage()
      .then((rows) => {
        if (!cancelled) setSplits(new Map(rows.map((r) => [r.policy_id, r])));
      })
      .catch(() => undefined); // the split is an annotation; the budget still shows
    return () => {
      cancelled = true;
    };
  }, [orgName, byok.enabled, revision]);
  return (
    <div className="min-w-0 space-y-5">
      {!embedded && (
        <PageHeader
          as="h1"
          icon={<Gauge />}
          title={title}
          description={description}
        />
      )}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="space-y-1">
          <p className="text-sm text-muted-foreground">
            {orgName ? `Budgets in ${orgName}` : "Usage budgets"}
          </p>
          {data && service.setBudgetTimeZone && (
            <BudgetTimeZoneControl
              zone={data.budget_time_zone || "UTC"}
              save={service.setBudgetTimeZone}
              onSaved={() => setRevision((v) => v + 1)}
            />
          )}
        </div>
        <div className="flex flex-wrap gap-2">
          <Button
            type="button"
            variant="outline"
            disabled={loading}
            onClick={() => setRevision((v) => v + 1)}
          >
            <RefreshCw aria-hidden="true" />
            Refresh
          </Button>
          <Button
            ref={createButton}
            type="button"
            disabled={editor !== null}
            onClick={() => setEditor("new")}
          >
            <Plus aria-hidden="true" />
            Set budget
          </Button>
        </div>
      </div>
      {error && (
        <div role="alert" className="rounded-md border border-destructive p-4">
          <p>{error}</p>
          <Button variant="outline" onClick={() => setRevision((v) => v + 1)}>
            Retry loading budgets
          </Button>
        </div>
      )}
      {editor && (
        <div ref={editorContainer}>
          <PolicyForm
            key={editor === "new" ? "new" : editor.id}
            service={service}
            loadScopeTargets={loadScopeTargets}
            scopeLabels={labels}
            initialScope={initialScope}
            initialPolicy={editor === "new" ? undefined : editor}
            defaultTimeZone={data?.budget_time_zone}
            onSaved={saved}
            onCancel={closeEditor}
          />
        </div>
      )}
      {loading && !data && <p role="status">Loading budgets…</p>}
      {!error && data && (
        <>
          {data.policies.length === 0 ? (
            <section className="rounded-lg border p-6">
              <h2 className="font-semibold">No budget configured here</h2>
              <p className="mt-2 text-sm text-muted-foreground">
                Set a shared organization budget, a team budget or a member
                budget. Inherited limits and available credit still apply.
              </p>
            </section>
          ) : (
            <BudgetTable
              data={data}
              labels={labels}
              splits={splits}
              editing={editor !== null}
              onEdit={(policy) => setEditor(policy)}
              onReset={(windowId, name) => {
                setActionError(null);
                setAction({ kind: "reset", id: windowId, name });
              }}
              onDelete={(policy, name) => {
                setActionError(null);
                setAction({ kind: "delete", id: policy.id, name });
              }}
            />
          )}
          <section className="space-y-3 rounded-lg border p-4">
            <h2 className="font-semibold">Inherited constraints</h2>
            <p className="text-sm text-muted-foreground">
              Every matching policy applies. Track-only budgets count and alert
              but do not block; blocking budgets and credit admission remain
              independent. A request to a model outside a budget's model set
              is not counted there.
            </p>
            {data.inherited.length === 0 ? (
              <p className="text-sm">
                No inherited platform or global member policies are enabled.
              </p>
            ) : (
              data.inherited.map((p) => (
                <p key={p.id} className="break-words text-sm">
                  {policyScope(p, labels)}: {limitLabel(p)} per{" "}
                  {formatPeriod(p)} ·{" "}
                  {p.enforcement_mode === "block"
                    ? "Stops requests"
                    : "Track only"}{" "}
                  · {filterLabel(p)}. Managed by the platform.
                </p>
              ))
            )}
          </section>
        </>
      )}
      <Dialog
        open={action !== null}
        onOpenChange={(open) => {
          if (!open && !pending) setAction(null);
        }}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>
              {action?.kind === "delete"
                ? "Delete budget"
                : "Reset budget window"}
            </DialogTitle>
            <DialogDescription>
              {action?.name}.{" "}
              {action?.kind === "delete"
                ? "This removes this policy and its usage-limit history. Other policies still apply."
                : "This ends the current period and releases its budget reservations; for a rolling budget, every day in its range. The next matching request opens a fresh allowance; a calendar budget still ends at its next boundary."}{" "}
              Neither action adds credit or changes wallet charges.
            </DialogDescription>
          </DialogHeader>
          {actionError && (
            <p role="alert" className="text-sm text-destructive">
              {actionError}
            </p>
          )}
          <DialogFooter>
            <Button
              variant="outline"
              disabled={pending}
              onClick={() => setAction(null)}
            >
              Cancel
            </Button>
            <Button disabled={pending} onClick={() => void confirmAction()}>
              {pending
                ? "Saving…"
                : action?.kind === "delete"
                  ? "Delete budget"
                  : "Reset window"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
