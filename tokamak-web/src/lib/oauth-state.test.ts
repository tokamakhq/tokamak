import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LOCAL_STORAGE_KEY } from "@/constants";
import { retrieveOAuthState, storeOAuthState } from "./oauth";

const state = "a".repeat(32);
const codeVerifier = "v".repeat(64);
let storage: Map<string, string>;

beforeEach(() => {
  storage = new Map();
  vi.stubGlobal("sessionStorage", {
    getItem: (key: string) => storage.get(key) ?? null,
    setItem: (key: string, value: string) => void storage.set(key, value),
    removeItem: (key: string) => void storage.delete(key),
  });
  vi.stubGlobal("localStorage", { removeItem: vi.fn() });
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("browser-bound OAuth transactions", () => {
  it.each(["//attacker.example", "/\\attacker.example", "https://attacker.example"])("rejects unsafe redirect %s", (redirectUrl) => {
    storeOAuthState({ state, codeVerifier, redirectUrl });
    expect(retrieveOAuthState(state)?.redirectUrl).toBeUndefined();
  });
  it("consumes a matching transaction once", () => {
    storeOAuthState({ state, codeVerifier, redirectUrl: "/usage" });
    expect(retrieveOAuthState(state)).toEqual({ codeVerifier, redirectUrl: "/usage" });
    expect(retrieveOAuthState(state)).toBeNull();
  });

  it("rejects unsolicited and encoded callback data without losing a pending flow", () => {
    storeOAuthState({ state, codeVerifier });
    expect(retrieveOAuthState("b".repeat(32))).toBeNull();
    expect(retrieveOAuthState(btoa(JSON.stringify({ state, codeVerifier })))).toBeNull();
    expect(retrieveOAuthState(state)?.codeVerifier).toBe(codeVerifier);
  });

  it("keeps independent pending flows separate", () => {
    storeOAuthState({ state, codeVerifier });
    storeOAuthState({ state: "b".repeat(32), codeVerifier: "w".repeat(64) });
    expect(retrieveOAuthState(state)?.codeVerifier).toBe(codeVerifier);
    expect(retrieveOAuthState("b".repeat(32))?.codeVerifier).toBe("w".repeat(64));
  });

  it("does not accept a flow in a different tab's storage", () => {
    storeOAuthState({ state, codeVerifier });
    storage = new Map();
    expect(retrieveOAuthState(state)).toBeNull();
  });

  it("expires transactions after ten minutes", () => {
    vi.useFakeTimers();
    storeOAuthState({ state, codeVerifier });
    vi.advanceTimersByTime(10 * 60 * 1000);
    expect(retrieveOAuthState(state)).toBeNull();
    expect(storage.size).toBe(0);
  });

  it.each(["invalid-json", "null", "{}", JSON.stringify({ codeVerifier, createdAt: "invalid" })])(
    "fails closed for malformed persisted data: %s", (value) => {
      storage.set(`${LOCAL_STORAGE_KEY.OAUTH_STATE}:${state}`, value);
      expect(retrieveOAuthState(state)).toBeNull();
    },
  );

  it("fails closed when browser storage is unavailable", () => {
    vi.stubGlobal("sessionStorage", {
      getItem: () => { throw new Error("blocked"); },
      setItem: () => { throw new Error("blocked"); },
    });
    expect(retrieveOAuthState(state)).toBeNull();
    expect(() => storeOAuthState({ state, codeVerifier })).toThrow("blocked");
  });
});
