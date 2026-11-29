import puppeteer from 'puppeteer-core';
const browser = await puppeteer.connect({ browserURL: 'http://127.0.0.1:9222', defaultViewport: { width: 1280, height: 900 } });
const page = (await browser.pages()).find(p => !p.url().startsWith('devtools://'));
await page.goto('http://localhost:3001/cli/authorize', { waitUntil: 'networkidle2' });
await new Promise(r => setTimeout(r, 3000));
const info = await page.evaluate(() => {
  const el = document.querySelector('[aria-label="Jan"]');
  if (!el) return 'no lockup';
  const span = el.querySelector('span');
  const cs = getComputedStyle(span);
  const parent = getComputedStyle(el.parentElement);
  const r = el.getBoundingClientRect();
  return { text: span.innerText, color: cs.color, fontSize: cs.fontSize, weight: cs.fontWeight,
           parentColor: parent.color, box: `${Math.round(r.width)}x${Math.round(r.height)}` };
});
console.log(JSON.stringify(info, null, 1));
await browser.disconnect();
