import puppeteer from 'puppeteer-core';
const EXPECT = process.argv[2];
const browser = await puppeteer.connect({ browserURL: 'http://127.0.0.1:9222', defaultViewport: { width: 1280, height: 900 } });
const getPage = async () => (await browser.pages()).find(p => !p.url().startsWith('devtools://'));
let page, landed = false;
for (let i = 0; i < 160; i++) {           // ~8 min
  page = await getPage();
  if (page && page.url().includes('/cli/authorize')) { landed = true; break; }
  await new Promise(r => setTimeout(r, 3000));
}
if (!landed) { console.log('TIMEOUT: never returned to /cli/authorize'); await browser.disconnect(); process.exit(2); }
console.log('RETURNED:', page.url());
await new Promise(r => setTimeout(r, 4000));
const text = await page.evaluate(() => document.body?.innerText?.trim().slice(0, 900) || '');
console.log('PAGE TEXT:\n' + text);
await page.screenshot({ path: (process.env.SHOT_DIR || 'todos/screenshots/cli-login-e2e/latest/') + 'step3-approve.png' });
if (EXPECT && !text.includes(EXPECT)) {
  console.log(`ABORT: expected code ${EXPECT} not shown on page — NOT approving.`);
  await browser.disconnect(); process.exit(3);
}
console.log(`CODE MATCH: ${EXPECT} shown on page`);
const clicked = await page.evaluate(() => {
  const b = Array.from(document.querySelectorAll('button')).find(x => x.innerText.trim().toLowerCase() === 'approve');
  if (!b) return false; b.click(); return true;
});
console.log('APPROVE CLICKED:', clicked);
await new Promise(r => setTimeout(r, 6000));
console.log('AFTER:\n' + await page.evaluate(() => document.body?.innerText?.trim().slice(0, 600) || ''));
await page.screenshot({ path: (process.env.SHOT_DIR || 'todos/screenshots/cli-login-e2e/latest/') + 'step4-approved.png' });
await browser.disconnect();
