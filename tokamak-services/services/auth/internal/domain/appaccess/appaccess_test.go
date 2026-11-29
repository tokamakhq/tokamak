package appaccess

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestParseRegistry(t *testing.T) {
	r, err := ParseRegistry(" example-app=example-app=Example app , reports=reports-client ")
	if err != nil {
		t.Fatal(err)
	}
	if apps := r.All(); len(apps) != 2 || apps[0].Name != "Example app" || apps[1].Name != "reports" || apps[1].ClientID != "reports-client" {
		t.Fatalf("registry: %+v", apps)
	}
	if empty, err := ParseRegistry(""); err != nil || len(empty.All()) != 0 {
		t.Fatalf("empty registry: %v %v", empty, err)
	}
	for _, bad := range []string{"example-app", "Work=client", "a=client", "x1=", "dup=a,dup=b", "one=same,two=same"} {
		if _, err := ParseRegistry(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestByAudience(t *testing.T) {
	r, _ := ParseRegistry("example-app=example-app,reports=reports-client")
	if app, ok := r.ByAudience([]string{"account", "example-app"}); !ok || app.ID != "example-app" {
		t.Fatalf("one application in the audience: %v %v", app, ok)
	}
	for _, aud := range [][]string{nil, {"account"}, {"tokamak-client"}, {"example-app", "reports-client"}} {
		if _, ok := r.ByAudience(aud); ok {
			t.Errorf("audience %v resolved", aud)
		}
	}
}

func TestNormalizeScopes(t *testing.T) {
	got, err := NormalizeScopes([]string{"tokamak.usage.read", " tokamak.insights.read", "tokamak.usage.read"})
	if err != nil || !slices.Equal(got, []string{"tokamak.insights.read", "tokamak.usage.read"}) {
		t.Fatalf("normalized: %v %v", got, err)
	}
	for _, bad := range [][]string{nil, {}, {"tokamak.insights.summaries.read"}, {"admin"}} {
		if _, err := NormalizeScopes(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestCursor(t *testing.T) {
	c, err := ParseCursor("12345.67")
	if err != nil || c.TxID != 12345 || c.ID != 67 || c.String() != "12345.67" {
		t.Fatalf("cursor: %+v %v", c, err)
	}
	if c, err := ParseCursor(""); err != nil || c != (Cursor{}) {
		t.Fatalf("empty cursor: %+v %v", c, err)
	}
	for _, bad := range []string{"12", "a.b", "1.-2", "-1.2", "1.2.3"} {
		if _, err := ParseCursor(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestDecide(t *testing.T) {
	live := OrganizationFacts{MembershipID: 4, ApplicationOn: true}
	cases := []struct {
		name   string
		facts  OrganizationFacts
		result string
		reason string
	}{
		{"member, enabled", live, ResultAllow, ""},
		{"not a member", OrganizationFacts{ApplicationOn: true}, ResultDeny, ReasonNotMember},
		{"archived", OrganizationFacts{MembershipID: 4, ApplicationOn: true, Archived: true}, ResultDeny, ReasonOrganizationArchived},
		{"application off", OrganizationFacts{MembershipID: 4}, ResultDeny, ReasonApplicationNotEnabled},
	}
	for _, tc := range cases {
		if result, reason := Decide(tc.facts); result != tc.result || reason != tc.reason {
			t.Errorf("%s: %s/%s, want %s/%s", tc.name, result, reason, tc.result, tc.reason)
		}
	}
}

func TestValidUntil(t *testing.T) {
	now := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	if got := ValidUntil(now, 5*time.Minute, now.Add(time.Hour)); !got.Equal(now.Add(5 * time.Minute)) {
		t.Fatalf("ttl bound: %v", got)
	}
	if got := ValidUntil(now, 5*time.Minute, now.Add(2*time.Minute)); !got.Equal(now.Add(2 * time.Minute)) {
		t.Fatalf("an answer must not outlive its token: %v", got)
	}
	if got := ValidUntil(now, 5*time.Minute, time.Time{}); !got.Equal(now.Add(5 * time.Minute)) {
		t.Fatalf("no token expiry: %v", got)
	}
}

func TestDays(t *testing.T) {
	if d, err := Days(0, 90, 365); err != nil || d != 90 {
		t.Fatalf("default: %d %v", d, err)
	}
	for _, bad := range []int{-1, 366} {
		if _, err := Days(bad, 90, 365); !errors.Is(err, ErrInvalid) {
			t.Errorf("%d accepted", bad)
		}
	}
}
