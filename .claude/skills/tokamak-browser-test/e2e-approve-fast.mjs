import puppeteer from 'puppeteer-core';
const URL_ = process.argv[2], EXPECT = process.argv[3];
const SHOT = 'todos/screenshots/cli-login-e2e/latest/';
const sleep = ms => new Promise(r => setTimeout(r, ms));
const browser = await puppeteer.connect({ browserURL: 'http://127.0.0.1:9222', defaultViewport: { width: 1280, height: 900 } });
const page = (await browser.pages()).find(p => !p.url().startsWith('devtools://'));
await page.goto(URL_, { waitUntil: 'domcontentloaded', timeout: 60000 });
let text = '';
for (let i = 0; i < 25; i++) {
  await sleep(700);
  text = await page.evaluate(() => document.body?.innerText?.trim() || '');
  if (text.includes(EXPECT)) break;
}
console.log('URL :', page.url());
console.log('TEXT:\n' + text.slice(0, 500));
await page.screenshot({ path: SHOT + 'auth-01-approve-page.png' });
if (!text.includes(EXPECT)) { console.log(`ABORT: ${EXPECT} not shown`); await browser.disconnect(); process.exit(3); }
console.log(`CODE MATCH ${EXPECT} -> approving`);
const ok = await page.evaluate(() => {
  const b = Array.from(document.querySelectorAll('button')).find(x => x.innerText.trim().toLowerCase() === 'approve');
  if (!b) return false; b.click(); return true;
});
console.log('approve clicked:', ok);
await sleep(5000);
console.log('AFTER:\n' + (await page.evaluate(() => document.body?.innerText?.trim().slice(0,300) || '')));
await page.screenshot({ path: SHOT + 'auth-02-approved.png' });
await browser.disconnect();
