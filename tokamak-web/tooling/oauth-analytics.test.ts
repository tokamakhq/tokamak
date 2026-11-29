// @vitest-environment jsdom
/// <reference lib="dom" />
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { afterEach, describe, expect, it } from "vitest";

// Execute the actual pre-React HTML, not a reimplementation of its guard.
const html = readFileSync(resolve(process.cwd(), "index.html"), "utf8");
const inline = html.match(/<script>([\s\S]*?)<\/script>/)?.[1];
if (!inline) throw new Error("Missing analytics bootstrap");
const loadedScripts = () => Array.from(document.querySelectorAll("script[src]"));
const analyticsWindow = window as Window & { dataLayer?: unknown[][]; gtag?: unknown };

afterEach(() => {
  // A successful initialization removes the listener, so each test can start
  // from an independent callback document without retaining a pending handler.
  history.replaceState(null, "", "/clean");
  window.dispatchEvent(new Event("tokamak:oauth-navigation-clean"));
  document.head.innerHTML = "";
  delete analyticsWindow.dataLayer;
  delete analyticsWindow.gtag;
});

describe("pre-React callback analytics suppression", () => {
  it.each(["/auth/callback", "/auth/callback/", "/auth/cli-callback", "/auth/cli-callback/", "/auth/email-login"])(
    "does not load or queue analytics on %s; resumes only after clean navigation", (path) => {
      history.replaceState({ router: true }, "", `${path}?code=credential-canary&state=state-canary#secret`);
      window.eval(inline);
      expect(loadedScripts()).toHaveLength(0);
      expect(analyticsWindow.dataLayer).toBeUndefined();
      history.replaceState(history.state, "", path);
      window.dispatchEvent(new Event("tokamak:oauth-navigation-clean"));
      expect(loadedScripts()).toHaveLength(0);
      history.replaceState(history.state, "", "/cli/authorize");
      window.dispatchEvent(new Event("tokamak:oauth-navigation-clean"));
      expect(loadedScripts()).toHaveLength(1);
      const config = Array.from(analyticsWindow.dataLayer![1]);
      expect(config[0]).toBe("config");
      expect(config[2]).toEqual({ page_path: "/cli/authorize", page_referrer: "" });
      expect(JSON.stringify(analyticsWindow.dataLayer)).not.toMatch(/credential-canary|state-canary/);
      window.dispatchEvent(new Event("tokamak:oauth-navigation-clean"));
      expect(loadedScripts()).toHaveLength(1);
    },
  );

  it("retains normal analytics initialization on ordinary documents", () => {
    expect(html).not.toMatch(/<script[^>]+src="https:\/\/www.googletagmanager.com/);
    history.replaceState(null, "", "/");
    window.eval(inline);
    expect(loadedScripts()).toHaveLength(1);
    expect(analyticsWindow.dataLayer).toHaveLength(2);
  });
});
