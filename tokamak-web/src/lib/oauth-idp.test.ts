import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

let googleDirect = false;

vi.mock("@/services/auth-config-service", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/services/auth-config-service")>()),
  getAuthConfig: async () => ({
    auth_mode: "oauth",
    google_direct: googleDirect,
    auth_url: "https://id.example.com",
    auth_realm: "tokamak",
    auth_client_id: "jan-client",
    oauth_redirect_uri: "https://app.example.com/auth/callback",
  }),
}));

import { buildGoogleAuthUrl, buildIdpAuthUrl, retrieveOAuthState } from "./oauth";

beforeEach(() => {
  const store = new Map<string, string>();
  vi.stubGlobal("sessionStorage", {
    getItem: (k: string) => store.get(k) ?? null,
    setItem: (k: string, v: string) => void store.set(k, v),
    removeItem: (k: string) => void store.delete(k),
  });
  vi.stubGlobal("localStorage", { removeItem: vi.fn() });
});

afterEach(() => {
  googleDirect = false;
  vi.unstubAllGlobals();
});

it("starts direct Google authorization via auth and preserves the flow through the callback", async () => {
  googleDirect = true;
  const fetch = vi.fn(async (url: string, request: RequestInit) => {
    expect(url).toMatch(/\/auth\/google\/start$/);
    expect(request.credentials).toBe("include");
    const { state, code_challenge } = JSON.parse(String(request.body));
    expect(code_challenge).toMatch(/^[A-Za-z0-9_-]{43}$/);
    return Response.json({
      authorization_url: `https://accounts.google.com/o/oauth2/v2/auth?state=${state}`,
    });
  });
  vi.stubGlobal("fetch", fetch);

  const url = new URL(await buildIdpAuthUrl("google", "/usage"));
  expect(url.origin).toBe("https://accounts.google.com");
  const flow = retrieveOAuthState(url.searchParams.get("state")!);
  expect(flow).toMatchObject({ directGoogle: true, redirectUrl: "/usage" });
  expect(flow?.codeVerifier).toHaveLength(128);
  expect(fetch).toHaveBeenCalledOnce();
});

it("puts only the opaque nonce in the authorization URL", async () => {
  const url = new URL(await buildIdpAuthUrl(null));
  const state = url.searchParams.get("state")!;
  expect(state).toMatch(/^[A-Za-z0-9._~-]{32}$/);
  const flow = retrieveOAuthState(state)!;
  expect(flow.codeVerifier.length).toBe(128);
  expect(url.toString()).not.toContain(flow.codeVerifier);
});

describe("buildIdpAuthUrl", () => {
  it("hints Keycloak at the chosen provider", async () => {
    const url = new URL(await buildIdpAuthUrl("microsoft", "/usage"));
    expect(url.origin + url.pathname).toBe("https://id.example.com/realms/tokamak/protocol/openid-connect/auth");
    expect(url.searchParams.get("kc_idp_hint")).toBe("microsoft");
    expect(url.searchParams.get("prompt")).toBe("select_account");
    expect(url.searchParams.get("code_challenge_method")).toBe("S256");
    expect(url.searchParams.get("redirect_uri")).toBe("https://app.example.com/auth/callback");
  });

  it("omits the hint for the hosted sign-in fallback", async () => {
    const url = new URL(await buildIdpAuthUrl(null));
    expect(url.searchParams.has("kc_idp_hint")).toBe(false);
    expect(url.searchParams.has("prompt")).toBe(false);
  });

  it("keeps buildGoogleAuthUrl as the Google shortcut", async () => {
    const url = new URL(await buildGoogleAuthUrl());
    expect(url.searchParams.get("kc_idp_hint")).toBe("google");
  });
});

describe("isSelfIssuedSession", () => {
  const token = (alg: string) =>
    `${btoa(JSON.stringify({ alg, typ: "JWT" })).replace(/=+$/, "")}.e30.sig`;

  it("tells Tokamak-issued sessions from Keycloak ones by the token", async () => {
    const { isSelfIssuedSession } = await import("./oauth");
    expect(isSelfIssuedSession(token("HS256"))).toBe(true);
    expect(isSelfIssuedSession(token("RS256"))).toBe(false);
    expect(isSelfIssuedSession("garbage")).toBeNull();
    expect(isSelfIssuedSession(null)).toBeNull();
  });
});
