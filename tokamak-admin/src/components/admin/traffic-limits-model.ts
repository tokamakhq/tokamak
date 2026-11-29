import {
  TRAFFIC_SCOPES,
  type TrafficEnforcement,
  type TrafficLimit,
  type TrafficPolicy,
  type TrafficPolicyBounds,
  type TrafficScope,
} from "@/services/traffic-policy-service";

// The pure half of the traffic-limits page: turning a policy into editable
// text, validating it, and describing what a save would change.
//
// It is separated from the component because this is the part that must not be
// wrong. These limits are the platform's admission control; a form that
// silently coerces a bad value into a number is how a stray keystroke removes
// a limit. Every rule below is tested directly.

export type Dimension = "concurrent" | "rpm" | "tpm";

export const DIMENSIONS: Dimension[] = ["concurrent", "rpm", "tpm"];

export const DIMENSION_LABEL: Record<Dimension, string> = {
  concurrent: "Concurrent",
  rpm: "Requests / min",
  tpm: "Tokens / min",
};

export const SCOPE_LABEL: Record<TrafficScope, string> = {
  organization: "Organization",
  team: "Team",
  user: "User",
  key: "API key",
  account: "Account",
  provider: "Provider",
};

export const SCOPE_HINT: Record<TrafficScope, string> = {
  organization: "Everything one customer organization has in flight.",
  team: "One team inside an organization.",
  user: "One signed-in person, across all of their keys.",
  key: "A single API key.",
  account: "One upstream provider account (a credential Tokamak calls with).",
  provider: "All traffic Tokamak sends to one upstream provider.",
};

/** A limit while it is being edited: the raw strings from the inputs, so a
 * half-typed or emptied field stays exactly what the operator typed instead of
 * collapsing to 0 — which would mean unlimited. */
export type DraftLimit = Record<Dimension, string>;

export interface DraftOverride {
  /** Stable across re-renders so React keys survive editing the scope or
   * target; not sent to the server. */
  rowId: string;
  scope: TrafficScope;
  target: string;
  limit: DraftLimit;
}

/** The three refusals a switch can suppress, in the order the page lists them:
 * the one that comes from upstream first, then our own. */
export const REFUSALS = ["cooldown", "concurrency", "rate"] as const;

export type Refusal = (typeof REFUSALS)[number];

/** Field name on the wire. The mapping is written out, but its value type is
 * `keyof TrafficEnforcement`, so renaming a field on the wire interface fails
 * to compile here rather than silently sending a key the server ignores. */
export const REFUSAL_FIELD: Record<Refusal, keyof TrafficEnforcement> = {
  cooldown: "disable_cooldown",
  concurrency: "disable_concurrency",
  rate: "disable_rate",
};

export const REFUSAL_LABEL: Record<Refusal, string> = {
  cooldown: "Upstream cooldown",
  concurrency: "Concurrency limits",
  rate: "Rate limits",
};

export const REFUSAL_CODE: Record<Refusal, string> = {
  cooldown: "upstream_cooldown",
  concurrency: "concurrency_limit",
  rate: "rate_limit",
};

export const REFUSAL_HINT: Record<Refusal, string> = {
  cooldown:
    "Refuse callers while an upstream 429 still has the provider parked. Turning this off is how you end a cooldown the router is inflicting on itself.",
  concurrency: "Refuse callers over the concurrent-lease limits above.",
  rate: "Refuse callers over the requests- and tokens-per-minute limits above.",
};

/** The page edits ENFORCEMENT; the wire carries DISABLES. Kept as enforcement
 * in the draft because that is what the operator is deciding, and inverted at
 * exactly one place in each direction. */
export type DraftEnforcement = Record<Refusal, boolean>;

export interface Draft {
  scopes: Record<TrafficScope, DraftLimit>;
  overrides: DraftOverride[];
  enforce: DraftEnforcement;
  /** Raw text, for the same reason the limits are: an emptied box must stay
   * empty rather than collapse to 0, which here means "a 429 parks nothing". */
  cooldownSeconds: string;
}

export function limitToDraft(limit: TrafficLimit): DraftLimit {
  return {
    concurrent: String(limit.concurrent ?? 0),
    rpm: String(limit.rpm ?? 0),
    tpm: String(limit.tpm ?? 0),
  };
}

/** Splits a stored override key into its scope and target.
 *
 * Keys are `kind:id` and the id may itself contain a colon (provider account
 * identifiers do), so only the FIRST colon separates. A key whose kind is not
 * one of the six buckets cannot be produced by the router and is surfaced as
 * an organization row rather than dropped — silently discarding a stored
 * override on load would delete it on the next save. */
