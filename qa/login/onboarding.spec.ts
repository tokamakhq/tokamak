import { expect, test, type Page } from "@playwright/test";
import { mkdir } from "node:fs/promises";

// The callback only accepts a state the app itself stored in sessionStorage
// (`storeOAuthState`): 32 URL-safe characters, a 43+ character PKCE verifier
// and a recent timestamp. Seed the same record before landing on the callback.
const OAUTH_STATE = "synthetic-oauth-state-0123456789a".slice(0, 32);
async function openOidcCallback(page: Page, redirectUrl: string) {
  await page.addInitScript(([key, value]) => sessionStorage.setItem(key, value), [
    `oauth_state:${OAUTH_STATE}`,
    JSON.stringify({ codeVerifier: "synthetic-verifier-".padEnd(43, "x"), redirectUrl, createdAt: Date.now() }),
  ] as [string, string]);
  await page.goto(`/auth/callback?code=synthetic&state=${OAUTH_STATE}`);
}

async function fixture(page: Page, shared = true, restored = false) {
  const token = `e30.${Buffer.from(JSON.stringify({ sub: "7", email: "customer@example.invalid", name: "Customer" })).toString("base64url")}.synthetic`;
  const refreshedToken = token.replace(".synthetic", ".refreshed");
  const state = { bootstrap: 0, pending: 0, active: shared ? 9 : 7, restricted: false, excluded: false, unavailable: false, empty: false, switches: [] as number[], switchError: false,
    personalExists: true, pinned: false, forceDrift: false, documents: 0, accepted: false, holdBootstrap: false,
    releaseBootstrap: undefined as (() => void) | undefined, bootstrapTokens: [] as string[],
  };
  if (restored) await page.addInitScript((accessToken) => {
    if (!localStorage.getItem("auth-storage")) localStorage.setItem("auth-storage", JSON.stringify({ state: { user: { id: "7", name: "Customer" }, isAuthenticated: true, accessToken, refreshToken: "synthetic-refresh" }, version: 0 }));
  }, token);
  await page.route("**/*", async (route) => {
    const url = new URL(route.request().url());
    if (url.origin !== "http://127.0.0.1:3147") return route.abort();
    if (route.request().resourceType() === "document") {
      state.documents += 1;
      return route.continue();
    }
    const send = (json: unknown, status = 200) => route.fulfill({ status, json });
    if (url.pathname === "/v1/auth-config") return send({ auth_mode: "oauth", login_methods: [] });
    if (url.pathname === "/auth/signin-methods") return send({ password: true, email_code: true });
    if (["/auth/password/login", "/auth/email-code/verify", "/v1/auth/oidc/token"].includes(url.pathname)) {
      const refreshing = route.request().postDataJSON()?.grant_type === "refresh_token";
      return send({ access_token: refreshing ? refreshedToken : token, refresh_token: "synthetic" });
    }
    if (url.pathname === "/auth/email-code/start") return send({ challenge_id: "synthetic", expires_in: 600 });
    if (url.pathname === "/auth/me") return send({ id: 7, email: "customer@example.invalid", enabled: true }, state.restricted ? 403 : 200);
    if (url.pathname === "/v1/me/bootstrap") {
      state.bootstrap += 1;
      const authorization = route.request().headers().authorization;
      state.bootstrapTokens.push(authorization);
      if (state.holdBootstrap && authorization !== `Bearer ${refreshedToken}`) {
        await new Promise<void>((resolve) => { state.releaseBootstrap = resolve; });
        return send({}, 401);
      }
      if (!state.personalExists && !state.unavailable) {
        state.personalExists = true;
        if (!state.pinned || state.forceDrift) state.active = 7;
      }
      return send(state.restricted || state.excluded ? { ok: true, onboarding_eligible: false } : { onboarding_eligible: true, personal_org: { state: state.unavailable ? "unavailable" : state.bootstrap <= state.pending ? "pending" : "active", organization_id: 7 } });
    }
    if (url.pathname === "/v1/me/organizations") return send({ data: state.empty ? [] : [
      ...(state.personalExists ? [{ id: 7, public_id: "personal", name: "Customer", is_personal: true, role: "owner", active: state.active === 7 }] : []),
      ...(shared ? [{ id: 9, public_id: "shared", name: "Shared studio", role: "member", active: state.active === 9 }] : []),
    ] });
    if (url.pathname === "/v1/me/active-organization") {
      state.switches.push(route.request().postDataJSON().organization_id);
      if (state.switchError) return send({ message: "Membership no longer available" }, 403);
      state.active = state.switches.at(-1)!;
      state.pinned = true;
      return send({ active_organization_id: state.active });
    }
    if (url.pathname === "/v1/invites/synthetic-invite/accept") {
      state.accepted = true;
      state.empty = false;
      return send({ data: { organization_id: 9, role: "member", user_id: 7, completed: true, unavailable_team_ids: [] } });
    }
    if (url.pathname === "/v1/invites/synthetic-invite") return send({ data: {
      organization_id: 9, organization_name: "Shared studio", email: "customer@example.invalid", role: "member",
      teams: [], unavailable_team_ids: [], completed: state.accepted,
    } });
    if (url.pathname === "/v1/me/permissions") return send({ data: { assignments: [], permissions: {} } });
    if (url.pathname.startsWith("/v1/") || url.pathname.startsWith("/auth/")) return send({ data: [], message: "Synthetic fixture" }, 404);
    return route.continue();
  });
  return state;
}

