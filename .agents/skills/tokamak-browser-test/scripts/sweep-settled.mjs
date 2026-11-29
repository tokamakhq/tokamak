// sweep.mjs variant for chart-heavy pages: brings the tab to the foreground and
// settles longer so JS-driven entrance animations (recharts/react-smooth) finish.
// Headless Chrome throttles rAF in unfocused tabs, which freezes those
// animations at frame ~1 and screenshots charts as a single left-edge sliver.
//
//   node scripts/sweep-settled.mjs <routes.json> [outDir] [baseUrl] [settleMs]
import puppeteer from 'puppeteer-core';
import fs from 'fs';
import path from 'path';

const [routesFile, outDir = 'shots', baseUrl = 'http://localhost:3001', settleArg = '5000'] = process.argv.slice(2);
if (!routesFile) {
  console.error('usage: node scripts/sweep-settled.mjs <routes.json> [outDir] [baseUrl] [settleMs]');
  process.exit(2);
}
const SETTLE = parseInt(settleArg, 10) || 5000;
fs.mkdirSync(outDir, { recursive: true });

const ROUTES = JSON.parse(fs.readFileSync(routesFile, 'utf8'))
  .map(([name, u]) => [name, /^https?:\/\//.test(u) ? u : baseUrl.replace(/\/$/, '') + u]);

const browser = await puppeteer.connect({ browserURL: 'http://127.0.0.1:9222', defaultViewport: null });
const pages = await browser.pages();
const page = pages[0] ?? await browser.newPage();
await page.setViewport({ width: 1440, height: 900 });
await page.bringToFront();

const results = [];
for (const [name, url] of ROUTES) {
  const net = [], con = [];
  const onC = m => { if (m.type() === 'error') con.push(m.text().slice(0, 200)); };
  const onR = r => { if (r.status() >= 400) net.push(`${r.status()} ${r.request().method()} ${new URL(r.url()).pathname}`); };
  const onF = r => net.push(`FAIL ${new URL(r.url()).pathname} ${r.failure()?.errorText}`);
  page.on('console', onC); page.on('response', onR); page.on('requestfailed', onF);

  let status = 'n/a';
  try {
    const rs = await page.goto(url, { waitUntil: 'networkidle2', timeout: 30000 });
    status = rs ? rs.status() : '-';
  } catch (e) {
    status = `NAV_ERR ${e.message.slice(0, 80)}`;
  }
  await page.bringToFront();
  await new Promise(r => setTimeout(r, SETTLE));

  try { await page.screenshot({ path: path.resolve(outDir, `${name}.png`) }); } catch {}

  let info = {};
  try {
    info = await page.evaluate(() => ({
      final: location.pathname,
      title: document.title,
      text: (document.body?.innerText || '').replace(/\s*\n\s*/g, ' | ').slice(0, 900),
    }));
  } catch (e) { info = { err: e.message.slice(0, 100) }; }

  page.off('console', onC); page.off('response', onR); page.off('requestfailed', onF);
  const r = { name, url, status, ...info, net: [...new Set(net)].slice(0, 12), con: [...new Set(con)].slice(0, 6) };
  results.push(r);
  console.error(`[${name}] ${status} -> ${info.final || '?'}  net:${r.net.length} con:${r.con.length}`);
}

fs.writeFileSync(path.resolve(outDir, 'sweep-out.json'), JSON.stringify(results, null, 2));
console.log('DONE', results.length, '->', path.resolve(outDir, 'sweep-out.json'));
await browser.disconnect();
