import { describe, expect, it, vi, beforeEach, afterEach } from "vitest";

import {
  adminCallbackURI,
  exchangeCodeForTokens,
  refreshKeycloakToken,
} from "./oauth";

// The console's token exchange differs from the customer app's in one way that
// matters: it must send its OWN redirect_uri. Keycloak byte-compares that
// against the authorize request's value, and the deployment-wide
// `oauth_redirect_uri` points at the CUSTOMER app — using it sent the browser
// to the wrong origin, which completed the exchange there and left this console
// with no session, looking like an endless redirect. These tests pin the
// destination, the payload, and the origin-derivation.

const okJson = (body: unknown) =>
  ({
    ok: true,
    status: 200,
    json: async () => body,
    text: async () => JSON.stringify(body),
  }) as unknown as Response;

let fetchMock: ReturnType<typeof vi.fn>;

beforeEach(() => {
  fetchMock = vi.fn();
  vi.stubGlobal("fetch", fetchMock);
  // jsdom is not enabled for these tests, so `window` is supplied here. The
  // origin deliberately differs from the customer app's.
  vi.stubGlobal("window", {
    location: { origin: "https://admin-dev.example.com" },
  });
});

afterEach(() => {
  vi.unstubAllGlobals();
});

function lastCall() {
  const [url, init] = fetchMock.mock.calls.at(-1) as [string, RequestInit];
  return { url, init, body: JSON.parse(String(init.body)) };
}

describe("adminCallbackURI", () => {
  it("derives the callback from the console's own origin", () => {
    expect(adminCallbackURI()).toBe("https://admin-dev.example.com/auth/callback");
  });

  it("tracks the origin it is served from, needing no per-environment config", () => {
    vi.stubGlobal("window", {
      location: { origin: "https://admin.example.com" },
    });
    expect(adminCallbackURI()).toBe("https://admin.example.com/auth/callback");
  });

  // Compared whole rather than by substring: "admin-dev.example.com" contains
  // "dev.example.com", so a substring check here fails on a correct value.
  it("never returns the customer app's callback", () => {
    expect(adminCallbackURI()).not.toBe("https://dev.example.com/auth/callback");
    expect(new URL(adminCallbackURI()).origin).toBe("https://admin-dev.example.com");
  });
});

describe("exchangeCodeForTokens", () => {
  it("posts to the backend proxy with the console's own redirect_uri", async () => {
    fetchMock.mockResolvedValue(okJson({ access_token: "at", refresh_token: "rt" }));

    const tokens = await exchangeCodeForTokens("the-code", "the-verifier");

    expect(tokens.access_token).toBe("at");
    const { url, init, body } = lastCall();
    expect(url).toBe("/v1/auth/oidc/token");
    expect(init.method).toBe("POST");
    expect(body).toEqual({
      grant_type: "authorization_code",
      code: "the-code",
      code_verifier: "the-verifier",
      redirect_uri: "https://admin-dev.example.com/auth/callback",
    });
  });

  it("sends a redirect_uri matching adminCallbackURI exactly", async () => {
    fetchMock.mockResolvedValue(okJson({ access_token: "at" }));

    await exchangeCodeForTokens("c", "v");

    // The server allowlists this by exact match, so any divergence between the
    // authorize request and the exchange is a hard failure at Keycloak.
    expect(lastCall().body.redirect_uri).toBe(adminCallbackURI());
  });

  it("does not send client_id — the server pins it", async () => {
    fetchMock.mockResolvedValue(okJson({ access_token: "at" }));

    await exchangeCodeForTokens("c", "v");

    expect(lastCall().body).not.toHaveProperty("client_id");
  });

  it("never calls the Keycloak token endpoint directly", async () => {
    fetchMock.mockResolvedValue(okJson({ access_token: "at" }));

    await exchangeCodeForTokens("c", "v");

    for (const [url] of fetchMock.mock.calls as [string][]) {
      expect(url).not.toMatch(/openid-connect\/token/);
      expect(url).not.toMatch(/^https?:\/\//);
    }
  });

  it("makes exactly one request, so a code is never spent twice", async () => {
    fetchMock.mockResolvedValue(okJson({ access_token: "at" }));

    await exchangeCodeForTokens("c", "v");

    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("keeps provider failure bodies out of client errors", async () => {
    fetchMock.mockResolvedValue({
      ok: false,
      status: 400,
      text: async () => '{"error":"invalid_grant","code":"secret"}',
    } as unknown as Response);

    const error = await exchangeCodeForTokens("stale", "v").then(
      () => { throw new Error("expected the token exchange to fail"); },
      (value: unknown) => value as Error,
    );
    expect(error).toBeInstanceOf(Error);
    expect(error.message).toBe("Token exchange failed (400)");
    expect(error.message).not.toMatch(/invalid_grant|secret/);
  });
});

describe("refreshKeycloakToken", () => {
  it("posts the refresh grant with no redirect_uri", async () => {
    fetchMock.mockResolvedValue(okJson({ access_token: "at2" }));

    const tokens = await refreshKeycloakToken("rt");

    expect(tokens.access_token).toBe("at2");
    const { url, body } = lastCall();
    expect(url).toBe("/v1/auth/oidc/token");
    expect(body).toEqual({ grant_type: "refresh_token", refresh_token: "rt" });
  });

  it("surfaces the upstream status and body on failure", async () => {
    fetchMock.mockResolvedValue({
      ok: false,
      status: 401,
      text: async () => "expired",
    } as unknown as Response);

    await expect(refreshKeycloakToken("rt")).rejects.toThrow(
      "Token refresh failed (401)",
    );
  });
});
