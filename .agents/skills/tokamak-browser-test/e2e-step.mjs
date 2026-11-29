import puppeteer from 'puppeteer-core';

const url = process.argv[2];
const shot = process.argv[3] || 'step.png';

const browser = await puppeteer.connect({
  browserURL: 'http://127.0.0.1:9222',
  defaultViewport: { width: 1280, height: 900 },
});
const pages = await browser.pages();
const page = pages.find(p => !p.url().startsWith('devtools://')) || await browser.newPage();

if (url && url !== '-') {
  await page.goto(url, { waitUntil: 'networkidle2', timeout: 60000 }).catch(e => console.log('NAV-WARN:', e.message));
}
await new Promise(r => setTimeout(r, 2500));

console.log('URL   :', page.url());
console.log('TITLE :', await page.title());
const text = await page.evaluate(() => document.body?.innerText?.trim().slice(0, 1200) || '(no body)');
console.log('TEXT  :\n' + text);
const buttons = await page.evaluate(() =>
  Array.from(document.querySelectorAll('button, a[role=button], input[type=submit]'))
    .map(b => (b.innerText || b.value || '').trim()).filter(Boolean));
console.log('BUTTONS:', JSON.stringify(buttons));
await page.screenshot({ path: shot, fullPage: false });
console.log('SHOT  :', shot);
await browser.disconnect();
