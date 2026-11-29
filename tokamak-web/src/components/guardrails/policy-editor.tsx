import { useState } from "react";
import { Link, useNavigate } from "@tanstack/react-router";
import { ArrowDown, ArrowLeft, ArrowUp, FlaskConical, History, Pencil, Plus, Trash2 } from "lucide-react";
import {
  Badge,
  Button,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
  Input,
  Switch,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  Textarea,
  toast,
} from "@tokamak/ui";
import { ErrorBanner, Panel } from "@tokamak/analytics";

import { errorMessage } from "@/components/capture/capture-access";
import { useLoaded } from "@/components/people/people-data";
import { cn } from "@/lib/utils";
import {
  guardrailService,
  isFeatureDisabled,
  isVersionConflict,
  type GuardrailMeta,
  type GuardrailPolicy,
  type GuardrailPolicyInput,
  type GuardrailRule,
  type GuardrailRuleType,
} from "@/services/guardrail-service";
import { useGuardrailStore } from "@/stores/guardrail-store";
import { useGuardrailMeta, useGuardrailOverview } from "./guardrail-data";
import { GuardrailGate, type GuardrailAccess } from "./guardrail-gate";
import { RULE_TYPES, RULE_TYPE_LABEL, STAGE_LABEL, newRule, overrideCount, policyInput, ruleDetail } from "./guardrail-model";
import { ActionBadge, Callout, EnforcementBanner, Field } from "./guardrail-ui";
import { PolicyHistorySheet } from "./policy-history-sheet";
import { RuleSheet } from "./rule-sheet";

// One guardrail policy (/admin/organization/guardrails/$policyId; `new` starts
// one, from `?preset=`). Rules run in order; each opens a drawer for its own
// settings. Saving sends the version the edit started from, so two admins
// editing at once get a clear conflict instead of overwriting each other.

const BLANK: GuardrailPolicyInput = { name: "", description: "", enabled: true, is_default: false, rules: [], allow_unscreened_voice: false };

export function PolicyEditorPage({ policyId, preset }: { policyId: string; preset?: string }) {
  return (
    <div className="min-w-0 space-y-6" data-testid="guardrail-editor">
      <Link to="/admin/organization/guardrails" className="inline-flex items-center gap-1 text-sm text-muted-foreground hover:text-foreground">
        <ArrowLeft className="size-4" aria-hidden /> Guardrails
      </Link>
      <GuardrailGate>{(access) => <Loader access={access} policyId={policyId} preset={preset} />}</GuardrailGate>
    </div>
  );
}

function Loader({ access, policyId, preset }: { access: GuardrailAccess; policyId: string; preset?: string }) {
  const orgId = access.orgId;
  const isNew = policyId === "new";
  const meta = useGuardrailMeta(orgId);
  const overview = useGuardrailOverview(orgId);
  const loaded = useLoaded(() => guardrailService.get(policyId), [orgId, policyId], !isNew);

  if (loaded.error) return <ErrorBanner message={`Could not load the guardrail: ${loaded.error}`} onRetry={loaded.reload} />;
  if (isNew && preset && !meta.data) {
    return meta.error ? <ErrorBanner message={`Could not load presets: ${meta.error}`} onRetry={meta.reload} /> : <p role="status" className="text-sm text-muted-foreground">Loading preset…</p>;
  }
  if (!isNew && !loaded.data) return <p role="status" className="text-sm text-muted-foreground">Loading guardrail…</p>;

  const fromPreset = isNew && preset ? meta.data?.presets.find((p) => p.key === preset)?.policy : undefined;
  // The first policy of an organization starts as its default.
  const first = isNew && overview.data !== null && overview.data.policies.length === 0;
  const initial: GuardrailPolicyInput = loaded.data
    ? policyInput(loaded.data)
    : fromPreset
      ? { ...policyInput(fromPreset), is_default: first }
      : { ...BLANK, is_default: first };

  return (
    <>
      <EnforcementBanner enforcement={overview.data?.enforcement} />
      <EditorForm
        key={loaded.data ? `${loaded.data.id}:${loaded.data.version}` : `new:${preset ?? ""}`}
        orgId={orgId}
        saved={loaded.data}
        initial={initial}
        meta={meta.data}
        cloakAvailable={overview.data?.cloak_available ?? meta.data?.cloak_available ?? true}
        onReload={loaded.reload}
      />
    </>
  );
}

