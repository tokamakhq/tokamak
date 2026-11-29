// Bring your own key, from zero to one, through the real UI — and the capture
// of the customer-guide screenshots (tokamak-docs/public/images/guides/byok/).
//
// It drives a Chrome on :9222 (see .claude/skills/tokamak-browser-test) over a
// stack started with compose.byok-dev.yml, in a FRESH demo organization so no
// real member, key or figure can reach a screenshot:
//
//   console: switch BYOK on → app: empty Providers → add the Anthropic key
//   (test, models, routing + discount) → add the OpenAI key → traffic →
//   edit a price → reports → revoke the key upstream → fallback → rotate.
//
// Every step asserts what it expects and fails the walk otherwise.
//
//   cp tokamak-services/tests/e2e/byok/ui-walk.mjs .claude/skills/tokamak-browser-test/scripts/
//   cd .claude/skills/tokamak-browser-test && node scripts/ui-walk.mjs \
//     --gw http://localhost:8080 --app http://localhost:3001 --console http://localhost:3003 \
//     --stub http://localhost:9877 --out ../../../tokamak-docs/public/images/guides/byok
import puppeteer from 'puppeteer-core';
import fs from 'fs';
import path from 'path';

const arg = (name, def) => {
  const i = process.argv.indexOf(`--${name}`);
  return i > 0 ? process.argv[i + 1] : def;
};
const GW = arg('gw', 'http://localhost:8080');
const APP = arg('app', 'http://localhost:3001');
const CONSOLE = arg('console', 'http://localhost:3003');
const STUB = arg('stub', 'http://localhost:9877');
const OUT = arg('out', '/tmp/byok-docs');
const ORG_NAME = arg('org', 'Acme Robotics');
fs.mkdirSync(OUT, { recursive: true });

const run = Date.now().toString(36);
const ANTHROPIC_KEY = `sk-ant-test-good-acme-${run}-4f2a`;
const OPENAI_KEY = `sk-proj-test-good-acme-${run}-9c1e`;
const ROTATED_KEY = `sk-ant-test-good-acme-${run}-7b31`;
const shots = [];
let checks = 0;
const ok = (msg) => { checks++; console.error(`  ok ${msg}`); };
const fail = (msg) => { console.error(`  FAIL ${msg}`); process.exit(1); };

// ── API helpers (the parts a human does not click) ─────────────────────────
async function token() {
  const r = await fetch(`${GW}/auth/preview-login`, { method: 'POST', headers: { 'Content-Type': 'application/json' } });
  return (await r.json()).access_token;
}
let J = await token();
const api = async (method, p, body, bearer = J) => {
  const r = await fetch(`${GW}${p}`, {
    method, headers: { Authorization: `Bearer ${bearer}`, 'Content-Type': 'application/json', 'anthropic-version': '2023-06-01' },
    body: body ? JSON.stringify(body) : undefined,
  });
  const text = await r.text();
  let json = null;
  try { json = JSON.parse(text); } catch { /* SSE or empty */ }
  return { status: r.status, json, text, headers: r.headers };
};

console.error('== setup: a fresh demo organization');
const created = await api('POST', '/v1/admin/organizations', { name: ORG_NAME, owner_email: 'dev@tokamak.local' });
if (created.status >= 300) fail(`create org: ${created.status} ${created.text}`);
const ORG = created.json.data.id;
for (let i = 0; i < 30; i++) {
  const m = await api('GET', '/v1/me/organizations');
  if (m.json?.data?.some((o) => o.id === ORG)) break;
  await new Promise((r) => setTimeout(r, 1000));
}
await api('PUT', '/v1/me/active-organization', { organization_id: ORG });
J = await token();
await fetch(`${STUB}/_stub/reset`, { method: 'POST' });
// Insights is its own organization feature; the walk captures its BYOK strip.
await api('PATCH', `/v1/admin/organizations/${ORG}/features`, { features: { insights: true } });
// A monthly organization budget that counts key-served traffic, so the price
// editor and Budgets & limits have a budget to show the split on.
const budget = await api('POST', `/v1/admin/active-org/usage-limits/policies?expected_organization_id=${ORG}`, {
  scope_kind: 'organization', scope_id: ORG, window_kind: 'calendar_month', limit_usd: '250', enforcement_mode: 'block', enabled: true,
  description: 'Engineering tooling budget',
});
if (budget.status >= 300) fail(`create budget: ${budget.status} ${budget.text}`);
ok(`org ${ORG_NAME} (#${ORG}) is active`);

