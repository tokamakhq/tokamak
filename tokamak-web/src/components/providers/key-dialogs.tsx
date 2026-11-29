import { useState } from "react";
import { RotateCw } from "lucide-react";
import {
  AlertDialog,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Input,
  Label,
  toast,
} from "@tokamak/ui";

import { byokService, type ProviderCredential } from "@/services/byok-service";
import { errorMessage } from "./byok-hooks";
import { kindMeta } from "./byok-model";

type KeyRef = Pick<ProviderCredential, "id" | "alias" | "kind" | "secret_hint">;

/**
 * Rotate: a new secret replaces the old one and re-enables the key in one
 * step. The pasted value lives only in this dialog's state, which unmounts
 * (and so forgets it) when the dialog closes.
 */
export function RotateKeyDialog({ credential, onOpenChange, onRotated }: { credential: KeyRef | null; onOpenChange: (open: boolean) => void; onRotated: () => void }) {
  return (
    <Dialog open={credential !== null} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-md" data-testid="byok-rotate-dialog">
        {credential && <RotateForm credential={credential} onCancel={() => onOpenChange(false)} onRotated={onRotated} />}
      </DialogContent>
    </Dialog>
  );
}

function RotateForm({ credential, onCancel, onRotated }: { credential: KeyRef; onCancel: () => void; onRotated: () => void }) {
  const [secret, setSecret] = useState("");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const meta = kindMeta(credential.kind);
  const submit = async () => {
    if (!secret.trim()) return;
    setSaving(true);
    setError(null);
    try {
      await byokService.rotateCredential(credential.id, secret.trim());
      setSecret("");
      toast.success(`${credential.alias} rotated and re-enabled`);
      onRotated();
    } catch (err) {
      setError(errorMessage(err, "The key could not be rotated."));
    } finally {
      setSaving(false);
    }
  };
  return (
    <form
      className="grid gap-4"
      onSubmit={(e) => {
        e.preventDefault();
        void submit();
      }}
    >
      <DialogHeader>
        <DialogTitle>Rotate {credential.alias}</DialogTitle>
        <DialogDescription>
          Paste a new {meta.label} API key. It replaces <span className="font-mono text-xs">{credential.secret_hint}</span> and re-enables the key. It is write-only and sent only to {meta.endpoint || "the provider"}.
        </DialogDescription>
      </DialogHeader>
      <div className="grid gap-1.5">
        <Label htmlFor="byok-rotate-secret">New API key</Label>
        <Input
          id="byok-rotate-secret"
          type="password"
          autoComplete="new-password"
          spellCheck={false}
          className="font-mono text-xs"
          value={secret}
          onChange={(e) => setSecret(e.target.value)}
          data-testid="byok-rotate-secret"
        />
        {error && <p role="alert" className="text-xs text-destructive">{error}</p>}
      </div>
      <DialogFooter>
        <Button type="button" variant="outline" onClick={onCancel}>Cancel</Button>
        <Button type="submit" disabled={saving || !secret.trim()}><RotateCw aria-hidden /> {saving ? "Rotating…" : "Rotate key"}</Button>
      </DialogFooter>
    </form>
  );
}

export function DeleteKeyDialog({ credential, onOpenChange, onDeleted }: { credential: KeyRef | null; onOpenChange: (open: boolean) => void; onDeleted: () => void }) {
  const [deleting, setDeleting] = useState(false);
  const remove = async () => {
    if (!credential) return;
    setDeleting(true);
    try {
      await byokService.deleteCredential(credential.id);
      toast.success(`${credential.alias} deleted`);
      onDeleted();
    } catch (err) {
      toast.error(errorMessage(err, "The key could not be deleted."));
    } finally {
      setDeleting(false);
    }
  };
  return (
    <AlertDialog open={credential !== null} onOpenChange={onOpenChange}>
      <AlertDialogContent data-testid="byok-delete-dialog">
        <AlertDialogHeader>
          <AlertDialogTitle>Delete {credential?.alias}?</AlertDialogTitle>
          <AlertDialogDescription>
            The encrypted secret and its model mappings are removed. Requests for its models are then served by another key or by Tokamak at list price, depending on your routing. Usage history keeps its internal prices.
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel disabled={deleting}>Cancel</AlertDialogCancel>
          <Button variant="destructive" disabled={deleting} onClick={() => void remove()} data-testid="byok-delete-confirm">
            {deleting ? "Deleting…" : "Delete key"}
          </Button>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}
