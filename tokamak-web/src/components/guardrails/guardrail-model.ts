import type {
  GuardrailAction,
  GuardrailEnforcement,
  GuardrailPolicy,
  GuardrailPolicyInput,
  GuardrailRule,
  GuardrailRuleType,
  GuardrailRuleTypeMeta,
  GuardrailStage,
  GuardrailTestFormat,
  GuardrailTestMatch,
} from "@/services/guardrail-service";
import type { AgentAssignments } from "@/services/admin-service";

// Pure helpers the guardrail pages share: labels, the rule chips, the default
// shape of a new rule, and the sandbox's sample input. Kept free of React so
// they are unit-tested on their own.

export const GUARDRAIL_TABS = ["policies", "matches", "test", "keys", "settings"] as const;
export type GuardrailTab = (typeof GUARDRAIL_TABS)[number];

export const GUARDRAIL_TAB_LABEL: Record<GuardrailTab, string> = {
  policies: "Policies",
  matches: "Matches",
  test: "Test",
  keys: "API keys",
  settings: "Settings",
};

export const ACTIONS: GuardrailAction[] = ["flag", "mask", "cloak", "block"];
export const STAGES: GuardrailStage[] = ["input", "output", "both"];

export const ACTION_LABEL: Record<GuardrailAction, string> = { flag: "Flag", mask: "Mask", cloak: "Cloak", block: "Block" };
/** One hue per action: block red, mask amber, cloak teal, flag blue. */
export const ACTION_CLASS: Record<GuardrailAction, string> = {
  block: "border-destructive/30 bg-destructive/10 text-destructive",
  mask: "border-warning/30 bg-warning/10 text-warning",
  cloak: "border-chart-7/30 bg-chart-7/10 text-chart-7",
  flag: "border-info/30 bg-info/10 text-info",
};

export const STAGE_LABEL: Record<GuardrailStage, string> = { input: "Requests", output: "Responses", both: "Requests and responses" };
export const STAGE_SHORT: Record<GuardrailStage, string> = { input: "Input", output: "Output", both: "Both" };

export const RULE_TYPE_LABEL: Record<GuardrailRuleType, string> = {
  secrets: "Secrets",
  pii: "PII",
  keyword: "Keyword",
  regex: "Regex",
  max_chars: "Size cap",
  prompt_injection: "Prompt injection",
};

export const RULE_TYPES: GuardrailRuleType[] = ["secrets", "pii", "keyword", "regex", "max_chars", "prompt_injection"];

export const FORMAT_LABEL: Record<GuardrailTestFormat, string> = {
  text: "Plain text",
  chat: "Chat Completions",
  messages: "Anthropic Messages",
  responses: "Responses",
};

export const ENFORCEMENT_NOTICE: Record<Exclude<GuardrailEnforcement, "enforce">, string> = {
  flag_only:
    "Your platform operator has set guardrails to Flag only. Blocks, masks and cloaks are recorded as flags and requests reach providers unchanged until enforcement is restored.",
  off: "Your platform operator has switched guardrail screening off for the platform. Requests are forwarded unchanged and nothing is recorded until it is switched back on.",
};

/** Actions a rule type accepts: the catalog's answer, else the engine's own rules. */
export function actionsFor(type: GuardrailRuleType, meta?: GuardrailRuleTypeMeta[]): GuardrailAction[] {
  const known = meta?.find((m) => m.type === type)?.actions;
  if (known?.length) return known;
  if (type === "secrets") return ["flag", "mask", "block"];
  if (type === "prompt_injection") return ["flag", "block"];
  if (type === "max_chars") return ["block"];
  return ACTIONS;
}

/** Stages a rule type screens: the catalog's answer, else the engine's own rules. */
export function stagesFor(type: GuardrailRuleType, meta?: GuardrailRuleTypeMeta[]): GuardrailStage[] {
  const known = meta?.find((m) => m.type === type)?.stages;
  if (known?.length) return known;
  return type === "max_chars" ? ["input"] : STAGES;
}

/** A lowercase rule id no other rule of the policy uses: `pii`, `pii-2`, … */
export function nextRuleId(type: GuardrailRuleType, rules: Pick<GuardrailRule, "id">[]): string {
  const base = type.replace(/_/g, "-");
  const taken = new Set(rules.map((r) => r.id));
  if (!taken.has(base)) return base;
  for (let i = 2; ; i++) if (!taken.has(`${base}-${i}`)) return `${base}-${i}`;
}

