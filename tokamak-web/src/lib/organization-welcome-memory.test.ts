import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { hasSeenOrganizationWelcome, rememberOrganizationWelcome } from "./organization-welcome-memory";

let store: Record<string, string>;

beforeEach(() => {
  store = {};
  vi.stubGlobal("localStorage", {
    getItem: (key: string) => store[key] ?? null,
    setItem: (key: string, value: string) => { store[key] = value; },
    removeItem: (key: string) => { delete store[key]; },
  });
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("organization welcome memory", () => {
  it("asks on a user's first sign-in and not after they answer", () => {
    expect(hasSeenOrganizationWelcome("23")).toBe(false);
    rememberOrganizationWelcome("23");
    expect(hasSeenOrganizationWelcome("23")).toBe(true);
    expect(hasSeenOrganizationWelcome(23)).toBe(true);
  });

  it("keeps each user on a shared device separate", () => {
    rememberOrganizationWelcome("23");
    rememberOrganizationWelcome("23");
    expect(hasSeenOrganizationWelcome("24")).toBe(false);
    expect(JSON.parse(store["organization-welcome-seen"])).toEqual(["23"]);
  });

  it("survives sign-out, which clears only auth-storage", () => {
    rememberOrganizationWelcome("23");
    localStorage.removeItem("auth-storage");
    expect(hasSeenOrganizationWelcome("23")).toBe(true);
  });

  it("treats a missing user or unreadable storage as not seen", () => {
    rememberOrganizationWelcome(undefined);
    expect(store).toEqual({});
    expect(hasSeenOrganizationWelcome(null)).toBe(false);
    store["organization-welcome-seen"] = "{not json";
    expect(hasSeenOrganizationWelcome("23")).toBe(false);
  });
});
