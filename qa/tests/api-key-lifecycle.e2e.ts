// Flow: API key lifecycle (qa/flows/03-api-key-lifecycle.md)
//
// An API flow: no browser beyond the gateway origin, no model. The plan's
// five scenarios, with the revoke in `finally` — opened before the first
// check on the minted key — so nothing usable is left behind even when an
// assertion fails.
import { test, expect } from 'e2e';
import { z } from 'zod';
import { apiUrl, ownerBearer, whoami } from './_api.js';

const Key = z.object({
  id: z.string(),
  name: z.string(),
  status: z.enum(['active', 'revoked']),
  key: z.string().startsWith('sk_live_').optional(),
  organization_id: z.number().optional(),
  revoked_at: z.string().nullable().optional(),
});

test('API key lifecycle: mint, listed, authenticates, revoke, refused', { tags: ['api'] }, async () => {
  const API = apiUrl();
  const bearer = await ownerBearer();
  const owner = { authorization: `Bearer ${bearer}`, 'content-type': 'application/json' };
  const me = await whoami(bearer);
  const orgs = (await (await fetch(`${API}/v1/me/organizations`, { headers: owner })).json()) as { data?: { id: number; active: boolean }[] };
  const org = (orgs.data ?? []).find((o) => o.active) ?? (orgs.data ?? [])[0];
  expect(org, 'the owner is active in an organization').toBeDefined();

  const name = `qa-key-${Date.now().toString(36)}`;
  const created = await fetch(`${API}/auth/api-keys`, { method: 'POST', headers: owner, body: JSON.stringify({ name, organization_id: org!.id }) });
  // Capture the id BEFORE any check: a 201 whose body fails a check below is
  // still a live sk_live_ key, and the finally must be able to revoke it.
  // A non-JSON body (a proxy's HTML 502, a plain-text 4xx) parses to {} so the
  // status assertion below reports the failure instead of a SyntaxError.
  const body = (await created.json().catch(() => ({}))) as { id?: string };
  const keyId = body.id;
  let revoked = false;
  const revoke = async () => {
    if (!keyId || revoked) return;
    await fetch(`${API}/auth/api-keys/${keyId}`, { method: 'DELETE', headers: owner }).catch(() => {});
    revoked = true;
  };
  try {
    expect(created.status, 'POST /auth/api-keys creates the disposable key').toBe(201);
    const minted = expect(body).toMatchSchema(Key);                          // 1 mint: 201, active, sk_live_
    expect(minted.status).toBe('active');
    expect(minted.key, 'the secret is returned once, at creation').toBeDefined();
    expect(minted.organization_id, 'the key is scoped to the organization the flows act in').toBe(org!.id);

    const list = (await (await fetch(`${API}/auth/api-keys`, { headers: owner })).json()) as { items?: { id: string; key?: string }[] };
    const listed = (list.items ?? []).find((k) => k.id === minted.id);
    expect(listed, `the list names ${name}`).toBeDefined();                  // 2 listed…
    expect(listed?.key, 'the list never carries the secret').toBeUndefined(); //   …without the secret

    const asKey = await fetch(`${API}/v1/me/identity`, { headers: { authorization: `Bearer ${minted.key}` } });
    expect(asKey.status, 'identity via the key').toBe(200);                  // 3 authenticates as its owner
    const identity = (await asKey.json()) as { auth_method?: string; api_key_id?: string; email?: string };
    expect(identity.auth_method).toBe('api_key');
    expect(identity.api_key_id).toBe(minted.id);
    expect(identity.email).toBe(me.email);
    const models = await fetch(`${API}/v1/models`, { headers: { authorization: `Bearer ${minted.key}` } });
    expect(models.status, 'GET /v1/models via the key').toBe(200);
    const viaHeader = await fetch(`${API}/v1/models`, { headers: { 'x-api-key': minted.key! } });
    expect(viaHeader.status, 'GET /v1/models via x-api-key').toBe(200);     //   …and through the x-api-key header

    const del = await fetch(`${API}/auth/api-keys/${minted.id}`, { method: 'DELETE', headers: owner });
    expect(del.status, `DELETE /auth/api-keys/${minted.id}`).toBe(204);     // 4 revoke
    revoked = true;
    const after = expect(await (await fetch(`${API}/auth/api-keys/${minted.id}`, { headers: owner })).json()).toMatchSchema(Key);
    expect(after.status).toBe('revoked');
    expect(after.revoked_at, 'revocation is timestamped').toBeTruthy();

    const refused = await fetch(`${API}/v1/models`, { headers: { authorization: `Bearer ${minted.key}` } });
    expect(refused.status, 'a revoked key must be refused').toBe(401);      // 5 refused
    const refusedHeader = await fetch(`${API}/v1/models`, { headers: { 'x-api-key': minted.key! } });
    expect(refusedHeader.status, 'a revoked key is refused as x-api-key too').toBe(401);
  } finally {
    await revoke();
  }
});
