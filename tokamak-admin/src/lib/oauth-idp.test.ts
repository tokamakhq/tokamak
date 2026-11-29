import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("@/services/auth-config-service", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/services/auth-config-service")>()),
  getAuthConfig: async () => ({
    auth_mode: "oauth",
    auth_url: "https://id.example.com",
    auth_realm: "tokamak",
    auth_client_id: "jan-client",
    // The customer app's callback: the console must NOT use it.
    oauth_redirect_uri: "https://app.example.com/auth/callback",
  }),
}));

import { buildIdpAuthUrl, retrieveOAuthState } from "./oauth";
import { loginMethodsOf } from "@/services/auth-config-service";

beforeEach(() => {
  const store = new Map<string, string>();
  vi.stubGlobal("sessionStorage", {
    getItem: (k: string) => store.get(k) ?? null,
    setItem: (k: string, v: string) => void store.set(k, v),
    removeItem: (k: string) => void store.delete(k),
  });
  vi.stubGlobal("localStorage", { removeItem: vi.fn() });
  vi.stubGlobal("window", { location: { origin: "https://admin.example.com" } });
});

afterEach(() => {
  vi.unstubAllGlobals();
});

it("puts only the opaque nonce in the authorization URL", async () => {
  const url = new URL(await buildIdpAuthUrl(null));
  const state = url.searchParams.get("state")!;
  expect(state).toMatch(/^[A-Za-z0-9._~-]{32}$/);
  const flow = retrieveOAuthState(state)!;
  expect(flow.codeVerifier.length).toBe(128);
  expect(url.toString()).not.toContain(flow.codeVerifier);
});

describe("buildIdpAuthUrl (console)", () => {
  it("hints the provider and returns to the console's own callback", async () => {
    const url = new URL(await buildIdpAuthUrl("microsoft"));
    expect(url.searchParams.get("kc_idp_hint")).toBe("microsoft");
    expect(url.searchParams.get("redirect_uri")).toBe("https://admin.example.com/auth/callback");
  });

  it("omits the hint for the hosted sign-in fallback", async () => {
    const url = new URL(await buildIdpAuthUrl(null));
    expect(url.searchParams.has("kc_idp_hint")).toBe(false);
  });
});

describe("loginMethodsOf (console)", () => {
  it("keeps the Google-only gate for older backends", () => {
    expect(loginMethodsOf({})).toEqual(["google"]);
    expect(loginMethodsOf({ login_methods: ["password", "microsoft"] })).toEqual(["password", "microsoft"]);
  });
});
