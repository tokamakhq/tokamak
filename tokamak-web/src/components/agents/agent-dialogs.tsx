import { useState } from "react";
import { Copy, Eye, EyeOff } from "lucide-react";
import {
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Input,
  Label,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  toast,
} from "@tokamak/ui";
import { apiUrl } from "@/lib/api-origin";
import { agentService, type AgentKey } from "@/services/agent-service";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { KEY_EXPIRY_OPTIONS, agentErrorMessage } from "./managed-agents-model";

/** The one-time secret of a freshly minted agent key. Never stored client-side. */
export function OneTimeSecret({ secret, keyInfo }: { secret: string; keyInfo?: AgentKey }) {
  const [revealed, setRevealed] = useState(false);
  const [copyError, setCopyError] = useState<string | null>(null);
  async function copy() {
    try {
      await navigator.clipboard.writeText(secret);
      setCopyError(null);
      toast.success("Key copied");
    } catch {
      setCopyError("Clipboard access was denied. Reveal the key and copy it manually before closing.");
    }
  }
  return (
    <div className="space-y-3">
      <div className="space-y-2">
        <Label htmlFor="agent-secret">Key{keyInfo ? <span className="font-normal text-muted-foreground"> · {keyInfo.name}</span> : null}</Label>
        <div className="flex flex-wrap gap-2">
          <Input id="agent-secret" data-private="true" type={revealed ? "text" : "password"} value={secret} readOnly autoComplete="off" className="min-w-0 flex-1 font-mono" />
          <Button type="button" variant="outline" onClick={() => setRevealed((v) => !v)}>
            {revealed ? <EyeOff className="size-4" aria-hidden /> : <Eye className="size-4" aria-hidden />}
            {revealed ? "Hide" : "Reveal"}
          </Button>
          <Button type="button" onClick={() => void copy()}><Copy className="size-4" aria-hidden />Copy</Button>
        </div>
        {copyError ? <p role="alert" className="text-sm text-destructive">{copyError}</p> : null}
      </div>
      <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1 text-sm">
        <dt className="text-muted-foreground">Base URL</dt>
        <dd className="break-all font-mono text-xs leading-5">{apiUrl("v1")}</dd>
        <dt className="text-muted-foreground">Class</dt>
        <dd>Inference only</dd>
        {keyInfo ? (
          <>
            <dt className="text-muted-foreground">Expires</dt>
            <dd>{new Date(keyInfo.expires_at).toLocaleDateString()}</dd>
          </>
        ) : null}
      </dl>
      <p className="rounded-md bg-muted/60 p-3 text-sm">
        Copy the key now; you won't see it again. Store it in your CI or secret manager, for example as <code>TOKAMAK_API_KEY</code>. Anyone with the key can spend on this agent's budget until it is revoked.
      </p>
    </div>
  );
}

/** Mint one more key for an agent, then show its secret once. */
export function CreateAgentKeyDialog({ agentId, agentName, open, onOpenChange, onCreated }: {
  agentId: string;
  agentName: string;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onCreated?: () => void;
}) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      {open ? <CreateKeyBody agentId={agentId} agentName={agentName} onClose={() => onOpenChange(false)} onCreated={onCreated} /> : null}
    </Dialog>
  );
}

function CreateKeyBody({ agentId, agentName, onClose, onCreated }: { agentId: string; agentName: string; onClose: () => void; onCreated?: () => void }) {
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const orgAtOpen = useState(() => resolveActiveOrganization(organizations, activeOrganizationId)?.id)[0];
  const [name, setName] = useState("");
  const [days, setDays] = useState("90");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [created, setCreated] = useState<{ key: AgentKey; secret: string } | null>(null);

  async function submit(event: React.FormEvent) {
    event.preventDefault();
    const trimmed = name.trim();
    if (!trimmed) {
      setError("Give the key a name, for example ci-rotation.");
      return;
    }
    // A write must act in the organization the dialog was opened in.
    const state = useOrganizationStore.getState();
    if (state.isSwitching || resolveActiveOrganization(state.organizations, state.activeOrganizationId)?.id !== orgAtOpen) {
      setError("The active organization changed. Close this dialog and try again.");
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const out = await agentService.createKey(agentId, { name: trimmed, expires_in_days: Number(days) });
      setCreated(out);
      onCreated?.();
    } catch (err) {
      setError(agentErrorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <DialogContent className="sm:max-w-lg">
      <DialogHeader>
        <DialogTitle>{created ? `New key for ${agentName}` : `Create a key for ${agentName}`}</DialogTitle>
        <DialogDescription>
          {created ? "The key works right away." : "Agent keys are inference keys. To rotate, create the new key, switch the agent over, then revoke the old one."}
        </DialogDescription>
      </DialogHeader>
      {created ? (
        <>
          <OneTimeSecret secret={created.secret} keyInfo={created.key} />
          <DialogFooter><Button onClick={onClose}>I saved the key</Button></DialogFooter>
        </>
      ) : (
        <form className="space-y-4" onSubmit={(e) => void submit(e)}>
          <div className="space-y-2">
            <Label htmlFor="agent-key-name">Key name</Label>
            <Input id="agent-key-name" value={name} onChange={(e) => setName(e.target.value)} maxLength={64} placeholder="ci-rotation" autoFocus />
          </div>
          <div className="space-y-2">
            <Label htmlFor="agent-key-expiry">Expires</Label>
            <Select value={days} onValueChange={setDays}>
              <SelectTrigger id="agent-key-expiry"><SelectValue /></SelectTrigger>
              <SelectContent>
                {KEY_EXPIRY_OPTIONS.map((o) => <SelectItem key={o.days} value={String(o.days)}>{o.label}</SelectItem>)}
              </SelectContent>
            </Select>
            <p className="text-xs text-muted-foreground">The platform's maximum key lifetime still applies.</p>
          </div>
          {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
            <Button type="submit" disabled={busy}>{busy ? "Creating…" : "Create key"}</Button>
          </DialogFooter>
        </form>
      )}
    </DialogContent>
  );
}

/** A confirmation step for disable, revoke and delete. */
export function ConfirmDialog({ open, onOpenChange, title, description, confirmLabel, destructive, confirmText, onConfirm }: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: string;
  description: string;
  confirmLabel: string;
  destructive?: boolean;
  /** When set, the person must type this to confirm. */
  confirmText?: string;
  onConfirm: () => Promise<void>;
}) {
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const blocked = Boolean(confirmText) && typed.trim() !== confirmText;
  async function run() {
    setBusy(true);
    setError(null);
    try {
      await onConfirm();
      setTyped("");
      onOpenChange(false);
    } catch (err) {
      setError(agentErrorMessage(err));
    } finally {
      setBusy(false);
    }
  }
  return (
    <Dialog open={open} onOpenChange={(o) => { if (!o) { setTyped(""); setError(null); } onOpenChange(o); }}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription>{description}</DialogDescription>
        </DialogHeader>
        {confirmText ? (
          <div className="space-y-2">
            <Label htmlFor="agent-confirm-text">Type <code>{confirmText}</code> to confirm</Label>
            <Input id="agent-confirm-text" value={typed} onChange={(e) => setTyped(e.target.value)} autoComplete="off" />
          </div>
        ) : null}
        {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)}>Cancel</Button>
          <Button variant={destructive ? "destructive" : "default"} disabled={busy || blocked} onClick={() => void run()}>
            {busy ? "Working…" : confirmLabel}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