export function splitOverrideKey(key: string): {
  scope: TrafficScope;
  target: string;
} {
  const at = key.indexOf(":");
  const kind = at === -1 ? "" : key.slice(0, at);
  const target = at === -1 ? key : key.slice(at + 1);
  const scope = (TRAFFIC_SCOPES as readonly string[]).includes(kind)
    ? (kind as TrafficScope)
    : "organization";
  return { scope, target: at === -1 ? key : target };
}

let rowCounter = 0;
function nextRowId(): string {
  rowCounter += 1;
  return `row-${rowCounter}`;
}

/** Builds the editable draft.
 *
 * The cooldown is a SEPARATE argument because it is a separate setting
 * (INFERENCE_COOLDOWN_MAX) that this page edits alongside the policy. It is
 * required rather than defaulted so every call site has to say which cooldown
 * it means — the one in force, or the shipped default. */
export function enforcementToDraft(
  enforce: TrafficEnforcement | undefined,
): DraftEnforcement {
  const out = {} as DraftEnforcement;
  for (const refusal of REFUSALS) {
    // Absent means ENFORCED, matching the server. Reading a missing field as
    // "off" would show admission control disabled on a deployment that has it
    // fully on, and then save that back.
    out[refusal] = !(enforce?.[REFUSAL_FIELD[refusal]] ?? false);
  }
  return out;
}

export function draftToEnforcement(draft: DraftEnforcement): TrafficEnforcement {
  return {
    disable_cooldown: !draft.cooldown,
    disable_concurrency: !draft.concurrency,
    disable_rate: !draft.rate,
  };
}

export function policyToDraft(
  policy: TrafficPolicy,
  cooldownSeconds: number,
): Draft {
  const scopes = {} as Record<TrafficScope, DraftLimit>;
  for (const scope of TRAFFIC_SCOPES) {
    scopes[scope] = limitToDraft(policy[scope] ?? { concurrent: 0, rpm: 0, tpm: 0 });
  }
  const overrides = Object.entries(policy.overrides ?? {})
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([key, limit]) => ({
      rowId: nextRowId(),
      ...splitOverrideKey(key),
      limit: limitToDraft(limit),
    }));
  return {
    scopes,
    overrides,
    cooldownSeconds: String(cooldownSeconds ?? 0),
    enforce: enforcementToDraft(policy.enforce),
  };
}

export function emptyOverrideRow(): DraftOverride {
  return {
    rowId: nextRowId(),
    scope: "organization",
    target: "",
    limit: { concurrent: "0", rpm: "0", tpm: "0" },
  };
}

const MAX_BY_DIMENSION = (
  bounds: TrafficPolicyBounds,
): Record<Dimension, number> => ({
  concurrent: bounds.max_concurrent,
  rpm: bounds.max_rpm,
  tpm: bounds.max_tpm,
});

/** Validates one field, returning an operator-readable message or null.
 *
 * Empty is an error rather than a zero: the difference between "I have not
 * filled this in" and "I mean unlimited" is the whole point of the field. */
export function fieldError(
  raw: string,
  dimension: Dimension,
  bounds: TrafficPolicyBounds,
): string | null {
  const text = raw.trim();
  if (text === "") return "Required — enter 0 for unlimited";
  if (!/^\d+$/.test(text)) return "Whole numbers only";
  const value = Number(text);
  if (!Number.isSafeInteger(value)) return "Too large";
  const max = MAX_BY_DIMENSION(bounds)[dimension];
  if (value > max) return `At most ${max.toLocaleString()}`;
  return null;
}

/** Validates the cooldown box against the range the ROUTER honours.
 *
 * Both ends are real. The router parks a refused scope for at least a second
 * whatever it is told, and clamps at the maximum, so a value outside the range
 * would be saved, echoed back, and then ignored — the worst outcome for a
 * field someone reaches for mid-incident. */
export function cooldownError(
  raw: string,
  bounds: TrafficPolicyBounds,
): string | null {
  const text = raw.trim();
  if (text === "") return "Required";
  if (!/^\d+$/.test(text)) return "Whole seconds only";
  const value = Number(text);
  if (!Number.isSafeInteger(value)) return "Too large";
  if (value < bounds.min_cooldown_seconds) {
    return `At least ${bounds.min_cooldown_seconds.toLocaleString()} second${bounds.min_cooldown_seconds === 1 ? "" : "s"}`;
  }
  if (value > bounds.max_cooldown_seconds) {
    return `At most ${bounds.max_cooldown_seconds.toLocaleString()} seconds — longer is clamped by the router`;
  }
  return null;
}

