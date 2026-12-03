import { describe, expect, it, vi } from "vitest";

vi.mock("@/services/auth-config-service", () => ({ getPasswordEmail: vi.fn() }));

import { emailActionsAllowed, emailKnownOff, probePasswordEmail, probeStateOf } from "./password-email-probe";

describe("password email probe state", () => {
  it("keeps a failed read distinct from an answer", () => {
    expect(probeStateOf(null)).toEqual({ status: "failed" });
    expect(probeStateOf(true)).toEqual({ status: "ready", email: true });
    expect(probeStateOf(false)).toEqual({ status: "ready", email: false });
  });

  it("offers email actions only for a confirmed true, and says 'off' only for a confirmed false", () => {
    for (const p of [{ status: "pending" }, { status: "failed" }] as const) {
      expect(emailActionsAllowed(p)).toBe(false);
      expect(emailKnownOff(p)).toBe(false);
    }
    expect(emailActionsAllowed({ status: "ready", email: true })).toBe(true);
    expect(emailKnownOff({ status: "ready", email: true })).toBe(false);
    expect(emailActionsAllowed({ status: "ready", email: false })).toBe(false);
    expect(emailKnownOff({ status: "ready", email: false })).toBe(true);
  });

  it("a retry after a failure reads again and can settle", async () => {
    const read = vi.fn<() => Promise<boolean | null>>()
      .mockResolvedValueOnce(null)
      .mockRejectedValueOnce(new Error("boom"))
      .mockResolvedValueOnce(true);
    expect(await probePasswordEmail(read)).toEqual({ status: "failed" });
    expect(await probePasswordEmail(read)).toEqual({ status: "failed" });
    expect(await probePasswordEmail(read)).toEqual({ status: "ready", email: true });
    expect(read).toHaveBeenCalledTimes(3);
  });
});
