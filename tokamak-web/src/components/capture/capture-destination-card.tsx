import { useState, type ReactNode } from "react";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  Button,
  Input,
  Label,
  Switch,
  toast,
} from "@tokamak/ui";
import { Panel } from "@tokamak/analytics";

import { captureService, type CaptureDestination, type CaptureDestinationInput, type CaptureOverview } from "@/services/capture-service";
import { errorMessage } from "./capture-access";
import { formatBytes, shortDateTime } from "./capture-model";
import { Choice, Pill } from "./capture-ui";

// Where records land: the platform bucket (the default, quota-bound) or the
// organization's own S3-compatible bucket. Saving an own bucket verifies it
// on the server (put, head, delete of a probe object) and answers verified_at
// or last_error. The secret is write-only: the form never shows it back, and
// an empty secret field on a re-save keeps the stored one. The access key id
// is answered masked, so it is typed again on every save.

type Kind = "platform" | "org";

function emptyForm(d: CaptureDestination | null): CaptureDestinationInput {
  return {
    bucket: d?.bucket ?? "",
    region: d?.region ?? "",
    endpoint: d?.endpoint ?? "",
    prefix: d?.prefix ?? "tokamak/",
    path_style: d?.path_style ?? false,
    access_key_id: "",
    secret_access_key: "",
  };
}