/** A new rule of a type, starting in Flag as the tip recommends. */
export function newRule(type: GuardrailRuleType, rules: Pick<GuardrailRule, "id">[]): GuardrailRule {
  const base: GuardrailRule = { id: nextRuleId(type, rules), type, stage: "input", action: "flag", enabled: true };
  switch (type) {
    case "secrets":
      return { ...base, stage: "both" };
    case "pii":
      return { ...base, entities: ["email", "phone"], threshold: 0.5, block_scope: "whole_request" };
    case "keyword":
      return { ...base, words: [], whole_word: true };
    case "regex":
      return { ...base, patterns: [] };
    case "max_chars":
      return { ...base, action: "block", limit: 2_000_000 };
    case "prompt_injection":
      return { ...base, segments: "untrusted" };
  }
}

/** One line under the rule's name in the editor's table. */
export function ruleDetail(rule: GuardrailRule, secretRules?: number): string {
  switch (rule.type) {
    case "secrets":
      return secretRules ? `All ${secretRules.toLocaleString("en-US")} secret patterns plus .env assignments` : "Secret patterns plus .env assignments";
    case "pii": {
      const n = rule.entities?.length ?? 0;
      const c = rule.custom?.length ?? 0;
      return `${n} ${n === 1 ? "entity" : "entities"}${c ? `, ${c} custom` : ""}`;
    }
    case "keyword": {
      const words = rule.words ?? [];
      const shown = words.slice(0, 3).join(", ");
      return words.length ? `${shown}${words.length > 3 ? ` +${words.length - 3}` : ""}${rule.whole_word ? " (whole words)" : ""}` : "No words yet";
    }
    case "regex": {
      const n = rule.patterns?.length ?? 0;
      return `${n} ${n === 1 ? "pattern" : "patterns"}`;
    }
    case "max_chars":
      return `${(rule.limit ?? 0).toLocaleString("en-US")} characters`;
    case "prompt_injection":
      return rule.segments === "all" ? "Every message" : "Tool results and documents only";
  }
}

/** Per-entity overrides that differ from the rule's own action. */
export function overrideCount(rule: GuardrailRule): number {
  return Object.values(rule.entity_actions ?? {}).filter((a) => a !== rule.action).length;
}

export interface RuleChip {
  key: string;
  label: string;
  action: GuardrailAction;
}

/**
 * The chips on a policy card: one per enabled rule ("Secrets · mask"), plus
 * one per distinct entity-action override of a PII rule ("Card, SSN · block").
 */
export function ruleChips(rules: GuardrailRule[]): RuleChip[] {
  const chips: RuleChip[] = [];
  for (const r of rules) {
    if (!r.enabled) continue;
    const label = r.type === "max_chars" ? `Size cap ${compactChars(r.limit ?? 0)}` : RULE_TYPE_LABEL[r.type];
    chips.push({ key: r.id, label: r.type === "max_chars" ? label : `${label} · ${r.action}`, action: r.action });
    if (r.type === "pii") {
      const byAction = new Map<GuardrailAction, string[]>();
      for (const [entity, action] of Object.entries(r.entity_actions ?? {})) {
        if (action === r.action) continue;
        byAction.set(action, [...(byAction.get(action) ?? []), entity]);
      }
      for (const [action, entities] of byAction) {
        const names = entities.slice(0, 2).join(", ") + (entities.length > 2 ? ` +${entities.length - 2}` : "");
        chips.push({ key: `${r.id}:${action}`, label: `${names} · ${action}`, action });
      }
    }
  }
  return chips;
}

function compactChars(n: number): string {
  if (n >= 1_000_000) return `${+(n / 1_000_000).toFixed(1)}M chars`;
  if (n >= 1_000) return `${+(n / 1_000).toFixed(1)}K chars`;
  return `${n} chars`;
}

/** What a POST or PUT sends for a policy (server-owned fields dropped). */
export function policyInput(
  p: Pick<GuardrailPolicy, "name" | "description" | "enabled" | "is_default" | "rules" | "allow_unscreened_voice">,
): GuardrailPolicyInput {
  return {
    name: p.name.trim(),
    description: p.description,
    enabled: p.enabled,
    is_default: p.is_default,
    rules: p.rules.map(cleanRule),
    allow_unscreened_voice: p.allow_unscreened_voice ?? false,
  };
}

