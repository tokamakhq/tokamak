import { describe, expect, it, vi, afterEach } from "vitest";
import { keyStatus } from "./api-key-status";

const key: ApiKey = {
  id: "fixture",
  name: "Test",
  created_at: "2026-09-01T00:00:00Z",
  status: "active",
};
afterEach(() => vi.useRealTimers());
describe("credential lifecycle presentation", () => {
  it("does not show an elapsed key as active even when its stored status has not changed", () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-09-05T12:00:00Z"));
    expect(keyStatus({ ...key, expires_at: "2026-09-05T12:00:00Z" })).toBe(
      "expired",
    );
    expect(keyStatus({ ...key, expires_at: "2026-09-06T12:00:00Z" })).toBe(
      "active",
    );
  });
  it("keeps terminal revocation ahead of temporary disablement and expiration", () => {
    expect(
      keyStatus({
        ...key,
        revoked_at: "2026-09-02T00:00:00Z",
        disabled_at: "2026-09-01T00:00:00Z",
        status: "expired",
      }),
    ).toBe("revoked");
    expect(keyStatus({ ...key, disabled_at: "2026-09-02T00:00:00Z" })).toBe(
      "disabled",
    );
  });
});
