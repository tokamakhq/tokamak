import puppeteer from 'puppeteer-core';
const AUTH_URL = process.argv[2], EXPECT = process.argv[3];
const SHOT = process.env.SHOT_DIR || 'todos/screenshots/cli-login-e2e/latest/';
const sleep = ms => new Promise(r => setTimeout(r, ms));
const browser = await puppeteer.connect({ browserURL: 'http://127.0.0.1:9222', defaultViewport: { width: 1280, height: 900 } });
const page = (await browser.pages()).find(p => !p.url().startsWith('devtools://'));

if (page.url().includes('/organizations/create')) {
  console.log('[A] completing org onboarding');
  const sel = 'input[type=text], input:not([type]), input[name*=name i]';
  await page.waitForSelector(sel, { timeout: 15000 });
  await page.type(sel, 'Local E2E Org', { delay: 25 });
  await page.evaluate(() => {
    const b = Array.from(document.querySelectorAll('button')).find(x => /create organization/i.test(x.innerText));
    if (b) b.click();
  });
  await sleep(6000);
  console.log('    ->', page.url());
  await page.screenshot({ path: SHOT + 'p4-org.png' });
}

console.log('[B] re-open authorize URL');
await page.goto(AUTH_URL, { waitUntil: 'networkidle2', timeout: 60000 });
await sleep(4000);
console.log('    ->', page.url());
const text = await page.evaluate(() => document.body?.innerText?.trim().slice(0, 900) || '');
console.log('    text:\n' + text);
await page.screenshot({ path: SHOT + 'p5-approve.png' });
if (!text.includes(EXPECT)) { console.log(`ABORT: ${EXPECT} not shown — not approving`); await browser.disconnect(); process.exit(3); }
console.log(`[C] CODE MATCH ${EXPECT} — approving`);
const ok = await page.evaluate(() => {
  const b = Array.from(document.querySelectorAll('button')).find(x => x.innerText.trim().toLowerCase() === 'approve');
  if (!b) return false; b.click(); return true;
});
console.log('    clicked:', ok);
await sleep(7000);
console.log('[D] after:\n' + await page.evaluate(() => document.body?.innerText?.trim().slice(0,600) || ''));
await page.screenshot({ path: SHOT + 'p6-approved.png' });
await browser.disconnect();