/** Drops the fields a rule type does not read, so the stored JSON stays tidy. */
export function cleanRule(r: GuardrailRule): GuardrailRule {
  const base: GuardrailRule = { id: r.id, type: r.type, stage: r.stage, action: r.action, enabled: r.enabled, ...(r.name ? { name: r.name } : {}) };
  switch (r.type) {
    case "secrets":
      return { ...base, ...(r.exclude?.length ? { exclude: r.exclude } : {}) };
    case "pii": {
      const entities = r.entities ?? [];
      const custom = (r.custom ?? []).filter((c) => c.name.trim() || c.pattern.trim());
      const known = new Set([...entities, ...custom.map((c) => c.name)]);
      const entity_actions = Object.fromEntries(Object.entries(r.entity_actions ?? {}).filter(([k, a]) => known.has(k) && a !== r.action));
      return {
        ...base,
        entities,
        ...(custom.length ? { custom } : {}),
        ...(Object.keys(entity_actions).length ? { entity_actions } : {}),
        ...(r.threshold ? { threshold: r.threshold } : {}),
        block_scope: r.block_scope ?? "whole_request",
      };
    }
    case "keyword":
      return { ...base, words: (r.words ?? []).map((w) => w.trim()).filter(Boolean), whole_word: Boolean(r.whole_word) };
    case "regex":
      return { ...base, patterns: (r.patterns ?? []).filter((p) => p.trim()), ...(r.mask_with ? { mask_with: r.mask_with } : {}) };
    case "max_chars":
      return { ...base, limit: r.limit ?? 0 };
    case "prompt_injection":
      return { ...base, segments: r.segments ?? "untrusted" };
  }
}

/** One value per non-empty line. */
export function linesOf(text: string): string[] {
  return text.split(/\r?\n/).map((l) => l.trim()).filter(Boolean);
}

/** Matches per action, for the sandbox's decision badges. */
export function countByAction(matches: Pick<GuardrailTestMatch, "action">[]): Partial<Record<GuardrailAction, number>> {
  const out: Partial<Record<GuardrailAction, number>> = {};
  for (const m of matches) out[m.action] = (out[m.action] ?? 0) + 1;
  return out;
}

export const DECISION_LABEL: Record<"none" | GuardrailAction, string> = {
  none: "Decision: forward unchanged",
  flag: "Decision: forward and record",
  mask: "Decision: forward with changes",
  cloak: "Decision: forward with changes",
  block: "Decision: block the request",
};

export const ACTION_PAST: Record<GuardrailAction, string> = { flag: "flagged", mask: "masked", cloak: "cloaked", block: "blocked" };

/** Every value here is invented; it exercises secrets, email, phone and IBAN rules. */
const SAMPLE_USER = "Fix the failing invoice test. The customer is Jane Doe, jane.doe@acme.com, 0912 345 678.";
const SAMPLE_ENV = [
  "DATABASE_URL=postgres://app:Pa55w0rd!q7@db.internal:5432/billing",
  "AWS_ACCESS_KEY_ID=AKIAZ7Q4W2E6R3T5Y7UA",
  "GITHUB_TOKEN=ghp_aB3dE5gH7jK9mN1pQ3sT5vW7yZ0bC2eF4hJ6",
].join("\n");
const SAMPLE_CSV = "id,name,email,iban\nEMP-004211,Jane Doe,jane.doe@acme.com,DE89 3704 0044 0532 0130 00\nbuild 2026.10.02.1453 ok";

