import { useState } from "react";
import { RefreshCw } from "lucide-react";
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
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Switch,
  ToggleGroup,
  ToggleGroupItem,
  toast,
} from "@tokamak/ui";
import { ErrorBanner, Panel } from "@tokamak/analytics";

import { Choice } from "@/components/capture/capture-ui";
import { errorMessage } from "@/components/capture/capture-access";
import type { GuardrailSettings, GuardrailSettingsInput } from "@/services/guardrail-service";
import { useGuardrailStore } from "@/stores/guardrail-store";
import { useGuardrailSettings } from "./guardrail-data";
import { RETENTION_DAYS, SCAN_BUDGETS, formatMiB } from "./guardrail-model";
import { Callout, Field } from "./guardrail-ui";

// Guardrails → Settings: what happens when screening cannot run, what is kept
// and for how long, the scan budget, and the key behind cloaked stand-ins.
// Each change saves at once and is audit-logged by the server.

export function SettingsTab({ orgId }: { orgId: number }) {
  const settings = useGuardrailSettings(orgId);
  if (settings.error && !settings.data) return <ErrorBanner message={`Could not load guardrail settings: ${settings.error}`} onRetry={settings.reload} />;
  if (!settings.data) return <p role="status" className="text-sm text-muted-foreground">Loading settings…</p>;
  return <SettingsBody orgId={orgId} settings={settings.data.settings} cloakAvailable={settings.data.cloak_available} />;
}

