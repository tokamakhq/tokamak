import { describe, expect, it } from "vitest";
import {
  REFUSALS,
  cooldownError,
  diffCooldown,
  diffPolicy,
  draftFingerprint,
  draftToEnforcement,
  emptyOverrideRow,
  enforcementToDraft,
  fieldError,
  formatCooldown,
  formatLimitValue,
  policyToDraft,
  splitOverrideKey,
  summariseLimit,
  validateDraft,
  type Draft,
} from "./traffic-limits-model";
import type {
  TrafficPolicy,
  TrafficPolicyBounds,
} from "@/services/traffic-policy-service";

const BOUNDS: TrafficPolicyBounds = {
  max_concurrent: 1_000_000,
  max_rpm: 10_000_000,
  max_tpm: 1_000_000_000_000,
  max_overrides: 500,
  min_cooldown_seconds: 1,
  max_cooldown_seconds: 900,
};

/** The shipped INFERENCE_COOLDOWN_MAX, in the unit the form edits. */
const COOLDOWN = 900;

const POLICY: TrafficPolicy = {
  organization: { concurrent: 32, rpm: 600, tpm: 0 },
  team: { concurrent: 16, rpm: 300, tpm: 0 },
  user: { concurrent: 8, rpm: 120, tpm: 0 },
  key: { concurrent: 4, rpm: 60, tpm: 0 },
  account: { concurrent: 4, rpm: 60, tpm: 0 },
  provider: { concurrent: 16, rpm: 600, tpm: 0 },
};

function draftOf(policy: TrafficPolicy, cooldown = COOLDOWN): Draft {
  return policyToDraft(policy, cooldown);
}

describe("fieldError", () => {
  it("rejects an empty field rather than reading it as zero", () => {
    // Zero means UNLIMITED. If clearing a box saved as 0, backspacing over a
    // limit would remove it and the form would report success.
    expect(fieldError("", "concurrent", BOUNDS)).toMatch(/Required/);
    expect(fieldError("   ", "rpm", BOUNDS)).toMatch(/Required/);
  });

  it("accepts an explicit zero", () => {
    expect(fieldError("0", "tpm", BOUNDS)).toBeNull();
  });

  it("rejects anything that is not a whole number", () => {
    for (const bad of ["1.5", "-4", "1e3", "12abc", "abc", "+7", " 1 2 "]) {
      expect(fieldError(bad, "rpm", BOUNDS), bad).not.toBeNull();
    }
  });

  it("tolerates surrounding whitespace on a valid number", () => {
    expect(fieldError("  600  ", "rpm", BOUNDS)).toBeNull();
  });

  it("enforces the per-dimension ceiling the server sent", () => {
    expect(fieldError("1000000", "concurrent", BOUNDS)).toBeNull();
    expect(fieldError("1000001", "concurrent", BOUNDS)).toMatch(/At most/);
    // The ceilings differ per dimension: an rpm value that is fine would be
    // over the limit for concurrency.
    expect(fieldError("1000001", "rpm", BOUNDS)).toBeNull();
  });
});

describe("splitOverrideKey", () => {
  it("splits on the first colon only, so ids may contain colons", () => {
    expect(splitOverrideKey("account:aws:us-east-1")).toEqual({
      scope: "account",
      target: "aws:us-east-1",
    });
  });

  it("reads each of the six scopes", () => {
    expect(splitOverrideKey("provider:anthropic").scope).toBe("provider");
    expect(splitOverrideKey("key:abc").scope).toBe("key");
    expect(splitOverrideKey("team:7").scope).toBe("team");
  });

  it("keeps an unrecognised key visible instead of dropping it", () => {
    // Dropping it on load would delete the stored override on the next save.
    const parsed = splitOverrideKey("mystery:9");
    expect(parsed.target).toBe("9");
    expect(parsed.scope).toBe("organization");
  });
});