/** The sandbox's starting input in each request format. */
export function sampleInput(format: GuardrailTestFormat): string {
  const text = `${SAMPLE_USER}\n\n# tool_result · Read .env\n${SAMPLE_ENV}\n\n# tool_result · Read fixtures/customers.csv\n${SAMPLE_CSV}`;
  switch (format) {
    case "text":
      return text;
    case "chat":
      return JSON.stringify(
        {
          model: "gpt-5",
          messages: [
            { role: "user", content: SAMPLE_USER },
            { role: "assistant", content: null, tool_calls: [{ id: "call_1", type: "function", function: { name: "read_file", arguments: "{\"path\":\".env\"}" } }] },
            { role: "tool", tool_call_id: "call_1", content: SAMPLE_ENV },
            { role: "user", content: SAMPLE_CSV },
          ],
        },
        null,
        2,
      );
    case "messages":
      return JSON.stringify(
        {
          model: "claude-sonnet-4-5",
          max_tokens: 1024,
          messages: [
            { role: "user", content: SAMPLE_USER },
            { role: "assistant", content: [{ type: "tool_use", id: "toolu_1", name: "Read", input: { file_path: ".env" } }] },
            {
              role: "user",
              content: [
                { type: "tool_result", tool_use_id: "toolu_1", content: SAMPLE_ENV },
                { type: "text", text: SAMPLE_CSV },
              ],
            },
          ],
        },
        null,
        2,
      );
    case "responses":
      return JSON.stringify(
        {
          model: "gpt-5",
          input: [
            { role: "user", content: [{ type: "input_text", text: SAMPLE_USER }] },
            { type: "function_call_output", call_id: "call_1", output: SAMPLE_ENV },
            { role: "user", content: [{ type: "input_text", text: SAMPLE_CSV }] },
          ],
        },
        null,
        2,
      );
  }
}

/** Pretty-prints a JSON refusal body; anything else is shown as sent. */
export function prettyJson(text: string): string {
  try {
    return JSON.stringify(JSON.parse(text), null, 2);
  } catch {
    return text;
  }
}

export const RETENTION_DAYS = [7, 30, 90, 180, 365];
export const MIB = 1024 * 1024;
export const SCAN_BUDGETS = [1, 4, 8, 16].map((n) => n * MIB);

/** A scan budget in bytes as "4 MiB". */
export function formatMiB(bytes: number): string {
  return `${+(bytes / MIB).toFixed(2)} MiB`;
}

export interface OrgKeyOption {
  id: string;
  name: string;
  ownerEmail?: string;
  ownerUserId?: number;
}

/**
 * Every inference key the organization's agent-assignment projection lists,
 * across the agent groups and the unassigned group, once each, by name.
 * Management keys never carry inference, so they cannot carry a policy.
 */
export function collectOrgKeys(a: Pick<AgentAssignments, "agents" | "unassigned"> | null | undefined): OrgKeyOption[] {
  if (!a) return [];
  const seen = new Map<string, OrgKeyOption>();
  for (const group of [...(a.agents ?? []), ...(a.unassigned ? [a.unassigned] : [])]) {
    for (const k of group.keys ?? []) {
      if (k.kind !== "inference" || seen.has(k.id)) continue;
      seen.set(k.id, { id: k.id, name: k.name || k.id, ownerEmail: k.owner_email, ownerUserId: k.owner_user_id });
    }
  }
  return [...seen.values()].sort((x, y) => x.name.localeCompare(y.name));
}

export const RULE_ID = /^[a-z][a-z0-9_-]{0,47}$/;
export const CUSTOM_NAME = /^[a-z][a-z0-9_]{0,31}$/;

/** The local checks the engine would refuse anyway, said before a round trip. */
export function validateRule(rule: GuardrailRule, takenIds: string[]): string | null {
  if (!RULE_ID.test(rule.id)) return "The rule id must start with a letter and use lowercase letters, digits, - or _ (48 at most).";
  if (takenIds.includes(rule.id)) return `Another rule already uses the id “${rule.id}”.`;
  switch (rule.type) {
    case "pii": {
      if (!(rule.entities?.length || rule.custom?.length)) return "Choose at least one entity.";
      for (const c of rule.custom ?? []) {
        if (!CUSTOM_NAME.test(c.name)) return `Custom entity name “${c.name}” must be lowercase letters, digits or _.`;
        if (!c.pattern.trim()) return `Custom entity “${c.name}” needs a pattern.`;
      }
      const t = rule.threshold ?? 0.5;
      if (!(t >= 0 && t <= 1)) return "The threshold is between 0 and 1.";
      return null;
    }
    case "keyword":
      return rule.words?.length ? null : "Add at least one word.";
    case "regex":
      return rule.patterns?.length ? null : "Add at least one pattern.";
    case "max_chars":
      return rule.limit && rule.limit > 0 ? null : "The cap is a positive number of characters.";
    default:
      return null;
  }
}
