import assert from 'node:assert/strict';
import { createHash, randomBytes } from 'node:crypto';
import { readFile, writeFile } from 'node:fs/promises';
import { execFileSync } from 'node:child_process';

const gateway = 'http://127.0.0.1:58080';
const resource = `${gateway}/v1/mcp`;
const runId = randomBytes(8).toString('hex');
const fixtures = JSON.parse(await readFile('/tmp/tokamak-mcp-e2e-fixtures.json', 'utf8'));
assert.equal(fixtures.length, 4);
for (const fixture of fixtures) {
  assert.ok(Number.isSafeInteger(fixture.id) && fixture.id > 0);
  assert.ok(['owner', 'admin', 'billing_admin', 'member'].includes(fixture.role));
  assert.equal(fixture.email, `${fixture.role}@example.test`);
}
function coreSQL(sql) {
  return execFileSync('docker', ['exec', '-i', 'tokamak-mcp-core-test-20261008', 'psql', '-U', 'postgres', '-d', 'tokamak_mcp_test', '-v', 'ON_ERROR_STOP=1', '-At'], { input: `SET search_path=mcp_e2e,public;\n${sql}`, encoding: 'utf8' });
}
coreSQL(`BEGIN;
INSERT INTO organizations(id,public_id,name,slug,enabled_features) VALUES(901,'org_mcp_e2e','Synthetic MCP Studio','mcp-e2e','{"insights":true}') ON CONFLICT(id) DO NOTHING;
${fixtures.map((fixture) => `INSERT INTO users(id,issuer,subject,email,name,auth_provider) VALUES(${fixture.id},'tokamak-auth','mcp-e2e-${fixture.role}','${fixture.email}','${fixture.role}','local') ON CONFLICT(id) DO NOTHING;
INSERT INTO organization_members(public_id,organization_id,user_id,role) VALUES('mem_mcp_${fixture.role}',901,${fixture.id},'${fixture.role}') ON CONFLICT DO NOTHING;`).join('\n')}
DELETE FROM token_usage WHERE organization_id=901;
DELETE FROM client_sessions WHERE organization_id=901;
${fixtures.map((fixture, index) => `INSERT INTO token_usage(user_id,organization_id,model,provider,prompt_tokens,completion_tokens,total_tokens,estimated_cost_usd,created_at,request_id,client_name,status,credential_source,cost_basis) VALUES('${fixture.id}',901,'synthetic-model','synthetic-provider',100,200,300,'${index + 1}.000000000001',NOW()-interval '10 seconds','mcp-e2e-${fixture.role}-${runId}','codex-cli',200,'org_key','byok_internal');
INSERT INTO client_sessions(id,organization_id,user_id,client_name,session_id,started_at,last_seen_at,prompts,active_seconds,metered_cost_usd,reported_cost_usd) VALUES(repeat(md5('${fixture.id}'),2),901,${fixture.id},'codex-cli','mcp-e2e-${fixture.role}',NOW()-interval '30 seconds',NOW()-interval '10 seconds',${index + 1},30,0,0.25);`).join('\n')}
COMMIT;`);