async function signIn(page: Page, code = false, redirect = "/") {
  await page.goto(`/login?redirect=${encodeURIComponent(redirect)}`);
  await page.getByLabel("Email", { exact: true }).fill("customer@example.invalid");
  if (code) {
    await page.getByRole("button", { name: "Email me a sign-in code" }).click();
    await page.getByLabel("Sign-in code").fill("123456");
  } else await page.getByLabel("Password", { exact: true }).fill("synthetic-password");
  await page.getByRole("button", { name: "Sign in", exact: true }).click();
}

test("waits for readiness, preserves shared selection and switches once with keyboard", async ({ page }) => {
  const state = await fixture(page);
  state.pending = 1;
  await signIn(page);
  await expect(page.getByRole("status")).toContainText("This can take up to 90 seconds");
  expect(await page.evaluate(() => JSON.parse(localStorage.getItem("auth-storage") ?? "{}").state?.isAuthenticated)).not.toBe(true);
  const dialog = page.getByRole("dialog", { name: "Choose your organization" });
  await expect(dialog).toBeVisible();
  await expect(dialog).toContainText("2 organizations · 1 shared");
  await expect(dialog.getByRole("button", { name: /Shared studio/ })).toHaveAttribute("aria-pressed", "true");
  expect(state.bootstrap).toBe(2);
  expect(state.switches).toEqual([]);
  await mkdir("../todos/screenshots/onboarding", { recursive: true });
  await page.screenshot({ path: "../todos/screenshots/onboarding/shared.png", fullPage: true });
  await dialog.getByRole("button", { name: /Personal account/ }).focus();
  await page.keyboard.press("Enter");
  await expect(dialog).toHaveCount(0);
  await expect.poll(() => state.switches).toEqual([7]);
  await page.reload();
  await expect(dialog).toHaveCount(0);
});

test("a returning user lands in the remembered organization without the chooser", async ({ page }) => {
  const state = await fixture(page);
  await signIn(page);
  const dialog = page.getByRole("dialog", { name: "Choose your organization" });
  await dialog.getByRole("button", { name: /Personal account/ }).click();
  await expect(dialog).toHaveCount(0);
  await expect.poll(() => state.switches).toEqual([7]);
  // Signing out clears the session only; the answered chooser is remembered.
  await page.evaluate(() => localStorage.removeItem("auth-storage"));
  const before = state.bootstrap;
  await signIn(page);
  await expect.poll(() => state.bootstrap).toBeGreaterThan(before);
  await page.waitForLoadState("networkidle");
  await expect(page.getByRole("dialog")).toHaveCount(0);
  expect(state.switches).toEqual([7]);
  expect(state.active).toBe(7);
});

test("email-code login gives a single personal welcome on mobile", async ({ page }) => {
  await mkdir("../todos/screenshots/onboarding", { recursive: true });
  await page.setViewportSize({ width: 390, height: 844 });
  await fixture(page, false);
  await signIn(page, true);
  const dialog = page.getByRole("dialog", { name: "Your personal account is ready" });
  await expect(dialog).toBeVisible();
  await expect(dialog.getByRole("button", { name: "Get started" })).toBeFocused();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  await page.screenshot({ path: "../todos/screenshots/onboarding/personal-mobile.png", fullPage: true });
  await page.keyboard.press("Enter");
  await expect(dialog).toHaveCount(0);
});

test("failed switching keeps the last active organization and allows retry", async ({ page }) => {
  const state = await fixture(page);
  state.switchError = true;
  await signIn(page);
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("button", { name: /Personal account/ }).click();
  await expect(dialog.getByRole("alert")).toBeVisible();
  await expect(dialog.getByRole("button", { name: /Shared studio/ })).toHaveAttribute("aria-pressed", "true");
  state.switchError = false;
  await dialog.getByRole("button", { name: /Personal account/ }).click();
  await expect.poll(() => state.active).toBe(7);
});