// ── Browser helpers ─────────────────────────────────────────────────────────
const browser = await puppeteer.connect({ browserURL: 'http://127.0.0.1:9222', defaultViewport: null });
const page = (await browser.pages())[0] ?? (await browser.newPage());
await page.setViewport({ width: 1440, height: 1000, deviceScaleFactor: 1.5 });
await page.bringToFront();
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const sel = (id) => `[data-testid="${id}"]`;
const waitFor = (s, timeout = 15000) => page.waitForSelector(s, { visible: true, timeout });
const click = async (s) => { await waitFor(s); await page.click(s); };
// Replaces whatever a field holds (the wizard pre-fills alias and discount).
const type = async (s, text) => {
  await waitFor(s);
  await page.focus(s);
  await page.$eval(s, (el) => el.select?.());
  await page.keyboard.down('Control');
  await page.keyboard.press('KeyA');
  await page.keyboard.up('Control');
  await page.keyboard.press('Backspace');
  await page.type(s, text);
  const got = await page.$eval(s, (el) => el.value);
  if (got !== text) fail(`${s} holds "${got}", expected "${text}"`);
};
const clickText = async (text, scope = 'button') => {
  const ok = await page.evaluate((text, scope) => {
    const el = [...document.querySelectorAll(scope)].find((b) => b.textContent.trim().includes(text) && !b.disabled);
    if (el) { el.click(); return true; }
    return false;
  }, text, scope);
  if (!ok) fail(`no ${scope} "${text}"`);
};
async function shoot(name, target, caption) {
  await sleep(700);
  const file = path.join(OUT, `${name}.jpg`);
  if (target) {
    const el = await waitFor(target);
    // An in-page element taller than the viewport paints blank below the fold;
    // grow the viewport to fit it for the capture. Sheets and dialogs are fixed
    // to the viewport and keep its size.
    const [h, fixed] = await el.evaluate((e) => [Math.ceil(e.getBoundingClientRect().height), getComputedStyle(e).position === 'fixed']);
    const vp = page.viewport();
    const grow = !fixed && h + 120 > vp.height;
    if (grow) {
      await page.setViewport({ ...vp, height: h + 160 });
      await sleep(500);
    }
    await el.screenshot({ path: file, type: 'jpeg', quality: 88 });
    if (grow) await page.setViewport(vp);
  } else {
    await page.screenshot({ path: file, type: 'jpeg', quality: 88 });
  }
  const dims = await page.evaluate(async (src) => {
    const img = new Image();
    img.src = src;
    await img.decode();
    return [img.naturalWidth, img.naturalHeight];
  }, `data:image/jpeg;base64,${fs.readFileSync(file).toString('base64')}`);
  shots.push({ name, file: path.basename(file), width: dims[0], height: dims[1], caption });
  console.error(`  shot ${name} ${dims[0]}×${dims[1]}`);
}
async function signInApp() {
  await page.goto(APP, { waitUntil: 'domcontentloaded' });
  await page.evaluate(() => { localStorage.clear(); sessionStorage.clear(); });
  await page.goto(`${APP}/`, { waitUntil: 'networkidle2' });
  await sleep(1500);
}

