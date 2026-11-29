// Flow: login (qa/flows/01-login.md)
import { test, expect } from '@playwright/test';
import {
  API_URL,
  BASE_URL,
  authFile,
  idpReachable,
  loadState,
  loginWithPassword,
  passwordCredentials,
  watchServerErrors,
} from './fixtures';

test.describe('Login', () => {
  test('an unauthenticated visitor is sent to the sign-in page', async ({ page }) => {
    const state = loadState();
    test.skip(state.deploymentAuth === 'preview_local', 'a preview stack signs every visitor in by itself (scenario 3 covers it)');
    // An organization page behind a permission guard. The old Overview
    // bookmark is not one: it now forwards to Home, which is public and shows
    // a visitor the landing page.
    await page.goto('/admin/organization/settings');
    // The guard carries the requested page as `?redirect=`, so signing in
    // returns the visitor to it rather than to Home.
    await expect(page).toHaveURL(/\/login\?redirect=%2Fadmin%2Forganization%2Fsettings$/);
    await expect(page.getByRole('button', { name: /continue with google/i })).toBeVisible();
    // Nothing from the console leaks to a visitor.
    await expect(page.getByRole('link', { name: 'Members' })).toHaveCount(0);
  });

  test('the sign-in button hands off to the identity provider', async ({ page }) => {
    const state = loadState();
    test.skip(state.deploymentAuth === 'preview_local', 'a preview stack has no identity provider');
    const cfg = (await (await fetch(`${API_URL}/v1/auth-config`)).json()) as { auth_url: string };
    const idp = new URL(cfg.auth_url).host;
    // Only the request matters: from a sandbox the provider is unreachable and
    // the navigation itself would time out, so the hand-off is observed as
    // the browser asking for the provider, not as the provider answering.
    const handoff = page.waitForRequest((req) => new URL(req.url()).host === idp, { timeout: 30_000 });
    // The page first draws the Google button alone and adds the password form
    // once both auth reads answer, so the check waits for them: before that,
    // "no password field" would hold whatever the app goes on to render.
    const apiPath = (suffix: string) => (res: { url(): string }) => new URL(res.url()).pathname.endsWith(suffix);
    const configRead = page.waitForResponse(apiPath('/v1/auth-config'));
    const methodsRead = page.waitForResponse(apiPath('/auth/signin-methods'));
    await page.goto('/login');
    await Promise.all([configRead, methodsRead]);
    await page.waitForLoadState('networkidle').catch(() => {});
    // The app shows a credential form of its own only when the auth service
    // advertises the password method. Judged here, on the app: once the
    // hand-off lands, the page is the provider's, and where the provider is
    // reachable its own sign-in page has password fields.
    const methods = await fetch(`${API_URL}/auth/signin-methods`).then((r) => (r.ok ? r.json() : {})).catch(() => ({}));
    if ((methods as { password?: boolean }).password !== true) {
      await expect(page.getByRole('button', { name: /continue with google/i })).toBeVisible();
      await expect(page.locator('input[type="password"]')).toHaveCount(0);
    }
    await page.getByRole('button', { name: /continue with google/i }).click();
    const req = await handoff;
    const target = new URL(req.url());
    expect(target.pathname, 'the SPA asks Keycloak for an authorization code').toContain('/protocol/openid-connect/auth');
    expect(target.searchParams.get('response_type')).toBe('code');
    expect(target.searchParams.get('code_challenge_method'), 'PKCE is used').toBe('S256');
  });

  test('a preview stack signs the visitor in by itself', async ({ page }) => {
    const state = loadState();
    test.skip(state.deploymentAuth !== 'preview_local', 'this deployment authenticates through an identity provider');
    const net = watchServerErrors(page);
    await page.goto('/account');
    // A fresh browser completes the post-login organization chooser before
    // the modal releases the workspace navigation to accessibility queries.
    await page.getByRole('button', { name: /^(Continue with current organization|Get started)$/ }).click();
    // Signed in: the workspace shell is up with its nav groups, and the
    // browser is anywhere but /login. Where it lands is the dispatcher's
    // business (an owner's "/" goes to the console), so only the sign-in is
    // asserted and the landing URL is recorded.
    await expect(page.getByRole('link', { name: 'Home', exact: true }).first()).toBeVisible();
    await expect(page).not.toHaveURL(/\/login/);
    await page.waitForLoadState('networkidle').catch(() => {});
    expect(await net.settle(), 'server errors while bootstrapping the preview session').toEqual([]);
    test.info().annotations.push({ type: 'landed', description: new URL(page.url()).pathname });
  });

  test('a signed-in owner lands on Home', async ({ browser }) => {
    const state = loadState();
    const context = await browser.newContext({ storageState: authFile('owner') });
    const page = await context.newPage();
    const net = watchServerErrors(page);
    await page.goto('/');
    await expect(page).toHaveURL(new URL('/', BASE_URL).href);
    await expect(page.getByRole('heading', { level: 1, name: /^Good (morning|afternoon|evening)/ })).toBeVisible();
    expect(await net.settle(), 'server errors on the overview').toEqual([]);
    await context.close();
    test.info().annotations.push({ type: 'auth', description: state.mode });
  });

  test('signed in, the account surface renders', async ({ browser }) => {
    const context = await browser.newContext({ storageState: authFile('owner') });
    const page = await context.newPage();
    const net = watchServerErrors(page);
    await page.goto('/account');
    await expect(page).toHaveURL(/\/account\/?$/);
    await expect(page.getByRole('heading', { name: 'Profile' })).toBeVisible();
    expect(await net.settle(), 'server errors on /account').toEqual([]);
    await context.close();
  });

  test('the SSO form signs a real user in', async ({ page }) => {
    const state = loadState();
    const creds = passwordCredentials('owner');
    test.skip(!creds, 'no E2E_USER_EMAIL / E2E_USER_PASSWORD for this deployment');
    test.skip(state.deploymentAuth === 'preview_local', 'a preview stack has no identity provider');
    const cfg = (await (await fetch(`${API_URL}/v1/auth-config`)).json()) as { auth_url: string; auth_realm: string };
    test.skip(!(await idpReachable(cfg.auth_url, cfg.auth_realm)), `the identity provider ${cfg.auth_url} is not reachable from here`);
    await loginWithPassword(page, creds!.email, creds!.password);
    await expect(page).not.toHaveURL(/\/login/);
  });

  test('a wrong password is refused', async ({ page }) => {
    const state = loadState();
    const creds = passwordCredentials('owner');
    test.skip(!creds, 'no E2E_USER_EMAIL / E2E_USER_PASSWORD for this deployment');
    test.skip(state.deploymentAuth === 'preview_local', 'a preview stack has no identity provider');
    const cfg = (await (await fetch(`${API_URL}/v1/auth-config`)).json()) as { auth_url: string; auth_realm: string };
    test.skip(!(await idpReachable(cfg.auth_url, cfg.auth_realm)), `the identity provider ${cfg.auth_url} is not reachable from here`);
    await page.route(/\/protocol\/openid-connect\/auth(\?|$)/, async (route) => {
      const target = new URL(route.request().url());
      target.searchParams.delete('kc_idp_hint');
      target.searchParams.delete('prompt');
      await route.continue({ url: target.toString() });
    });
    await page.goto('/login');
    await page.getByRole('button', { name: /continue with google/i }).click();
    const user = page.locator('#username, input[name="username"], input[name="email"]').first();
    await user.waitFor({ timeout: 30_000 });
    await user.fill(creds!.email);
    await page.locator('#password, input[name="password"]').first().fill('definitely-not-' + creds!.password);
    await page.locator('#kc-login, button[type="submit"]').first().click();
    // Still on the credential form, with an error; never back on the app.
    await expect(page.locator('#password, input[name="password"]').first()).toBeVisible();
    expect(page.url().startsWith(BASE_URL)).toBeFalsy();
  });
  test.describe("Tokamak's email and password form", () => {
    // The auth service owns the Tokamak-served methods; the sign-in page
    // reads them from it, and so does this check.
    async function passwordAdvertised(): Promise<boolean> {
      const res = await fetch(`${API_URL}/auth/signin-methods`);
      if (!res.ok) return false;
      return ((await res.json()) as { password?: boolean }).password === true;
    }

    test('signs a real user in', async ({ page }) => {
      const creds = passwordCredentials('owner');
      test.skip(!creds, 'no E2E_USER_EMAIL / E2E_USER_PASSWORD for this deployment');
      test.skip(loadState().deploymentAuth === 'preview_local', 'a preview stack has no identity provider');
      test.skip(!(await passwordAdvertised()), 'this deployment does not advertise the password form');
      await page.goto('/login');
      const dialog = page.getByRole('dialog');
      await dialog.locator('#login-email').fill(creds!.email);
      await dialog.locator('#login-password').fill(creds!.password);
      const posted = page.waitForRequest((req) => req.method() === 'POST' && req.url().endsWith('/auth/password/login'));
      await dialog.getByRole('button', { name: 'Sign in', exact: true }).click();
      expect(new URL((await posted).url()).origin, 'the password goes to the app API, never the IdP').toBe(new URL(API_URL).origin);
      await expect(page).not.toHaveURL(/\/login/, { timeout: 30_000 });
      expect(page.url().startsWith(BASE_URL)).toBeTruthy();
    });

    test('refuses a wrong password', async ({ page }) => {
      const creds = passwordCredentials('owner');
      test.skip(!creds, 'no E2E_USER_EMAIL / E2E_USER_PASSWORD for this deployment');
      test.skip(loadState().deploymentAuth === 'preview_local', 'a preview stack has no identity provider');
      test.skip(!(await passwordAdvertised()), 'this deployment does not advertise the password form');
      await page.goto('/login');
      const dialog = page.getByRole('dialog');
      await dialog.locator('#login-email').fill(creds!.email);
      await dialog.locator('#login-password').fill('definitely-not-' + creds!.password);
      const answered = page.waitForResponse((res) => res.url().endsWith('/auth/password/login'));
      await dialog.getByRole('button', { name: 'Sign in', exact: true }).click();
      const res = await answered;
      expect(res.status()).toBe(401);
      expect(((await res.json()) as { code?: string }).code).toBe('invalid_credentials');
      await expect(dialog.getByText('Incorrect email or password.')).toBeVisible();
    });
  });
});
