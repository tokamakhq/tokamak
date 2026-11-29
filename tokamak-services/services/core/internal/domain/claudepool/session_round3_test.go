package claudepool

import (
	"context"
	"testing"
)

// A rolling key rotation must never retire healthy rows.

// During a rolling deploy an older pod meets rows the newer pods' rekey job has
// already rewritten under a key id it does not hold. That is a rotation
// artefact, not corruption: skip the row for this request, never invalidate it.
func TestBegin_UnknownKeyIDIsSkippedNotInvalidated(t *testing.T) {
	rotated := active(1, "new")
	rotated.KeyID = "v2" // plainCipher only holds v1 and legacy-mps
	repo := &fakeRepo{
		settings: &OrgSettings{OrganizationID: 7, Enabled: true, CredentialOrder: OrderPoolFirst},
		rows:     []Credential{rotated, active(2, "old")},
	}
	svc := newSvc(repo, plainCipher{})
	s := svc.Begin(context.Background(), BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: claudeCodeShape})
	if s == nil || s.Credential() == nil || s.Credential().Secret != "old" {
		t.Fatalf("the request must be served by the row this pod can open; got %+v", s)
	}
	if len(repo.invalid) != 0 {
		t.Fatalf("a row under a key id this process does not hold must not be invalidated; got %v", repo.invalid)
	}
}

type rowsRekeyRepo struct {
	fakeRepo
	rows    []Credential
	updated []int64
}

func (r *rowsRekeyRepo) ListForRekey(_ context.Context, _ string, _ []string, _ int) ([]Credential, error) {
	return r.rows, nil
}

func (r *rowsRekeyRepo) UpdateCiphertext(_ context.Context, id int64, _, _ string) error {
	r.updated = append(r.updated, id)
	return nil
}

// The rekey sweep runs with no request behind it. A decrypt failure there —
// typically a pod booted with a wrong or stale MODEL_PROVIDER_SECRET — leaves
// the row exactly as it was for the next sweep; it must never turn every
// migrated credential invalid in one pass.
func TestService_RekeyLeavesUndecryptableRowsUntouched(t *testing.T) {
	legacy := active(1, "bad")
	legacy.KeyID = LegacyKeyID
	fine := active(2, "fine")
	fine.KeyID = LegacyKeyID
	repo := &rowsRekeyRepo{rows: []Credential{legacy, fine}}
	svc := NewService(repo, plainCipher{failOn: "enc:bad"}, nil, Config{PlatformEnabled: true})
	n, err := svc.Rekey(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 || len(repo.updated) != 1 || repo.updated[0] != 2 {
		t.Fatalf("the decryptable row is rewritten (n=%d updated=%v)", n, repo.updated)
	}
	if len(repo.invalid) != 0 {
		t.Fatalf("rekey must not invalidate rows it cannot open; got %v", repo.invalid)
	}
}