describe("policyToDraft", () => {
  it("renders every scope as text", () => {
    const draft = draftOf(POLICY);
    expect(draft.scopes.organization).toEqual({
      concurrent: "32",
      rpm: "600",
      tpm: "0",
    });
    expect(draft.scopes.provider.rpm).toBe("600");
  });

  it("lists overrides in a stable order with unique row ids", () => {
    const draft = draftOf({
      ...POLICY,
      overrides: {
        "team:9": { concurrent: 1, rpm: 2, tpm: 3 },
        "organization:42": { concurrent: 4, rpm: 5, tpm: 6 },
      },
    });
    expect(draft.overrides.map((o) => `${o.scope}:${o.target}`)).toEqual([
      "organization:42",
      "team:9",
    ]);
    expect(new Set(draft.overrides.map((o) => o.rowId)).size).toBe(2);
  });
});

describe("validateDraft", () => {
  it("round-trips a clean draft back to the policy it came from", () => {
    const { errors, policy } = validateDraft(draftOf(POLICY), BOUNDS);
    expect(errors).toEqual({});
    // Plus the enforcement block, which is always sent — see "ALWAYS sends the
    // block" below for why leaving it out would be unsafe.
    expect(policy).toEqual({
      ...POLICY,
      enforce: {
        disable_cooldown: false,
        disable_concurrency: false,
        disable_rate: false,
      },
    });
  });

  it("reports the offending field by path and withholds the policy", () => {
    const draft = draftOf(POLICY);
    draft.scopes.user.rpm = "";
    const { errors, policy } = validateDraft(draft, BOUNDS);
    expect(errors["user.rpm"]).toMatch(/Required/);
    expect(policy).toBeUndefined();
  });

  it("collects every bad field, not just the first", () => {
    const draft = draftOf(POLICY);
    draft.scopes.user.rpm = "";
    draft.scopes.key.concurrent = "-1";
    const { errors } = validateDraft(draft, BOUNDS);
    expect(Object.keys(errors).sort()).toEqual(["key.concurrent", "user.rpm"]);
  });

  it("emits overrides keyed as scope:id", () => {
    const draft = draftOf(POLICY);
    draft.overrides = [
      {
        rowId: "r1",
        scope: "organization",
        target: "42",
        limit: { concurrent: "99", rpm: "98", tpm: "97" },
      },
    ];
    const { policy } = validateDraft(draft, BOUNDS);
    expect(policy?.overrides).toEqual({
      "organization:42": { concurrent: 99, rpm: 98, tpm: 97 },
    });
  });

  it("omits overrides entirely when there are none", () => {
    const { policy } = validateDraft(draftOf(POLICY), BOUNDS);
    expect(policy).not.toHaveProperty("overrides");
  });

  it("refuses a pasted whole key in the id box", () => {
    // `organization:organization:42` would store cleanly and match nothing.
    const draft = draftOf(POLICY);
    draft.overrides = [
      { ...emptyOverrideRow(), rowId: "r1", scope: "organization", target: "organization:42" },
    ];
    const { errors } = validateDraft(draft, BOUNDS);
    expect(errors["r1.target"]).toMatch(/without the scope/);
  });

  it("still allows an id that legitimately contains a colon", () => {
    const draft = draftOf(POLICY);
    draft.overrides = [
      { ...emptyOverrideRow(), rowId: "r1", scope: "account", target: "aws:us-east-1" },
    ];
    const { errors, policy } = validateDraft(draft, BOUNDS);
    expect(errors).toEqual({});
    expect(policy?.overrides).toHaveProperty("account:aws:us-east-1");
  });

  it("flags two rows that would collapse onto one key", () => {
    // Without this the later row silently wins and one of the two edits is lost.
    const draft = draftOf(POLICY);
    draft.overrides = [
      { ...emptyOverrideRow(), rowId: "r1", scope: "team", target: "7" },
      { ...emptyOverrideRow(), rowId: "r2", scope: "team", target: "7" },
    ];
    const { errors } = validateDraft(draft, BOUNDS);
    expect(errors["r2.target"]).toMatch(/Duplicate/);
    expect(errors["r1.target"]).toBeUndefined();
  });

  it("requires an id on a newly added row", () => {
    const draft = draftOf(POLICY);
    draft.overrides = [{ ...emptyOverrideRow(), rowId: "r1" }];
    const { errors } = validateDraft(draft, BOUNDS);
    expect(errors["r1.target"]).toMatch(/Required/);
  });

  it("enforces the override count ceiling", () => {
    const draft = draftOf(POLICY);
    draft.overrides = Array.from({ length: 501 }, (_, i) => ({
      ...emptyOverrideRow(),
      rowId: `r${i}`,
      scope: "team" as const,
      target: String(i),
    }));
    const { errors } = validateDraft(draft, BOUNDS);
    expect(errors["overrides"]).toMatch(/At most 500/);
  });
});

