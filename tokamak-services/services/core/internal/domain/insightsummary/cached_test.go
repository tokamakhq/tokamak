package insightsummary

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCachedDigestNeverGeneratesOrWrites(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(map[bool]string{false: "pending", true: "stale"}[cached], func(t *testing.T) {
			store, generator, service := fixture()
			day := time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC)
			service.now = func() time.Time { return day.Add(14 * time.Hour) }
			store.sessions = digestSessions(day)
			if cached {
				store.digest = &Digest{Headline: "Previously generated", GeneratedAt: day.Add(-24 * time.Hour), SourceFingerprint: "older"}
			}
			out, err := service.CachedDigest(context.Background(), DigestRequest{OrganizationID: 1, ScopeKind: ScopeOrg, Start: day.Add(-6 * 24 * time.Hour), End: day.Add(13 * time.Hour), Regenerate: true})
			if err != nil {
				t.Fatal(err)
			}
			if generator.calls != 0 || generator.dayCalls != 0 || generator.periodCalls != 0 || store.put != nil || store.putD != nil || len(store.putDays) != 0 || len(store.consumed) != 0 {
				t.Fatal("cached read generated or persisted data")
			}
			if out.Fresh || !out.Stale || out.Sessions != 5 || out.Prompts != 28 {
				t.Fatalf("cached counters: %+v", out)
			}
			if cached && out.Headline != "Previously generated" {
				t.Fatal("cached text lost")
			}
			if !cached && !out.GeneratedAt.IsZero() {
				t.Fatal("fabricated generation timestamp")
			}
		})
	}
}

func TestCachedDigestRejectsUnboundScope(t *testing.T) {
	_, _, service := fixture()
	for _, request := range []DigestRequest{{ScopeKind: ScopeOrg}, {OrganizationID: 1, ScopeKind: ScopeMember}, {OrganizationID: 1, ScopeKind: ScopeOrg, ScopeID: 9}} {
		if _, err := service.CachedDigest(context.Background(), request); !errors.Is(err, ErrScope) {
			t.Fatalf("invalid scope accepted: %v", err)
		}
	}
}
