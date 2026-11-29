import { useState } from "react";
import { Plus } from "lucide-react";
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
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  toast,
} from "@tokamak/ui";
import { ErrorBanner, formatRelative } from "@tokamak/analytics";

import { errorMessage } from "@/components/capture/capture-access";
import type { GuardrailBinding, GuardrailPolicySummary } from "@/services/guardrail-service";
import { useGuardrailStore } from "@/stores/guardrail-store";
import { useGuardrailBindings, useOrgKeys } from "./guardrail-data";
import type { OrgKeyOption } from "./guardrail-model";
import { Callout, Field } from "./guardrail-ui";

// Guardrails → API keys: the keys that carry a policy of their own instead of
// the organization's default. Setting a key's policy is audit-logged.

export function KeysTab({ orgId, policies }: { orgId: number; policies: GuardrailPolicySummary[] }) {
  const bindings = useGuardrailBindings(orgId);
  const keys = useOrgKeys(orgId);
  const unbindKey = useGuardrailStore((s) => s.unbindKey);
  const [assigning, setAssigning] = useState<{ keyId?: string; policyId?: string } | null>(null);
  const [removing, setRemoving] = useState<GuardrailBinding | null>(null);
  const [busy, setBusy] = useState(false);
  const byPolicy = new Map(policies.map((p) => [p.id, p]));
  const defaultPolicy = policies.find((p) => p.is_default && p.enabled);

  const remove = async (b: GuardrailBinding) => {
    setBusy(true);
    try {
      await unbindKey(orgId, b.api_key_id);
      toast.success(`${b.key_name} now follows the default guardrail`);
      setRemoving(null);
    } catch (err) {
      toast.error(errorMessage(err, "The key's policy could not be removed."));
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <div className="flex flex-wrap items-start justify-between gap-3">
        <p className="max-w-2xl text-sm text-muted-foreground">
          Keys listed here use their own guardrail. Every other key uses the default{defaultPolicy ? <> (<span className="font-mono">{defaultPolicy.name}</span>)</> : ", and there is no enabled default yet, so they are not screened"}.
        </p>
        <Button size="sm" onClick={() => setAssigning({})} disabled={!policies.length}><Plus aria-hidden /> Assign policy to a key</Button>
      </div>
      <Callout tone="warning">A key set to a disabled policy gets no screening at all; it never falls back to the default.</Callout>
      {bindings.error ? <ErrorBanner message={`Could not load key policies: ${bindings.error}`} onRetry={bindings.reload} /> : null}
      <div className="overflow-x-auto rounded-lg border border-border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Key</TableHead>
              <TableHead>Policy</TableHead>
              <TableHead>Set by</TableHead>
              <TableHead>Set</TableHead>
              <TableHead><span className="sr-only">Actions</span></TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {(bindings.data ?? []).map((b) => {
              const p = byPolicy.get(b.policy_id);
              return (
                <TableRow key={b.api_key_id}>
                  <TableCell className="font-mono text-sm">{b.key_name || b.api_key_id}</TableCell>
                  <TableCell>
                    <span className="inline-flex items-center gap-1.5">
                      <span className="font-mono text-sm">{b.policy_name || p?.name || b.policy_id}</span>
                      {p && !p.enabled ? <Badge variant="outline" className="border-warning/30 bg-warning/10 text-[11px] text-warning">Disabled · not screened</Badge> : null}
                    </span>
                  </TableCell>
                  <TableCell className="text-sm">{b.bound_by || "—"}</TableCell>
                  <TableCell className="text-sm text-muted-foreground" title={b.bound_at}>{formatRelative(b.bound_at)}</TableCell>
                  <TableCell className="text-right">
                    <span className="inline-flex gap-1">
                      <Button size="xs" variant="outline" onClick={() => setAssigning({ keyId: b.api_key_id, policyId: b.policy_id })}>Change</Button>
                      <Button size="xs" variant="outline" className="text-destructive" onClick={() => setRemoving(b)}>Remove</Button>
                    </span>
                  </TableCell>
                </TableRow>
              );
            })}
            {bindings.data && bindings.data.length === 0 ? (
              <TableRow>
                <TableCell colSpan={5} className="py-8 text-center text-sm text-muted-foreground">No key has its own guardrail. Every key uses the default.</TableCell>
              </TableRow>
            ) : null}
            {bindings.loading && !bindings.data ? (
              <TableRow>
                <TableCell colSpan={5} className="py-8 text-center text-sm text-muted-foreground">Loading…</TableCell>
              </TableRow>
            ) : null}
          </TableBody>
        </Table>
      </div>
      <p className="text-xs text-muted-foreground">Every response says what was done in its X-Tokamak-Guardrail header. Matched content stays with this organization&rsquo;s owners and admins.</p>

      {assigning ? (
        <AssignDialog
          orgId={orgId}
          initial={assigning}
          policies={policies}
          keys={keys.data ?? []}
          keysLoading={keys.loading}
          keysError={keys.error}
          onRetryKeys={keys.reload}
          onClose={() => setAssigning(null)}
        />
      ) : null}
      <AlertDialog open={removing !== null} onOpenChange={(o) => !o && setRemoving(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Remove {removing?.key_name}&rsquo;s guardrail?</AlertDialogTitle>
            <AlertDialogDescription>The key goes back to the organization&rsquo;s default guardrail within 30 seconds.</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={busy}
              onClick={(e) => {
                e.preventDefault();
                if (removing) void remove(removing);
              }}
            >
              Remove
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  );
}

function AssignDialog({ orgId, initial, policies, keys, keysLoading, keysError, onRetryKeys, onClose }: {
  orgId: number;
  initial: { keyId?: string; policyId?: string };
  policies: GuardrailPolicySummary[];
  keys: OrgKeyOption[];
  keysLoading: boolean;
  keysError: string | null;
  onRetryKeys: () => void;
  onClose: () => void;
}) {
  const bindKey = useGuardrailStore((s) => s.bindKey);
  const bindings = useGuardrailStore((s) => s.bindings.data);
  const [keyId, setKeyId] = useState(initial.keyId);
  const [policyId, setPolicyId] = useState(initial.policyId);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const bound = bindings?.find((b) => b.api_key_id === keyId);
  // A key bound earlier may since have left the active list; keep it selectable.
  const options: OrgKeyOption[] = bound && !keys.some((k) => k.id === bound.api_key_id) ? [{ id: bound.api_key_id, name: bound.key_name }, ...keys] : keys;
  const selectedPolicy = policies.find((p) => p.id === policyId);

  const save = async () => {
    const key = options.find((k) => k.id === keyId);
    if (!key || !policyId) return;
    setBusy(true);
    setError(null);
    try {
      await bindKey(orgId, key.id, key.name, policyId);
      toast.success(`${key.name} now uses ${selectedPolicy?.name ?? "the guardrail"}`);
      onClose();
    } catch (err) {
      setError(errorMessage(err, "The key's policy could not be set."));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Assign policy to a key</DialogTitle>
          <DialogDescription>The key uses this guardrail instead of the organization&rsquo;s default. It applies within 30 seconds.</DialogDescription>
        </DialogHeader>
        <div className="space-y-4">
          {keysError ? <ErrorBanner message={`Could not load the organization's keys: ${keysError}`} onRetry={onRetryKeys} /> : null}
          <Field label="API key" hint={bound && bound.policy_id !== policyId ? `Currently uses ${bound.policy_name}.` : undefined}>
            <Select value={keyId} onValueChange={setKeyId} disabled={Boolean(initial.keyId)}>
              <SelectTrigger className="w-full" aria-label="API key"><SelectValue placeholder={keysLoading ? "Loading keys…" : "Choose a key"} /></SelectTrigger>
              <SelectContent>
                {options.map((k) => (
                  <SelectItem key={k.id} value={k.id}>
                    <span className="font-mono">{k.name}</span>
                    {k.ownerEmail ? <span className="text-muted-foreground"> · {k.ownerEmail}</span> : null}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </Field>
          <Field label="Guardrail">
            <Select value={policyId} onValueChange={setPolicyId}>
              <SelectTrigger className="w-full font-mono" aria-label="Guardrail"><SelectValue placeholder="Choose a policy" /></SelectTrigger>
              <SelectContent>
                {policies.map((p) => (
                  <SelectItem key={p.id} value={p.id} className="font-mono">{p.name}{p.is_default ? " (default)" : ""}{p.enabled ? "" : " (disabled)"}</SelectItem>
                ))}
              </SelectContent>
            </Select>
          </Field>
          {selectedPolicy && !selectedPolicy.enabled ? <Callout tone="warning">This policy is disabled: the key will get no screening at all until it is enabled.</Callout> : null}
          {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          <Button disabled={busy || !keyId || !policyId} onClick={() => void save()}>{busy ? "Saving…" : "Assign"}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
