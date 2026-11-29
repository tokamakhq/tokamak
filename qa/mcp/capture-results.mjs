import { chromium } from '@playwright/test';
import { createServer } from 'node:http';
import { readFile } from 'node:fs/promises';
import path from 'node:path';

const root = path.resolve(import.meta.dirname, '../..');
const report = JSON.parse(await readFile(path.join(root, 'todos/screenshots/insights-mcp-local-results.json'), 'utf8'));
const escape = (value) => String(value).replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;').replaceAll('"', '&quot;');
const server = createServer((request, response) => {
  const persona = request.url === '/member' ? 'member' : 'owner';
  const sample = report.samples[persona];
  const organization = persona === 'owner';
  const result = organization ? sample.organization_usage : sample.own;
  response.setHeader('Content-Type', 'text/html; charset=utf-8');
  response.end(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Tokamak MCP local response</title><style>
  *{box-sizing:border-box}body{margin:0;background:#fcfaf4;color:#25251d;font:15px system-ui,sans-serif}main{max-width:1160px;margin:32px auto;padding:0 24px}header{display:flex;justify-content:space-between;align-items:center;border-bottom:1px solid #dddace;padding-bottom:20px}.brand{font-size:25px;font-weight:800}.label{font:12px monospace;letter-spacing:.04em;color:#646453}h1{font-size:32px;letter-spacing:-.03em;margin-bottom:8px}p{color:#626253;line-height:1.5}.grid{display:grid;grid-template-columns:1fr 1fr;gap:20px;margin:24px 0}.card{background:white;border:1px solid #dddace;border-radius:16px;padding:24px}h2{font-size:16px;margin:0 0 16px}.metric{font-size:32px;font-weight:650}pre{font:12px/1.55 ui-monospace,monospace;background:#f3f1e8;border-radius:10px;padding:18px;white-space:pre-wrap;overflow-wrap:anywhere;color:#39392e}.badge{display:inline-block;background:#eaf1df;color:#344b18;border-radius:20px;padding:6px 12px;font-size:12px}.notice{border-left:3px solid #b0782c;padding:10px 16px;background:#f6efe0}dl{display:grid;grid-template-columns:130px 1fr;gap:12px;font-size:14px}dt{color:#626253}dd{margin:0}footer{font-size:12px;color:#626253;margin:22px 0}@media(max-width:700px){.grid{grid-template-columns:1fr}}</style><main>
  <header><span class="brand">tokamak</span><span class="label">LOCAL ACCEPTANCE · SYNTHETIC DATA</span></header>
  <h1>${organization ? 'Organization usage, through MCP' : 'A member sees only their own data'}</h1>
  <p>Real OAuth → gateway delegation → core → PostgreSQL response. This is an acceptance viewer, not a deployed product page.</p>
  <div class="grid"><section class="card"><h2>Request & access</h2><dl><dt>Caller</dt><dd>${escape(sample.own.actor.email)}</dd><dt>Organization</dt><dd>${escape(result.scope.organization_id)}</dd><dt>Effective scope</dt><dd>${escape(result.scope.kind)}</dd><dt>Email header</dt><dd>X-Tokamak-User-Email</dd></dl><pre>${escape(JSON.stringify({name:'tokamak_usage_summary',arguments:{user_email:sample.own.actor.email,scope:result.scope.kind}},null,2))}</pre><span class="badge">Verified identity · read-only</span></section>
  <section class="card"><h2>Recorded usage</h2><div class="metric">${escape(result.data.current.request_count)} requests</div><p>${escape(result.data.current.total_tokens)} tokens · exact cost: ${escape(result.data.current.estimated_cost_usd)} USD</p><div class="notice">Usage cost is not a wallet debit. This synthetic fixture is BYOK usage: it is not billed.</div><p>${organization ? 'Organization authority includes all four synthetic members.' : 'Organization requests are refused. Entering an owner’s email does not change the signed-in identity.'}</p></section></div>
  <section class="card"><h2>Structured data returned to the client</h2><pre>${escape(JSON.stringify(result,null,2))}</pre></section>
  <footer>Captured ${escape(report.tested_at)} · ${escape(report.gateway)} · Unknown freshness remains null; no customer records or credentials are shown.</footer>
  </main></html>`);
});
await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
const browser = await chromium.launch({ headless: true });
try {
  const page = await browser.newPage({ viewport: { width: 1280, height: 1024 } });
  for (const persona of ['owner', 'member']) {
    await page.goto(`http://127.0.0.1:${server.address().port}/${persona}`);
    await page.screenshot({ path: path.join(root, `todos/screenshots/insights-mcp-local-${persona}-response.png`), fullPage: true });
  }
} finally { await browser.close(); await new Promise((resolve) => server.close(resolve)); }
