// Walk a list of routes through the already-running Chrome (CDP :9222).
//
//   node scripts/sweep.mjs <routes.json> [outDir] [baseUrl]
//
// routes.json is [["name","/path or full url"], ...]. If an entry is a bare
// path, baseUrl is prepended (default http://localhost:3001).
//
// Per route: screenshot to <outDir>/<name>.png, and a record of http status,
// the FINAL pathname after client-side redirects, visible text, every >=400
// response and every console error. Progress goes to stderr as it runs; the
// full result array lands in <outDir>/sweep-out.json.
//
// Read sweep-out.json rather than the stderr stream — the >=400 list is where
// the real findings are. A route that renders fine can still be firing 500s
// underneath, because the SPA often falls back to a second endpoint.
import puppeteer from 'puppeteer-core';
import fs from 'fs';
import path from 'path';

const [routesFile, outDir = 'shots', baseUrl = 'http://localhost:3001'] = process.argv.slice(2);
if (!routesFile) {
  console.error('usage: node scripts/sweep.mjs <routes.json> [outDir] [baseUrl]');
  process.exit(2);
}
fs.mkdirSync(outDir, { recursive: true });

const ROUTES = JSON.parse(fs.readFileSync(routesFile, 'utf8'))
  .map(([name, u]) => [name, /^https?:\/\//.test(u) ? u : baseUrl.replace(/\/$/, '') + u]);

const browser = await puppeteer.connect({ browserURL: 'http://127.0.0.1:9222', defaultViewport: null });
const pages = await browser.pages();
const page = pages[0] ?? await browser.newPage();
await page.setViewport({ width: 1440, height: 900 });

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
  await new Promise(r => setTimeout(r, 2200));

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
