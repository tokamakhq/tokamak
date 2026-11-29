import puppeteer from 'puppeteer-core';
const label = process.argv[2];
const shot = process.argv[3];
const browser = await puppeteer.connect({ browserURL: 'http://127.0.0.1:9222', defaultViewport: { width: 1280, height: 900 } });
const pages = await browser.pages();
const page = pages.find(p => !p.url().startsWith('devtools://')) || (await browser.pages())[0];
const clicked = await page.evaluate((lbl) => {
  const els = Array.from(document.querySelectorAll('button, a[role=button], a, input[type=submit]'));
  const el = els.find(e => ((e.innerText || e.value || '').trim().toLowerCase().includes(lbl.toLowerCase())));
  if (!el) return false;
  el.click(); return true;
}, label);
console.log('CLICKED:', clicked);
await new Promise(r => setTimeout(r, 6000));
console.log('URL   :', page.url());
console.log('TITLE :', await page.title());
console.log('TEXT  :\n' + await page.evaluate(() => document.body?.innerText?.trim().slice(0, 900) || '(none)'));
if (shot) { await page.screenshot({ path: shot }); console.log('SHOT  :', shot); }
await browser.disconnect();
