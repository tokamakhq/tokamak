// sweep-settled.mjs for dashboards whose content scrolls inside a layout
// container (so page.screenshot({fullPage}) sees only the viewport): renders
// each route in a TALL viewport so the whole page fits, and PACES the routes so
// a burst of dashboards does not trip the API's per-minute rate limit — the
// analytics pages fire ~8 requests each on first paint.
//
//   node scripts/sweep-tall.mjs <routes.json> [outDir] [baseUrl] [settleMs] [pauseMs] [height]
import puppeteer from 'puppeteer-core';
import fs from 'fs';
import path from 'path';

const [routesFile, outDir = 'shots', baseUrl = 'http://localhost:3001', settleArg = '6000', pauseArg = '8000', heightArg = '2400'] = process.argv.slice(2);
if (!routesFile) {
  console.error('usage: node scripts/sweep-tall.mjs <routes.json> [outDir] [baseUrl] [settleMs] [pauseMs] [height]');
  process.exit(2);
}
const SETTLE = parseInt(settleArg, 10) || 6000;
const PAUSE = parseInt(pauseArg, 10) || 8000;
const HEIGHT = parseInt(heightArg, 10) || 2400;
fs.mkdirSync(outDir, { recursive: true });

const ROUTES = JSON.parse(fs.readFileSync(routesFile, 'utf8'))
  .map(([name, u]) => [name, /^https?:\/\//.test(u) ? u : baseUrl.replace(/\/$/, '') + u]);

const browser = await puppeteer.connect({ browserURL: 'http://127.0.0.1:9222', defaultViewport: null });
const pages = await browser.pages();
const page = pages[0] ?? await browser.newPage();
await page.setViewport({ width: 1440, height: HEIGHT });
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
    const rs = await page.goto(url, { waitUntil: 'networkidle2', timeout: 45000 });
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
      final: location.pathname + location.search,
      title: document.title,
      text: (document.body?.innerText || '').replace(/\s*\n\s*/g, ' | ').slice(0, 1200),
    }));
  } catch (e) { info = { err: e.message.slice(0, 100) }; }

  page.off('console', onC); page.off('response', onR); page.off('requestfailed', onF);
  const r = { name, url, status, ...info, net: [...new Set(net)].slice(0, 12), con: [...new Set(con)].slice(0, 6) };
  results.push(r);
  console.error(`[${name}] ${status} -> ${info.final || '?'}  net:${r.net.length} con:${r.con.length}`);
  await new Promise(r => setTimeout(r, PAUSE));
}
fs.writeFileSync(path.resolve(outDir, 'sweep-out.json'), JSON.stringify(results, null, 2));
console.error(`DONE ${results.length} -> ${path.resolve(outDir, 'sweep-out.json')}`);
await browser.disconnect();
