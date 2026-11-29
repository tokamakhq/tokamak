import { describe, expect, it } from "vitest";
import { policyFormSchema } from "./policy-form-schema";
import {
  defaultFormValues,
  subjectLabel,
  tagRuleLabel,
  toPayload,
  type PolicyFormValuesShape,
} from "./shared";

const agentForm = (over: Partial<PolicyFormValuesShape> = {}): PolicyFormValuesShape => ({
  ...defaultFormValues,
  scope_kind: "agent",
  scope_id: "501",
  limit_usd: "0.25",
  ...over,
});

describe("agent budgets by tag", () => {
  it("sends the normalised tag rule only for an agent budget", () => {
    const payload = toPayload(
      agentForm({ allocation: "per_tag", tag_key: " User: ", tag_match: "Tier:Guest, app:drive,tier:guest" }),
    );
    expect(payload.scope_kind).toBe("agent");
    expect(payload.allocation).toBe("per_tag");
    expect(payload.tag_key).toBe("user");
    expect(payload.tag_match).toEqual(["app:drive", "tier:guest"]);
    // A per-tag allowance never alerts, so it stores no thresholds.
    expect(payload.alert_thresholds).toEqual([]);
    expect(toPayload(agentForm()).alert_thresholds).toEqual([50, 80, 100]);

    // A shared agent budget clears any key the form still holds.
    expect(toPayload(agentForm({ tag_key: "user" })).tag_key).toBeNull();
    // Other scopes never send tag fields: tags stay labels there.
    const team = toPayload({ ...defaultFormValues, scope_kind: "team", scope_id: "3", limit_usd: "5", tag_match: "tier:guest" });
    expect(team).not.toHaveProperty("tag_match");
    expect(team).not.toHaveProperty("tag_key");
  });

  it("validates tags and the per-tag key", () => {
    expect(policyFormSchema.safeParse(agentForm({ allocation: "per_tag", tag_key: "user", tag_match: "tier:guest" })).success).toBe(true);
    const badTag = policyFormSchema.safeParse(agentForm({ tag_match: "tier guest" }));
    expect(badTag.success).toBe(false);
    expect(badTag.error?.issues[0]?.path).toEqual(["tag_match"]);
    const noKey = policyFormSchema.safeParse(agentForm({ allocation: "per_tag", tag_key: "" }));
    expect(noKey.success).toBe(false);
    expect(noKey.error?.issues[0]?.path).toEqual(["tag_key"]);
    const colonKey = policyFormSchema.safeParse(agentForm({ allocation: "per_tag", tag_key: "user:id" }));
    expect(colonKey.success).toBe(false);
  });

  it("labels per-tag rows and summarises the rule", () => {
    expect(subjectLabel("tag:user:g_a", new Map())).toBe("user:g_a");
    expect(subjectLabel("user:7", new Map([["user:7", "Ana"]]))).toBe("Ana");
    expect(subjectLabel("user:0", new Map())).toBe("Service accounts");
    expect(
      tagRuleLabel({
        id: 1,
        scope_kind: "agent",
        allocation: "per_tag",
        tag_key: "user",
        tag_match: ["tier:guest"],
        window_seconds: 86400,
        enabled: true,
        enforcement_mode: "block",
      }),
    ).toBe("tagged tier:guest · each user: value separately");
  });
});
