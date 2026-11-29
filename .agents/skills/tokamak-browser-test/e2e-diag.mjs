import puppeteer from 'puppeteer-core';
const sleep = ms => new Promise(r => setTimeout(r, ms));
const browser = await puppeteer.connect({ browserURL: 'http://127.0.0.1:9222', defaultViewport: { width: 1280, height: 900 } });
const page = (await browser.pages()).find(p => !p.url().startsWith('devtools://'));
page.on('console', m => { if (['error','warning'].includes(m.type())) console.log('CONSOLE', m.type(), m.text().slice(0,200)); });
page.on('response', async r => {
  if (r.url().includes('localhost:8080')) {
    let body = ''; try { body = (await r.text()).slice(0, 200); } catch {}
    console.log('HTTP', r.status(), r.request().method(), r.url().replace('http://localhost:8080',''), body ? '| ' + body : '');
  }
});
console.log('inputs:', JSON.stringify(await page.evaluate(() =>
  Array.from(document.querySelectorAll('input')).map(i => ({t:i.type,n:i.name,ph:i.placeholder,id:i.id})))));
await page.evaluate(() => { const i = document.querySelector('input:not([type=search])'); if (i) { i.focus(); } });
await page.keyboard.type('Local E2E Org', { delay: 30 });
await sleep(500);
console.log('value now:', await page.evaluate(() => { const i = document.querySelector('input:not([type=search])'); return i ? i.value : null; }));
await page.evaluate(() => { const b = Array.from(document.querySelectorAll('button')).find(x => /create organization/i.test(x.innerText)); if (b) b.click(); });
await sleep(8000);
console.log('URL:', page.url());
console.log('TEXT:', (await page.evaluate(() => document.body.innerText.trim().slice(0,400))).replace(/\n/g,' | '));
await browser.disconnect();
