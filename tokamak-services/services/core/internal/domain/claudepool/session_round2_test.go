package claudepool

import (
	"context"
	"testing"

	"tokamak/core/internal/domain/credentialsource"
)

// Tests for a retry whose client never built is
// undone; corrupt rows are marked invalid.

func TestSession_UndoRestoresTheContactedCredential(t *testing.T) {
	repo := &fakeRepo{
		settings: &OrgSettings{OrganizationID: 7, Enabled: true, CredentialOrder: OrderPoolFirst},
		rows:     []Credential{active(1, "a"), active(2, "b")},
	}
	svc := newSvc(repo, plainCipher{})
	ctx := context.Background()
	s := svc.Begin(ctx, BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: claudeCodeShape})
	s.Observe(ctx, Observation{Status: 401})
	if next, ok := s.Next(ctx, Observation{Status: 401}); !ok || next.Secret != "b" {
		t.Fatalf("expected b, got %+v %v", next, ok)
	}
	// The client for b could not be built: nothing contacted b.
	s.Undo()
	if s.Credential().Secret != "a" {
		t.Fatalf("Undo must put the cursor back on a; got %q", s.Credential().Secret)
	}
	src, id := s.Served()
	if src != credentialsource.SourcePool || id == nil || *id != 1 {
		t.Fatalf("attribution must stay with the credential that was contacted; got %v %v", src, id)
	}
	// And the retry budget is not consumed by a retry that never happened.
	if next, ok := s.Next(ctx, Observation{Status: 401}); !ok || next.Secret != "b" {
		t.Fatalf("after Undo the same step is available again; got %+v %v", next, ok)
	}
}

func TestBegin_CorruptCiphertextIsMarkedInvalidNotJustSkipped(t *testing.T) {
	repo := &fakeRepo{
		settings: &OrgSettings{OrganizationID: 7, Enabled: true, CredentialOrder: OrderPoolFirst},
		rows:     []Credential{active(1, "bad"), active(2, "good")},
	}
	svc := newSvc(repo, plainCipher{failOn: "enc:bad"})
	s := svc.Begin(context.Background(), BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: claudeCodeShape})
	if s == nil || s.Credential().Secret != "good" {
		t.Fatalf("the corrupt row is skipped for this request; got %+v", s)
	}
	if len(repo.invalid) != 1 || repo.invalid[0] != 1 {
		t.Fatalf("a row this process cannot open under a known key is corrupt and must be marked invalid; got %v", repo.invalid)
	}
}

func TestHostAllowed(t *testing.T) {
	allow := []string{"api.anthropic.com"}
	for _, ok := range []string{"https://api.anthropic.com/v1", "HTTPS://API.ANTHROPIC.COM"} {
		if !HostAllowed(ok, allow) {
			t.Fatalf("%q should be allowed", ok)
		}
	}
	for _, bad := range []string{"http://api.anthropic.com/v1", "https://evil.example.com", "", "::not a url", "https://api.anthropic.com.evil.com"} {
		if HostAllowed(bad, allow) {
			t.Fatalf("%q must be refused", bad)
		}
	}
}
