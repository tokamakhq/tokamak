import assert from 'node:assert/strict';
import { test } from 'node:test';
import { effectiveOrganizationID } from '../tests/identity.ts';

test('a session with no explicit organization uses the server-resolved default', () => {
  const session = { id: '12', email: 'qa@example.invalid', auth_method: 'jwt', organization_id: 0, active_organization_id: 7 };
  assert.equal(effectiveOrganizationID(session), 7);
});

test('an API key binding wins over a different browser selection', () => {
  const key = { id: '12', email: 'qa@example.invalid', auth_method: 'api_key', organization_id: 3, active_organization_id: 7 };
  assert.equal(effectiveOrganizationID(key), 3);
});

test('an omitted organization field still uses the resolved active organization', () => {
  assert.equal(effectiveOrganizationID({ active_organization_id: 7 }), 7);
});

test('absent and zero scopes stay unresolved', () => {
  for (const identity of [undefined, {}, { organization_id: 0 }, { organization_id: 0, active_organization_id: 0 }]) {
    assert.equal(effectiveOrganizationID(identity), undefined);
  }
});
