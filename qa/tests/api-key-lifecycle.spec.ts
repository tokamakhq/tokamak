// Flow: API key lifecycle (qa/flows/03-api-key-lifecycle.md)
import { test, expect } from '@playwright/test';
import { RUN_ID, type ApiKeyRecord, type Identity, apiFor, apiWithBearer, loadState } from './fixtures';

test.describe('API key lifecycle', () => {
  test('mint, use, revoke, refuse', async () => {
    const state = loadState();
    const owner = await apiFor('owner');
    const name = `qa-key-${RUN_ID}`;
    let id: string | null = null;
    let revoked = false;

    try {
      // 1. Mint.
      const created = await owner.post('/auth/api-keys', { data: { name, organization_id: state.org.id } });
      expect(created.status(), 'POST /auth/api-keys creates the disposable key').toBe(201);
      const key = (await created.json()) as ApiKeyRecord;
      id = key.id;
      expect(key.name).toBe(name);
      expect(key.status).toBe('active');
      expect(key.key, 'the secret is returned once, at creation').toMatch(/^sk_live_/);
      expect(key.organization_id, 'the key is scoped to the organization the flows act in').toBe(state.org.id);
      const secret = key.key as string;

      // 2. Listed, without the secret.
      const list = await owner.get('/auth/api-keys');
      expect(list.status(), await list.text()).toBe(200);
      const items = ((await list.json()) as { items?: ApiKeyRecord[] }).items ?? [];
      const listed = items.find((k) => k.id === id);
      expect(listed, `the list names ${name}`).toBeTruthy();
      expect(listed?.name).toBe(name);
      expect(listed?.key, 'the list never carries the secret').toBeUndefined();

      // 3. The key authenticates as its owner.
      const asKey = await apiWithBearer(secret);
      const me = await asKey.get('/v1/me/identity');
      expect(me.status(), `identity via the key: ${await me.text()}`).toBe(200);
      const identity = (await me.json()) as Identity;
      expect(identity.auth_method).toBe('api_key');
      expect(identity.api_key_id).toBe(id);
      expect(identity.email).toBe(state.personas.owner?.email);

      const models = await asKey.get('/v1/models');
      expect(models.status(), `GET /v1/models via bearer key: ${await models.text()}`).toBe(200);
      expect(((await models.json()) as { object?: string }).object).toBe('list');
      await asKey.dispose();

      const viaHeader = await owner.get('/v1/models', {
        headers: { Authorization: '', 'x-api-key': secret },
      });
      expect(viaHeader.status(), `GET /v1/models via x-api-key: ${await viaHeader.text()}`).toBe(200);

      // 4. Revoke.
      const del = await owner.delete(`/auth/api-keys/${id}`);
      expect(del.status(), `DELETE /auth/api-keys/${id}: ${await del.text()}`).toBe(204);
      revoked = true;
      const after = await owner.get(`/auth/api-keys/${id}`);
      expect(after.status(), await after.text()).toBe(200);
      const record = (await after.json()) as ApiKeyRecord;
      expect(record.status).toBe('revoked');
      expect(record.revoked_at, 'revocation is timestamped').toBeTruthy();

      // 5. Refused.
      const refused = await apiWithBearer(secret);
      const r = await refused.get('/v1/models');
      expect(r.status(), 'a revoked key must be refused').toBe(401);
      await refused.dispose();
    } finally {
      if (id && !revoked) {
        // Leave nothing usable behind, even when an assertion above failed.
        await owner.delete(`/auth/api-keys/${id}`).catch(() => {});
      }
      await owner.dispose();
    }
  });
});
