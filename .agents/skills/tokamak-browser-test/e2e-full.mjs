import puppeteer from 'puppeteer-core';
const AUTH_URL = process.argv[2];
const USER = process.env.KC_USER, PASS = process.env.KC_PASS;
const SHOT = process.env.SHOT_DIR || 'todos/screenshots/cli-login-e2e/latest/';
const sleep = ms => new Promise(r => setTimeout(r, ms));

const browser = await puppeteer.connect({ browserURL: 'http://127.0.0.1:9222', defaultViewport: { width: 1280, height: 900 } });
const page = (await browser.pages()).find(p => !p.url().startsWith('devtools://'));

// Clean slate for the SPA origin
await page.goto('http://localhost:3001/', { waitUntil: 'domcontentloaded' }).catch(()=>{});
await page.evaluate(() => { localStorage.clear(); sessionStorage.clear(); });

console.log('[1] goto authorize URL');
await page.goto(AUTH_URL, { waitUntil: 'networkidle2', timeout: 60000 });
await sleep(2000);
console.log('    ->', page.url());

// Catch the Keycloak authorize navigation and strip kc_idp_hint so we get
// Keycloak's own login form instead of being brokered straight to Google.
let kcUrl = null;
await page.setRequestInterception(true);
const handler = req => {
  const u = req.url();
  if (!kcUrl && u.includes('/realms/tokamak/protocol/openid-connect/auth') && req.isNavigationRequest()) {
    kcUrl = u; req.abort().catch(()=>{}); return;
  }
  req.continue().catch(()=>{});
};
page.on('request', handler);

console.log('[2] click Continue with Google (intercepting)');
await page.evaluate(() => {
  const b = Array.from(document.querySelectorAll('button,a')).find(e => (e.innerText||'').includes('Continue with Google'));
  if (b) b.click();
});
for (let i = 0; i < 40 && !kcUrl; i++) await sleep(250);
page.off('request', handler);
await page.setRequestInterception(false);
if (!kcUrl) { console.log('FAIL: never saw Keycloak authorize navigation'); process.exit(2); }

const stripped = new URL(kcUrl);
stripped.searchParams.delete('kc_idp_hint');
stripped.searchParams.delete('prompt');
console.log('[3] Keycloak authorize without idp hint');
console.log('    redirect_uri =', stripped.searchParams.get('redirect_uri'));
await page.goto(stripped.toString(), { waitUntil: 'networkidle2', timeout: 60000 });
await sleep(1500);
console.log('    ->', page.url(), '|', await page.title());
await page.screenshot({ path: SHOT + 'kc-login.png' });

console.log('[4] fill Keycloak credentials');
await page.waitForSelector('#username, input[name=username]', { timeout: 20000 });
await page.type('#username, input[name=username]', USER, { delay: 20 });
await page.type('#password, input[name=password]', PASS, { delay: 20 });
await Promise.all([
  page.waitForNavigation({ waitUntil: 'networkidle2', timeout: 60000 }).catch(e => console.log('    nav:', e.message)),
  page.click('#kc-login, input[type=submit], button[type=submit]'),
]);
await sleep(4000);
console.log('    ->', page.url());
const bodyNow = await page.evaluate(() => document.body?.innerText?.trim().slice(0,500) || '');
console.log('    body:', bodyNow.replace(/\n/g, ' | ').slice(0, 300));
await page.screenshot({ path: SHOT + 'after-login.png' });

console.log('[5] wait for return to /cli/authorize');
for (let i = 0; i < 40; i++) { if (page.url().includes('/cli/authorize')) break; await sleep(1500); }
console.log('    ->', page.url());
await sleep(4000);
console.log('    text:\n' + await page.evaluate(() => document.body?.innerText?.trim().slice(0,800) || ''));
await page.screenshot({ path: SHOT + 'approve-page.png' });
await browser.disconnect();
