import { beforeEach, describe, expect, it, vi } from "vitest";

// Mock the SERVICE, not fetch: the store's job is organization scoping, late
// response handling and immutable patches.
const svc = vi.hoisted(() => ({
  overview: vi.fn(),
  meta: vi.fn(),
  bindings: vi.fn(),
  settings: vi.fn(),
  create: vi.fn(),
  update: vi.fn(),
  revert: vi.fn(),
  remove: vi.fn(),
  makeDefault: vi.fn(),
  bind: vi.fn(),
  unbind: vi.fn(),
  saveSettings: vi.fn(),
  rotateCloakKey: vi.fn(),
}));
vi.mock("@/services/guardrail-service", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/services/guardrail-service")>()),
  guardrailService: svc,
}));

import type { GuardrailOverview, GuardrailPolicy, GuardrailPolicySummary } from "@/services/guardrail-service";
import { useOrganizationStore } from "./organization-store";
import { GuardrailScopeError, useGuardrailStore } from "./guardrail-store";

const ORG_A = 1;
const ORG_B = 2;

const policy = (over: Partial<GuardrailPolicySummary> = {}): GuardrailPolicySummary => ({
  id: "grd_a",
  name: "acme-default",
  description: "",
  enabled: true,
  is_default: true,
  rules: [],
  version: 1,
  created_by: "u1",
  updated_by: "u1",
  created_at: "2026-10-01T00:00:00Z",
  updated_at: "2026-10-01T00:00:00Z",
  bound_keys: 0,
  matches_7d: 0,
  rules_count: 0,
  ...over,
});

const overview = (policies: GuardrailPolicySummary[]): GuardrailOverview => ({ feature_enabled: true, enforcement: "enforce", cloak_available: true, policies });

function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((r) => (resolve = r));
  return { promise, resolve };
}

function actAs(orgId: number | null, isSwitching = false) {
  useOrganizationStore.setState({ activeOrganizationId: orgId, isSwitching });
}

beforeEach(() => {
  for (const fn of Object.values(svc)) fn.mockReset();
  useGuardrailStore.getState().reset();
  useGuardrailStore.getState().scope(null);
  actAs(ORG_A);
});

describe("guardrail store scoping", () => {
  it("loads only for the organization it is scoped to", async () => {
    svc.overview.mockResolvedValue(overview([policy()]));
    await useGuardrailStore.getState().loadOverview(ORG_A);
    expect(svc.overview).not.toHaveBeenCalled();

    useGuardrailStore.getState().scope(ORG_A);
    await useGuardrailStore.getState().loadOverview(ORG_A);
    expect(useGuardrailStore.getState().overview.data?.policies).toHaveLength(1);
    // Cached: a second load without force does not refetch.
    await useGuardrailStore.getState().loadOverview(ORG_A);
    expect(svc.overview).toHaveBeenCalledTimes(1);
  });

  it("empties every slice when the organization changes and drops the late answer", async () => {
    useGuardrailStore.getState().scope(ORG_A);
    const late = deferred<GuardrailOverview>();
    svc.overview.mockReturnValue(late.promise);
    const pending = useGuardrailStore.getState().loadOverview(ORG_A);

    actAs(ORG_B);
    useGuardrailStore.getState().scope(ORG_B);
    late.resolve(overview([policy({ name: "a-only" })]));
    await pending;

    const s = useGuardrailStore.getState();
    expect(s.orgId).toBe(ORG_B);
    expect(s.overview.data).toBeNull();
    expect(s.overview.loading).toBe(false);
  });

  it("drops an answer that lands while the organization store is switching", async () => {
    useGuardrailStore.getState().scope(ORG_A);
    const late = deferred<GuardrailOverview>();
    svc.overview.mockReturnValue(late.promise);
    const pending = useGuardrailStore.getState().loadOverview(ORG_A);
    actAs(ORG_A, true);
    late.resolve(overview([policy()]));
    await pending;
    expect(useGuardrailStore.getState().overview.data).toBeNull();
  });

  it("keeps the error of a failed load", async () => {
    useGuardrailStore.getState().scope(ORG_A);
    svc.settings.mockRejectedValue(new Error("boom"));
    await useGuardrailStore.getState().loadSettings(ORG_A);
    expect(useGuardrailStore.getState().settings.error).toBe("boom");
  });
});

