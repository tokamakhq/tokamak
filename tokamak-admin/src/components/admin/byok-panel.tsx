import { useState } from "react";
import { ShieldCheck } from "lucide-react";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  Badge,
  Button,
  Label,
  Switch,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  toast,
} from "@tokamak/ui";

import { useBillingResource, when } from "@/components/admin/billing/shared";
import type { PlatformOrganization } from "@/services/admin-service";
import {
  BYOK_PROVIDER_KINDS,
  bpsToPercentInput,
  byokAdminService,
  type ByokCredential,
  type ByokSettings,
  type ByokSettingsPatch,
} from "@/services/byok-admin-service";

// Bring your own key, per organization, in the org side sheet. A platform
// admin decides whether the org may use its own provider keys (the `byok`
// feature flag, same switch as the Features tab), what the platform charges on
// key-served requests, whether a failed key may fall back to platform capacity
// at list price, and which provider kinds the org may add. The keys themselves
// belong to the org's owner and admins in the customer app; this panel only
// shows their metadata and health.
//
// Mirrors GET/PUT /v1/admin/organizations/:id/byok
// (tokamak-services/docs/reference/byok.md § Platform console).

function errText(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

const STATUS_STYLE: Record<string, string> = {
  active: "border-success/40 bg-success/10 text-success",
  disabled: "border-border bg-muted text-muted-foreground",
  invalid: "border-destructive/40 bg-destructive/10 text-destructive",
};

// The list is read as the server reads it: exactly the kinds it names. The
// server refuses an empty list; switching BYOK off is how to allow none.
function allowedSet(settings: ByokSettings): Set<string> {
  return new Set(settings.allowed_kinds);
}

function lastFailure(c: ByokCredential): string {
  const what = c.invalid_reason || c.last_error_code;
  if (!what && !c.last_error_at) return "—";
  return [what, c.last_error_at ? when(c.last_error_at) : null].filter(Boolean).join(" · ");
}

export function ByokPanel({
  org,
  enabled,
  busy: flagBusy,
  onToggleEnabled,
}: {
  org: PlatformOrganization;
  /** The resolved `byok` feature flag, as the Features tab reads it. */
  enabled: boolean;
  busy: boolean;
  onToggleEnabled: (enabled: boolean) => void;
}) {
  const [state, reload] = useBillingResource(() => byokAdminService.getOrganization(org.id), [org.id, enabled]);
  const [saving, setSaving] = useState(false);
  const save = async (patch: ByokSettingsPatch, ok: string) => {
    setSaving(true);
    try {
      await byokAdminService.updateOrganization(org.id, patch);
      toast.success(ok);
      reload();
      return true;
    } catch (e) {
      toast.error(errText(e));
      return false;
    } finally {
      setSaving(false);
    }
  };

  // The key a platform admin is about to delete (confirmation open).
  const [deleting, setDeleting] = useState<ByokCredential | null>(null);
  const removeKey = async (cred: ByokCredential) => {
    setSaving(true);
    try {
      await byokAdminService.deleteCredential(org.id, cred.id);
      toast.success(`Deleted “${cred.alias}” from ${org.name}`);
      reload();
    } catch (e) {
      toast.error(errText(e));
    } finally {
      setSaving(false);
      setDeleting(null);
    }
  };

  const busy = flagBusy || saving;
  const settings = state.kind === "ready" ? state.data.settings : null;
  const credentials = state.kind === "ready" ? state.data.credentials : [];

  const toggleKind = (kind: string, on: boolean) => {
    if (!settings) return;
    const current = allowedSet(settings);
    if (on) current.add(kind);
    else current.delete(kind);
    const next = BYOK_PROVIDER_KINDS.filter((k) => current.has(k));
    void save({ allowed_kinds: next }, `${kind} ${on ? "allowed" : "not allowed"} for “${org.name}”`);
  };

  return (
    <div className="space-y-6" data-testid="byok-admin-panel">
      <section className="space-y-3">
        <div>
          <h3 className="flex items-center gap-2 text-sm font-semibold">
            <ShieldCheck className="size-4 text-muted-foreground" />
            Bring your own key
          </h3>
          <p className="text-xs text-muted-foreground">
            Requests an organization&rsquo;s own Anthropic or OpenAI key serves are metered at its internal price and
            never charged to its wallet. Keys, mappings and prices are managed by the org&rsquo;s owner and admins.
          </p>
        </div>

        <div className="flex items-start justify-between gap-4 rounded-md border border-border p-3">
          <div>
            <Label htmlFor="byok-enabled" className="text-sm">
              BYOK enabled
            </Label>
            <p className="text-xs text-muted-foreground">
              Feature flag <code>byok</code> · lets owners and admins add provider keys. While off, every customer BYOK
              route answers <code>byok_disabled</code>.
            </p>
          </div>
          <Switch
            id="byok-enabled"
            checked={enabled}
            disabled={flagBusy}
            onCheckedChange={(v) => onToggleEnabled(v)}
            aria-label={`Bring your own key for ${org.name}`}
          />
        </div>

        {state.kind === "loading" && <p className="text-sm text-muted-foreground">Loading BYOK settings…</p>}
        {(state.kind === "error" || state.kind === "not-configured") && (
          <div className="flex items-center justify-between gap-3 rounded-md border border-destructive/40 bg-destructive/10 p-3">
            <p className="text-xs text-destructive">
              Could not load BYOK settings: {state.kind === "error" ? state.message : (state.detail ?? "service unavailable")}
            </p>
            <Button variant="outline" size="xs" onClick={reload}>
              Retry
            </Button>
          </div>
        )}

        {settings && (
          <>
            <div className="flex items-start justify-between gap-4 rounded-md border border-border p-3" data-testid="byok-fee">
              <div>
                <p className="text-sm font-medium">Platform fee</p>
                <p className="text-xs text-muted-foreground">
                  Key-served requests carry no Tokamak charge. A fee on them is not charged yet, so it stays at 0%.
                </p>
              </div>
              <span className="shrink-0 text-sm tabular-nums">{bpsToPercentInput(settings.fee_bps)}%</span>
            </div>

            <div className="flex items-start justify-between gap-4 rounded-md border border-border p-3">
              <div>
                <Label htmlFor="byok-fallback" className="text-sm">
                  Allow fallback to platform
                </Label>
                <p className="text-xs text-muted-foreground">
                  When an org key fails, retry once on Tokamak capacity and charge list price. Off makes every such
                  request fail with <code>byok_key_unavailable</code> instead.
                </p>
              </div>
              <Switch
                id="byok-fallback"
                checked={settings.allow_fallback}
                disabled={busy}
                onCheckedChange={(v) =>
                  void save({ allow_fallback: v }, `Fallback to platform ${v ? "allowed" : "off"} for “${org.name}”`)
                }
              />
            </div>

            <div className="flex items-start justify-between gap-4 rounded-md border border-border p-3">
              <div>
                <span className="text-sm font-medium">Allowed provider kinds</span>
                <p className="text-xs text-muted-foreground">
                  Which templates this organization may add keys for.
                  {settings.allowed_kinds.length === 0 && " None is allowed: no key of any kind serves until one is switched on."}
                </p>
              </div>
              <div className="flex shrink-0 flex-col gap-2">
                {BYOK_PROVIDER_KINDS.map((kind) => {
                  const allowed = allowedSet(settings);
                  const on = allowed.has(kind);
                  // Clearing the last kind would store an empty list, which
                  // reads as "every kind" — so the last one cannot be turned off.
                  const last = on && allowed.size === 1;
                  return (
                    <Label key={kind} className="flex items-center justify-end gap-2 text-sm font-normal">
                      <span className="font-mono text-xs">{kind}</span>
                      <Switch
                        checked={on}
                        disabled={busy || last}
                        onCheckedChange={(v) => toggleKind(kind, v)}
                        aria-label={`Allow ${kind} keys for ${org.name}`}
                        title={last ? "At least one kind stays allowed" : undefined}
                      />
                    </Label>
                  );
                })}
              </div>
            </div>
          </>
        )}
      </section>

      {settings && (
        <section className="space-y-3">
          <div>
            <h3 className="text-sm font-semibold">Keys</h3>
            <p className="text-xs text-muted-foreground">
              Platform admins see key metadata and health only — never secrets.
            </p>
          </div>
          <div className="overflow-x-auto rounded-md border border-border">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Alias</TableHead>
                  <TableHead>Kind</TableHead>
                  <TableHead>Key</TableHead>
                  <TableHead>Status</TableHead>
                  <TableHead className="text-right">Models</TableHead>
                  <TableHead>Last used</TableHead>
                  <TableHead>Last failure</TableHead>
                  <TableHead className="w-0"><span className="sr-only">Actions</span></TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {credentials.map((c) => (
                  <TableRow key={c.id}>
                    <TableCell>
                      <span className="font-medium">{c.alias || "—"}</span>
                      {c.pinned && (
                        <Badge variant="outline" className="ml-1 text-[11px]">
                          pinned
                        </Badge>
                      )}
                      {c.account_label && <span className="block text-xs text-muted-foreground">{c.account_label}</span>}
                    </TableCell>
                    <TableCell className="font-mono text-xs">{c.kind}</TableCell>
                    <TableCell className="font-mono text-xs">{c.secret_hint || "—"}</TableCell>
                    <TableCell>
                      <Badge variant="outline" className={`text-[11px] ${STATUS_STYLE[c.status] ?? ""}`}>
                        {c.status}
                      </Badge>
                    </TableCell>
                    <TableCell className="text-right tabular-nums">
                      {c.models_enabled}/{c.models_total}
                    </TableCell>
                    <TableCell className="text-xs text-muted-foreground">{when(c.last_used_at)}</TableCell>
                    <TableCell className="max-w-48 truncate text-xs text-muted-foreground" title={lastFailure(c)}>
                      {lastFailure(c)}
                    </TableCell>
                    <TableCell className="text-right">
                      <Button size="sm" variant="ghost" className="text-destructive" disabled={busy} onClick={() => setDeleting(c)}>
                        Delete
                      </Button>
                    </TableCell>
                  </TableRow>
                ))}
                {credentials.length === 0 && (
                  <TableRow>
                    <TableCell colSpan={8} className="py-4 text-center text-xs text-muted-foreground">
                      {enabled
                        ? "No keys yet. The organization's owner or admins add them in the customer app."
                        : "No keys. Turn BYOK on to let the organization add its own."}
                    </TableCell>
                  </TableRow>
                )}
              </TableBody>
            </Table>
          </div>
        </section>
      )}

      <AlertDialog open={deleting !== null} onOpenChange={(open) => { if (!open) setDeleting(null); }}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete this provider key?</AlertDialogTitle>
            <AlertDialogDescription>
              “{deleting?.alias}” ({deleting?.secret_hint}) stops serving {org.name}'s requests immediately and its
              encrypted secret is removed. Its usage history stays. The organization can add a new key later.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              onClick={() => deleting && void removeKey(deleting)}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              Delete key
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