test("restricted login reaches the access gate without a chooser", async ({ page }) => {
  const state = await fixture(page);
  state.restricted = true;
  await signIn(page);
  await expect(page.getByRole("heading", { name: "Could not load your account" })).toBeVisible();
  await expect(page.getByRole("dialog")).toHaveCount(0);
});

test("unavailable personal setup preserves shared access with an explicit warning", async ({ page }) => {
  const state = await fixture(page);
  state.unavailable = true;
  await signIn(page);
  await expect(page.getByRole("dialog", { name: "Choose your organization" })).toBeVisible();
  await page.getByRole("button", { name: "Continue with current organization" }).click();
  await expect(page.getByRole("alert")).toContainText("Personal account setup is unavailable");
  expect(state.switches).toEqual([]);
  state.unavailable = false;
  await page.getByRole("button", { name: "Retry account setup" }).click();
  await expect(page.getByRole("alert")).toHaveCount(0);
  await expect.poll(() => state.bootstrap).toBe(2);
});

test("restored shared sessions repair personal provisioning", async ({ page }) => {
  const state = await fixture(page, true, true);
  await page.goto("/");
  await expect.poll(() => state.bootstrap).toBe(1);
  await expect(page.getByRole("dialog")).toHaveCount(0);
  expect(state.switches).toEqual([]);
});

test("empty restored sessions show recoverable setup, never forced creation", async ({ page }) => {
  const state = await fixture(page, false, true);
  state.empty = true;
  state.unavailable = true;
  await page.goto("/");
  await expect(page.getByRole("heading", { name: "Setting up your personal account" })).toBeVisible();
  expect(new URL(page.url()).pathname).toBe("/");
});

for (const restored of [false, true]) {
  test(`excluded zero-org ${restored ? "restored" : "new"} session shows one actionable access screen`, async ({ page }) => {
    const state = await fixture(page, false, restored);
    state.excluded = true;
    state.empty = true;
    if (restored) await page.goto("/");
    else await signIn(page);
    const heading = page.getByRole("heading", { name: "Organization access unavailable" });
    await expect(heading).toBeVisible();
    await expect(page.locator("main:visible")).toHaveCount(1);
    await expect(page.getByRole("heading", { name: "Setting up your personal account" })).toHaveCount(0);
    await expect(page.getByRole("button", { name: "Retry account setup", exact: true })).toBeEnabled();
    await page.reload();
    await expect(heading).toBeVisible();
    await expect(page.locator("main:visible")).toHaveCount(1);
    await expect(page.getByRole("button", { name: "Retry account setup", exact: true })).toBeEnabled();
    await mkdir("../todos/screenshots/onboarding", { recursive: true });
    await page.screenshot({ path: `../todos/screenshots/onboarding/excluded-${restored ? "restored" : "new"}.png`, fullPage: true });
  });
}

test("a stalled organization read releases setup retry and a retry repairs the session", async ({ page }) => {
  const state = await fixture(page, false, true);
  state.empty = true;
  state.unavailable = true;
  let reads = 0;
  let stalled = true;
  await page.route("**/v1/me/organizations", async (route) => {
    reads += 1;
    if (reads > 1 && stalled) {
      await new Promise<void>((resolve) => setTimeout(resolve, 12_000));
      return route.fulfill({ json: { data: [] } }).catch(() => {});
    }
    return route.fallback();
  });
  await page.goto("/");
  const retry = page.getByRole("button", { name: "Retry account setup", exact: true });
  await expect(retry).toBeDisabled();
  await expect(retry).toBeEnabled({ timeout: 15_000 });
  await expect(page.getByRole("alert")).toBeVisible();
  await expect(page.locator("main:visible")).toHaveCount(1);
  await mkdir("../todos/screenshots/onboarding", { recursive: true });
  await page.screenshot({ path: "../todos/screenshots/onboarding/stalled-read-retry.png", fullPage: true });
  stalled = false;
  state.empty = false;
  state.unavailable = false;
  await retry.click();
  await expect(page.getByRole("heading", { name: "Setting up your personal account" })).toHaveCount(0);
  await expect(page.getByRole("alert")).toHaveCount(0);
});

