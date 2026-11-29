import { test, expect, type Page } from "@playwright/test";
import { mkdir } from "node:fs/promises";

async function configure(page: Page, password: boolean, emailCode: boolean, signup: boolean, providers: string[]) {
  await page.route("**/*", async (route) => {
    const url = new URL(route.request().url());
    if (url.origin !== "http://127.0.0.1:3147") return route.abort();
    if (url.pathname === "/v1/auth-config") return route.fulfill({ json: {
      auth_mode: "oauth", auth_url: "http://127.0.0.1:3147/identity",
      auth_realm: "test", auth_client_id: "test", login_methods: providers,
      oauth_redirect_uri: "http://127.0.0.1:3147/auth/callback",
    } });
    if (url.pathname === "/auth/signin-methods") return route.fulfill({ json: {
      password, email_code: emailCode, self_signup: signup,
    } });
    if (url.pathname.startsWith("/v1/") || url.pathname.startsWith("/auth/")) return route.fulfill({ status: 404, json: {} });
    return route.continue();
  });
}

for (const preference of ["dark", "system"]) {
  test(`homepage stays light with ${preference} preference`, async ({ page }) => {
    await page.emulateMedia({ colorScheme: "dark" });
    await page.addInitScript((theme) => localStorage.setItem("theme", theme), preference);
    await configure(page, true, true, true, []);
    await page.goto("/");
    const card = page.locator("section.bg-card");
    await expect(page.getByLabel("Email", { exact: true })).toBeVisible();
    await expect(page.locator("html")).toHaveClass("light");
    await expect(card).toHaveCSS("background-color", "rgb(255, 255, 255)");
    await expect(card).toHaveCSS("color", "rgb(0, 0, 0)");
    await mkdir("../todos/screenshots/login", { recursive: true });
    await page.screenshot({ path: `../todos/screenshots/login/homepage-light-${preference}-signin.png`, fullPage: true });
    await page.getByRole("button", { name: "Create an account" }).click();
    await expect(page.getByLabel("Full name")).toBeVisible();
    await expect(card).toHaveCSS("background-color", "rgb(255, 255, 255)");
    await page.screenshot({ path: `../todos/screenshots/login/homepage-light-${preference}-signup.png`, fullPage: true });
    await page.setViewportSize({ width: 390, height: 844 });
    await page.screenshot({ path: `../todos/screenshots/login/homepage-light-${preference}-mobile.png`, fullPage: true });
    expect(await page.evaluate(() => localStorage.getItem("theme"))).toBe(preference);
    await page.goto("/login");
    await expect(page.getByLabel("Email", { exact: true })).toBeVisible();
    await expect(page.locator("html")).toHaveClass("dark");
    expect(await page.evaluate(() => localStorage.getItem("theme"))).toBe(preference);
    await page.goto("/");
    await expect(page.locator("html")).toHaveClass("light");
    await expect(page.locator("section.bg-card")).toHaveCSS("background-color", "rgb(255, 255, 255)");
  });
}