describe("diffPolicy", () => {
  it("is empty when nothing changed", () => {
    expect(diffPolicy(POLICY, POLICY)).toEqual([]);
  });

  it("names the scope and dimension that moved", () => {
    const next = { ...POLICY, organization: { concurrent: 320, rpm: 600, tpm: 0 } };
    expect(diffPolicy(POLICY, next)).toEqual([
      { label: "Organization · Concurrent", from: "32", to: "320" },
    ]);
  });

  it("spells zero as Unlimited on both sides", () => {
    // "600 -> 0" reads like a lockout; it is the opposite.
    const next = { ...POLICY, user: { concurrent: 8, rpm: 0, tpm: 5000 } };
    expect(diffPolicy(POLICY, next)).toEqual([
      { label: "User · Requests / min", from: "120", to: "Unlimited" },
      { label: "User · Tokens / min", from: "Unlimited", to: "5,000" },
    ]);
  });

  it("reports an added override in full", () => {
    const next: TrafficPolicy = {
      ...POLICY,
      overrides: { "team:9": { concurrent: 1, rpm: 2, tpm: 0 } },
    };
    expect(diffPolicy(POLICY, next)).toEqual([
      {
        label: "Override team:9",
        from: "—",
        to: "Concurrent 1, Requests / min 2, Tokens / min Unlimited",
      },
    ]);
  });

  it("says what removing an override actually does", () => {
    // Deleting the row does not block the target; it returns it to the scope
    // default, which may be far higher or lower than the override.
    const current: TrafficPolicy = {
      ...POLICY,
      overrides: { "team:9": { concurrent: 1, rpm: 2, tpm: 0 } },
    };
    expect(diffPolicy(current, POLICY)).toEqual([
      {
        label: "Override team:9 (removed)",
        from: "Concurrent 1, Requests / min 2, Tokens / min Unlimited",
        to: "Scope default",
      },
    ]);
  });

  it("reports a changed override per dimension", () => {
    const current: TrafficPolicy = {
      ...POLICY,
      overrides: { "team:9": { concurrent: 1, rpm: 2, tpm: 3 } },
    };
    const next: TrafficPolicy = {
      ...POLICY,
      overrides: { "team:9": { concurrent: 1, rpm: 20, tpm: 3 } },
    };
    expect(diffPolicy(current, next)).toEqual([
      { label: "Override team:9 · Requests / min", from: "2", to: "20" },
    ]);
  });
});

