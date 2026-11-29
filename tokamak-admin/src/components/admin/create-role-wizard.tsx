// Guided "Create custom role" flow — a thinner companion to RoleEditor.
// Walks the admin through scope → identity → permissions in three steps so
// the model (role-as-template, scope-as-where, permission-as-what) becomes
// the structure of the screen. Saving creates the role only; assignment is
// a separate step on the Assignments tab.

import { useEffect, useMemo, useState } from "react";
import { ChevronLeft, ChevronRight, Loader2, Search } from "lucide-react";

import { Button, Checkbox } from "@tokamak/ui";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@tokamak/ui";
import { Input } from "@tokamak/ui";
import { Textarea } from "@tokamak/ui";
import { toast } from "@tokamak/ui";

import {
  rbacService,
  type RBACPermission,
  type RBACRole,
  type ScopeKind,
} from "@/services/rbac-service";
import { useAuth } from "@/stores/auth-store";
import { cn } from "@/lib/utils";

import { RBAC_COPY } from "./rbac-copy";
import {
  findRoleNameCollision,
  groupBy,
  roleCollisionMessage,
} from "./rbac-helpers";
import { ErrorBanner, Field } from "./rbac-shared";
import { ScopeSelect } from "./scope-select";

interface CreateRoleWizardProps {
  roles: RBACRole[];
  permissions: RBACPermission[];
  defaultOrganizationID: number | null;
  defaultScope?: ScopeKind;
  onClose: () => void;
  onSaved: () => void | Promise<void>;
}

type Step = 1 | 2 | 3;