describe("guardrail store writes", () => {
  beforeEach(async () => {
    useGuardrailStore.getState().scope(ORG_A);
    svc.overview.mockResolvedValue(overview([policy(), policy({ id: "grd_b", name: "ci-strict", is_default: false })]));
    await useGuardrailStore.getState().loadOverview(ORG_A);
    // The refetch a write triggers stays pending, so it never races the assertions.
    svc.overview.mockReturnValue(new Promise(() => {}));
  });

  it("refuses a write for an organization the gateway is not acting as", async () => {
    actAs(ORG_B);
    await expect(useGuardrailStore.getState().makeDefault(ORG_A, "grd_b")).rejects.toBeInstanceOf(GuardrailScopeError);
    expect(svc.makeDefault).not.toHaveBeenCalled();
    await expect(useGuardrailStore.getState().deletePolicy(ORG_B, "grd_b")).rejects.toBeInstanceOf(GuardrailScopeError);
  });

  it("moves the default without mutating the previous overview", async () => {
    const before = useGuardrailStore.getState().overview.data!;
    svc.makeDefault.mockResolvedValue(undefined);
    await useGuardrailStore.getState().makeDefault(ORG_A, "grd_b");
    const after = useGuardrailStore.getState().overview.data!;
    expect(after).not.toBe(before);
    expect(before.policies.find((p) => p.id === "grd_a")?.is_default).toBe(true);
    expect(after.policies.find((p) => p.id === "grd_b")?.is_default).toBe(true);
    expect(after.policies.find((p) => p.id === "grd_a")?.is_default).toBe(false);
  });

  it("patches a saved policy into the overview and sends the version", async () => {
    const saved: GuardrailPolicy = { ...policy({ id: "grd_b", name: "ci-strict-2", is_default: false }), version: 4 };
    svc.update.mockResolvedValue(saved);
    const input = { name: "ci-strict-2", description: "", enabled: true, is_default: false, rules: [], allow_unscreened_voice: false, version: 3 };
    await useGuardrailStore.getState().updatePolicy(ORG_A, "grd_b", input);
    expect(svc.update).toHaveBeenCalledWith("grd_b", input);
    expect(useGuardrailStore.getState().overview.data?.policies.find((p) => p.id === "grd_b")?.name).toBe("ci-strict-2");
  });

  it("removes a deleted policy and the bindings that named it", async () => {
    svc.bindings.mockResolvedValue([
      { api_key_id: "k1", key_name: "ci", policy_id: "grd_b", policy_name: "ci-strict", bound_by: "u1", bound_at: "2026-10-01T00:00:00Z" },
      { api_key_id: "k2", key_name: "dev", policy_id: "grd_a", policy_name: "acme-default", bound_by: "u1", bound_at: "2026-10-01T00:00:00Z" },
    ]);
    await useGuardrailStore.getState().loadBindings(ORG_A);
    svc.remove.mockResolvedValue(undefined);
    await useGuardrailStore.getState().deletePolicy(ORG_A, "grd_b");
    const s = useGuardrailStore.getState();
    expect(s.overview.data?.policies.map((p) => p.id)).toEqual(["grd_a"]);
    expect(s.bindings.data?.map((b) => b.api_key_id)).toEqual(["k2"]);
  });

  it("does not patch state for a write whose organization moved on mid-flight", async () => {
    const late = deferred<void>();
    svc.unbind.mockReturnValue(late.promise);
    svc.bindings.mockResolvedValue([{ api_key_id: "k1", key_name: "ci", policy_id: "grd_b", policy_name: "ci-strict", bound_by: "u1", bound_at: "x" }]);
    await useGuardrailStore.getState().loadBindings(ORG_A);
    const pending = useGuardrailStore.getState().unbindKey(ORG_A, "k1");
    actAs(ORG_B);
    useGuardrailStore.getState().scope(ORG_B);
    late.resolve();
    await pending;
    expect(useGuardrailStore.getState().bindings.data).toBeNull();
  });

  it("stores saved settings and a rotated cloak key", async () => {
    svc.settings.mockResolvedValue({ settings: { fail_mode: "open", cloak_key_version: 1 }, cloak_available: true });
    await useGuardrailStore.getState().loadSettings(ORG_A);
    svc.rotateCloakKey.mockResolvedValue({ fail_mode: "open", cloak_key_version: 2 });
    await useGuardrailStore.getState().rotateCloakKey(ORG_A);
    expect(useGuardrailStore.getState().settings.data?.settings.cloak_key_version).toBe(2);
    expect(useGuardrailStore.getState().settings.data?.cloak_available).toBe(true);
  });
});
