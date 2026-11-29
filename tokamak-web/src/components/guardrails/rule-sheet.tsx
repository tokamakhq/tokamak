import { useState } from "react";
import { Plus, Trash2 } from "lucide-react";
import {
  Button,
  Checkbox,
  Input,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Sheet,
  SheetContent,
  SheetDescription,
  SheetFooter,
  SheetHeader,
  SheetTitle,
  Switch,
  Textarea,
  ToggleGroup,
  ToggleGroupItem,
} from "@tokamak/ui";

import { Choice } from "@/components/capture/capture-ui";
import type {
  GuardrailAction,
  GuardrailCustomEntity,
  GuardrailEntityMeta,
  GuardrailMeta,
  GuardrailRule,
  GuardrailStage,
} from "@/services/guardrail-service";
import { ACTION_LABEL, CUSTOM_NAME, RULE_ID, RULE_TYPE_LABEL, STAGE_LABEL, actionsFor, linesOf, stagesFor, validateRule } from "./guardrail-model";
import { Callout, Field } from "./guardrail-ui";

// The drawer that edits one rule of a policy draft. Common fields first
// (id, applies to, action, on), then the rule type's own: PII entities with a
// per-entity action and custom RE2 entities, keyword and regex lists, the size
// cap and the prompt-injection scope. "Apply" hands the edited rule back to the
// editor; nothing is saved until the policy is.

const DEFAULT = "__default__";

export function RuleSheet({ rule, meta, cloakAvailable, takenIds, onApply, onClose }: {
  /** The rule being edited; null closes the sheet. */
  rule: GuardrailRule | null;
  meta: GuardrailMeta | null;
  cloakAvailable: boolean;
  /** Ids the policy's other rules use. */
  takenIds: string[];
  onApply: (rule: GuardrailRule) => void;
  onClose: () => void;
}) {
  return (
    <Sheet open={rule !== null} onOpenChange={(o) => !o && onClose()}>
      <SheetContent className="w-full overflow-y-auto sm:max-w-xl">
        {rule ? <RuleForm key={rule.id} rule={rule} meta={meta} cloakAvailable={cloakAvailable} takenIds={takenIds} onApply={onApply} onClose={onClose} /> : null}
      </SheetContent>
    </Sheet>
  );
}