function EditorForm({ orgId, saved: initialSaved, initial, meta, cloakAvailable, onReload }: {
  orgId: number;
  saved: GuardrailPolicy | null;
  initial: GuardrailPolicyInput;
  meta: GuardrailMeta | null;
  cloakAvailable: boolean;
  onReload: () => void;
}) {
  const navigate = useNavigate();
  const createPolicy = useGuardrailStore((s) => s.createPolicy);
  const updatePolicy = useGuardrailStore((s) => s.updatePolicy);
  const [saved, setSaved] = useState<GuardrailPolicy | null>(initialSaved);
  const [draft, setDraft] = useState<GuardrailPolicyInput>(initial);
  const [editing, setEditing] = useState<{ index: number; rule: GuardrailRule } | null>(null);
  const [historyOpen, setHistoryOpen] = useState(false);
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [conflict, setConflict] = useState(false);

  const isNew = saved === null;
  const baseline = JSON.stringify(saved ? policyInput(saved) : initial);
  const dirty = isNew || JSON.stringify(policyInput(draft)) !== baseline;
  const patch = (p: Partial<GuardrailPolicyInput>) => setDraft((d) => ({ ...d, ...p }));
  const setRules = (fn: (rules: GuardrailRule[]) => GuardrailRule[]) => setDraft((d) => ({ ...d, rules: fn(d.rules) }));
  const move = (i: number, by: -1 | 1) =>
    setRules((rules) => {
      const j = i + by;
      if (j < 0 || j >= rules.length) return rules;
      const next = [...rules];
      [next[i], next[j]] = [next[j], next[i]];
      return next;
    });
  const reset = (p: GuardrailPolicy) => {
    setSaved(p);
    setDraft(policyInput(p));
    setNote("");
    setError(null);
    setConflict(false);
  };

  const save = async () => {
    if (!draft.name.trim()) {
      setError("Give the guardrail a name.");
      return;
    }
    setBusy(true);
    setError(null);
    try {
      if (!saved) {
        const p = await createPolicy(orgId, policyInput(draft));
        toast.success(`Created ${p.name}`);
        void navigate({ to: "/admin/organization/guardrails/$policyId", params: { policyId: p.id }, replace: true });
      } else {
        const p = await updatePolicy(orgId, saved.id, { ...policyInput(draft), version: saved.version, ...(note.trim() ? { note: note.trim() } : {}) });
        toast.success(`Saved ${p.name} as v${p.version}`);
        reset(p);
      }
    } catch (err) {
      if (isVersionConflict(err)) setConflict(true);
      else if (isFeatureDisabled(err)) setError("Guardrails were switched off for this organization by the platform operator; changes cannot be saved.");
      else setError(errorMessage(err, "The guardrail could not be saved."));
    } finally {
      setBusy(false);
    }
  };

  const addRule = (type: GuardrailRuleType) => setEditing({ index: draft.rules.length, rule: newRule(type, draft.rules) });
  const applyRule = (rule: GuardrailRule) => {
    if (!editing) return;
    const { index } = editing;
    setRules((rules) => (index >= rules.length ? [...rules, rule] : rules.map((r, i) => (i === index ? rule : r))));
    setEditing(null);
  };
  const usesCloak = draft.rules.some((r) => r.enabled && (r.action === "cloak" || Object.values(r.entity_actions ?? {}).includes("cloak")));
  const maxRules = meta?.limits.max_rules;

  return (
    <>
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0 space-y-1">
          <h1 className="flex flex-wrap items-center gap-2 text-2xl font-semibold">
            <span className="truncate font-mono">{draft.name.trim() || (isNew ? "New guardrail" : saved.name)}</span>
            {draft.is_default ? <Badge variant="outline" className="border-primary/30 bg-primary/10 text-[11px] text-primary">Default</Badge> : null}
            {!draft.enabled ? <Badge variant="outline" className="bg-muted text-[11px] text-muted-foreground">Disabled</Badge> : null}
            {saved ? <Badge variant="outline" className="text-[11px] tabular-nums">v{saved.version} · saved {saved.updated_at.slice(0, 10)}</Badge> : null}
          </h1>
          <p className="text-sm text-muted-foreground">
            {draft.is_default
              ? "Applies to every key and session in this organization that has no policy of its own."
              : saved
                ? "Applies only to the keys set to it under API keys."
                : "Not applied to any traffic until it is the default or set on a key."}
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {saved ? (
            <>
              <Button variant="outline" size="sm" onClick={() => setHistoryOpen(true)}><History aria-hidden /> History</Button>
              <Button
                variant="outline"
                size="sm"
                title={dirty ? "Tests the saved version" : undefined}
                onClick={() => void navigate({ to: "/admin/organization/guardrails", search: { tab: "test", policy: saved.id } })}
              >
                <FlaskConical aria-hidden /> Test
              </Button>
            </>
          ) : null}
          <Button size="sm" disabled={busy || !dirty || conflict} onClick={() => void save()} data-testid="guardrail-save">
            {busy ? "Saving…" : saved ? `Save as v${saved.version + 1}` : "Create guardrail"}
          </Button>
        </div>
      </div>

      <Callout title="Tip">Start new rules in Flag for a few days, check Matches for false positives, then switch to Mask, Cloak or Block.</Callout>
      {conflict ? (
        <div role="alert" className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-destructive/30 bg-destructive/10 px-3 py-2.5 text-sm">
          <span>Someone else saved this guardrail since you opened it. Load the latest version to continue; your unsaved changes here are discarded.</span>
          <Button size="xs" variant="outline" onClick={onReload}>Load latest version</Button>
        </div>
      ) : null}
      {error ? <ErrorBanner message={error} /> : null}
      {usesCloak && !cloakAvailable ? <Callout tone="warning">Cloak is not configured on this deployment; cloak rules mask instead.</Callout> : null}

      <Panel title="Policy" bodyClassName="grid gap-4 md:grid-cols-2">
        <Field label="Name" htmlFor="guardrail-name">
          <Input id="guardrail-name" value={draft.name} maxLength={meta?.limits.max_name_len ?? 64} onChange={(e) => patch({ name: e.target.value })} className="font-mono" placeholder="acme-default" />
        </Field>
        <div className="flex flex-col gap-2">
          <ToggleLine label="Enabled" hint="A disabled policy screens nothing, including the keys set to it." checked={draft.enabled} onChange={(v) => patch({ enabled: v })} />
          <ToggleLine label="Default for the organization" hint="Screens every key without a policy of its own." checked={draft.is_default} onChange={(v) => patch({ is_default: v })} />
          <ToggleLine
            label="Allow unscreened voice"
            hint="Realtime voice and audio transcription send audio this policy cannot screen. Off, they are refused for keys this policy covers; on, that audio reaches the provider as spoken. Text to speech is always screened."
            checked={draft.allow_unscreened_voice}
            onChange={(v) => patch({ allow_unscreened_voice: v })}
          />
        </div>
        <div className="md:col-span-2">
          <Field label="Description" htmlFor="guardrail-description">
            <Textarea id="guardrail-description" rows={2} maxLength={500} value={draft.description} onChange={(e) => patch({ description: e.target.value })} />
          </Field>
        </div>
      </Panel>

      <Panel
        title="Rules"
        description="Rules run in order. Click a rule to edit it."
        actions={
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button size="sm" variant="outline" disabled={maxRules !== undefined && draft.rules.length >= maxRules}><Plus aria-hidden /> Add rule</Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              {RULE_TYPES.map((t) => (
                <DropdownMenuItem key={t} onSelect={() => addRule(t)}>{meta?.rule_types.find((m) => m.type === t)?.label ?? RULE_TYPE_LABEL[t]}</DropdownMenuItem>
              ))}
            </DropdownMenuContent>
          </DropdownMenu>
        }
        bodyClassName="p-0"
      >
        {draft.rules.length === 0 ? (
          <p className="px-4 py-6 text-center text-sm text-muted-foreground">No rules yet. Add one to start screening.</p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead className="w-10">#</TableHead>
                <TableHead>Rule</TableHead>
                <TableHead>Type</TableHead>
                <TableHead>Applies to</TableHead>
                <TableHead>Action</TableHead>
                <TableHead className="w-14">On</TableHead>
                <TableHead className="w-32"><span className="sr-only">Order and edit</span></TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {draft.rules.map((r, i) => {
                const overrides = overrideCount(r);
                return (
                  <TableRow key={`${r.id}:${i}`} className={cn("cursor-pointer", !r.enabled && "opacity-60")} onClick={() => setEditing({ index: i, rule: r })}>
                    <TableCell className="tabular-nums text-muted-foreground">{i + 1}</TableCell>
                    <TableCell className="whitespace-normal">
                      <p className="font-mono text-sm font-medium">{r.name || r.id}</p>
                      <p className="text-xs text-muted-foreground">{ruleDetail(r, meta?.secret_rules)}</p>
                    </TableCell>
                    <TableCell>{RULE_TYPE_LABEL[r.type]}</TableCell>
                    <TableCell>{STAGE_LABEL[r.stage]}</TableCell>
                    <TableCell>
                      <span className="inline-flex items-center gap-1.5">
                        <ActionBadge action={r.action} />
                        {overrides ? <span className="text-xs text-muted-foreground">+ {overrides} {overrides === 1 ? "override" : "overrides"}</span> : null}
                      </span>
                    </TableCell>
                    <TableCell onClick={(e) => e.stopPropagation()}>
                      <Switch checked={r.enabled} onCheckedChange={(v) => setRules((rules) => rules.map((x, j) => (j === i ? { ...x, enabled: v } : x)))} aria-label={`Rule ${r.id} switched on`} />
                    </TableCell>
                    <TableCell onClick={(e) => e.stopPropagation()}>
                      <span className="flex items-center justify-end gap-0.5">
                        <Button variant="ghost" size="icon-xs" aria-label={`Move ${r.id} up`} disabled={i === 0} onClick={() => move(i, -1)}><ArrowUp aria-hidden /></Button>
                        <Button variant="ghost" size="icon-xs" aria-label={`Move ${r.id} down`} disabled={i === draft.rules.length - 1} onClick={() => move(i, 1)}><ArrowDown aria-hidden /></Button>
                        <Button variant="ghost" size="icon-xs" aria-label={`Edit ${r.id}`} onClick={() => setEditing({ index: i, rule: r })}><Pencil aria-hidden /></Button>
                        <Button variant="ghost" size="icon-xs" aria-label={`Remove ${r.id}`} onClick={() => setRules((rules) => rules.filter((_, j) => j !== i))}><Trash2 aria-hidden /></Button>
                      </span>
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        )}
      </Panel>

      {saved ? (
        <div className="flex flex-wrap items-end gap-3">
          <div className="min-w-64 flex-1">
            <Field label="Change note (optional)" htmlFor="guardrail-note" hint="Shown in History next to the version you save.">
              <Input id="guardrail-note" value={note} maxLength={200} onChange={(e) => setNote(e.target.value)} placeholder="Switch cards to block after a week in flag" />
            </Field>
          </div>
        </div>
      ) : null}

      <section className="space-y-2">
        <div className="flex items-center justify-between gap-3">
          <h2 className="text-sm font-semibold">Policy JSON</h2>
          <span className="text-xs text-muted-foreground">read-only view of what the API stores</span>
        </div>
        <pre className="max-h-96 overflow-auto rounded-lg border border-border bg-muted/50 p-4 font-mono text-xs leading-relaxed">{JSON.stringify(policyInput(draft).rules, null, 2)}</pre>
      </section>

      <RuleSheet
        rule={editing?.rule ?? null}
        meta={meta}
        cloakAvailable={cloakAvailable}
        takenIds={draft.rules.filter((_, i) => i !== editing?.index).map((r) => r.id)}
        onApply={applyRule}
        onClose={() => setEditing(null)}
      />
      {saved ? <PolicyHistorySheet open={historyOpen} onOpenChange={setHistoryOpen} orgId={orgId} policy={saved} onReverted={reset} /> : null}
    </>
  );
}

function ToggleLine({ label, hint, checked, onChange }: { label: string; hint: string; checked: boolean; onChange: (v: boolean) => void }) {
  return (
    <div className="flex items-start justify-between gap-3 rounded-lg border border-border px-3 py-2">
      <div className="min-w-0">
        <p className="text-sm font-medium">{label}</p>
        <p className="text-xs text-muted-foreground">{hint}</p>
      </div>
      <Switch checked={checked} onCheckedChange={onChange} aria-label={label} />
    </div>
  );
}