describe("draftFingerprint", () => {
  it("is stable across two renders of the same policy", () => {
    expect(draftFingerprint(draftOf(POLICY))).toBe(draftFingerprint(draftOf(POLICY)));
  });

  it("changes when a scope limit is edited", () => {
    const edited = draftOf(POLICY);
    edited.scopes.organization.concurrent = "320";
    expect(draftFingerprint(edited)).not.toBe(draftFingerprint(draftOf(POLICY)));
  });

  it("still registers an edit that is not yet valid", () => {
    // This is the whole point: an invalid draft parses to no policy, so a
    // policy-level comparison would report "unchanged", grey out Save, and
    // leave the operator unable to reach the message saying what is wrong.
    const edited = draftOf(POLICY);
    edited.scopes.organization.concurrent = "9999999";
    expect(draftFingerprint(edited)).not.toBe(draftFingerprint(draftOf(POLICY)));

    const cleared = draftOf(POLICY);
    cleared.scopes.user.rpm = "";
    expect(draftFingerprint(cleared)).not.toBe(draftFingerprint(draftOf(POLICY)));
  });

  it("ignores whitespace, which is not a change", () => {
    const padded = draftOf(POLICY);
    padded.scopes.team.rpm = "  300  ";
    expect(draftFingerprint(padded)).toBe(draftFingerprint(draftOf(POLICY)));
  });

  it("ignores override row order, which is not stored", () => {
    const withOverrides: TrafficPolicy = {
      ...POLICY,
      overrides: {
        "team:9": { concurrent: 1, rpm: 2, tpm: 3 },
        "organization:42": { concurrent: 4, rpm: 5, tpm: 6 },
      },
    };
    const a = draftOf(withOverrides);
    const b = draftOf(withOverrides);
    b.overrides.reverse();
    expect(draftFingerprint(b)).toBe(draftFingerprint(a));
  });

  it("changes when an override is added or removed", () => {
    const base = draftOf(POLICY);
    const added = draftOf(POLICY);
    added.overrides = [
      { ...emptyOverrideRow(), rowId: "r1", scope: "team", target: "9" },
    ];
    expect(draftFingerprint(added)).not.toBe(draftFingerprint(base));
  });

  it("ignores the row id, which never leaves the browser", () => {
    const a = draftOf(POLICY);
    a.overrides = [{ ...emptyOverrideRow(), rowId: "r1", scope: "team", target: "9" }];
    const b = draftOf(POLICY);
    b.overrides = [{ ...emptyOverrideRow(), rowId: "r99", scope: "team", target: "9" }];
    expect(draftFingerprint(a)).toBe(draftFingerprint(b));
  });
});

describe("formatting", () => {
  it("groups thousands and names the absence of a limit", () => {
    expect(formatLimitValue(0)).toBe("Unlimited");
    expect(formatLimitValue(6000)).toBe("6,000");
  });

  it("summarises a limit across all three dimensions", () => {
    expect(summariseLimit({ concurrent: 4, rpm: 60, tpm: 0 })).toBe(
      "Concurrent 4, Requests / min 60, Tokens / min Unlimited",
    );
  });
});

describe("cooldownError", () => {
  it("rejects an empty box", () => {
    expect(cooldownError("", BOUNDS)).toMatch(/Required/);
    expect(cooldownError("   ", BOUNDS)).toMatch(/Required/);
  });

  it("rejects anything that is not a whole number of seconds", () => {
    for (const bad of ["15m", "1.5", "-30", "1e3", "90s", "abc"]) {
      expect(cooldownError(bad, BOUNDS), bad).not.toBeNull();
    }
  });

  it("enforces BOTH ends of the range the router honours", () => {
    // Outside this range the value is stored, echoed back, and then clamped
    // away by the router — the field would lie about what is in force.
    expect(cooldownError("0", BOUNDS)).toMatch(/At least/);
    expect(cooldownError("1", BOUNDS)).toBeNull();
    expect(cooldownError("900", BOUNDS)).toBeNull();
    expect(cooldownError("901", BOUNDS)).toMatch(/At most/);
  });
});

describe("formatCooldown", () => {
  it("reads back as a duration", () => {
    expect(formatCooldown(45)).toBe("45s");
    expect(formatCooldown(900)).toBe("15m");
    expect(formatCooldown(5400)).toBe("1h 30m");
    expect(formatCooldown(3661)).toBe("1h 1m 1s");
    expect(formatCooldown(86_400)).toBe("24h");
  });
});

describe("diffCooldown", () => {
  it("says nothing when the cooldown is untouched", () => {
    expect(diffCooldown(900, 900)).toBeNull();
  });

  it("shows both ends as durations, so the confirmation is readable", () => {
    expect(diffCooldown(900, 45)).toEqual({
      label: "Upstream 429 cooldown · maximum",
      from: "15m",
      to: "45s",
    });
  });
});

