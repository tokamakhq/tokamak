import { useState } from "react";
import { Pause, Play, RotateCw, Trash2, Zap } from "lucide-react";
import {
  Button,
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
  Switch,
  toast,
} from "@tokamak/ui";
import { ErrorBanner, formatInt } from "@tokamak/analytics";

import { byokService, type ByokSettings, type ByokTemplate, type CredentialDetail } from "@/services/byok-service";
import { errorMessage, runKeyTest, useByokLoad } from "./byok-hooks";
import { accessPill, eventPill, formatEventTime, formatShortDate, kindMeta, modelTail, withCustomMappings, type CustomMappingRow } from "./byok-model";
import { Callout, Cell, DataTable, ModelCell, Pill, Row } from "./byok-ui";
import { DeleteKeyDialog, RotateKeyDialog } from "./key-dialogs";
import { AddMappingForm } from "./custom-mapping";

interface Props {
  orgId: number;
  credentialId: string | null;
  /** Open the rotate dialog as soon as the key loads (the list's "Rotate key"). */
  rotateOnOpen?: boolean;
  settings?: ByokSettings;
  templates: ByokTemplate[];
  onClose: () => void;
  onChanged: () => void;
}

/** One key: health, metadata, per-model switches and its event feed. Never its secret. */
export function KeyDetailSheet({ credentialId, onClose, ...rest }: Props) {
  return (
    <Sheet open={credentialId !== null} onOpenChange={(open) => !open && onClose()}>
      {credentialId !== null && <Detail key={credentialId} credentialId={credentialId} onClose={onClose} {...rest} />}
    </Sheet>
  );
}

