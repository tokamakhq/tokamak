import assert from 'node:assert/strict';
import { readFile, readdir } from 'node:fs/promises';
import { spawn } from 'node:child_process';
import path from 'node:path';

assert.ok(process.env.DBUS_SESSION_BUS_ADDRESS, 'Use a private D-Bus session and unlocked test keyring');
assert.ok(process.env.HOME?.startsWith('/tmp/tokamak-mcp-keyring-home-'), 'Use a disposable HOME, never your real keyring');
const gateway = 'http://127.0.0.1:58080';
const binary = path.resolve('tokamak-cli/target/debug/tokamak');
const owner = JSON.parse(await readFile('/tmp/tokamak-mcp-e2e-fixtures.json', 'utf8')).find((fixture) => fixture.role === 'owner');
const children = [];
function start(arguments_) {
  const child = spawn(binary, arguments_, { stdio: ['pipe', 'pipe', 'pipe'] });
  children.push(child);
  const record = { child, stdout: '', stderr: '', closed: false, exit: null };
  child.stdout.on('data', (data) => { record.stdout += data.toString(); });
  child.stderr.on('data', (data) => { record.stderr += data.toString(); });
  child.on('close', (status) => { record.exit = status; record.closed = true; });
  child.on('error', () => { record.closed = true; record.exit = -1; });
  return record;
}
async function waitFor(predicate, label) {
  const end = Date.now() + 30000;
  while (Date.now() < end) { if (predicate()) return; await new Promise((resolve) => setTimeout(resolve, 25)); }
  throw new Error(`Timed out: ${label}`);
}
function message(bridge, body) { bridge.child.stdin.write(`${JSON.stringify({ jsonrpc: '2.0', ...body })}\n`); }
async function response(bridge, identity) {
  await waitFor(() => bridge.stdout.trim().split('\n').some((line) => { try { return JSON.parse(line).id === identity; } catch { return false; } }), `response ${identity}`);
  return bridge.stdout.trim().split('\n').map((line) => JSON.parse(line)).find((result) => result.id === identity);
}
try {
  const login = start(['mcp', 'login', '--no-browser', '--name', 'native-e2e', '--api-url', gateway, '--organization-id', '901', '--email', owner.email]);
  await waitFor(() => login.stderr.includes('/auth/mcp/authorize?') || login.closed, 'login authorization URL');
  assert.equal(login.closed, false, 'Login exited before browser consent');
  const authorize = new URL(login.stderr.match(/http:\/\/127\.0\.0\.1:58080\/auth\/mcp\/authorize\?[^\s]+/)[0]);
  const approval = Object.fromEntries(authorize.searchParams);
  approval.organization_id = Number(approval.organization_id); approval.approve = true;
  const approved = await fetch(`${gateway}/auth/mcp/authorize`, { method: 'POST', headers: { Authorization: `Bearer ${owner.login}`, 'Content-Type': 'application/json' }, body: JSON.stringify(approval) });
  assert.equal(approved.status, 200);
  const callback = await approved.json();
  const accepted = await fetch(callback.redirect_uri);
  assert.equal(accepted.status, 200);
  await waitFor(() => login.closed, 'secure credential storage');
  assert.equal(login.exit, 0, 'Native credential storage failed');
  assert.equal(login.stdout, '', 'Login must not write protocol stdout');
  console.log('PASS: real CLI OAuth loopback → native Linux Secret Service (isolated keyring)');

  const bridge = start(['mcp', 'serve', '--name', 'native-e2e']);
  message(bridge, { id: 1, method: 'initialize', params: { protocolVersion: '2025-11-25', capabilities: {}, clientInfo: { name: 'native-cli-acceptance', version: '1' } } });
  assert.equal((await response(bridge, 1)).result.protocolVersion, '2025-11-25');
  message(bridge, { method: 'notifications/initialized' });
  message(bridge, { id: 2, method: 'tools/list' });
  assert.ok((await response(bridge, 2)).result.tools.some((tool) => tool.name === 'tokamak_usage_summary'));
  message(bridge, { id: 3, method: 'tools/call', params: { name: 'tokamak_usage_summary', arguments: { user_email: owner.email } } });
  const result = await response(bridge, 3);
  assert.equal(Boolean(result.result.isError), false);
  assert.equal(result.result.structuredContent.scope.organization_id, 901);
  assert.equal(result.result.structuredContent.data.current.request_count, 1);
  assert.equal(typeof result.result.structuredContent.data.current.estimated_cost_usd, 'string');
  message(bridge, { id: 4, method: 'tools/call', params: { name: 'tokamak_usage_summary', arguments: { user_email: 'member@example.test' } } });
  assert.equal((await response(bridge, 4)).result.isError, true);
  bridge.child.stdin.end();
  await waitFor(() => bridge.closed, 'stdio shutdown');
  assert.equal(bridge.exit, 0);
  assert.equal(bridge.stdout.trim().split('\n').length, 4, 'Stdout contains only JSON-RPC responses');
  console.log('PASS: stdio initialize/list/call/notification → auth/gateway/core; spoofed tool actor refused');

  const listed = await fetch(`${gateway}/auth/mcp/connections?organization_id=901`, { headers: { Authorization: `Bearer ${owner.login}` } });
  const connections = (await listed.json()).connections;
  for (const connection of connections.filter((entry) => !entry.revoked_at)) {
    const revoked = await fetch(`${gateway}/auth/mcp/connections/${connection.id}`, { method: 'DELETE', headers: { Authorization: `Bearer ${owner.login}` } });
    assert.equal(revoked.status, 204);
  }
  const forgotten = start(['mcp', 'forget', '--name', 'native-e2e']);
  await waitFor(() => forgotten.closed, 'forget credentials'); assert.equal(forgotten.exit, 0);
  const missing = start(['mcp', 'serve', '--name', 'native-e2e']);
  await waitFor(() => missing.closed, 'missing credentials fail closed');
  assert.equal(missing.exit, 1); assert.equal(missing.stdout, '');
  const files = await readdir(path.join(process.env.HOME, '.tokamak'));
  assert.deepEqual(files, ['mcp-native-e2e.lock']);
  console.log('PASS: revocation/local forget; no credentials in Tokamak config; missing keyring entry fails closed');
} finally { for (const child of children) { if (child.exitCode === null) child.kill('SIGTERM'); } }