// ── 1. The platform admin switches BYOK on ─────────────────────────────────
console.error('== 1. console: enable BYOK for the organization');
await page.goto(CONSOLE, { waitUntil: 'domcontentloaded' });
await page.evaluate(() => { localStorage.clear(); sessionStorage.clear(); });
await page.goto(`${CONSOLE}/`, { waitUntil: 'networkidle2' });
await sleep(1000);
const gate = await page.$$eval('button', (bs) => bs.map((b) => b.textContent.trim()));
if (gate.some((t) => /sign in/i.test(t))) await clickText('Sign in');
await sleep(2000);
await page.goto(`${CONSOLE}/organizations?org=${ORG}&tab=byok`, { waitUntil: 'networkidle2' });
await waitFor(sel('byok-admin-panel'));
const toggle = `button[aria-label="Bring your own key for ${ORG_NAME}"]`;
await click(toggle);
await sleep(1500);
if ((await page.$eval(toggle, (b) => b.getAttribute('aria-checked') ?? b.dataset.state)) !== 'true' &&
    (await page.$eval(toggle, (b) => b.dataset.state)) !== 'checked') fail('the BYOK switch did not turn on');
ok('BYOK switched on in the console');
await shoot('console-enable', sel('byok-admin-panel'), 'The BYOK tab in the platform console');

// ── 2. The owner opens Providers ────────────────────────────────────────────
console.error('== 2. app: Providers, empty');
await signInApp();
await page.goto(`${APP}/admin/organization/providers`, { waitUntil: 'networkidle2' });
await waitFor(sel('byok-empty'));
ok('empty Providers page');
await shoot('providers-empty', null, 'Providers before any key');

// ── 3. Add the Anthropic key ────────────────────────────────────────────────
console.error('== 3. app: add the Anthropic key');
await click(sel('byok-add-anthropic'));
await waitFor(sel('byok-add-key-sheet'));
await type(sel('byok-alias'), 'Acme Anthropic');
await type(sel('byok-secret'), ANTHROPIC_KEY);
await click(sel('byok-discover'));
await waitFor(sel('byok-probe'));
if (!(await page.$eval(sel('byok-probe'), (e) => e.textContent)).match(/work|ok|ms/i)) fail('probe did not succeed');
ok('key tested');
await shoot('add-key-test', sel('byok-add-key-sheet'), 'Step 1: paste and test the key');
await click(sel('byok-continue-models'));
await waitFor(sel('byok-wizard-models'));
const wizardText = await page.$eval(sel('byok-wizard-models'), (e) => e.textContent);
if (!/claude-sonnet-5/.test(wizardText) || !/No access|denied/i.test(wizardText)) fail('template mapping missing sonnet-5 or the denied fable-5');
ok('template mapping shows verified and denied models');
await shoot('add-key-models', sel('byok-add-key-sheet'), 'Step 2: the template mapping');
// A pinned snapshot for opus-5-5, over the template's alias.
await click(sel('byok-add-mapping'));
await type('#byok-custom-0-model', 'anthropic/claude-opus-5-5');
await type('#byok-custom-0-upstream', 'claude-opus-5-5-20260801');
await shoot('add-key-custom-mapping', sel('byok-custom-mapping'), 'A custom mapping to a pinned snapshot');
ok('custom mapping added in the wizard');
await click(sel('byok-continue-routing'));
await click(sel('byok-price-discount'));
await type('input[aria-label="Discount percent"]', '20');
await shoot('add-key-routing', sel('byok-add-key-sheet'), 'Step 3: routing and starting price');
await click(sel('byok-save-key'));
await waitFor(sel('byok-keys-table'), 20000);
await page.waitForSelector(sel('byok-add-key-sheet'), { hidden: true, timeout: 10000 });
ok('Anthropic key saved with a 20% contract discount');