export function SettingsBody({ orgId, settings: s, cloakAvailable }: { orgId: number; settings: GuardrailSettings; cloakAvailable: boolean }) {
  const saveSettings = useGuardrailStore((st) => st.saveSettings);
  const rotateCloakKey = useGuardrailStore((st) => st.rotateCloakKey);
  const [busy, setBusy] = useState(false);
  const [rotating, setRotating] = useState(false);
  const [confirmRotate, setConfirmRotate] = useState(false);

  const save = async (patch: Partial<GuardrailSettingsInput>, done?: string) => {
    setBusy(true);
    try {
      const input: GuardrailSettingsInput = {
        fail_mode: s.fail_mode,
        log_matched_content: s.log_matched_content,
        retention_days: s.retention_days,
        max_scan_bytes: s.max_scan_bytes,
        on_truncate: s.on_truncate,
        ...patch,
      };
      await saveSettings(orgId, input);
      toast.success(done ?? "Guardrail settings saved");
    } catch (err) {
      toast.error(errorMessage(err, "The setting could not be saved."));
    } finally {
      setBusy(false);
    }
  };
  const rotate = async () => {
    setRotating(true);
    try {
      const next = await rotateCloakKey(orgId);
      toast.success(`Cloak key rotated to version ${next.cloak_key_version}`);
      setConfirmRotate(false);
    } catch (err) {
      toast.error(errorMessage(err, "The cloak key could not be rotated."));
    } finally {
      setRotating(false);
    }
  };
  const retentionOptions = RETENTION_DAYS.includes(s.retention_days) ? RETENTION_DAYS : [...RETENTION_DAYS, s.retention_days].sort((a, b) => a - b);
  const budgetOptions = SCAN_BUDGETS.includes(s.max_scan_bytes) ? SCAN_BUDGETS : [...SCAN_BUDGETS, s.max_scan_bytes].sort((a, b) => a - b);

  return (
    <>
      <div className="grid gap-4 xl:grid-cols-2">
        <Panel title="If screening is unavailable" bodyClassName="space-y-2">
          <div role="radiogroup" aria-label="If screening is unavailable" className="grid gap-2">
            <Choice
              active={s.fail_mode === "open"}
              disabled={busy}
              onClick={() => s.fail_mode !== "open" && void save({ fail_mode: "open" }, "Requests go through if screening is unavailable")}
              title="Let requests through"
              body="Requests are forwarded unscreened and the failure is counted. Recommended for most teams."
            />
            <Choice
              active={s.fail_mode === "closed"}
              disabled={busy}
              onClick={() => s.fail_mode !== "closed" && void save({ fail_mode: "closed" }, "Requests are refused if screening is unavailable")}
              title="Refuse requests (503 guardrail_unavailable)"
              body="Callers get 503 guardrail_unavailable, reported as an outage, not a policy refusal. For regulated data."
            />
          </div>
        </Panel>

        <Panel title="Records" bodyClassName="space-y-4">
          <div className="flex items-start justify-between gap-4">
            <div className="min-w-0">
              <p className="text-sm font-medium">Log matched content</p>
              <p className="mt-0.5 text-xs text-muted-foreground">Keep a short excerpt of each match for review. Secrets stay redacted. Applies to new matches only.</p>
            </div>
            <Switch
              checked={s.log_matched_content}
              disabled={busy}
              onCheckedChange={(v) => void save({ log_matched_content: v }, v ? "Matched content is logged" : "Matched content is no longer logged")}
              aria-label="Log matched content"
            />
          </div>
          {s.log_matched_content ? (
            <Callout tone="warning">Matches now keep excerpts of what members sent, which can include personal data. Only this organization&rsquo;s owners and admins can read them, and they are deleted with the matches.</Callout>
          ) : null}
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label="Keep matches for">
              <Select value={String(s.retention_days)} disabled={busy} onValueChange={(v) => void save({ retention_days: Number(v) })}>
                <SelectTrigger className="w-full" aria-label="Keep matches for"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {retentionOptions.map((d) => <SelectItem key={d} value={String(d)}>{d} days</SelectItem>)}
                </SelectContent>
              </Select>
            </Field>
            <Field label="Scan up to">
              <Select value={String(s.max_scan_bytes)} disabled={busy} onValueChange={(v) => void save({ max_scan_bytes: Number(v) })}>
                <SelectTrigger className="w-full" aria-label="Scan up to"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {budgetOptions.map((b) => <SelectItem key={b} value={String(b)}>{formatMiB(b)} per request</SelectItem>)}
                </SelectContent>
              </Select>
            </Field>
          </div>
          <Field label="If a request is larger">
            <ToggleGroup
              type="single"
              variant="segmented"
              size="sm"
              value={s.on_truncate}
              disabled={busy}
              onValueChange={(v) => v && v !== s.on_truncate && void save({ on_truncate: v as GuardrailSettingsInput["on_truncate"] })}
              aria-label="If a request is larger"
            >
              <ToggleGroupItem value="allow">Forward and mark as partly scanned</ToggleGroupItem>
              <ToggleGroupItem value="block">Block</ToggleGroupItem>
            </ToggleGroup>
          </Field>
        </Panel>

        <Panel title="Cloak key" description="Stand-ins are derived from this secret, so the same value always maps to the same stand-in." bodyClassName="space-y-3">
          {!cloakAvailable ? <Callout tone="warning">Cloak is not configured on this deployment; cloak rules mask instead.</Callout> : null}
          <div className="flex flex-wrap items-center justify-between gap-3">
            <p className="text-sm">
              <span className="font-mono">ck_v{s.cloak_key_version}</span>
              <span className="text-muted-foreground"> {s.cloak_key_rotated_at && !s.cloak_key_rotated_at.startsWith("0001") ? `rotated ${s.cloak_key_rotated_at.slice(0, 10)}` : "never rotated"} · never shown</span>
            </p>
            <Button size="sm" variant="outline" disabled={!cloakAvailable || rotating} onClick={() => setConfirmRotate(true)}>
              <RefreshCw aria-hidden /> Rotate key
            </Button>
          </div>
          <p className="text-xs text-muted-foreground">Rotating changes every stand-in. Expect one prompt-cache miss per active conversation.</p>
        </Panel>

        <Panel title="Permissions" bodyClassName="space-y-1 text-sm">
          <p>Owners and admins manage policies, key policies and these settings, and read matches and history.</p>
          <p className="text-muted-foreground">The platform operator sees counts only, never rules, patterns or matched content.</p>
          {s.updated_at && !s.updated_at.startsWith("0001") ? <p className="pt-2 text-xs text-muted-foreground">Last changed {s.updated_at.slice(0, 10)}{s.updated_by ? ` by ${s.updated_by}` : ""}.</p> : null}
        </Panel>
      </div>

      <AlertDialog open={confirmRotate} onOpenChange={setConfirmRotate}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Rotate the cloak key?</AlertDialogTitle>
            <AlertDialogDescription>
              Every cloaked value gets a new stand-in from the next request. Conversations in progress see different stand-ins for the same values and miss the prompt cache once. The old key cannot be restored.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={rotating}
              onClick={(e) => {
                e.preventDefault();
                void rotate();
              }}
            >
              {rotating ? "Rotating…" : "Rotate key"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  );
}
