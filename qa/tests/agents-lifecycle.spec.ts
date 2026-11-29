// Flow: Agents on service accounts (qa/flows/07-agents-lifecycle.md)
import { test, expect, type APIRequestContext } from '@playwright/test';
import { RUN_ID, type Identity, apiFor, apiWithBearer, loadState } from './fixtures';

interface AgentRecord {
  id: string;
  name: string;
  status: string;
  active_keys: number;
}

async function deleteAgent(owner: APIRequestContext, id: string): Promise<void> {
  // Soft assertions mark cleanup failures without replacing an earlier failure.
  try {
    const removed = await owner.delete(`/auth/service-accounts/${id}`);
    expect.soft(removed.status(), `cleanup agent ${id}: ${await removed.text()}`).toBe(204);
  } catch (error) {
    expect.soft(error, `cleanup agent ${id} could not reach the API`).toBeUndefined();
  }
}

test.describe('Agents on service accounts', () => {
  test('create, use, refuse account routes, disable, delete', async () => {
    const owner = await apiFor('owner');
    const name = `qa-agent-${RUN_ID}`.toLowerCase().replace(/[^a-z0-9-]/g, '-').slice(0, 40);
    let agentId: string | null = null;

    try {
      // 1. The owner creates an organization-owned agent with its first key.
      const created = await owner.post('/auth/service-accounts', {
        data: { name, description: 'QA disposable agent', first_key: { name: 'qa', expires_in_days: 1 } },
      });
      expect(created.status(), `POST /auth/service-accounts: ${await created.text()}`).toBe(201);
      const body = (await created.json()) as { agent: AgentRecord; secret: string };
      agentId = body.agent.id;
      expect(agentId).toMatch(/^sa_[0-9a-f]+$/);
      expect(body.secret, 'the secret is returned once, at creation').toMatch(/^sk_/);
      expect(body.agent, 'an agent declares no runtime; clients are observed per request').not.toHaveProperty('runtime');

      // 2. The key authenticates as the agent, not as the person who made it.
      const asAgent = await apiWithBearer(body.secret);
      const me = await asAgent.get('/v1/me/identity');
      expect(me.status(), await me.text()).toBe(200);
      const identity = (await me.json()) as Identity & { service_account_id?: string };
      expect(identity.auth_method).toBe('api_key');
      expect(identity.service_account_id).toBe(agentId);
      const models = await asAgent.get('/v1/models');
      expect(models.status(), `GET /v1/models via the agent key: ${await models.text()}`).toBe(200);

      // 3. ...and reaches no account route.
      for (const path of ['/auth/api-keys', '/auth/service-accounts']) {
        const r = await asAgent.get(path);
        expect(r.status(), `agent key on ${path}`).toBe(403);
        expect(((await r.json()) as { code?: string }).code).toBe('service_account_forbidden');
      }
      for (const path of ['/auth/api-keys', '/auth/cli/api-keys']) {
        const refused = await asAgent.post(path, { data: { name: 'forbidden-management', kind: 'management' } });
        expect(refused.status(), `agent key cannot mint credentials through ${path}`).toBe(403);
        expect(((await refused.json()) as { code?: string }).code).toBe('service_account_forbidden');
      }

      // 5. Disabling refuses the key at once; enabling restores it.
      expect((await owner.post(`/auth/service-accounts/${agentId}/disable`)).status()).toBe(200);
      expect((await asAgent.get('/v1/models')).status(), 'a disabled agent key is refused').toBe(401);
      expect((await owner.post(`/auth/service-accounts/${agentId}/enable`)).status()).toBe(200);
      expect((await asAgent.get('/v1/models')).status()).toBe(200);
      await asAgent.dispose();

      // 6. Delete revokes the key.
      expect((await owner.delete(`/auth/service-accounts/${agentId}`)).status()).toBe(204);
      const deletedAgent = agentId;
      agentId = null;
      const after = await apiWithBearer(body.secret);
      expect((await after.get('/v1/models')).status(), 'a deleted agent key is refused').toBe(401);
      await after.dispose();
      expect((await owner.get(`/auth/service-accounts/${deletedAgent}`)).status()).toBe(404);
    } finally {
      if (agentId) await deleteAgent(owner, agentId);
      await owner.dispose();
    }
  });

  test('a plain member can list agents but cannot create or manage one', async () => {
    const state = loadState();
    test.skip(!state.roles.includes('member'), 'no member credential; provide E2E_MEMBER_API_KEY or E2E_MEMBER_SESSION_TOKEN');
    test.skip(state.personas.member?.orgRole.toLowerCase() !== 'member', 'the denied row requires a plain member');
    const owner = await apiFor('owner');
    const member = await apiFor('member');
    let agentId: string | undefined;
    try {
      const created = await owner.post('/auth/service-accounts', {
        data: { name: `qa-member-${RUN_ID}`, first_key: { name: 'qa', expires_in_days: 1 } },
      });
      expect(created.status(), await created.text()).toBe(201);
      agentId = ((await created.json()) as { agent: AgentRecord }).agent.id;
      const list = await member.get('/auth/service-accounts');
      expect(list.status(), await list.text()).toBe(200);
      const listed = (await list.json()) as { can_manage: boolean; agents: AgentRecord[] };
      expect(listed.can_manage).toBe(false);
      expect(listed.agents.some((a) => a.id === agentId)).toBe(true);
      const denied = await member.post('/auth/service-accounts', { data: { name: `qa-denied-${RUN_ID}` } });
      expect(denied.status()).toBe(403);
      expect((await member.get(`/auth/service-accounts/${agentId}/keys`)).status()).toBe(403);
    } finally {
      if (agentId) await deleteAgent(owner, agentId);
      await owner.dispose();
      await member.dispose();
    }
  });
});
