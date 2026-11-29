// Route sweep: open every route of both front ends as a signed-in user, save a
// full-page screenshot per route, and record what HTTP status alone cannot
// show — console errors, failed requests, and permission banners in the page
// text.
//
//   SESSION_TOKEN=<jwt> pnpm --filter @tokamak/qa sweep
//
// Seed a SESSION token, not an inference API key. The SPA gates org-scoped
// pages (billing, org settings) on /v1/me/permissions, and for an API-key
// principal that map carries no organization scopes, so those pages render a
// "you cannot view" banner while the API itself would have answered 200. A
// sweep seeded with a key looks clean by status and is wrong by content; this
// script flags such pages as BANNER so the mistake is visible in the summary.
// A platform admin can mint a session for any user with
// POST /v1/admin/users/impersonate.
import { chromium } from '@playwright/test';
import fs from 'node:fs';
import path from 'node:path';

const SESSION = process.env.SESSION_TOKEN || '';
const KEY = process.env.E2E_API_KEY || '';
if (!SESSION && !KEY) {
  console.error('set SESSION_TOKEN (preferred) or E2E_API_KEY');
  process.exit(2);
}
const WEB = process.env.WEB_URL || 'https://dev.example.com';
const ADMIN = process.env.ADMIN_URL || 'https://admin-dev.example.com';
const OUT = process.env.OUT_DIR || path.resolve('sweep-out');
// What the SPA stores under auth-storage. The user block is display-only; the
// token is what every request carries.
const USER = {
  id: process.env.E2E_USER_ID || '0',
  name: process.env.E2E_USER_NAME || 'QA sweep',
  email: process.env.E2E_USER_EMAIL || 'qa@example.com',
  pro: true,
};
fs.mkdirSync(OUT, { recursive: true });

// Kept by hand: mirror tokamak-web/src/routes (TanStack file routes) and
// tokamak-admin/src/routes when a page is added, or the sweep silently skips it.
const WEB_ROUTES = [
  '/', '/login', '/cli', '/profile', '/leaderboard', '/analytics',
  '/organization-usage', '/organizations/create', '/design-system',
  '/account', '/account/api-keys', '/account/preferences', '/account/sessions',
  '/settings', '/settings/api-keys', '/settings/billing', '/settings/usage', '/settings/economics',
  '/settings/activity', '/settings/preferences', '/settings/privacy', '/settings/sessions',
  '/dashboard', '/dashboard/api-keys', '/dashboard/usage',
  '/usage', '/usage/cost', '/usage/models', '/usage/users', '/usage/limits', '/usage/leaderboard',
  '/admin', '/admin/organization', '/admin/organization/overview', '/admin/organization/general',
  '/admin/organization/members', '/admin/organization/teams', '/admin/organization/api-keys',
  '/admin/organization/limits', '/admin/organization/usage', '/admin/organization/analytics',
  '/admin/organization/activity', '/admin/organization/access-control', '/admin/organization/settings',
];
const ADMIN_ROUTES = [
  '/', '/organizations', '/people', '/invites', '/access-control', '/feature-flags',
  '/settings', '/usage', '/usage-limits',
  '/models', '/models/new', '/models/discovery', '/models/catalogs', '/models/pricing', '/models/providers',
  '/models/provider-models',
];

const session = {
  state: {
    user: USER,
    isAuthenticated: true, accessToken: SESSION || KEY, refreshToken: null,
    isImpersonating: false, originalAdmin: null,
  },
  version: 0,
};

const results = [];