describe("the cooldown inside a draft", () => {
  it("comes back out of a clean draft as a number", () => {
    const { errors, cooldownSeconds } = validateDraft(draftOf(POLICY), BOUNDS);
    expect(errors).toEqual({});
    expect(cooldownSeconds).toBe(COOLDOWN);
  });

  it("withholds BOTH the policy and the cooldown when it is invalid", () => {
    // One Save writes two settings. Returning a policy alongside a rejected
    // cooldown would let the caller store half of the operator's intent.
    const draft = draftOf(POLICY);
    draft.cooldownSeconds = "";
    const { errors, policy, cooldownSeconds } = validateDraft(draft, BOUNDS);
    expect(errors["cooldown"]).toMatch(/Required/);
    expect(policy).toBeUndefined();
    expect(cooldownSeconds).toBeUndefined();
  });

  it("counts as a change on its own", () => {
    // The limits are untouched here; if the fingerprint ignored the cooldown,
    // Save would stay greyed out and the field would be unusable.
    const edited = draftOf(POLICY);
    edited.cooldownSeconds = "60";
    expect(draftFingerprint(edited)).not.toBe(draftFingerprint(draftOf(POLICY)));
  });

  it("ignores whitespace, which is not a change", () => {
    const padded = draftOf(POLICY);
    padded.cooldownSeconds = "  900  ";
    expect(draftFingerprint(padded)).toBe(draftFingerprint(draftOf(POLICY)));
  });
});

describe("enforcement switches", () => {
  it("reads an ABSENT enforce block as everything enforced", () => {
    // The default on a deployment that has never touched this. Reading a
    // missing field as "off" would show admission control disabled on a
    // platform that has it fully on — and then save that back.
    const draft = enforcementToDraft(undefined);
    expect(draft).toEqual({ cooldown: true, concurrency: true, rate: true });
  });

  it("inverts between the page and the wire without losing a switch", () => {
    const wire = {
      disable_cooldown: true,
      disable_concurrency: false,
      disable_rate: true,
    };
    const draft = enforcementToDraft(wire);
    expect(draft).toEqual({ cooldown: false, concurrency: true, rate: false });
    expect(draftToEnforcement(draft)).toEqual(wire);
  });

  it("round-trips through a policy draft", () => {
    const policy: TrafficPolicy = {
      ...POLICY,
      enforce: {
        disable_cooldown: true,
        disable_concurrency: false,
        disable_rate: false,
      },
    };
    const { errors, policy: out } = validateDraft(draftOf(policy), BOUNDS);
    expect(errors).toEqual({});
    expect(out?.enforce).toEqual(policy.enforce);
  });

  it("ALWAYS sends the block, so a save cannot silently re-enable", () => {
    // validateDraft builds the body. If it omitted enforce when nothing was
    // disabled, a save from a page whose switches were off would turn them
    // back on without saying so.
    const { policy } = validateDraft(draftOf(POLICY), BOUNDS);
    expect(policy?.enforce).toEqual({
      disable_cooldown: false,
      disable_concurrency: false,
      disable_rate: false,
    });
  });

  it("counts as a change on its own", () => {
    const edited = draftOf(POLICY);
    edited.enforce.rate = false;
    expect(draftFingerprint(edited)).not.toBe(draftFingerprint(draftOf(POLICY)));
  });

  it("is listed FIRST in the diff, above every number", () => {
    // Switching enforcement off is the most consequential thing this page can
    // do; it must not scroll away below a list of limit changes.
    const next: TrafficPolicy = {
      ...POLICY,
      organization: { concurrent: 99, rpm: 99, tpm: 0 },
      enforce: {
        disable_cooldown: true,
        disable_concurrency: false,
        disable_rate: false,
      },
    };
    const changes = diffPolicy(POLICY, next);
    expect(changes[0].label).toMatch(/Upstream cooldown/);
    expect(changes[0].from).toBe("Enforced");
    expect(changes[0].to).toMatch(/upstream_cooldown/);
    expect(changes.length).toBeGreaterThan(1);
  });

  it("says nothing when the switches are untouched", () => {
    expect(diffPolicy(POLICY, POLICY)).toEqual([]);
    const bothOff: TrafficPolicy = {
      ...POLICY,
      enforce: {
        disable_cooldown: true,
        disable_concurrency: true,
        disable_rate: true,
      },
    };
    expect(diffPolicy(bothOff, bothOff)).toEqual([]);
  });

  it("names every refusal the backend can return", () => {
    expect([...REFUSALS]).toEqual(["cooldown", "concurrency", "rate"]);
  });
});
