import puppeteer from 'puppeteer-core';
const AUTH_URL = process.argv[2], EXPECT = process.argv[3];
const SHOT = process.env.SHOT_DIR || 'todos/screenshots/cli-login-e2e/latest/';
const sleep = ms => new Promise(r => setTimeout(r, ms));
const browser = await puppeteer.connect({ browserURL: 'http://127.0.0.1:9222', defaultViewport: { width: 1280, height: 900 } });
const page = (await browser.pages()).find(p => !p.url().startsWith('devtools://'));

await page.goto('http://localhost:3001/', { waitUntil: 'domcontentloaded' }).catch(()=>{});
await page.evaluate(() => { localStorage.clear(); sessionStorage.clear(); });

console.log('[1] goto', AUTH_URL);
await page.goto(AUTH_URL, { waitUntil: 'networkidle2', timeout: 60000 });
await sleep(2500);
console.log('    ->', page.url());
console.log('    buttons:', JSON.stringify(await page.evaluate(() =>
  Array.from(document.querySelectorAll('button,a[role=button]')).map(b => b.innerText.trim()).filter(Boolean))));
await page.screenshot({ path: SHOT + 'p1-login.png' });

if (page.url().includes('/login')) {
  console.log('[2] preview sign-in');
  const label = await page.evaluate(() => {
    const bs = Array.from(document.querySelectorAll('button,a[role=button]'));
    const b = bs.find(x => /preview|sandbox|dev|continue|sign in/i.test(x.innerText)) || bs[0];
    if (!b) return null; const t = b.innerText.trim(); b.click(); return t;
  });
  console.log('    clicked:', label);
  for (let i = 0; i < 30 && !page.url().includes('/cli/authorize'); i++) await sleep(1500);
}
console.log('[3] ->', page.url());
await sleep(3500);
const text = await page.evaluate(() => document.body?.innerText?.trim().slice(0, 900) || '');
console.log('    text:\n' + text);
await page.screenshot({ path: SHOT + 'p2-approve.png' });

if (!text.includes(EXPECT)) { console.log(`ABORT: code ${EXPECT} not on page — not approving`); await browser.disconnect(); process.exit(3); }
console.log(`[4] CODE MATCH ${EXPECT} — clicking Approve`);
const ok = await page.evaluate(() => {
  const b = Array.from(document.querySelectorAll('button')).find(x => x.innerText.trim().toLowerCase() === 'approve');
  if (!b) return false; b.click(); return true;
});
console.log('    approve clicked:', ok);
await sleep(6000);
console.log('[5] after:\n' + await page.evaluate(() => document.body?.innerText?.trim().slice(0,600) || ''));
await page.screenshot({ path: SHOT + 'p3-approved.png' });
await browser.disconnect();
