import puppeteer from 'puppeteer-core';
const SHOT = 'todos/screenshots/cli-login-e2e/latest/';
const sleep = ms => new Promise(r => setTimeout(r, ms));
const browser = await puppeteer.connect({ browserURL: 'http://127.0.0.1:9222', defaultViewport: { width: 1280, height: 900 } });
const ctx = browser.defaultBrowserContext();
await ctx.overridePermissions('http://localhost:3001', ['clipboard-read', 'clipboard-write']);
const page = (await browser.pages()).find(p => !p.url().startsWith('devtools://'));

await page.goto('http://localhost:3001/', { waitUntil: 'domcontentloaded' }).catch(()=>{});
await page.evaluate(() => { localStorage.clear(); sessionStorage.clear(); });

console.log('[1] goto /login?type=cli');
await page.goto('http://localhost:3001/login?type=cli', { waitUntil: 'networkidle2', timeout: 60000 });
for (let i = 0; i < 30 && !page.url().includes('cli-callback'); i++) await sleep(1000);
await sleep(2500);
console.log('    ->', page.url());
console.log('    text:\n' + await page.evaluate(() => document.body?.innerText?.trim().slice(0,600) || ''));
await page.screenshot({ path: SHOT + 'authtoken-01-token-page.png' });

console.log('[2] click Copy, read clipboard');
await page.bringToFront();
// Capture what the Copy button actually hands to the clipboard. More faithful
// than reading the clipboard back (and works headless): it proves the button
// copies the real token, not the masked display string.
await page.evaluate(() => {
  window.__copied = '';
  navigator.clipboard.writeText = (t) => { window.__copied = t; return Promise.resolve(); };
});
await page.evaluate(() => {
  const b = Array.from(document.querySelectorAll('button')).find(x => /copy token/i.test(x.innerText));
  if (b) b.click();
});
await sleep(1500);
const clip = await page.evaluate(() => window.__copied || '');
console.log('    clipboard len =', clip.length, '| alg =', clip ? Buffer.from(clip.split('.')[0], 'base64').toString().slice(0,40) : 'n/a');
await page.screenshot({ path: SHOT + 'authtoken-02-copied.png' });
if (clip) console.log('TOKEN=' + clip);
await browser.disconnect();
