// @vitest-environment jsdom
import React, { act, StrictMode, type ComponentType } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const mocks = vi.hoisted(() => ({
  navigate: vi.fn(),
  login: vi.fn(),
  exchange: vi.fn(),
  bootstrap: vi.fn(),
  authConfig: vi.fn(),
  accessToken: null as string | null,
}));
vi.mock("@tanstack/react-router", () => ({
  createFileRoute: () => (options: unknown) => ({ options }),
  useNavigate: () => mocks.navigate,
}));
vi.mock("@/stores/auth-store", () => ({
  useAuth: (select: (store: unknown) => unknown) => select({ loginWithOAuth: mocks.login, accessToken: mocks.accessToken }),
}));
vi.mock("@/lib/oauth", async (original) => ({
  ...await original<typeof import("./oauth")>(),
  exchangeCodeForTokens: mocks.exchange,
}));
vi.mock("@/lib/post-login", async (original) => ({
  SSOLoginRefused: (await original<typeof import("./post-login")>()).SSOLoginRefused,
  bootstrapLogin: mocks.bootstrap,
}));
vi.mock("@/services/auth-config-service", () => ({ getAuthConfig: mocks.authConfig }));
vi.mock("@/components/brand-logo", () => ({ BrandLogo: () => null }));

import { storeOAuthState } from "./oauth";
import { Route } from "../routes/auth/callback";
import { Route as CliRoute } from "../routes/auth/cli-callback";

const state = "s".repeat(32);
const verifier = "v".repeat(43);
const tokens = { access_token: "synthetic-access", refresh_token: "synthetic-refresh" };
let root: Root;
let host: HTMLDivElement;

function render(component = Route.options.component as ComponentType) {
  root.render(<StrictMode>{React.createElement(component)}</StrictMode>);
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.useFakeTimers();
  mocks.accessToken = null;
  mocks.bootstrap.mockResolvedValue(undefined);
  mocks.authConfig.mockResolvedValue({ auth_mode: "preview_local" });
  mocks.exchange.mockResolvedValue(tokens);
  sessionStorage.clear();
  localStorage.clear();
  window.history.replaceState({ router: { index: 7 } }, "", `/auth/callback?code=code-canary&state=${state}&other=secret#fragment-secret`);
  storeOAuthState({ state, codeVerifier: verifier, redirectUrl: "/cli/authorize" });
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
});
afterEach(async () => {
  await act(async () => root.unmount());
  host.remove();
  vi.useRealTimers();
});

describe("OAuth callback browser boundary", () => {
  it("scrubs immediately during a pending exchange and exchanges once in StrictMode", async () => {
    let complete!: (value: typeof tokens) => void;
    mocks.exchange.mockImplementation(() => {
      expect(location.search).toBe("");
      expect(location.hash).toBe("");
      return new Promise((resolve) => { complete = resolve; });
    });
    await act(async () => render());
    expect(location.pathname).toBe("/auth/callback");
    expect(history.state).toEqual({ router: { index: 7 } });
    expect(mocks.exchange).toHaveBeenCalledExactlyOnceWith("code-canary", verifier);
    expect(sessionStorage.length).toBe(0);
    expect(mocks.bootstrap).not.toHaveBeenCalled();
    await act(async () => complete(tokens));
    expect(mocks.login).toHaveBeenCalledOnce();
    expect(mocks.bootstrap).toHaveBeenCalledExactlyOnceWith(tokens.access_token, { returnTo: "/cli/authorize" });
    expect(mocks.navigate).toHaveBeenCalledExactlyOnceWith({ to: "/cli/authorize" });
  });

  it.each([
    "?error=provider-secret&error_description=credential-canary",
    "?state=missing-code",
    "?code=code-canary&state=wrong-state",
  ])("cleans malformed/provider-error callbacks without exchange (%s)", async (search) => {
    history.replaceState({ router: true }, "", `/auth/callback${search}#secret`);
    await act(async () => render());
    expect(location.search + location.hash).toBe("");
    expect(history.state).toEqual({ router: true });
    expect(mocks.exchange).not.toHaveBeenCalled();
    expect(host.textContent).toContain("Authentication failed.");
    expect(host.textContent).not.toMatch(/credential-canary|provider-secret|wrong-state|missing-code/);
  });

  it("does not render or log a raw exchange failure", async () => {
    mocks.exchange.mockRejectedValue(new Error("credential-canary verifier token"));
    const log = vi.spyOn(console, "error").mockImplementation(() => {});
    await act(async () => render());
    expect(host.textContent).toContain("Authentication failed.");
    expect(host.textContent).not.toContain("credential-canary");
    expect(location.search + location.hash).toBe("");
    expect(log).not.toHaveBeenCalled();
    log.mockRestore();
  });

  it("explains a single sign-on refusal with its fixed text", async () => {
    const { SSOLoginRefused } = await import("./post-login");
    mocks.exchange.mockResolvedValue({ access_token: "a", refresh_token: "r", expires_in: 60 });
    mocks.bootstrap.mockRejectedValue(new SSOLoginRefused("sso_domain_mismatch"));
    await act(async () => render());
    expect(host.textContent).toContain("outside the organization's verified domains");
    expect(host.textContent).not.toContain("Authentication failed.");
  });

  it("allows a late preview token after one-shot CLI query cleanup", async () => {
    history.replaceState({ router: true }, "", "/auth/cli-callback?unneeded=secret#secret");
    await act(async () => render(CliRoute.options.component as ComponentType));
    expect(location.search + location.hash).toBe("");
    expect(host.textContent).toContain("Processing authentication");
    mocks.accessToken = "late-preview-access-token";
    await act(async () => render(CliRoute.options.component as ComponentType));
    expect(host.textContent).toContain("authenticated successfully");
  });

  it("reports a missing CLI token after the bounded preview wait", async () => {
    history.replaceState(null, "", "/auth/cli-callback");
    await act(async () => render(CliRoute.options.component as ComponentType));
    await act(async () => vi.advanceTimersByTime(119_000));
    expect(host.textContent).toContain("Processing authentication");
    await act(async () => vi.advanceTimersByTime(1_000));
    expect(host.textContent).toContain("No authentication token found");
  });

  it("reports a missing CLI token immediately outside preview deployments", async () => {
    mocks.authConfig.mockResolvedValue({ auth_mode: "oauth" });
    history.replaceState(null, "", "/auth/cli-callback");
    await act(async () => render(CliRoute.options.component as ComponentType));
    expect(host.textContent).toContain("No authentication token found");
  });

  it("keeps the CLI code snapshot through StrictMode and store updates", async () => {
    history.replaceState(null, "", "/auth/cli-callback?code=cli-code#secret");
    await act(async () => render(CliRoute.options.component as ComponentType));
    mocks.accessToken = "another-token";
    await act(async () => render(CliRoute.options.component as ComponentType));
    expect(host.textContent).toContain("cli-code");
    expect(host.textContent).not.toContain("another-token");
    expect(location.search + location.hash).toBe("");
  });
});
