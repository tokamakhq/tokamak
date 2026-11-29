import { beforeEach, afterEach, expect, it, vi } from "vitest";
const read = vi.fn();
const write = vi.fn();
vi.mock("@/lib/api-client", () => ({
  fetchJsonWithAuth: (...args: unknown[]) => read(...args),
  fetchJsonWithAuthShared: (...args: unknown[]) => read(...args),
  fetchWithAuth: (...args: unknown[]) => write(...args),
}));
vi.mock("@/stores/admin-store", () => ({ notifyAdminWriteOccurred: vi.fn() }));
import {
  organizationBudgetService,
  UsageLimitClampError,
} from "./usage-limits-service";
import {
  defaultFormValues,
  toPayload,
  formatWindow,
  formatCurrency,
} from "@/components/admin/usage-limits/shared";
import { policyFormSchema } from "@/components/admin/usage-limits/policy-form-schema";

beforeEach(() => {
  vi.stubGlobal("window", { location: { origin: "http://localhost:33001" } });
  read.mockReset();
  write
    .mockReset()
    .mockResolvedValue({ ok: true, json: async () => ({ id: 1 }) });
});
afterEach(() => vi.unstubAllGlobals());
it("pins every budget operation to the organization where the draft began", async () => {
  const service = organizationBudgetService(42);
  await service.createPolicy({
    scope_kind: "team",
    scope_id: 9,
    limit_usd: "12.123456",
    window_kind: "calendar_month",
  });
  expect(write.mock.calls[0][0]).toContain("expected_organization_id=42");
  expect(JSON.parse(write.mock.calls[0][1].body)).toMatchObject({
    limit_usd: "12.123456",
    window_kind: "calendar_month",
  });
  await service.updatePolicy(1, { provider: null });
  await service.deletePolicy(1);
  await service.resetWindow(7);
  await service.getEffective("team", 9, 7);
  expect(
    new URL(read.mock.calls.at(-1)![0]).searchParams.get("exclude_policy_id"),
  ).toBe("7");
  for (const call of [...read.mock.calls, ...write.mock.calls])
    expect(new URL(call[0]).searchParams.get("expected_organization_id")).toBe(
      "42",
    );
  expect(new URL(read.mock.calls.at(-1)![0]).searchParams.get("scope_id")).toBe(
    "9",
  );
});
it("rejects a late workspace response asserted by another organization", async () => {
  const service = organizationBudgetService(42);
  read.mockResolvedValue({ organization_id: 99, policies: [] });
  await expect(service.getWorkspace!()).rejects.toThrow("Organization changed");
});
it("keeps parent-limit errors structured for field-level recovery", async () => {
  const violations = [
    {
      dimension: "usd",
      parent_window_kind: "calendar_month",
      parent_limit: "10",
    },
  ];
  write.mockResolvedValue({
    ok: false,
    status: 422,
    json: async () => ({ violations }),
  });
  await expect(
    organizationBudgetService(42).createPolicy({ scope_kind: "team" }),
  ).rejects.toBeInstanceOf(UsageLimitClampError);
});
it("preserves exact amounts and advanced filters across standard review", () => {
  const form = {
    ...defaultFormValues,
    scope_kind: "team" as const,
    scope_id: "9",
    window_kind: "calendar_month" as const,
    limit_usd: "12.123456",
    provider: "Local Provider",
    model: "vendor/model",
    source: "passthrough",
    limit_requests: "500",
  };
  expect(policyFormSchema.parse(form)).toEqual(form);
  expect(toPayload(form)).toMatchObject({
    scope_kind: "team",
    window_kind: "calendar_month",
    limit_usd: "12.123456",
    provider: "Local Provider",
    source: "passthrough",
    limit_requests: 500,
  });
  expect(
    policyFormSchema.safeParse({ ...form, limit_usd: "0.0000001" }).success,
  ).toBe(false);
  // Only a fixed duration uses window_seconds and shows its input, so only
  // then is an out-of-range value refused; on a calendar kind a leftover value
  // is replaced by the default rather than sent.
  expect(
    policyFormSchema.safeParse({ ...form, window_kind: "fixed", window_seconds: "31622401" }).success,
  ).toBe(false);
  expect(
    policyFormSchema.safeParse({ ...form, window_seconds: "31622401" }).success,
  ).toBe(true);
  expect(toPayload({ ...form, window_seconds: "31622401" }).window_seconds).toBe(18000);
  expect(formatWindow(2592000)).toBe("30 days");
  expect(formatWindow(18000, "calendar_month")).toBe("calendar month");
  expect(formatCurrency("0.000000000123")).toBe("<$0.0001");
  expect(formatCurrency("25.123456", 6)).toBe("$25.123456");
});
