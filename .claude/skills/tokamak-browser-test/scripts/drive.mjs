// Drive the already-running Chrome (CDP :9222) to ONE url and dump what it sees.
//
//   node scripts/drive.mjs <name> <url> [waitMs] [outDir]
//
// Prints a JSON blob: http status, final url, headings, links, button labels,
// visible text, every >=400 response and every console error. Screenshot lands
// in <outDir>/<name>.png (default ./shots) — Read it to actually look at the page.
import puppeteer from 'puppeteer-core';
import fs from 'fs';
import path from 'path';

const [name, url, waitMs = '2500', outDir = 'shots'] = process.argv.slice(2);
if (!name || !url) {
  console.error('usage: node scripts/drive.mjs <name> <url> [waitMs] [outDir]');
  process.exit(2);
}
fs.mkdirSync(outDir, { recursive: true });

const browser = await puppeteer.connect({ browserURL: 'http://127.0.0.1:9222', defaultViewport: null });
const pages = await browser.pages();
const page = pages.find(p => p.url() !== 'chrome://newtab/') ?? pages[0] ?? await browser.newPage();

const netErrors = [];
const consoleErrors = [];
page.on('console', m => { if (m.type() === 'error') consoleErrors.push(m.text().slice(0, 300)); });
page.on('requestfailed', r => netErrors.push(`${r.method()} ${r.url()} -> ${r.failure()?.errorText}`));
page.on('response', r => { if (r.status() >= 400) netErrors.push(`${r.status()} ${r.request().method()} ${r.url()}`); });

let status = 'n/a';
try {
  const resp = await page.goto(url, { waitUntil: 'networkidle2', timeout: 45000 });
  status = resp ? resp.status() : 'no-response';
} catch (e) {
  status = `NAV_ERROR: ${e.message.slice(0, 200)}`;
}
await new Promise(r => setTimeout(r, Number(waitMs)));

const shot = path.resolve(outDir, `${name}.png`);
await page.screenshot({ path: shot, fullPage: false });

const info = await page.evaluate(() => ({
  url: location.href,
  title: document.title,
  h: [...document.querySelectorAll('h1,h2,h3')].map(e => e.innerText.trim()).filter(Boolean).slice(0, 25),
  links: [...new Set([...document.querySelectorAll('a[href]')].map(a => a.getAttribute('href')))].slice(0, 60),
  buttons: [...new Set([...document.querySelectorAll('button,[role=button]')].map(b => b.innerText.trim()).filter(Boolean))].slice(0, 40),
  text: document.body ? document.body.innerText.replace(/\n{2,}/g, '\n').slice(0, 2500) : '',
}));

console.log(JSON.stringify({ name, status, shot, ...info, netErrors: [...new Set(netErrors)].slice(0, 25), consoleErrors: consoleErrors.slice(0, 15) }, null, 2));
await browser.disconnect();