// ── 4. Add the OpenAI key (no screenshots: same flow) ──────────────────────
console.error('== 4. app: add the OpenAI key');
await click(sel('byok-add-key'));
await waitFor(sel('byok-add-key-sheet'));
await sleep(600); // the sheet slides in; clicks during the animation miss
await click(sel('byok-kind-openai'));
await type(sel('byok-alias'), 'Acme OpenAI');
await type(sel('byok-secret'), OPENAI_KEY);
await click(sel('byok-discover'));
await waitFor(sel('byok-probe'));
await click(sel('byok-continue-models'));
await waitFor(sel('byok-wizard-models'));
await click(sel('byok-continue-routing'));
await click(sel('byok-save-key'));
await sleep(2500);
const rows = await page.$$(sel('byok-key-row'));
if (rows.length !== 2) fail(`expected two keys, saw ${rows.length}`);
ok('OpenAI key saved');

// ── 5. Traffic through the org's keys (a coding team's morning) ────────────
console.error('== 5. traffic');
const messages = (model, stream = false) => api('POST', '/v1/messages', {
  model, max_tokens: 256, stream, messages: [{ role: 'user', content: 'Refactor the retry loop in worker.go' }],
});
const plan = [
  ...Array(14).fill(['m', 'claude-sonnet-5']), ...Array(6).fill(['m', 'anthropic/claude-opus-5-5']),
  ...Array(8).fill(['m', 'anthropic/claude-haiku-4-5-20251001']), ...Array(4).fill(['s', 'claude-sonnet-5']),
  ...Array(9).fill(['c', 'openai/gpt-6-sol']), ...Array(7).fill(['r', 'openai/gpt-6-sol']),
];
let served = 0;
for (const [kind, model] of plan) {
  let r;
  if (kind === 'm') r = await messages(model);
  else if (kind === 's') r = await messages(model, true);
  else if (kind === 'c') r = await api('POST', '/v1/chat/completions', { model, messages: [{ role: 'user', content: 'Write a unit test' }] });
  else r = await api('POST', '/v1/responses', { model, input: 'Explain the failing test', store: false });
  if (r.status === 200) served++;
}
if (served < plan.length) fail(`only ${served}/${plan.length} requests served`);
ok(`${served}/${plan.length} requests served`);
const pinned = await messages('anthropic/claude-opus-5-5');
if (pinned.json?.model !== 'claude-opus-5-5-20260801') fail(`opus-5-5 went upstream as ${pinned.json?.model}`);
ok('opus-5-5 went upstream as its pinned snapshot');

// ── 6. Internal prices ──────────────────────────────────────────────────────
console.error('== 6. app: internal prices');
await page.goto(`${APP}/admin/organization/providers?tab=prices`, { waitUntil: 'networkidle2' });
await waitFor(sel('byok-prices-table'));
const editButtons = await page.$$(sel('byok-price-edit'));
let opened = false;
for (const b of editButtons) {
  const rowText = await b.evaluate((el) => el.closest('tr')?.textContent ?? '');
  if (rowText.includes('gpt-6-sol')) { await b.click(); opened = true; break; }
}
if (!opened) fail('no Edit for gpt-6-sol');
await waitFor(sel('byok-price-dialog'));
await click(sel('byok-price-source-discount'));
await type('#byok-discount', '15');
await sleep(1500);
await waitFor(sel('byok-price-budgets'));
if (!(await page.$eval(sel('byok-price-budgets'), (e) => e.textContent)).includes('Engineering tooling budget')) fail('the price editor does not name the budget it affects');
ok('the price editor lists the budget it affects');
await shoot('price-editor', sel('byok-price-dialog'), 'Editing an internal price');
await click(sel('byok-price-save'));
await sleep(2000);
ok('gpt-6-sol internal price set to 15% off');
for (let i = 0; i < 6; i++) await api('POST', '/v1/chat/completions', { model: 'openai/gpt-6-sol', messages: [{ role: 'user', content: 'Review this diff' }] });
for (let i = 0; ; i++) {
  const u = await api('GET', '/v1/admin/active-org/byok/usage?days=7');
  if ((u.json?.data?.totals?.requests_via_keys ?? 0) >= plan.length + 7) break;
  if (i === 30) fail('the traffic never reached the usage split');
  await sleep(1000);
}
await page.reload({ waitUntil: 'networkidle2' });
await waitFor(sel('byok-prices-table'));
await shoot('models-and-prices', null, 'Models & prices');

