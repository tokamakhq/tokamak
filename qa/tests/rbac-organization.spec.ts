// Flow: RBAC on organization routes (qa/flows/04-rbac-organization.md)
import { test, expect } from '@playwright/test';
import { effectiveOrganizationID } from './identity';
import { type Identity, type OrgMembership, anonymousApi, apiFor, loadState } from './fixtures';

const ME_ROUTES = ['/v1/me/identity', '/v1/me/organizations'];
const ADMIN_ROUTES = ['/v1/admin/active-org/settings', '/v1/admin/active-org/members', '/v1/admin/active-org/usage'];

test.describe('RBAC: organization routes', () => {
  test('the owner reaches every org-scoped read', async () => {
    const state = loadState();
    const api = await apiFor('owner');
    for (const route of [...ME_ROUTES, ...ADMIN_ROUTES]) {
      const r = await api.get(route);
      expect(r.status(), `owner GET ${route}: ${(await r.text()).slice(0, 200)}`).toBe(200);
    }
    const orgs = await api.get('/v1/me/organizations');
    const list = ((await orgs.json()) as { data?: OrgMembership[] }).data ?? [];
    const here = list.find((o) => o.public_id === state.org.publicId);
    expect(here, `memberships include ${state.org.publicId}`).toBeTruthy();
    expect(['owner', 'admin'], 'the owner login has admin standing').toContain(here!.role.toLowerCase());
    const identity = (await (await api.get('/v1/me/identity')).json()) as Identity;
    expect(effectiveOrganizationID(identity), 'the credential acts in the expected organization').toBe(state.org.id);
    await api.dispose();
  });

  test('a member reads the roster but cannot read administrative settings or usage', async () => {
    const state = loadState();
    test.skip(!state.roles.includes('member'), 'no member session on this deployment (E2E_MEMBER_API_KEY or E2E_MEMBER_EMAIL/PASSWORD)');
    const role = state.personas.member?.orgRole.toLowerCase();
    test.skip(
      role === 'owner' || role === 'admin',
      `the "member" login is a ${role} of the organization; the denied row needs a plain member`,
    );
    const api = await apiFor('member');
    for (const route of ME_ROUTES) {
      const r = await api.get(route);
      expect(r.status(), `member GET ${route}: ${(await r.text()).slice(0, 200)}`).toBe(200);
    }
    const orgs = await api.get('/v1/me/organizations');
    const list = ((await orgs.json()) as { data?: OrgMembership[] }).data ?? [];
    expect(list.some((o) => o.public_id === state.org.publicId), 'the member belongs to the same organization').toBe(true);
    const roster = await api.get('/v1/admin/active-org/members');
    expect(roster.status(), 'org.members.view allows member roster reads').toBe(200);
    for (const route of ADMIN_ROUTES.filter((path) => !path.endsWith('/members'))) {
      const r = await api.get(route);
      expect(r.status(), `member must be refused GET ${route}: ${(await r.text()).slice(0, 200)}`).toBe(403);
    }
    await api.dispose();
  });

  test('no credential, no data', async () => {
    const api = await anonymousApi();
    for (const route of [...ME_ROUTES, ...ADMIN_ROUTES]) {
      const r = await api.get(route);
      expect(r.status(), `anonymous GET ${route}: ${(await r.text()).slice(0, 200)}`).toBe(401);
    }
    await api.dispose();
  });

  test('the public surface stays public', async () => {
    const api = await anonymousApi();
    for (const route of ['/healthz', '/v1/auth-config']) {
      const r = await api.get(route);
      expect(r.status(), `anonymous GET ${route}: ${(await r.text()).slice(0, 200)}`).toBe(200);
    }
    await api.dispose();
  });
});
