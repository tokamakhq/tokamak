package orgcredential

import (
	"context"
	"errors"
	"testing"
)

// OrgHasNoKeys is what the model gate asks before exempting an unknown model
// from traffic-guard: it must say "no keys" only when Route would answer nil
// for every model, and "might" on any doubt.
func TestOrgHasNoKeysAgreesWithRoute(t *testing.T) {
	ctx := context.Background()
	svc, repo := newTestService(t)

	if !svc.OrgHasNoKeys(ctx, org) {
		t.Fatal("an organization with no stored key has no keys")
	}
	if !svc.OrgHasNoKeys(ctx, 0) {
		t.Fatal("no organization, no keys")
	}

	repo.creds[1] = &Credential{ID: 1, OrganizationID: org, Kind: "anthropic", Status: StatusActive}
	svc.hasKeys.Delete(org) // the 15 s negative entry would otherwise answer
	if svc.OrgHasNoKeys(ctx, org) {
		t.Fatal("an organization with a stored key might route")
	}

	// A failed count is doubt, not absence, and is not cached.
	svc.hasKeys.Delete(org)
	repo.failCount = errors.New("database down")
	if svc.OrgHasNoKeys(ctx, org) {
		t.Fatal("a failed lookup must read as 'might route'")
	}
	repo.failCount = nil

	// BYOK switched off for the organization: Route answers nil, so no keys.
	off := NewService(repo, fakeCipher{}, fakeProber{}, fakeFeatures{}, Config{})
	if !off.OrgHasNoKeys(ctx, org) {
		t.Fatal("BYOK off means no usable key")
	}
	// No cipher: no stored key can be read, Route answers nil.
	noCipher := NewService(repo, nil, fakeProber{}, fakeFeatures{org: true}, Config{})
	if !noCipher.OrgHasNoKeys(ctx, org) {
		t.Fatal("without a cipher no key can serve")
	}
}
