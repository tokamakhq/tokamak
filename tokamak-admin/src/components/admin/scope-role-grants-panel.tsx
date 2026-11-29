import { useEffect, useMemo, useState } from "react";
import { Loader2, Plus, Trash2 } from "lucide-react";
import { Badge } from "@tokamak/ui";
import { Button } from "@tokamak/ui";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@tokamak/ui";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@tokamak/ui";
import { Input } from "@tokamak/ui";
import { toast } from "@tokamak/ui";
import {
  rbacService,
  type RBACRole,
  type RBACScopeRoleGrant,
  type ScopeKind,
} from "@/services/rbac-service";
import { SCOPE_LABEL } from "./rbac-helpers";
import { ROLE_MODEL_FROZEN, ROLE_MODEL_FROZEN_NOTICE } from "./role-model-frozen";

interface ScopeRoleGrantsPanelProps {
  scopeKind: ScopeKind;
  scopeID: number | null;
  scopeLabel?: string;
  title?: string;
  description?: string;
}

// ScopeRoleGrantsPanel renders the "Roles attached to this entity" admin
// surface. Embed in Access Control (Assignments tab) and the per-entity
// Settings → Roles & access pages. Pass scopeID=null for platform.
//
// Attaching a role here means every member of the entity dynamically
// inherits the role's permissions on their next snapshot reload — no
// per-user fan-out required.
export function ScopeRoleGrantsPanel({
  scopeKind,
  scopeID,
  scopeLabel,
  title,
  description,
}: ScopeRoleGrantsPanelProps) {
  const [grants, setGrants] = useState<RBACScopeRoleGrant[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [attachOpen, setAttachOpen] = useState(false);
  const [pendingDetach, setPendingDetach] = useState<RBACScopeRoleGrant | null>(null);
  const [detaching, setDetaching] = useState(false);

  const heading =
    title ??
    `Roles attached to ${scopeLabel ?? SCOPE_LABEL[scopeKind]}${
      scopeID != null ? ` #${scopeID}` : ""
    }`;

  async function reload() {
    setLoading(true);
    setError(null);
    try {
      const data = await rbacService.listScopeRoleGrants(scopeKind, scopeID);
      setGrants(data);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to load grants");
    } finally {
      setLoading(false);
    }
  }

  useEffect(() => {
    void reload();
  }, [scopeKind, scopeID]);

  async function confirmDetach() {
    if (!pendingDetach) return;
    const grant = pendingDetach;
    setDetaching(true);
    try {
      await rbacService.detachScopeRole(grant.ID, scopeKind, scopeID ?? undefined);
      toast.success(`Detached ${grant.RoleName}`);
      setPendingDetach(null);
      await reload();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Failed to detach");
    } finally {
      setDetaching(false);
    }
  }

  return (
    <div className="rounded-md border bg-card">
      <div className="flex items-center justify-between gap-3 border-b px-4 py-3">
        <div>
          <h3 className="text-sm font-semibold">{heading}</h3>
          {description && (
            <p className="text-xs text-muted-foreground">{description}</p>
          )}
        </div>
        <div className="inline-flex" hidden={ROLE_MODEL_FROZEN}>
          <Button
            size="sm"
            disabled={ROLE_MODEL_FROZEN}
            title={ROLE_MODEL_FROZEN ? ROLE_MODEL_FROZEN_NOTICE : undefined}
            onClick={() => {
              if (ROLE_MODEL_FROZEN) return;
              setAttachOpen(true);
            }}
          >
            <Plus className="mr-1 size-4" />
            Attach role
          </Button>
        </div>
      </div>

      {loading ? (
        <div className="flex items-center justify-center py-8">
          <Loader2 className="size-5 animate-spin text-muted-foreground" />
        </div>
      ) : error ? (
        <div className="px-4 py-3 text-sm text-destructive">{error}</div>
      ) : grants.length === 0 ? (
        <div className="px-4 py-6 text-sm text-muted-foreground">
          No roles attached. Everyone in this {SCOPE_LABEL[scopeKind].toLowerCase()}{" "}
          gets only the permissions of their direct individual assignments.
          {ROLE_MODEL_FROZEN && (
            <p className="mt-2">{ROLE_MODEL_FROZEN_NOTICE}</p>
          )}
        </div>
      ) : (
        <ul className="divide-y">
          {grants.map((g) => (
            <li
              key={g.ID}
              className="flex items-center justify-between gap-3 px-4 py-3"
            >
              <div className="min-w-0">
                <div className="flex items-center gap-2">
                  <span className="text-sm font-medium">{g.RoleName}</span>
                  <Badge variant="outline" className="text-[10px]">
                    {SCOPE_LABEL[g.ScopeKind]}
                  </Badge>
                </div>
                <div className="mt-0.5 text-xs text-muted-foreground">
                  Attached {new Date(g.GrantedAt).toLocaleDateString()}{" "}
                  {g.Reason ? `· ${g.Reason}` : ""}
                </div>
              </div>
              <Button
                variant="ghost"
                size="sm"
                onClick={() => setPendingDetach(g)}
                title="Detach role"
              >
                <Trash2 className="size-4 text-destructive" />
              </Button>
            </li>
          ))}
        </ul>
      )}

      <AttachRoleDialog
        open={attachOpen && !ROLE_MODEL_FROZEN}
        scopeKind={scopeKind}
        scopeID={scopeID}
        scopeLabel={scopeLabel ?? SCOPE_LABEL[scopeKind]}
        existing={grants}
        onOpenChange={setAttachOpen}
        onAttached={reload}
      />

      <Dialog
        open={pendingDetach !== null}
        onOpenChange={(o) => {
          if (!detaching && !o) setPendingDetach(null);
        }}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Detach role?</DialogTitle>
            <DialogDescription>
              {pendingDetach
                ? `Remove "${pendingDetach.RoleName}" from ${
                    scopeLabel ?? SCOPE_LABEL[scopeKind]
                  }. Members of this entity lose the inherited permissions on their next request.`
                : ""}
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button
              variant="outline"
              onClick={() => setPendingDetach(null)}
              disabled={detaching}
            >
              Cancel
            </Button>
            <Button
              variant="destructive"
              onClick={confirmDetach}
              disabled={detaching}
            >
              {detaching ? (
                <>
                  <Loader2 className="mr-1 size-4 animate-spin" />
                  Detaching…
                </>
              ) : (
                "Detach"
              )}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}

interface AttachRoleDialogProps {
  open: boolean;
  scopeKind: ScopeKind;
  scopeID: number | null;
  scopeLabel: string;
  existing: RBACScopeRoleGrant[];
  onOpenChange: (open: boolean) => void;
  onAttached: () => Promise<void> | void;
}

function AttachRoleDialog({
  open,
  scopeKind,
  scopeID,
  scopeLabel,
  existing,
  onOpenChange,
  onAttached,
}: AttachRoleDialogProps) {
  const [roles, setRoles] = useState<RBACRole[]>([]);
  const [roleID, setRoleID] = useState<string>("");
  const [reason, setReason] = useState("");
  const [showAdvanced, setShowAdvanced] = useState(false);
  const [expiresAt, setExpiresAt] = useState("");
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    if (!open) return;
    let canceled = false;
    void (async () => {
      setLoading(true);
      try {
        const data = await rbacService.listRoles({ scope_kind: scopeKind });
        if (canceled) return;
        setRoles(data);
      } catch (err) {
        toast.error(err instanceof Error ? err.message : "Failed to load roles");
      } finally {
        if (!canceled) setLoading(false);
      }
    })();
    return () => {
      canceled = true;
    };
  }, [open, scopeKind]);

  const takenRoleIDs = useMemo(
    () => new Set(existing.map((g) => g.RoleID)),
    [existing],
  );

  const candidates = useMemo(
    () => roles.filter((r) => !takenRoleIDs.has(r.ID)),
    [roles, takenRoleIDs],
  );

  function reset() {
    setRoleID("");
    setReason("");
    setExpiresAt("");
    setShowAdvanced(false);
  }

  async function handleAttach() {
    // Not merely defensive: the button above is hidden, but this dialog is
    // also reachable from a stale mount. The server answers 409
    // role_model_frozen either way — refusing here keeps the failure legible
    // instead of surfacing a server error the user cannot act on.
    if (ROLE_MODEL_FROZEN) {
      toast.error(ROLE_MODEL_FROZEN_NOTICE);
      onOpenChange(false);
      return;
    }
    if (!roleID) {
      toast.error("Select a role");
      return;
    }
    setSaving(true);
    try {
      await rbacService.attachScopeRole({
        scope_kind: scopeKind,
        scope_id: scopeID,
        role_id: parseInt(roleID, 10),
        reason: reason.trim() || undefined,
        expires_at: expiresAt ? new Date(expiresAt).toISOString() : null,
      });
      toast.success(`Attached role to ${scopeLabel}`);
      reset();
      onOpenChange(false);
      await onAttached();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Failed to attach");
    } finally {
      setSaving(false);
    }
  }

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => {
        if (!saving) {
          if (!o) reset();
          onOpenChange(o);
        }
      }}
    >
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Attach role to {scopeLabel}</DialogTitle>
          <DialogDescription>
            All current and future members of this{" "}
            {SCOPE_LABEL[scopeKind].toLowerCase()} inherit this role's
            permissions automatically.
          </DialogDescription>
        </DialogHeader>

        {loading ? (
          <div className="flex items-center justify-center py-8">
            <Loader2 className="size-5 animate-spin text-muted-foreground" />
          </div>
        ) : (
          <div className="space-y-4 py-2">
            <div className="space-y-1.5">
              <label className="text-sm font-medium">Role</label>
              <Select value={roleID} onValueChange={setRoleID}>
                <SelectTrigger>
                  <SelectValue placeholder="Select a role" />
                </SelectTrigger>
                <SelectContent>
                  {candidates.map((r) => (
                    <SelectItem key={r.ID} value={String(r.ID)}>
                      {r.DisplayName || r.Name}
                      {r.IsSystem ? " · system" : " · custom"}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
              {candidates.length === 0 && (
                <p className="text-xs text-muted-foreground">
                  No more roles available — every role at{" "}
                  {SCOPE_LABEL[scopeKind].toLowerCase()} scope is already
                  attached.
                </p>
              )}
            </div>

            <div className="space-y-1.5">
              <label className="text-sm font-medium">Reason (optional)</label>
              <Input
                value={reason}
                onChange={(e) => setReason(e.target.value)}
                placeholder="e.g. enable Environment for the platform org"
                maxLength={500}
              />
            </div>

            <button
              type="button"
              onClick={() => setShowAdvanced((v) => !v)}
              className="text-xs text-muted-foreground hover:text-foreground"
            >
              {showAdvanced ? "▾" : "▸"} Advanced
            </button>
            {showAdvanced && (
              <div className="space-y-1.5">
                <label className="text-sm font-medium">Expires at</label>
                <Input
                  type="datetime-local"
                  value={expiresAt}
                  onChange={(e) => setExpiresAt(e.target.value)}
                />
              </div>
            )}
          </div>
        )}

        <DialogFooter>
          <Button
            variant="outline"
            onClick={() => onOpenChange(false)}
            disabled={saving}
          >
            Cancel
          </Button>
          <Button
            onClick={handleAttach}
            disabled={saving || loading || !roleID}
          >
            {saving ? (
              <>
                <Loader2 className="mr-1 size-4 animate-spin" />
                Attaching…
              </>
            ) : (
              "Attach"
            )}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
