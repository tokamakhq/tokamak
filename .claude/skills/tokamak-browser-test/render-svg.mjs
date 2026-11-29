import puppeteer from 'puppeteer-core';
import fs from 'fs';
const files = process.argv.slice(2);
const browser = await puppeteer.connect({ browserURL: 'http://127.0.0.1:9222', defaultViewport: { width: 900, height: 300 } });
const page = (await browser.pages()).find(p => !p.url().startsWith('devtools://'));
const html = files.map(f => {
  const svg = fs.readFileSync(f, 'utf-8');
  return `<div style="padding:14px;border-bottom:1px solid #ccc"><div style="font:12px monospace;color:#666">${f.split(/[\/]/).pop()}</div><div style="height:60px;display:flex;align-items:center">${svg.replace(/width="\d+"/, 'height="48"').replace(/height="\d+"/, '')}</div></div>`;
}).join('');
await page.setContent(`<body style="margin:0;background:#fff">${html}</body>`);
await new Promise(r => setTimeout(r, 1200));
await page.screenshot({ path: 'todos/screenshots/logo-candidates.png', fullPage: true });
console.log('rendered');
await browser.disconnect();