for (const method of ["password", "code", "oidc"] as const) {
  test(`zero-org ${method} login completes when provisioning is unavailable`, async ({ page }) => {
    const state = await fixture(page, false);
    state.empty = true;
    state.unavailable = true;
    if (method === "oidc") {
      await openOidcCallback(page, "/");
    } else await signIn(page, method === "code");
    await expect(page.getByRole("heading", { name: "Setting up your personal account" })).toBeVisible();
    await expect(page.getByRole("alert")).toContainText("Personal account setup is unavailable");
    expect(await page.evaluate(() => JSON.parse(localStorage.getItem("auth-storage") ?? "{}").state?.isAuthenticated)).toBe(true);
    expect(new URL(page.url()).pathname).toBe("/");
    await expect(page.getByRole("dialog")).toHaveCount(0);
  });
}

test("invitation return is preserved and does not open the chooser", async ({ page }) => {
  await fixture(page);
  await signIn(page, false, "/invites/synthetic-invite");
  await expect(page).toHaveURL(/\/invites\/synthetic-invite/);
  await expect(page.getByRole("dialog")).toHaveCount(0);
});

test("OIDC callback waits before publishing the authenticated session", async ({ page }) => {
  const state = await fixture(page);
  state.pending = 1;
  await openOidcCallback(page, "/");
  await expect.poll(() => state.bootstrap).toBe(1);
  expect(await page.evaluate(() => JSON.parse(localStorage.getItem("auth-storage") ?? "{}").state?.isAuthenticated)).not.toBe(true);
  await expect(page.getByRole("dialog", { name: "Choose your organization" })).toBeVisible();
  expect(state.bootstrap).toBe(2);
});

test("excluded platform operators retain platform paths without forced setup", async ({ page }) => {
  const state = await fixture(page, false, true);
  state.excluded = true;
  state.empty = true;
  await page.goto("/admin/platform");
  await expect.poll(() => state.bootstrap).toBe(1);
  expect(new URL(page.url()).pathname).toBe("/admin/platform");
  await expect(page.getByRole("heading", { name: "Setting up your personal account" })).toHaveCount(0);
  await expect(page.getByRole("dialog")).toHaveCount(0);
});

test("restored repair pins the implicit shared default before personal creation", async ({ page }) => {
  const state = await fixture(page, true, true);
  state.personalExists = false;
  await page.goto("/");
  await expect.poll(() => state.bootstrap).toBe(1);
  await expect(page.getByTestId("org-switcher-trigger")).toHaveAccessibleName(/Current organization: Shared studio/);
  expect(state.switches).toEqual([9]);
  expect(state.active).toBe(9);
  expect(state.documents).toBe(1);
});

test("server active drift during repair restores shared scope and reloads mounted state", async ({ page }) => {
  const state = await fixture(page, true, true);
  state.personalExists = false;
  state.forceDrift = true;
  await page.goto("/");
  await expect.poll(() => state.documents).toBe(2);
  await expect(page.getByTestId("org-switcher-trigger")).toHaveAccessibleName(/Current organization: Shared studio/);
  expect(state.switches).toEqual([9, 9]);
  expect(state.active).toBe(9);
});

for (const method of ["password", "code", "oidc"] as const) {
  test(`zero-org invitee can sign in with ${method} and accept while provisioning is unavailable`, async ({ page }) => {
    const state = await fixture(page);
    state.empty = true;
    state.personalExists = false;
    state.unavailable = true;
    if (method === "oidc") {
      await openOidcCallback(page, "/invites/synthetic-invite");
    } else await signIn(page, method === "code", "/invites/synthetic-invite");
    await expect(page).toHaveURL(/\/invites\/synthetic-invite/);
    await expect(page.getByRole("alert")).toContainText("Personal account setup is unavailable");
    await page.getByRole("button", { name: "Accept invitation" }).click();
    await expect(page.getByRole("heading", { name: "Invitation accepted for Shared studio" })).toBeVisible();
    expect(state.accepted).toBe(true);
    await expect(page.getByRole("dialog")).toHaveCount(0);
  });
}

test("token refresh restarts restored repair and ignores a late old-token 401", async ({ page }) => {
  const state = await fixture(page, true, true);
  state.holdBootstrap = true;
  await page.goto("/");
  await expect.poll(() => Boolean(state.releaseBootstrap)).toBe(true);
  await page.evaluate(async () => {
    const modulePath = "/src/stores/auth-store.ts";
    const { useAuth } = await import(modulePath);
    await useAuth.getState().refreshAccessToken();
  });
  await expect.poll(() => state.bootstrapTokens.some((token) => token.endsWith(".refreshed"))).toBe(true);
  state.releaseBootstrap?.();
  await expect(page.getByTestId("org-switcher-trigger")).toHaveAccessibleName(/Current organization: Shared studio/);
  await expect(page.getByRole("alert")).toHaveCount(0);
  expect(state.bootstrapTokens.filter((token) => token.endsWith(".synthetic"))).toHaveLength(1);
});