async function request(path, { bearer, email, body, method = 'GET', form, status = 200 } = {}) {
  const response = await fetch(`${gateway}${path}`, { method, headers: {
    ...(bearer ? { Authorization: `Bearer ${bearer}` } : {}), ...(email ? { 'X-Tokamak-User-Email': email } : {}),
    ...(body ? { 'Content-Type': 'application/json' } : {}), ...(form ? { 'Content-Type': 'application/x-www-form-urlencoded' } : {}),
    Accept: 'application/json, text/event-stream', 'MCP-Protocol-Version': '2025-11-25',
  }, body: body ? JSON.stringify(body) : form?.toString(), redirect: 'manual' });
  assert.equal(response.status, status, `${method} ${path}: unexpected HTTP status ${response.status}`);
  if (status === 204 || status === 202) return null;
  return response.json();
}
let sequence = 0;
async function tool(token, fixture, name, parameters = {}, expectedError = false) {
  const envelope = await request('/v1/mcp', { bearer: token, email: fixture.email, method: 'POST', body: {
    jsonrpc: '2.0', id: ++sequence, method: 'tools/call', params: { name, arguments: { user_email: fixture.email, ...parameters } },
  } });
  assert.ok(!envelope.error, `${name} unexpected protocol error`);
  assert.equal(Boolean(envelope.result.isError), expectedError, `${fixture.role}/${name}: ${JSON.stringify(envelope.result)}`);
  return expectedError ? envelope.result : envelope.result.structuredContent;
}
const start = new Date(Date.now() - 60000).toISOString();
const end = new Date(Date.now() + 1000).toISOString();
const samples = {};
for (const fixture of fixtures) {
  const verifier = randomBytes(32).toString('base64url');
  const consent = { client_id: 'tokamak-cli', redirect_uri: 'http://127.0.0.1:51234/callback', response_type: 'code', code_challenge: createHash('sha256').update(verifier).digest('base64url'), code_challenge_method: 'S256', resource, scope: 'tokamak.usage.read tokamak.insights.read', state: randomBytes(24).toString('base64url'), organization_id: 901, approve: true };
  const approved = await request('/auth/mcp/authorize', { method: 'POST', bearer: fixture.login, body: consent });
  const callback = new URL(approved.redirect_uri);
  assert.equal(callback.searchParams.get('state'), consent.state);
  assert.equal(callback.searchParams.get('iss'), gateway);
  const tokens = await request('/auth/mcp/token', { method: 'POST', form: new URLSearchParams({ grant_type: 'authorization_code', client_id: 'tokamak-cli', redirect_uri: consent.redirect_uri, resource, code: callback.searchParams.get('code'), code_verifier: verifier }) });
  assert.equal(tokens.user_email, fixture.email);
  assert.equal(tokens.organization_id, 901);
  const token = tokens.access_token;
  const init = { jsonrpc: '2.0', id: ++sequence, method: 'initialize', params: { protocolVersion: '2025-11-25', capabilities: {}, clientInfo: { name: 'local-mcp-acceptance', version: '1' } } };
  await request('/v1/mcp', { method: 'POST', bearer: token, body: init, status: 403 });
  await request('/v1/mcp', { method: 'POST', bearer: token, email: 'foreign@example.test', body: init, status: 403 });
  await request('/v1/mcp', { method: 'POST', bearer: token, email: fixture.email, body: init });
  await request('/v1/mcp', { method: 'POST', bearer: token, email: fixture.email, body: { jsonrpc: '2.0', method: 'notifications/initialized' }, status: 202 });
  const access = await tool(token, fixture, 'tokamak_get_access');
  const own = await tool(token, fixture, 'tokamak_usage_summary', { start, end });
  assert.equal(own.scope.user_id, fixture.id);
  assert.equal(own.scope.organization_id, 901);
  assert.equal(own.data.current.request_count, 1);
  assert.equal(typeof own.data.current.estimated_cost_usd, 'string');
  const orgUsage = await tool(token, fixture, 'tokamak_usage_summary', { start, end, scope: 'organization' }, fixture.role === 'member');
  if (fixture.role !== 'member') {
    assert.equal(orgUsage.data.current.request_count, 4);
    assert.equal(orgUsage.data.current.estimated_cost_usd, '10.000000000004');
  }
  const sessions = await tool(token, fixture, 'tokamak_insights_sessions', { start, end });
  assert.equal(sessions.data.sessions.length, 1);
  assert.equal(sessions.data.sessions[0].user_id, fixture.id);
  const orgInsights = await tool(token, fixture, 'tokamak_insights_sessions', { start, end, scope: 'organization' }, !['owner', 'admin'].includes(fixture.role));
  if (['owner', 'admin'].includes(fixture.role)) assert.equal(orgInsights.data.sessions.length, 4);
  for (const name of ['tokamak_usage_series', 'tokamak_usage_requests', 'tokamak_usage_tools', 'tokamak_insights_activity']) await tool(token, fixture, name, { start, end });
  await tool(token, fixture, 'tokamak_usage_breakdown', { start, end, by: 'model' });
  await tool(token, fixture, 'tokamak_insights_session', { session_id: sessions.data.sessions[0].id });
  if (['owner', 'admin'].includes(fixture.role)) {
    await tool(token, fixture, 'tokamak_insights_members', { start, end, scope: 'organization', limit: 2 });
    const member = fixtures.find((entry) => entry.role === 'member');
    const targeted = await tool(token, fixture, 'tokamak_insights_sessions', { start, end, scope: 'member', member_email: member.email });
    assert.equal(targeted.data.sessions.length, 1);
    assert.equal(targeted.data.sessions[0].user_id, member.id);
  }
  await tool(token, fixture, 'tokamak_usage_summary', { user_email: 'other@example.test', start, end }, true);
  await tool(token, fixture, 'tokamak_usage_summary', { organization_id: 902, start, end }, true);
  const refreshed = await request('/auth/mcp/token', { method: 'POST', form: new URLSearchParams({ grant_type: 'refresh_token', client_id: 'tokamak-cli', resource, refresh_token: tokens.refresh_token }) });
  await tool(refreshed.access_token, fixture, 'tokamak_get_access');
  await request('/auth/mcp/token', { method: 'POST', form: new URLSearchParams({ grant_type: 'refresh_token', client_id: 'tokamak-cli', resource, refresh_token: tokens.refresh_token }), status: 400 });
  await request('/v1/mcp', { method: 'POST', bearer: refreshed.access_token, email: fixture.email, body: init, status: 401 });
  await request(`/auth/mcp/connections/${tokens.grant_id}`, { method: 'DELETE', bearer: fixture.login, status: 204 });
  samples[fixture.role] = { access, own, organization_usage: orgUsage, sessions, organization_insights: orgInsights };
  console.log(`${fixture.role}: verified email, scope, exact money, scoped sessions, tools, refresh and replay revocation`);
}
await writeFile('todos/screenshots/insights-mcp-local-results.json', JSON.stringify({ synthetic: true, gateway, tested_at: new Date().toISOString(), samples }, null, 2));
console.log('PASS: real local auth → gateway delegation → core → PostgreSQL role matrix');