for (const pathname of ["/", "/login"]) {
  for (const [name, password, code, signup, providers] of [
    ["all", true, true, true, ["google", "microsoft"]],
    ["password", true, false, false, []],
    ["code", false, true, false, []],
    ["providers", false, false, false, ["google"]],
    ["disabled", false, false, true, []],
  ] as const) {
    test(`${pathname} ${name} flags`, async ({ page }) => {
      await configure(page, password, code, signup, [...providers]);
      await page.goto(pathname);
      await expect(page.getByRole("heading", { name: "Welcome to Tokamak" })).toBeVisible();
      await expect(page.locator('[aria-busy="true"]')).toHaveCount(0);
      await expect(page.getByLabel("Email", { exact: true })).toHaveCount(password || code ? 1 : 0);
      await expect(page.getByLabel("Password", { exact: true })).toHaveCount(password ? 1 : 0);
      await expect(page.getByRole("button", { name: "Email me a sign-in code" })).toHaveCount(code ? 1 : 0);
      await expect(page.getByRole("button", { name: "Continue with Google" })).toHaveCount([...providers].some(provider => provider === "google") ? 1 : 0);
      await expect(page.getByRole("button", { name: "Continue with Microsoft" })).toHaveCount([...providers].some(provider => provider === "microsoft") ? 1 : 0);
      await expect(page.getByRole("button", { name: "Create an account" })).toHaveCount(password && signup ? 1 : 0);
      if (name === "disabled") await expect(page.getByRole("status")).toContainText("Sign-in is currently unavailable");
      await mkdir("../todos/screenshots/login", { recursive: true });
      await page.screenshot({ path: `../todos/screenshots/login/${pathname === "/" ? "homepage" : "login"}-${name}.png`, fullPage: true });
    });
  }

  test(`${pathname} password and code requests`, async ({ page }) => {
    await configure(page, true, true, true, []);
    await page.route("**/auth/password/login", route => route.fulfill({ status: 401, json: { code: "invalid_credentials", error: "Incorrect email or password." } }));
    await page.route("**/auth/email-code/start", route => route.fulfill({ status: 202, json: { challenge_id: "test-challenge", expires_in: 600 } }));
    await page.goto(pathname);
    await page.getByLabel("Email", { exact: true }).fill("tester@example.invalid");
    await page.getByLabel("Password", { exact: true }).fill("test-password");
    const passwordRequest = page.waitForRequest("**/auth/password/login");
    await page.getByRole("button", { name: "Sign in", exact: true }).click();
    expect((await passwordRequest).postDataJSON()).toEqual({ email: "tester@example.invalid", password: "test-password" });
    await expect(page.getByRole("alert")).toContainText("Incorrect email or password.");
    await page.getByRole("button", { name: "Email me a sign-in code" }).click();
    await expect(page.getByLabel("Sign-in code")).toBeVisible();
    await page.route("**/auth/email-code/verify", route => route.fulfill({ status: 401, json: { code: "invalid_code", error: "That code is wrong or has expired." } }));
    await page.getByLabel("Sign-in code").fill("123456");
    const codeRequest = page.waitForRequest("**/auth/email-code/verify");
    await page.getByRole("button", { name: "Sign in", exact: true }).click();
    expect((await codeRequest).postDataJSON()).toEqual({ challenge_id: "test-challenge", code: "123456" });
    await expect(page.getByRole("alert")).toContainText("That code is wrong");
  });

  test(`${pathname} mobile layout`, async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    await configure(page, true, true, true, ["google"]);
    await page.goto(pathname);
    await expect(page.getByLabel("Password", { exact: true })).toBeVisible();
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
    await page.screenshot({ path: `../todos/screenshots/login/${pathname === "/" ? "homepage" : "login"}-mobile.png`, fullPage: true });
  });
}

test("homepage dialog preserves accessible fields", async ({ page }) => {
  await configure(page, true, true, true, []);
  await page.goto("/?modal=login");
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("Email", { exact: true }).fill("modal@example.invalid");
  await expect(dialog.getByLabel("Email", { exact: true })).toHaveValue("modal@example.invalid");
  await expect(dialog.getByLabel("Password", { exact: true })).toBeVisible();
});

for (const provider of ["google", "microsoft"]) {
  test(`${provider} starts PKCE with the selected provider`, async ({ page }) => {
    await configure(page, true, true, false, [provider]);
    await page.route("**/identity/**", route => route.fulfill({ body: "Synthetic identity provider" }));
    await page.goto("/login");
    await page.getByRole("button", { name: provider === "google" ? "Continue with Google" : "Continue with Microsoft" }).click();
    await page.waitForURL("**/identity/**");
    const destination = new URL(page.url());
    expect(destination.searchParams.get("kc_idp_hint")).toBe(provider);
    expect(destination.searchParams.get("code_challenge_method")).toBe("S256");
    expect(destination.searchParams.get("code_challenge")).toBeTruthy();
  });
}