/** Renders a cooldown the way an operator reads it: as a duration. */
export function formatCooldown(seconds: number): string {
  const parts: string[] = [];
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  const rest = seconds % 60;
  if (hours > 0) parts.push(`${hours}h`);
  if (minutes > 0) parts.push(`${minutes}m`);
  if (rest > 0 || parts.length === 0) parts.push(`${rest}s`);
  return parts.join(" ");
}

/** The cooldown line for the confirmation table, or null when it is unchanged.
 * Kept out of diffPolicy because the cooldown is not part of the policy — it
 * is a second setting saved in the same request. */
export function diffCooldown(from: number, to: number): PolicyChange | null {
  if (from === to) return null;
  return {
    label: "Upstream 429 cooldown · maximum",
    from: formatCooldown(from),
    to: formatCooldown(to),
  };
}

/** True when a target looks like a full `scope:id` key rather than a bare id.
 * Ids may legitimately contain colons (upstream account identifiers do), so
 * only a known scope prefix counts. */
function looksLikeAWholeKey(target: string): boolean {
  return TRAFFIC_SCOPES.some((scope) => target.startsWith(`${scope}:`));
}

/** Field path -> message. Paths are `<scope>.<dimension>` for the scope grid
 * and `<rowId>.<dimension>` / `<rowId>.target` for overrides. */
export type DraftErrors = Record<string, string>;

export interface ValidationResult {
  errors: DraftErrors;
  /** Present only when errors is empty. */
  policy?: TrafficPolicy;
  /** Present only when errors is empty. Seconds. */
  cooldownSeconds?: number;
}

export function validateDraft(
  draft: Draft,
  bounds: TrafficPolicyBounds,
): ValidationResult {
  const errors: DraftErrors = {};
  const scopes = {} as Record<TrafficScope, TrafficLimit>;

  for (const scope of TRAFFIC_SCOPES) {
    const limit = { concurrent: 0, rpm: 0, tpm: 0 };
    for (const dimension of DIMENSIONS) {
      const raw = draft.scopes[scope][dimension];
      const error = fieldError(raw, dimension, bounds);
      if (error) errors[`${scope}.${dimension}`] = error;
      else limit[dimension] = Number(raw.trim());
    }
    scopes[scope] = limit;
  }

  const overrides: Record<string, TrafficLimit> = {};
  const seen = new Set<string>();
  for (const row of draft.overrides) {
    const target = row.target.trim();
    if (target === "") {
      errors[`${row.rowId}.target`] = "Required";
    } else if (looksLikeAWholeKey(target)) {
      // A whole key pasted into the id box would be stored as
      // `organization:organization:42` and match nothing — the override would
      // appear saved and do nothing at all.
      errors[`${row.rowId}.target`] = "Enter the id only, without the scope prefix";
    } else if (`${row.scope}:${target}`.length > 256) {
      errors[`${row.rowId}.target`] = "Too long";
    } else if (seen.has(`${row.scope}:${target}`)) {
      errors[`${row.rowId}.target`] = "Duplicate — this scope and id already has a row";
    } else {
      seen.add(`${row.scope}:${target}`);
    }

    const limit = { concurrent: 0, rpm: 0, tpm: 0 };
    for (const dimension of DIMENSIONS) {
      const error = fieldError(row.limit[dimension], dimension, bounds);
      if (error) errors[`${row.rowId}.${dimension}`] = error;
      else limit[dimension] = Number(row.limit[dimension].trim());
    }
    if (target !== "" && !errors[`${row.rowId}.target`]) {
      overrides[`${row.scope}:${target}`] = limit;
    }
  }

  if (draft.overrides.length > bounds.max_overrides) {
    errors["overrides"] = `At most ${bounds.max_overrides} overrides`;
  }

  const cooldownMessage = cooldownError(draft.cooldownSeconds, bounds);
  if (cooldownMessage) errors["cooldown"] = cooldownMessage;

  if (Object.keys(errors).length > 0) return { errors };

  const policy = { ...scopes } as TrafficPolicy;
  if (Object.keys(overrides).length > 0) policy.overrides = overrides;
  // Always sent, never omitted: leaving it out would silently re-enable
  // whatever the operator had switched off.
  policy.enforce = draftToEnforcement(draft.enforce);
  return {
    errors,
    policy,
    cooldownSeconds: Number(draft.cooldownSeconds.trim()),
  };
}