async function sweep(label, origin, routes) {
  const browser = await chromium.launch();
  const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 }, ignoreHTTPSErrors: false });
  await ctx.addInitScript(s => window.localStorage.setItem('auth-storage', JSON.stringify(s)), session);
  const page = await ctx.newPage();

  for (const route of routes) {
    const consoleErrors = [];
    const netFails = [];
    const onC = m => { if (m.type() === 'error') consoleErrors.push(m.text().slice(0, 220)); };
    // Path only — a query string can carry a token or a key id, and this file is shared.
    const onR = r => { const s = r.status(); if (s >= 400) netFails.push(`${s} ${r.request().method()} ${r.url().replace(/^https?:\/\/[^/]+/, '').replace(/\?.*$/, '')}`.slice(0, 200)); };
    page.on('console', onC); page.on('response', onR);

    const rec = { app: label, route, status: null, finalUrl: null, consoleErrors, netFails, error: null, shot: null };
    try {
      const resp = await page.goto(origin + route, { waitUntil: 'domcontentloaded', timeout: 45000 });
      rec.status = resp ? resp.status() : null;
      await page.waitForTimeout(3500);
      rec.finalUrl = page.url().replace(origin, '') || '/';
      const name = `${label}${route === '/' ? '_root' : route.replace(/\//g, '_')}.png`;
      const file = path.join(OUT, name);
      await page.screenshot({ path: file, fullPage: true });
      rec.shot = name;
      // Scan the WHOLE body: a banner below the fold is still a banner.
      const body = await page.locator('body').innerText().catch(() => '');
      if (/something went wrong|unexpected error|failed to load|404|not found/i.test(body)) {
        rec.pageText = body.replace(/\s+/g, ' ').slice(0, 300);
      }
      const bannerHit = /cannot view|needs the [a-z.]+ permission|not authorized|access denied|forbidden|don't have permission|do not have permission/i.exec(body);
      if (bannerHit) rec.banner = body.slice(Math.max(0, bannerHit.index - 60), bannerHit.index + 160).replace(/\s+/g, ' ');
    } catch (e) {
      rec.error = String(e).slice(0, 250);
    }
    page.off('console', onC); page.off('response', onR);
    results.push(rec);
    const flag = rec.error ? 'ERR' : rec.banner ? 'BANNER' : (rec.finalUrl === '/login' && route !== '/login') ? 'AUTH' : (netFails.length || consoleErrors.length) ? 'warn' : 'ok';
    rec.flag = flag;
    console.log(`[${label}] ${route.padEnd(42)} http=${String(rec.status).padEnd(4)} final=${String(rec.finalUrl).padEnd(30)} ${flag} net=${netFails.length} con=${consoleErrors.length}`);
    // A session token is short-lived. Three routes in a row bouncing to /login
    // means it expired mid-sweep; the rest would be forty identical AUTH rows.
    authStreak = flag === 'AUTH' ? authStreak + 1 : 0;
    if (authStreak >= 3) {
      console.log(`[${label}] session appears to have expired (3 consecutive redirects to /login); stopping this sweep — mint a fresh SESSION_TOKEN and rerun`);
      results.push({ app: label, route: '*', flag: 'SESSION_EXPIRED', error: 'session expired mid-sweep' });
      break;
    }
  }
  await browser.close();
}
let authStreak = 0;

// Whatever happens mid-run, what was collected is written: a crash on route
// 30 must not discard the 29 screenshots and records before it.
try {
  await sweep('web', WEB, WEB_ROUTES);
  try { await sweep('admin', ADMIN, ADMIN_ROUTES); } catch (e) { console.log('admin sweep failed:', String(e).slice(0, 200)); }
} finally {
  fs.writeFileSync(path.join(OUT, 'results.json'), JSON.stringify(results, null, 2));
  console.log('\nDONE. screenshots + results.json in', OUT);
}
// The sweep is a report, so it exits 0 by default; SWEEP_STRICT=1 makes a
// flagged route (ERR, BANNER, AUTH, SESSION_EXPIRED) a non-zero exit for CI.
const flagged = results.filter(r => ['ERR', 'BANNER', 'AUTH', 'SESSION_EXPIRED'].includes(r.flag));
if (process.env.SWEEP_STRICT && flagged.length) {
  console.error(`${flagged.length} flagged route(s):`, flagged.map(r => `${r.app}${r.route}=${r.flag}`).join(' '));
  process.exit(1);
}