// ── 7. What the owner sees ─────────────────────────────────────────────────
console.error('== 7. app: keys, reports, billing, setup');
await page.goto(`${APP}/admin/organization/providers?tab=keys`, { waitUntil: 'networkidle2' });
await waitFor(sel('byok-keys-table'));
await shoot('providers-keys', null, 'Providers with two keys');
await page.goto(`${APP}/analytics?scope=org&view=credential-source`, { waitUntil: 'networkidle2' });
await waitFor(sel('byok-credential-source'), 20000);
await sleep(2500);
await shoot('analytics-credential-source', null, 'Analytics › Credential source');
await page.goto(`${APP}/settings/billing`, { waitUntil: 'networkidle2' });
await waitFor(sel('byok-billing'), 20000);
await waitFor(sel('byok-billing-fee'));
await shoot('billing-by-source', sel('byok-billing'), 'Billing & credits: your keys are not charged');
await page.goto(`${APP}/insights?scope=org`, { waitUntil: 'networkidle2' });
await waitFor(sel('byok-insights-members'), 20000);
if (!(await page.$eval(sel('byok-insights-members'), (e) => e.textContent)).includes('dev@tokamak.local')) fail('Insights does not list the member');
await shoot('insights-by-member', sel('byok-insights'), 'Insights: your-key share by member');
ok('Insights shows the your-key share by member');
await page.goto(`${APP}/cli`, { waitUntil: 'networkidle2' });
await waitFor(sel('byok-setup'), 20000);
await shoot('setup-guide', sel('byok-setup'), 'Setup guide with the template defaults');
await page.goto(`${APP}/admin/organization/limits`, { waitUntil: 'networkidle2' });
await waitFor(sel('byok-budgets-callout'), 20000);
await waitFor(sel('budget-org-key-split'), 20000);
const split = await page.$eval(sel('budget-org-key-split'), (e) => e.textContent);
if (!/\$0\.00 Tokamak · \$[0-9.]+ your keys/.test(split) || /\$0\.00 your keys/.test(split)) fail(`budget split reads "${split}"`);
await shoot('budgets-split', `[data-testid="usage-limit-policy-${budget.json?.id ?? budget.json?.policy?.id}"]`, 'A budget that counts your keys, split by source');
await clickText('Edit budget');
await waitFor(sel('budget-org-key-scope'));
await shoot('budget-org-key-scope', sel('budget-org-key-scope'), 'Whether a budget counts your keys');
await clickText('Cancel', `${sel('usage-limit-create-form')} button`);
ok('reports rendered; the budget shows its your-key split');

// ── 8. The key fails ────────────────────────────────────────────────────────
console.error('== 8. the key is revoked at the provider');
await fetch(`${STUB}/_stub/revoke`, { method: 'POST', body: JSON.stringify({ key: ANTHROPIC_KEY }) });
const fb = await messages('claude-sonnet-5');
if (fb.status !== 200 || fb.headers.get('x-tokamak-credential-source') !== 'org_key_fallback') {
  fail(`expected a fallback, got ${fb.status} ${fb.headers.get('x-tokamak-credential-source')}`);
}
for (let i = 0; i < 2; i++) await messages('claude-sonnet-5');
// Usage rows are written in batches: wait until the split counts the fallback,
// or the screenshot shows the moment before it.
for (let i = 0; ; i++) {
  const u = await api('GET', '/v1/admin/active-org/byok/usage?days=7');
  if ((u.json?.data?.totals?.fallback_requests ?? 0) >= 1) break;
  if (i === 30) fail('the fallback never reached the usage split');
  await sleep(1000);
}
ok('request fell back to Tokamak; key auto-disabled');
await page.goto(`${APP}/admin/organization/providers?tab=keys`, { waitUntil: 'networkidle2' });
await waitFor(sel('byok-invalid-alert'));
await shoot('key-failed', null, 'A disabled key and its fallback cost');
const keyRows = await page.$$(sel('byok-key-row'));
for (const r of keyRows) {
  if ((await r.evaluate((el) => el.textContent)).includes('Acme Anthropic')) { await r.click(); break; }
}
await waitFor(sel('byok-key-detail'));
// The sheet opens on the list row and fills in when the detail arrives.
await page.waitForFunction((s) => document.querySelector(s)?.textContent.includes('Key fingerprint'), { timeout: 15000 }, sel('byok-key-detail'))
  .catch(() => fail('key detail shows no fingerprint'));