/** A value identity for a draft, used to decide whether anything has been
 * edited.
 *
 * "Has it changed?" CANNOT be answered by diffing the parsed policies, because
 * an invalid draft has no policy to parse: typing a bad value would then read
 * as "no changes", the Save button would grey out, and the operator would have
 * no way to reach the message explaining what is wrong. Comparing the raw text
 * keeps an invalid edit visible as an edit.
 *
 * Row order is not part of the identity — overrides are stored as a map, so
 * dragging rows around changes nothing. */
export function draftFingerprint(draft: Draft): string {
  const scopes = TRAFFIC_SCOPES.map(
    (scope) =>
      `${scope}=${DIMENSIONS.map((d) => draft.scopes[scope][d].trim()).join("/")}`,
  ).join("|");
  const overrides = draft.overrides
    .map(
      (row) =>
        `${row.scope}:${row.target.trim()}=${DIMENSIONS.map((d) => row.limit[d].trim()).join("/")}`,
    )
    .sort()
    .join("|");
  const enforce = REFUSALS.map((r) => `${r}=${draft.enforce[r]}`).join("|");
  return `${scopes}#${overrides}#${draft.cooldownSeconds.trim()}#${enforce}`;
}

export interface PolicyChange {
  label: string;
  from: string;
  to: string;
}

/** Formats a limit value the way the page speaks about it: 0 is the absence of
 * a limit, not the number zero. */
export function formatLimitValue(value: number): string {
  return value === 0 ? "Unlimited" : value.toLocaleString();
}

/** Every difference between two policies, as lines an operator can read before
 * confirming a save. Removed overrides are reported explicitly, because
 * deleting a row raises that target's limits back to its scope default — the
 * least obvious thing this page can do. */
export function diffPolicy(
  current: TrafficPolicy,
  next: TrafficPolicy,
): PolicyChange[] {
  const changes: PolicyChange[] = [];

  for (const scope of TRAFFIC_SCOPES) {
    for (const dimension of DIMENSIONS) {
      const from = current[scope]?.[dimension] ?? 0;
      const to = next[scope]?.[dimension] ?? 0;
      if (from !== to) {
        changes.push({
          label: `${SCOPE_LABEL[scope]} · ${DIMENSION_LABEL[dimension]}`,
          from: formatLimitValue(from),
          to: formatLimitValue(to),
        });
      }
    }
  }

  // Listed FIRST in the change table. Switching enforcement off is the single
  // most consequential thing this page does, and it must not scroll away below
  // a list of number changes.
  const before = enforcementToDraft(current.enforce);
  const after = enforcementToDraft(next.enforce);
  const switched = REFUSALS.filter((r) => before[r] !== after[r]).map((r) => ({
    label: `${REFUSAL_LABEL[r]} — enforcement`,
    from: before[r] ? "Enforced" : `Off (no ${REFUSAL_CODE[r]})`,
    to: after[r] ? "Enforced" : `Off (no ${REFUSAL_CODE[r]})`,
  }));
  changes.unshift(...switched);

  const currentOverrides = current.overrides ?? {};
  const nextOverrides = next.overrides ?? {};
  const keys = [
    ...new Set([...Object.keys(currentOverrides), ...Object.keys(nextOverrides)]),
  ].sort();

  for (const key of keys) {
    const before = currentOverrides[key];
    const after = nextOverrides[key];
    if (!before) {
      changes.push({
        label: `Override ${key}`,
        from: "—",
        to: summariseLimit(after),
      });
      continue;
    }
    if (!after) {
      changes.push({
        label: `Override ${key} (removed)`,
        from: summariseLimit(before),
        to: "Scope default",
      });
      continue;
    }
    for (const dimension of DIMENSIONS) {
      if (before[dimension] !== after[dimension]) {
        changes.push({
          label: `Override ${key} · ${DIMENSION_LABEL[dimension]}`,
          from: formatLimitValue(before[dimension]),
          to: formatLimitValue(after[dimension]),
        });
      }
    }
  }

  return changes;
}

export function summariseLimit(limit: TrafficLimit): string {
  return DIMENSIONS.map(
    (d) => `${DIMENSION_LABEL[d]} ${formatLimitValue(limit[d])}`,
  ).join(", ");
}