function RuleForm({ rule, meta, cloakAvailable, takenIds, onApply, onClose }: {
  rule: GuardrailRule;
  meta: GuardrailMeta | null;
  cloakAvailable: boolean;
  takenIds: string[];
  onApply: (rule: GuardrailRule) => void;
  onClose: () => void;
}) {
  const [draft, setDraft] = useState<GuardrailRule>(rule);
  const [wordsText, setWordsText] = useState((rule.words ?? []).join("\n"));
  const [patternsText, setPatternsText] = useState((rule.patterns ?? []).join("\n"));
  const [excludeText, setExcludeText] = useState((rule.exclude ?? []).join("\n"));
  const [error, setError] = useState<string | null>(null);
  const patch = (p: Partial<GuardrailRule>) => setDraft((d) => ({ ...d, ...p }));
  const actions = actionsFor(draft.type, meta?.rule_types);
  const stages = stagesFor(draft.type, meta?.rule_types);

  const apply = () => {
    const next: GuardrailRule = {
      ...draft,
      id: draft.id.trim(),
      ...(draft.type === "keyword" ? { words: linesOf(wordsText) } : {}),
      ...(draft.type === "regex" ? { patterns: linesOf(patternsText) } : {}),
      ...(draft.type === "secrets" ? { exclude: linesOf(excludeText) } : {}),
    };
    const problem = validateRule(next, takenIds);
    if (problem) {
      setError(problem);
      return;
    }
    onApply(next);
  };

  return (
    <>
      <SheetHeader>
        <SheetTitle>Edit rule · <span className="font-mono">{draft.id || RULE_TYPE_LABEL[draft.type]}</span></SheetTitle>
        <SheetDescription>{RULE_TYPE_LABEL[draft.type]} rule. Changes apply to the draft; save the policy to publish them.</SheetDescription>
      </SheetHeader>
      <div className="space-y-5 px-4">
        <div className="grid gap-3 sm:grid-cols-2">
          <Field label="Rule id" htmlFor="rule-id" hint="Lowercase letters, digits, - or _. Shown in matches.">
            <Input id="rule-id" value={draft.id} onChange={(e) => patch({ id: e.target.value })} className="font-mono" aria-invalid={!RULE_ID.test(draft.id.trim())} />
          </Field>
          <Field label="Label (optional)" htmlFor="rule-name">
            <Input id="rule-name" value={draft.name ?? ""} maxLength={80} onChange={(e) => patch({ name: e.target.value })} />
          </Field>
        </div>
        <div className="flex items-center justify-between gap-3 rounded-lg border border-border px-3 py-2">
          <span className="text-sm font-medium">Rule switched on</span>
          <Switch checked={draft.enabled} onCheckedChange={(v) => patch({ enabled: v })} aria-label="Rule switched on" />
        </div>
        {stages.length > 1 ? (
          <Field label="Applies to">
            <ToggleGroup type="single" variant="segmented" size="sm" value={draft.stage} onValueChange={(v) => v && patch({ stage: v as GuardrailStage })} aria-label="Applies to">
              {stages.map((s) => <ToggleGroupItem key={s} value={s}>{s === "both" ? "Both" : STAGE_LABEL[s]}</ToggleGroupItem>)}
            </ToggleGroup>
          </Field>
        ) : (
          <p className="text-xs text-muted-foreground">Applies to requests only.</p>
        )}
        {actions.length > 1 ? (
          <Field label={draft.type === "pii" ? "Default action" : "Action"} hint={actionHint(draft.action, cloakAvailable)}>
            <ToggleGroup type="single" variant="segmented" size="sm" value={draft.action} onValueChange={(v) => v && patch({ action: v as GuardrailAction })} aria-label="Action">
              {actions.map((a) => <ToggleGroupItem key={a} value={a}>{ACTION_LABEL[a]}</ToggleGroupItem>)}
            </ToggleGroup>
          </Field>
        ) : (
          <p className="text-xs text-muted-foreground">A request over the cap is blocked.</p>
        )}

        {draft.type === "secrets" ? (
          <>
            <Callout tone="muted">
              {meta?.secret_rules ? `All ${meta.secret_rules.toLocaleString("en-US")} secret patterns` : "Every secret pattern"} plus <code className="font-mono">.env</code> style assignments. Secrets are masked or blocked, never cloaked.
            </Callout>
            <Field label="Skip these detectors" hint="Optional: one detector id per line, for a pattern that misfires on your data.">
              <Textarea rows={3} value={excludeText} onChange={(e) => setExcludeText(e.target.value)} className="font-mono text-xs" aria-label="Skip these detectors" />
            </Field>
          </>
        ) : null}

        {draft.type === "pii" ? <PiiFields rule={draft} entities={meta?.entities ?? []} actions={actions} cloakAvailable={cloakAvailable} onChange={patch} /> : null}

        {draft.type === "keyword" ? (
          <>
            <Field label="Words" hint="One word or phrase per line. Matching ignores case.">
              <Textarea rows={6} value={wordsText} onChange={(e) => setWordsText(e.target.value)} aria-label="Words" />
            </Field>
            <div className="flex items-center justify-between gap-3 rounded-lg border border-border px-3 py-2">
              <div>
                <p className="text-sm font-medium">Whole words only</p>
                <p className="text-xs text-muted-foreground">“rival” does not match “rivalry”.</p>
              </div>
              <Switch checked={Boolean(draft.whole_word)} onCheckedChange={(v) => patch({ whole_word: v })} aria-label="Whole words only" />
            </div>
          </>
        ) : null}

        {draft.type === "regex" ? (
          <>
            <Field label="Patterns" hint="One RE2 pattern per line (no lookaround or backreferences).">
              <Textarea rows={5} value={patternsText} onChange={(e) => setPatternsText(e.target.value)} className="font-mono text-xs" aria-label="Patterns" />
            </Field>
            <Field label="Mask with" htmlFor="rule-mask" hint="Replacement text when the action is Mask. Empty uses [REDACTED].">
              <Input id="rule-mask" value={draft.mask_with ?? ""} maxLength={64} onChange={(e) => patch({ mask_with: e.target.value })} className="font-mono" />
            </Field>
          </>
        ) : null}

        {draft.type === "max_chars" ? (
          <Field label="Largest request" htmlFor="rule-limit" hint="Characters of screened text in one request.">
            <Input id="rule-limit" type="number" min={1} value={draft.limit ?? ""} onChange={(e) => patch({ limit: Number(e.target.value) || 0 })} className="w-48" />
          </Field>
        ) : null}

        {draft.type === "prompt_injection" ? (
          <Field label="Screen">
            <div role="radiogroup" aria-label="Screen" className="grid gap-2 sm:grid-cols-2">
              <Choice active={draft.segments !== "all"} onClick={() => patch({ segments: "untrusted" })} title="Untrusted content" body="Tool results, fetched pages and documents. Fewer false positives." />
              <Choice active={draft.segments === "all"} onClick={() => patch({ segments: "all" })} title="Every message" body="Also what members type themselves." />
            </div>
          </Field>
        ) : null}

        {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
      </div>
      <SheetFooter className="flex-row justify-end gap-2">
        <Button variant="outline" onClick={onClose}>Cancel</Button>
        <Button onClick={apply}>Apply</Button>
      </SheetFooter>
    </>
  );
}

function actionHint(action: GuardrailAction, cloakAvailable: boolean): string {
  switch (action) {
    case "flag":
      return "Records the match; the request goes through unchanged.";
    case "mask":
      return "Replaces the match with a placeholder such as [EMAIL].";
    case "cloak":
      return cloakAvailable
        ? "Swaps the match for a consistent stand-in and restores it in the answer."
        : "Cloak is not configured on this deployment; cloak rules mask instead.";
    case "block":
      return "Refuses the request; it is not sent to a provider or charged.";
  }
}

function PiiFields({ rule, entities, actions, cloakAvailable, onChange }: {
  rule: GuardrailRule;
  entities: GuardrailEntityMeta[];
  actions: GuardrailAction[];
  cloakAvailable: boolean;
  onChange: (p: Partial<GuardrailRule>) => void;
}) {
  const selected = new Set(rule.entities ?? []);
  const overrides = rule.entity_actions ?? {};
  const custom = rule.custom ?? [];
  const toggle = (key: string, on: boolean) => {
    const next = on ? [...(rule.entities ?? []), key] : (rule.entities ?? []).filter((e) => e !== key);
    onChange({ entities: next, ...(on ? {} : { entity_actions: without(overrides, key) }) });
  };
  const setOverride = (key: string, value: string) => {
    const rest = without(overrides, key);
    onChange({ entity_actions: value === DEFAULT ? rest : { ...rest, [key]: value as GuardrailAction } });
  };
  const setCustom = (i: number, p: Partial<GuardrailCustomEntity>) => onChange({ custom: custom.map((c, j) => (j === i ? { ...c, ...p } : c)) });

  return (
    <>
      <Field label="Entities">
        <div className="divide-y divide-border rounded-lg border border-border">
          {entities.length === 0 ? <p className="px-3 py-2 text-xs text-muted-foreground">Loading the entity catalog…</p> : null}
          {entities.map((e) => {
            const on = selected.has(e.key);
            const allowed = actions.filter((a) => a !== "cloak" || e.cloakable);
            return (
              <div key={e.key} className="flex items-center gap-3 px-3 py-2">
                <Checkbox id={`entity-${e.key}`} checked={on} onCheckedChange={(v) => toggle(e.key, v === true)} />
                <label htmlFor={`entity-${e.key}`} className="min-w-0 flex-1 cursor-pointer text-sm">
                  {e.label}
                  {e.check ? <span className="ml-1.5 text-xs text-muted-foreground">{e.check}</span> : null}
                  {e.needs_context ? <span className="ml-1.5 text-xs text-muted-foreground">needs context</span> : null}
                </label>
                {on ? (
                  <Select value={overrides[e.key] ?? DEFAULT} onValueChange={(v) => setOverride(e.key, v)}>
                    <SelectTrigger size="sm" className="w-32" aria-label={`Action for ${e.label}`}><SelectValue /></SelectTrigger>
                    <SelectContent>
                      <SelectItem value={DEFAULT}>Default ({ACTION_LABEL[rule.action].toLowerCase()})</SelectItem>
                      {allowed.map((a) => <SelectItem key={a} value={a}>{ACTION_LABEL[a]}</SelectItem>)}
                    </SelectContent>
                  </Select>
                ) : (
                  <span className="w-32 text-right text-xs text-muted-foreground">off</span>
                )}
              </div>
            );
          })}
        </div>
      </Field>
      {!cloakAvailable && rule.action === "cloak" ? <Callout tone="warning">Cloak is not configured on this deployment; cloak rules mask instead.</Callout> : null}

      <Field label="Custom entities" hint="RE2 patterns for identifiers of your own, such as employee ids.">
        <div className="space-y-2">
          {custom.map((c, i) => (
            <div key={i} className="grid grid-cols-[1fr_1.5fr] gap-2 rounded-lg border border-border p-2 sm:grid-cols-[8rem_1fr_6rem_8rem_auto]">
              <Input value={c.name} placeholder="employee_id" onChange={(e) => setCustom(i, { name: e.target.value })} className="font-mono text-xs" aria-label="Custom entity name" aria-invalid={Boolean(c.name) && !CUSTOM_NAME.test(c.name)} />
              <Input value={c.pattern} placeholder="\bEMP-\d{6}\b" onChange={(e) => setCustom(i, { pattern: e.target.value })} className="font-mono text-xs" aria-label="Custom entity pattern" />
              <Select value={c.checksum || "none"} onValueChange={(v) => setCustom(i, { checksum: v === "luhn" ? "luhn" : "" })}>
                <SelectTrigger size="sm" aria-label="Checksum"><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value="none">No check</SelectItem>
                  <SelectItem value="luhn">Luhn</SelectItem>
                </SelectContent>
              </Select>
              <Input value={c.mask_with ?? ""} placeholder="[EMPLOYEE_ID]" onChange={(e) => setCustom(i, { mask_with: e.target.value })} className="font-mono text-xs" aria-label="Mask with" />
              <Button variant="ghost" size="icon-sm" aria-label={`Remove ${c.name || "custom entity"}`} onClick={() => onChange({ custom: custom.filter((_, j) => j !== i) })}>
                <Trash2 aria-hidden />
              </Button>
            </div>
          ))}
          <Button variant="outline" size="xs" onClick={() => onChange({ custom: [...custom, { name: "", pattern: "", checksum: "", mask_with: "" }] })}>
            <Plus aria-hidden /> Add custom entity
          </Button>
        </div>
      </Field>

      <Field label="Confidence threshold" htmlFor="rule-threshold" hint="Matches scored below this are ignored (0 to 1). Context words raise a score.">
        <Input id="rule-threshold" type="number" min={0} max={1} step={0.05} value={rule.threshold ?? 0.5} onChange={(e) => onChange({ threshold: Number(e.target.value) })} className="w-28" />
      </Field>

      <Field label="When a block rule matches">
        <div role="radiogroup" aria-label="When a block rule matches" className="grid gap-2">
          <Choice active={rule.block_scope !== "latest_turn"} onClick={() => onChange({ block_scope: "whole_request" })} title="Scan the whole request" body="Safer. A match anywhere in the conversation blocks it." />
          <Choice active={rule.block_scope === "latest_turn"} onClick={() => onChange({ block_scope: "latest_turn" })} title="Only the newest turn" body="Keeps long agent sessions usable, but older messages are not blocked." />
        </div>
      </Field>
    </>
  );
}

function without(o: Record<string, GuardrailAction>, key: string): Record<string, GuardrailAction> {
  return Object.fromEntries(Object.entries(o).filter(([k]) => k !== key));
}
