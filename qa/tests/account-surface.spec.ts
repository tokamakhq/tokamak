// Flow: account surface (qa/flows/05-account-surface.md)
import { test, expect, type BrowserContext, type Page } from '@playwright/test';
import { authFile, loadState, watchServerErrors } from './fixtures';

// The Account area holds the person's own pages. Budgets & limits is the
// member's view of the organization's limits (rail: Organization); it stays
// here because every signed-in person has it.
const PAGES: { name: string; path: string; heading?: string }[] = [
  { name: 'Profile', path: '/account', heading: 'Profile' },
  { name: 'Preferences', path: '/account/preferences' },
  { name: 'Budgets & limits', path: '/settings/usage', heading: 'Your budgets' },
  { name: 'Sessions placeholder', path: '/account/sessions' },
];

// Old personal addresses land on their Account page; the API keys query and
// hash ride along so #create-key and #agent-<id> still open their dialog.
const LEGACY: [from: string, to: RegExp][] = [
  ['/settings', /\/account\/?$/],
  ['/settings/preferences', /\/account\/preferences$/],
  ['/settings/privacy', /\/account\/preferences$/],
  ['/settings/sessions', /\/account\/sessions$/],
  ['/profile', /\/account\/?$/],
  ['/settings/api-keys?status=revoked#create-key', /\/account\/api-keys\?status=revoked#create-key$/],
];

test.describe('Account surface', () => {
  let context: BrowserContext;
  let page: Page;

  test.beforeEach(async ({ browser }) => {
    context = await browser.newContext({ storageState: authFile('owner') });
    page = await context.newPage();
  });
  test.afterEach(async () => {
    await context.close();
  });

  for (const p of PAGES) {
    test(`${p.name} renders without server errors`, async () => {
      const net = watchServerErrors(page);
      await page.goto(p.path);
      await expect(page, `${p.name} stays on its own path`).toHaveURL(new RegExp(p.path.replace(/\//g, '\\/') + '\\/?(\\?|$)'));
      const heading = p.heading ? page.getByRole('heading', { name: p.heading }) : page.getByRole('heading');
      await expect(heading.first()).toBeVisible();
      await page.waitForLoadState('networkidle').catch(() => {});
      expect(await net.settle(), `server errors while loading ${p.name}`).toEqual([]);
    });
  }

  for (const [from, to] of LEGACY) {
    test(`${from} redirects to the Account area`, async () => {
      await page.goto(from);
      await expect(page).toHaveURL(to);
    });
  }

  test('an owner manages caller-owned API keys in the personal surface', async () => {
    const net = watchServerErrors(page);
    await page.goto('/account/api-keys');
    await expect(page).toHaveURL(/\/account\/api-keys/);
    await expect(page.getByRole('heading', { name: 'Your API keys' }).first()).toBeVisible();
    await expect(page.getByRole('button', { name: 'Create API key', exact: true })).toBeVisible();
    await page.waitForLoadState('networkidle').catch(() => {});
    expect(await net.settle(), 'server errors while loading API keys').toEqual([]);
  });

  test('a member keeps the personal API keys page', async ({ browser }) => {
    const state = loadState();
    test.skip(!state.roles.includes('member'), 'no member session on this deployment');
    const role = state.personas.member?.orgRole.toLowerCase();
    test.skip(role === 'owner' || role === 'admin', `the "member" login is a ${role}; the in-place case needs a plain member`);
    const ctx = await browser.newContext({ storageState: authFile('member') });
    const p = await ctx.newPage();
    const net = watchServerErrors(p);
    await p.goto('/account/api-keys');
    await expect(p).toHaveURL(/\/account\/api-keys/);
    await expect(p.getByRole('heading', { name: 'Your API keys' }).first()).toBeVisible();
    await p.waitForLoadState('networkidle').catch(() => {});
    expect(await net.settle(), 'server errors while loading the personal API keys').toEqual([]);
    await ctx.close();
  });
});