export function CreateRoleWizard({
  roles: _roles,
  permissions,
  defaultOrganizationID,
  defaultScope,
  onClose,
  onSaved,
}: CreateRoleWizardProps) {
  const callerOrganizationID = useAuth((state) => state.user?.organization_id);
  const [step, setStep] = useState<Step>(1);
  const [scope, setScope] = useState<ScopeKind>(defaultScope ?? "org");
  const [name, setName] = useState("");
  const [display, setDisplay] = useState("");
  const [description, setDescription] = useState("");
  const [selected, setSelected] = useState<Set<number>>(() => new Set());
  const [permSearch, setPermSearch] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);

  const resolvedOrgID =
    defaultOrganizationID ?? callerOrganizationID ?? undefined;

  const trimmedName = name.trim();
  const trimmedDisplay = display.trim();

  const groupedPerms = useMemo(() => {
    const filtered = permissions.filter((p) => p.ScopeKind === scope);
    const q = permSearch.trim().toLowerCase();
    const matched = q
      ? filtered.filter(
          (p) =>
            p.Name.toLowerCase().includes(q) ||
            p.Description.toLowerCase().includes(q),
        )
      : filtered;
    return groupBy(matched, (p) => p.Resource);
  }, [permissions, scope, permSearch]);

  // Reset selection when scope changes so a permission from the prior scope
  // doesn't sneak through (createRole validates permission scopes server-side
  // anyway, but resetting keeps the picker honest).
  useEffect(() => {
    setSelected(new Set());
  }, [scope]);

  const togglePerm = (id: number) => {
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  };

  const canAdvance =
    step === 1
      ? true
      : step === 2
        ? trimmedName.length >= 2 && trimmedDisplay.length >= 1
        : true;

  const submit = async () => {
    setError(null);
    setSaving(true);
    try {
      if (!trimmedName) throw new Error("Machine name is required");
      if (!trimmedDisplay) throw new Error("Display name is required");
      const collision = await findRoleNameCollision(
        scope,
        resolvedOrgID,
        trimmedName,
      );
      if (collision) {
        throw new Error(roleCollisionMessage(collision, trimmedName));
      }
      await rbacService.createRole({
        name: trimmedName,
        display_name: trimmedDisplay,
        description: description.trim() || undefined,
        scope_kind: scope,
        organization_id: resolvedOrgID,
        permission_ids: Array.from(selected),
      });
      toast.success(RBAC_COPY.wizard.finishToast);
      await onSaved();
    } catch (e) {
      setError(e instanceof Error ? e.message : "Failed to create role");
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
    >
      <DialogContent className="max-w-2xl">
        <DialogHeader>
          <DialogTitle>{RBAC_COPY.wizard.title}</DialogTitle>
          <DialogDescription>{RBAC_COPY.wizard.description}</DialogDescription>
        </DialogHeader>

        <StepIndicator step={step} />

        {error && <ErrorBanner message={error} />}

        {step === 1 && (
          <div className="space-y-3 py-2">
            <p className="text-xs text-muted-foreground">
              Roles live at exactly one scope. Pick where this role applies —
              the same role can later be granted to multiple people on
              different instances of that scope.
            </p>
            <Field label="Scope">
              <ScopeSelect
                value={scope}
                onValueChange={setScope}
                excludePlatform
              />
            </Field>
          </div>
        )}

        {step === 2 && (
          <div className="grid gap-3 py-2 sm:grid-cols-2">
            <Field
              label="Machine name"
              hint="Lowercase, no spaces. Used in code and APIs."
            >
              <Input
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="qa_reviewer"
                autoFocus
              />
            </Field>
            <Field
              label="Display name"
              hint="Shown to humans in the admin UI."
            >
              <Input
                value={display}
                onChange={(e) => setDisplay(e.target.value)}
                placeholder="QA Reviewer"
              />
            </Field>
            <Field label="Description" className="sm:col-span-2">
              <Textarea
                value={description}
                onChange={(e) => setDescription(e.target.value)}
                placeholder="What this role is for, and who it's typically given to."
                rows={3}
              />
            </Field>
          </div>
        )}

        {step === 3 && (
          <div className="space-y-3 py-2">
            <div className="flex items-center justify-between gap-3">
              <div className="text-xs text-muted-foreground">
                {selected.size}{" "}
                {selected.size === 1 ? "permission" : "permissions"} selected
              </div>
              <div className="relative w-64">
                <Search className="pointer-events-none absolute left-2 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
                <Input
                  value={permSearch}
                  onChange={(e) => setPermSearch(e.target.value)}
                  placeholder="Search permissions"
                  className="pl-7 text-xs"
                />
              </div>
            </div>
            <div className="max-h-[420px] space-y-3 overflow-y-auto rounded-md border bg-muted/10 p-3">
              {groupedPerms.size === 0 ? (
                <p className="py-6 text-center text-xs text-muted-foreground">
                  No permissions defined for this scope yet.
                </p>
              ) : (
                [...groupedPerms.entries()]
                  .sort(([a], [b]) => a.localeCompare(b))
                  .map(([resource, list]) => (
                    <div key={resource}>
                      <div className="mb-1.5 text-[10px] font-semibold uppercase tracking-wide text-muted-foreground">
                        {resource}
                      </div>
                      <div className="grid gap-1 sm:grid-cols-2">
                        {list.map((p) => {
                          const checked = selected.has(p.ID);
                          return (
                            <label
                              key={p.ID}
                              className={cn(
                                "flex cursor-pointer items-start gap-2 rounded border px-2.5 py-1.5 text-left transition-colors",
                                checked
                                  ? "border-primary/50 bg-primary/[0.06]"
                                  : "border-border/60 bg-background hover:border-primary/40 hover:bg-accent/40",
                              )}
                            >
                              <Checkbox
                                checked={checked}
                                onCheckedChange={() => togglePerm(p.ID)}
                                className="mt-0.5"
                              />
                              <span className="min-w-0 flex-1">
                                <code className="block truncate font-mono text-[11px]">
                                  {p.Action}
                                </code>
                                {p.Description && (
                                  <p className="mt-0.5 text-[10px] text-muted-foreground">
                                    {p.Description}
                                  </p>
                                )}
                              </span>
                            </label>
                          );
                        })}
                      </div>
                    </div>
                  ))
              )}
            </div>
          </div>
        )}

        <DialogFooter className="flex items-center justify-between gap-2 sm:justify-between">
          <Button
            variant="ghost"
            size="sm"
            onClick={() => setStep((s) => (s > 1 ? ((s - 1) as Step) : s))}
            disabled={step === 1 || saving}
          >
            <ChevronLeft className="mr-1 size-4" />
            {RBAC_COPY.wizard.back}
          </Button>
          {step < 3 ? (
            <Button
              size="sm"
              onClick={() => setStep((s) => ((s + 1) as Step))}
              disabled={!canAdvance}
            >
              {RBAC_COPY.wizard.next}
              <ChevronRight className="ml-1 size-4" />
            </Button>
          ) : (
            <Button size="sm" onClick={submit} disabled={saving || !canAdvance}>
              {saving && <Loader2 className="mr-1 size-4 animate-spin" />}
              {RBAC_COPY.wizard.finish}
            </Button>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function StepIndicator({ step }: { step: Step }) {
  const steps: { n: Step; label: string }[] = [
    { n: 1, label: RBAC_COPY.wizard.step1 },
    { n: 2, label: RBAC_COPY.wizard.step2 },
    { n: 3, label: RBAC_COPY.wizard.step3 },
  ];
  return (
    <div className="flex items-center gap-2 text-xs">
      {steps.map((s, idx) => (
        <div key={s.n} className="flex items-center gap-2">
          <span
            className={cn(
              "inline-flex size-6 items-center justify-center rounded-full border text-[11px] font-semibold",
              step === s.n
                ? "border-primary bg-primary text-primary-foreground"
                : step > s.n
                  ? "border-primary/40 bg-primary/10 text-primary"
                  : "border-border bg-muted/30 text-muted-foreground",
            )}
          >
            {s.n}
          </span>
          <span
            className={cn(
              "font-medium",
              step === s.n ? "text-foreground" : "text-muted-foreground",
            )}
          >
            {s.label}
          </span>
          {idx < steps.length - 1 && (
            <span className="mx-1 h-px w-6 bg-border" />
          )}
        </div>
      ))}
    </div>
  );
}