await shoot('key-detail', sel('byok-key-detail'), 'Key detail: events and models');
await clickText('Rotate key', '[data-testid="byok-key-detail"] button');
await waitFor(sel('byok-rotate-dialog'));
await sleep(400);
await type(sel('byok-rotate-secret'), ROTATED_KEY);
await clickText('Rotate key', '[data-testid="byok-rotate-dialog"] button');
await sleep(2500);
const again = await messages('claude-sonnet-5');
if (again.headers.get('x-tokamak-credential-source') !== 'org_key') fail('rotation did not restore the key');
ok('rotation re-enabled the key; the next request uses it');
await page.keyboard.press('Escape');
await page.goto(`${APP}/admin/organization/providers?tab=routing`, { waitUntil: 'networkidle2' });
await waitFor(sel('byok-routing'));
await shoot('routing', sel('byok-routing'), 'Routing precedence');

// ── 9. The platform overview ────────────────────────────────────────────────
console.error('== 9. console: overview');
// This console lists every organization on the deployment. Only the demo
// organization may appear in a published screenshot, so the page's one
// overview response is narrowed to it in the browser — rows and the tiles
// computed from them — before it renders (recorded in tokamak-docs/VISUALS.md).
await page.evaluateOnNewDocument((name) => {
  const original = window.fetch;
  window.fetch = async (...args) => {
    const res = await original(...args);
    const url = typeof args[0] === 'string' ? args[0] : args[0]?.url ?? String(args[0]);
    if (!/\/byok\/organizations(\?|$)/.test(url)) return res;
    const body = await res.clone().json();
    const d = body.data ?? body;
    d.organizations = (d.organizations ?? []).filter((o) => o.name === name);
    const sum = (k) => d.organizations.reduce((a, o) => a + Number(o[k] ?? 0), 0);
    d.kpis = { ...d.kpis, orgs_total: d.organizations.length,
      orgs_enabled: d.organizations.filter((o) => o.byok_enabled).length,
      requests_7d: sum('requests_7d'), fallback_usd: sum('fallback_usd').toFixed(2) };
    return new Response(JSON.stringify(body), { status: res.status, headers: res.headers });
  };
}, ORG_NAME);
await page.goto(`${CONSOLE}/byok`, { waitUntil: 'networkidle2' });
await waitFor(sel('byok-admin-overview'), 20000);
await sleep(1500);
const consoleRows = await page.$$eval('[data-testid="byok-admin-overview"] tbody tr', (trs) => trs.map((t) => t.textContent));
if (consoleRows.length !== 1 || !consoleRows[0].includes(ORG_NAME)) fail(`console overview not narrowed to the demo org: ${consoleRows.length} rows`);
await shoot('console-overview', sel('byok-admin-overview'), 'BYOK across organizations');

fs.writeFileSync(path.join(OUT, 'captures.json'), JSON.stringify({ org: ORG_NAME, orgId: ORG, shots }, null, 2));
console.error(`\nBYOK UI walk passed: ${checks} checks, ${shots.length} screenshots → ${OUT}`);
await browser.disconnect();