function Detail({ orgId, credentialId, rotateOnOpen, settings, templates, onClose, onChanged }: Omit<Props, "credentialId"> & { credentialId: string }) {
  const detail = useByokLoad(`credential:${orgId}:${credentialId}`, () => byokService.getCredential(credentialId));
  const [rotating, setRotating] = useState(Boolean(rotateOnOpen));
  const [deleting, setDeleting] = useState(false);
  const [busy, setBusy] = useState(false);
  // Optimistic switch positions while a PUT is in flight, by model id.
  const [pending, setPending] = useState<Record<string, boolean>>({});
  const key = detail.data;
  const meta = key ? kindMeta(key.kind) : undefined;
  const endpoint = key ? templates.find((t) => t.kind === key.kind)?.endpoint || meta?.endpoint : undefined;
  const changed = () => {
    detail.reload();
    onChanged();
  };

  const setEnabled = async (current: CredentialDetail, modelId: string, enabled: boolean) => {
    setPending((p) => ({ ...p, [modelId]: enabled }));
    try {
      await byokService.setCredentialModels(
        current.id,
        current.models.map((m) => ({ model_public_id: m.model_public_id, upstream_model_id: m.upstream_model_id, enabled: m.model_public_id === modelId ? enabled : m.enabled })),
      );
      changed();
    } catch (err) {
      toast.error(errorMessage(err, "The model could not be updated."));
    } finally {
      setPending((p) => {
        const next = { ...p };
        delete next[modelId];
        return next;
      });
    }
  };
  const saveModels = async (current: CredentialDetail, next: { model_public_id: string; upstream_model_id: string; enabled: boolean }[], done: string) => {
    setBusy(true);
    try {
      await byokService.setCredentialModels(current.id, next);
      toast.success(done);
      changed();
      return true;
    } catch (err) {
      toast.error(errorMessage(err, "The models could not be updated."));
      return false;
    } finally {
      setBusy(false);
    }
  };
  const currentMappings = (current: CredentialDetail) =>
    current.models.map((m) => ({ model_public_id: m.model_public_id, upstream_model_id: m.upstream_model_id, enabled: m.enabled }));
  const addTemplateModels = (current: CredentialDetail) =>
    saveModels(
      current,
      [...currentMappings(current), ...current.new_template_models.map((m) => ({ model_public_id: m.model_public_id, upstream_model_id: m.upstream_model_id, enabled: true }))],
      `${current.new_template_models.length} template ${current.new_template_models.length === 1 ? "model" : "models"} added to ${current.alias}`,
    );
  const addMapping = (current: CredentialDetail, row: CustomMappingRow) =>
    saveModels(current, withCustomMappings(currentMappings(current), [row]), `${row.model_public_id.trim()} now goes upstream as ${row.upstream_model_id.trim()}`);
  const setStatus = async (current: CredentialDetail, status: "active" | "disabled") => {
    setBusy(true);
    try {
      await byokService.updateCredential(current.id, { status });
      toast.success(`${current.alias} ${status === "active" ? "enabled" : "disabled"}`);
      changed();
    } catch (err) {
      toast.error(errorMessage(err, "The key could not be updated."));
    } finally {
      setBusy(false);
    }
  };
  const test = async (current: CredentialDetail) => {
    setBusy(true);
    await runKeyTest(current, changed);
    setBusy(false);
  };

  return (
    <SheetContent className="w-full gap-0 p-0 sm:max-w-[760px]" data-testid="byok-key-detail">
      <SheetHeader className="border-b border-border px-5 py-4">
        <SheetTitle>{key?.alias ?? "Provider key"}</SheetTitle>
        <SheetDescription>
          {key ? `${meta?.label} key · added ${formatShortDate(key.created_at)}${key.created_by_email ? ` by ${key.created_by_email}` : ""}` : "Loading…"}
        </SheetDescription>
      </SheetHeader>
      <div className="flex-1 space-y-5 overflow-y-auto px-5 py-5">
        {detail.error ? <ErrorBanner message={errorMessage(detail.error, "Could not load this key.")} onRetry={detail.reload} /> : null}
        {!key && !detail.error && <p role="status" className="text-sm text-muted-foreground">Loading key…</p>}
        {key && (
          <>
            {key.status === "invalid" && (
              <Callout
                tone="danger"
                title={`Disabled after ${key.last_error_code || "a provider error"}`}
                actions={
                  <>
                    <Button size="sm" onClick={() => setRotating(true)}><RotateCw aria-hidden /> Rotate key</Button>
                    <Button size="sm" variant="outline" disabled={busy} onClick={() => void test(key)}><Zap aria-hidden /> Test</Button>
                  </>
                }
              >
                {meta?.label} rejected the key{key.last_error_at ? ` at ${formatEventTime(key.last_error_at)}` : ""}.{key.invalid_reason ? ` ${key.invalid_reason}.` : ""} Rotating saves a new secret and re-enables the key in one step.
              </Callout>
            )}
            {key.status === "disabled" && (
              <Callout tone="warn" title="This key is disabled">
                Its models are served by another key or by Tokamak, depending on your routing. Enable it to route through it again.
              </Callout>
            )}
            <dl className="grid grid-cols-[150px_1fr] gap-x-4 gap-y-2 text-[13px]">
              <dt className="text-muted-foreground">Provider</dt>
              <dd>{meta?.label}{endpoint ? ` · ${endpoint}` : ""}</dd>
              <dt className="text-muted-foreground">Secret</dt>
              <dd>
                <span className="font-mono text-xs">{key.secret_hint}</span>
                <span className="text-muted-foreground"> · {key.rotated_at ? `rotated ${formatEventTime(key.rotated_at)}` : "rotated never"}</span>
              </dd>
              {key.key_fingerprint && (
                <>
                  <dt className="text-muted-foreground">Key fingerprint</dt>
                  <dd className="font-mono text-xs" title="A hash of the stored secret, never the secret; it changes when the key is rotated">{key.key_fingerprint}</dd>
                </>
              )}
              <dt className="text-muted-foreground">Priority</dt>
              <dd>{key.sort_order} · {key.pinned ? "pinned — no fallback" : settings && !settings.allow_fallback ? "fallback off for this organization" : "fallback allowed"}</dd>
              <dt className="text-muted-foreground">Template</dt>
              <dd>
                {key.template_version || "—"}
                {key.new_template_models.length > 0 && (
                  <>
                    {" · "}
                    <button
                      type="button"
                      className="text-primary underline-offset-2 hover:underline disabled:opacity-50"
                      disabled={busy}
                      title={key.new_template_models.map((m) => m.model_public_id).join(", ")}
                      onClick={() => void addTemplateModels(key)}
                      data-testid="byok-add-template-models"
                    >
                      {key.new_template_models.length} new {key.new_template_models.length === 1 ? "model" : "models"} available — add
                    </button>
                  </>
                )}
              </dd>
              {key.account_label && (
                <>
                  <dt className="text-muted-foreground">Account</dt>
                  <dd className="font-mono text-xs">{key.account_label}</dd>
                </>
              )}
              <dt className="text-muted-foreground">Last used</dt>
              <dd>{key.last_used_at ? formatEventTime(key.last_used_at) : "Never"} · {formatInt(key.requests_7d)} requests in 7 days</dd>
            </dl>
            <div>
              <p className="mb-2 text-sm font-semibold">Models</p>
              <div className="rounded-xl border border-border bg-card">
                <DataTable data-testid="byok-key-models" head={[{ label: "Tokamak model" }, { label: "Upstream" }, { label: "Access" }, { label: "7d requests", right: true }, { label: "Enabled", right: true }]}>
                  {key.models.map((m) => {
                    const access = accessPill(m.access);
                    const checked = pending[m.model_public_id] ?? m.enabled;
                    return (
                      <Row key={m.model_public_id}>
                        <Cell><ModelCell name={modelTail(m.model_public_id)} sub={m.model_public_id} /></Cell>
                        <Cell><span className="whitespace-nowrap font-mono text-xs">{m.upstream_model_id}</span></Cell>
                        <Cell><span title={m.access_detail ?? undefined}><Pill tone={access.tone}>{access.label}</Pill></span></Cell>
                        <Cell right>{formatInt(m.requests_7d)}</Cell>
                        <Cell right>
                          <Switch
                            aria-label={`Serve ${m.model_public_id} with ${key.alias}`}
                            checked={checked}
                            disabled={m.model_public_id in pending || (m.access === "denied" && !m.enabled)}
                            onCheckedChange={(v) => void setEnabled(key, m.model_public_id, v)}
                          />
                        </Cell>
                      </Row>
                    );
                  })}
                </DataTable>
                {key.models.length === 0 && <p className="p-4 text-sm text-muted-foreground">No models are mapped to this key.</p>}
              </div>
              <div className="mt-2">
                <AddMappingForm kind={key.kind} busy={busy} onAdd={(row) => addMapping(key, row)} />
              </div>
            </div>
            <div data-testid="byok-key-events">
              <p className="mb-1 text-sm font-semibold">Events</p>
              {key.events.length === 0 && <p className="text-sm text-muted-foreground">No events yet.</p>}
              {key.events.map((e, i) => {
                const pill = eventPill(e.kind);
                return (
                  <div key={`${e.at}-${i}`} className="flex gap-3 border-b border-border py-2.5 last:border-b-0">
                    <div className="w-24 shrink-0 text-xs text-muted-foreground">{formatEventTime(e.at)}</div>
                    <div className="min-w-0">
                      <Pill tone={pill.tone}>{pill.label}</Pill>
                      <p className="mt-1 text-xs text-muted-foreground">
                        {e.detail}
                        {e.actor_email && !e.detail.includes(e.actor_email) ? ` — ${e.actor_email}` : ""}
                      </p>
                    </div>
                  </div>
                );
              })}
            </div>
          </>
        )}
      </div>
      <div className="flex items-center justify-between gap-2 border-t border-border px-5 py-3">
        <div className="flex items-center gap-2">
          {key && (
            <>
              <Button variant="outline" className="border-destructive/40 text-destructive hover:text-destructive" onClick={() => setDeleting(true)} data-testid="byok-delete-key">
                <Trash2 aria-hidden /> Delete key
              </Button>
              {key.status === "active" ? (
                <Button variant="outline" disabled={busy} onClick={() => void setStatus(key, "disabled")}><Pause aria-hidden /> Disable</Button>
              ) : key.status === "disabled" ? (
                <Button variant="outline" disabled={busy} onClick={() => void setStatus(key, "active")}><Play aria-hidden /> Enable</Button>
              ) : null}
            </>
          )}
        </div>
        <Button variant="outline" onClick={onClose}>Close</Button>
      </div>
      <RotateKeyDialog
        credential={rotating && key ? key : null}
        onOpenChange={(open) => !open && setRotating(false)}
        onRotated={() => {
          setRotating(false);
          changed();
        }}
      />
      <DeleteKeyDialog
        credential={deleting && key ? key : null}
        onOpenChange={(open) => !open && setDeleting(false)}
        onDeleted={() => {
          setDeleting(false);
          onChanged();
          onClose();
        }}
      />
    </SheetContent>
  );
}