export function DestinationCard({ overview, orgId, disabled, onChanged }: { overview: CaptureOverview; orgId: number | undefined; disabled: boolean; onChanged: (d: CaptureDestination | null) => void }) {
  const dest = overview.destination_kind === "org" ? overview.destination : null;
  const [kind, setKind] = useState<Kind>(dest ? "org" : "platform");
  const [form, setForm] = useState<CaptureDestinationInput>(() => emptyForm(dest));
  const [busy, setBusy] = useState<"save" | "verify" | "remove" | null>(null);
  const [confirmRemove, setConfirmRemove] = useState(false);
  const platform = overview.platform_bucket;
  const canOwn = overview.cipher_available;
  const set = <K extends keyof CaptureDestinationInput>(k: K, v: CaptureDestinationInput[K]) => setForm((f) => ({ ...f, [k]: v }));
  // The key id comes back masked, so every save re-enters it; the secret may
  // be left empty on a re-save to keep the stored one.
  const needsSecret = !dest?.secret_set;
  // An existing destination keeps its stored key id and secret when the fields are left empty.
  const complete = Boolean(form.bucket.trim() && (form.access_key_id.trim() || dest?.access_key_id)) && (!needsSecret || Boolean(form.secret_access_key));

  const save = async () => {
    setBusy("save");
    try {
      const saved = await captureService.saveDestination({ ...form, access_key_id: form.access_key_id.trim() });
      setForm((f) => ({ ...f, access_key_id: "", secret_access_key: "" }));
      onChanged(saved);
      if (saved?.last_error) toast.error(`Saved, but verification failed: ${saved.last_error}`);
      else toast.success("Destination saved and verified");
    } catch (err) {
      toast.error(errorMessage(err, "The destination could not be saved."));
    } finally {
      setBusy(null);
    }
  };
  const verify = async () => {
    setBusy("verify");
    try {
      const res = await captureService.verifyDestination();
      onChanged(res.destination);
      if (res.ok) toast.success("Bucket verified: put, head and delete all succeeded");
      else toast.error(`Verification failed: ${res.error ?? res.destination?.last_error ?? "unknown error"}`);
    } catch (err) {
      toast.error(errorMessage(err, "The bucket could not be verified."));
    } finally {
      setBusy(null);
    }
  };
  const remove = async () => {
    setBusy("remove");
    try {
      await captureService.deleteDestination();
      onChanged(null);
      setKind("platform");
      setForm(emptyForm(null));
      toast.success("Own bucket removed; new records go to the platform bucket");
    } catch (err) {
      toast.error(errorMessage(err, "The destination could not be removed."));
    } finally {
      setBusy(null);
      setConfirmRemove(false);
    }
  };

  const choose = (next: Kind) => {
    if (next === kind) return;
    // Leaving a saved own bucket is a removal, confirmed first.
    if (next === "platform" && dest) setConfirmRemove(true);
    else setKind(next);
  };

  const badge = dest ? (
    dest.verified_at && !dest.last_error ? <Pill tone="success">Verified {shortDateTime(dest.verified_at)}</Pill> : <Pill tone="destructive">{dest.last_error ? "Verification failed" : "Unverified"}</Pill>
  ) : platform ? <Pill tone="info">Platform bucket</Pill> : null;

  return (
    <Panel title="Destination" actions={badge} bodyClassName="space-y-4">
      <div role="radiogroup" aria-label="Destination" className="grid grid-cols-2 gap-2">
        <Choice active={kind === "platform"} disabled={disabled || !platform} onClick={() => choose("platform")} title="Platform bucket" body={platform ? `Up to ${formatBytes(platform.quota_bytes)} included` : "Not configured on this deployment"} />
        <Choice active={kind === "org"} disabled={disabled || !canOwn} onClick={() => choose("org")} title="Your S3" body={canOwn ? "AWS, GCS interop, MinIO, R2" : "Unavailable: the deployment has no secret cipher"} />
      </div>

      {kind === "platform" ? (
        <p className="text-xs text-muted-foreground">
          {platform ? <>Records land at <code className="font-mono">s3://{platform.bucket}/{platform.prefix}/org={orgId ?? "…"}/</code>, kept for the retention you set.</> : "No platform bucket is configured, so records are staged until you add your own bucket."}
        </p>
      ) : (
        <form
          className="space-y-3"
          onSubmit={(e) => {
            e.preventDefault();
            void save();
          }}
        >
          <Field id="dest-bucket" label="Bucket"><Input id="dest-bucket" className="font-mono" value={form.bucket} onChange={(e) => set("bucket", e.target.value)} disabled={disabled} placeholder="my-training-bucket" /></Field>
          <div className="grid grid-cols-2 gap-2">
            <Field id="dest-region" label="Region"><Input id="dest-region" className="font-mono" value={form.region} onChange={(e) => set("region", e.target.value)} disabled={disabled} placeholder="us-west-2" /></Field>
            <Field id="dest-endpoint" label="Endpoint"><Input id="dest-endpoint" className="font-mono" value={form.endpoint} onChange={(e) => set("endpoint", e.target.value)} disabled={disabled} placeholder="default (AWS)" /></Field>
          </div>
          <Field id="dest-prefix" label="Prefix"><Input id="dest-prefix" className="font-mono" value={form.prefix} onChange={(e) => set("prefix", e.target.value)} disabled={disabled} /></Field>
          <label className="flex items-center justify-between gap-3 text-sm">
            Path-style addressing <span className="text-xs text-muted-foreground">(MinIO and most self-hosted)</span>
            <Switch checked={form.path_style} onCheckedChange={(v) => set("path_style", v)} disabled={disabled} aria-label="Path-style addressing" />
          </label>
          <Field id="dest-key" label="Access key id"><Input id="dest-key" className="font-mono" autoComplete="off" value={form.access_key_id} onChange={(e) => set("access_key_id", e.target.value)} disabled={disabled} placeholder={dest?.access_key_id ? `${dest.access_key_id} · leave empty to keep` : "AKIA…"} /></Field>
          <Field id="dest-secret" label="Secret access key">
            <Input id="dest-secret" type="password" autoComplete="new-password" value={form.secret_access_key} onChange={(e) => set("secret_access_key", e.target.value)} disabled={disabled} placeholder={dest?.secret_set ? "Set · encrypted at rest · never shown" : ""} />
          </Field>
          {dest?.last_error ? <p role="alert" className="rounded-md border border-destructive/30 bg-destructive/5 px-3 py-2 text-xs text-destructive">{dest.last_error}</p> : null}
          <div className="flex flex-wrap gap-2">
            <Button type="submit" size="sm" disabled={disabled || busy !== null || !complete}>{busy === "save" ? "Saving…" : "Save"}</Button>
            {dest ? <Button type="button" variant="outline" size="sm" disabled={disabled || busy !== null} onClick={() => void verify()}>{busy === "verify" ? "Verifying…" : "Verify (put · head · delete)"}</Button> : null}
            {dest ? <Button type="button" variant="ghost" size="sm" className="text-destructive" disabled={disabled || busy !== null} onClick={() => setConfirmRemove(true)}>Remove</Button> : null}
          </div>
          <p className="text-xs text-muted-foreground">
            Objects land at <code className="font-mono">s3://{form.bucket || "…"}/{form.prefix.replace(/^\/+|\/+$/g, "") ? `${form.prefix.replace(/^\/+|\/+$/g, "")}/` : ""}org={orgId ?? "…"}/dt=YYYY-MM-DD/hour=HH/&lt;execution_id&gt;.json.gz</code>. Add a bucket lifecycle rule as a backstop to the retention.
          </p>
        </form>
      )}

      <AlertDialog open={confirmRemove} onOpenChange={setConfirmRemove}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Remove your bucket?</AlertDialogTitle>
            <AlertDialogDescription>New records go to the platform bucket{platform ? "" : " — none is configured, so they are staged until a bucket is added"}. Objects already in your bucket stay there; the stored secret is deleted.</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction onClick={(e) => { e.preventDefault(); void remove(); }} disabled={busy === "remove"}>{busy === "remove" ? "Removing…" : "Remove"}</AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </Panel>
  );
}

function Field({ id, label, children }: { id: string; label: string; children: ReactNode }) {
  return (
    <div className="space-y-1">
      <Label htmlFor={id}>{label}</Label>
      {children}
    </div>
  );
}
