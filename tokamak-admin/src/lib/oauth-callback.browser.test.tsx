// @vitest-environment jsdom
import React, { act, StrictMode, type ComponentType } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const mocks = vi.hoisted(() => ({ navigate: vi.fn(), login: vi.fn(), exchange: vi.fn() }));
vi.mock("@tanstack/react-router", () => ({
  createFileRoute: () => (options: unknown) => ({ options }),
  useNavigate: () => mocks.navigate,
}));
vi.mock("@/stores/auth-store", () => ({
  useAuth: (select: (store: unknown) => unknown) => select({ loginWithOAuth: mocks.login }),
}));
vi.mock("@/lib/oauth", async (original) => ({
  ...await original<typeof import("./oauth")>(),
  exchangeCodeForTokens: mocks.exchange,
}));
vi.mock("@tokamak/ui", () => ({ Button: ({ children }: { children: React.ReactNode }) => <button>{children}</button> }));

import { storeOAuthState } from "./oauth";
import { Route } from "../routes/auth.callback";

const state = "s".repeat(32);
const verifier = "v".repeat(43);
const tokens = { access_token: "synthetic-access", refresh_token: "synthetic-refresh" };
let root: Root;
let host: HTMLDivElement;

function render() {
  root.render(<StrictMode>{React.createElement(Route.options.component as ComponentType)}</StrictMode>);
}
beforeEach(() => {
  vi.clearAllMocks();
  mocks.exchange.mockResolvedValue(tokens);
  sessionStorage.clear();
  localStorage.clear();
  window.history.replaceState({ router: { index: 7 } }, "", `/auth/callback?code=code-canary&state=${state}&other=secret#fragment-secret`);
  storeOAuthState({ state, codeVerifier: verifier });
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
});
afterEach(async () => {
  await act(async () => root.unmount());
  host.remove();
});

describe("admin OAuth callback browser boundary", () => {
  it("scrubs before pending exchange and preserves StrictMode one-shot semantics", async () => {
    let complete!: (value: typeof tokens) => void;
    mocks.exchange.mockImplementation(() => {
      expect(location.search + location.hash).toBe("");
      return new Promise((resolve) => { complete = resolve; });
    });
    await act(async () => render());
    expect(history.state).toEqual({ router: { index: 7 } });
    expect(mocks.exchange).toHaveBeenCalledExactlyOnceWith("code-canary", verifier);
    expect(sessionStorage.length).toBe(0);
    expect(mocks.login).not.toHaveBeenCalled();
    await act(async () => complete(tokens));
    expect(mocks.login).toHaveBeenCalledExactlyOnceWith(tokens);
    expect(mocks.navigate).toHaveBeenCalledExactlyOnceWith({ to: "/", replace: true });
  });

  it.each([
    "?error=provider-secret&error_description=credential-canary",
    "?state=missing-code",
    "?code=code-canary&state=wrong-state",
  ])("cleans invalid callbacks without leaking provider data (%s)", async (search) => {
    history.replaceState({ router: true }, "", `/auth/callback${search}#secret`);
    await act(async () => render());
    expect(location.search + location.hash).toBe("");
    expect(history.state).toEqual({ router: true });
    expect(mocks.exchange).not.toHaveBeenCalled();
    expect(host.textContent).toContain("Authentication failed.");
    expect(host.textContent).not.toMatch(/credential-canary|provider-secret|wrong-state|missing-code/);
  });

  it("keeps raw exchange errors out of UI and console", async () => {
    mocks.exchange.mockRejectedValue(new Error("credential-canary verifier token"));
    const log = vi.spyOn(console, "error").mockImplementation(() => {});
    await act(async () => render());
    expect(host.textContent).toContain("Authentication failed.");
    expect(host.textContent).not.toContain("credential-canary");
    expect(location.search + location.hash).toBe("");
    expect(log).not.toHaveBeenCalled();
    log.mockRestore();
  });
});
