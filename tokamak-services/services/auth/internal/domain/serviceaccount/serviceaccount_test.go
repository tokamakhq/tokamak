package serviceaccount

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestNormalizeName(t *testing.T) {
	cases := map[string]string{
		"release-bot":  "release-bot",
		"  CI-Runner ": "ci-runner",
		"a1b":          "a1b",
	}
	for in, want := range cases {
		got, err := NormalizeName(in)
		if err != nil || got != want {
			t.Fatalf("NormalizeName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "ab", "-bot", "bot-", "has space", "under_score", "a--b", strings.Repeat("a", 41)} {
		if _, err := NormalizeName(bad); !errors.Is(err, ErrInvalidName) {
			t.Fatalf("NormalizeName(%q) err = %v, want ErrInvalidName", bad, err)
		}
	}
}

func TestNormalizeDescription(t *testing.T) {
	if d, err := NormalizeDescription("  checks deploys  "); err != nil || d != "checks deploys" {
		t.Fatalf("got %q, %v", d, err)
	}
	if _, err := NormalizeDescription(strings.Repeat("é", MaxDescriptionRunes+1)); !errors.Is(err, ErrInvalidDescription) {
		t.Fatalf("over-long purpose err = %v", err)
	}
	if _, err := NormalizeDescription(strings.Repeat("é", MaxDescriptionRunes)); err != nil {
		t.Fatalf("purpose at the limit must pass: %v", err)
	}
}

func TestPublicID(t *testing.T) {
	id, err := NewPublicID()
	if err != nil || !ValidPublicID(id) {
		t.Fatalf("NewPublicID() = %q, %v", id, err)
	}
	for _, bad := range []string{"", "sa_", "sa_XYZ12345", "claude_code", "custom:0123456789abcdef", "sa_0123"} {
		if ValidPublicID(bad) {
			t.Fatalf("ValidPublicID(%q) = true", bad)
		}
	}
}

func TestStatus(t *testing.T) {
	now := time.Now()
	if (Account{}).Status() != "active" {
		t.Fatal("zero account should be active")
	}
	if (Account{DisabledAt: &now}).Status() != "disabled" {
		t.Fatal("disabled")
	}
	if (Account{DisabledAt: &now, DeletedAt: &now}).Status() != "deleted" {
		t.Fatal("deleted wins")
	}
}

// Authority follows the agent's owner: org agents need org standing, a team's
// agents need standing at that exact team (or the org).
func TestAuthority(t *testing.T) {
	orgAdmin := Authority{Organization: true}
	teamLead := Authority{Teams: map[int64]bool{7: true}}
	member := Authority{}

	for _, tc := range []struct {
		name    string
		a       Authority
		team    int64
		allowed bool
		refusal error
	}{
		{"org admin, org agent", orgAdmin, 0, true, nil},
		{"org admin, any team", orgAdmin, 9, true, nil},
		{"team lead, own team", teamLead, 7, true, nil},
		{"team lead, org agent", teamLead, 0, false, ErrOrgAgentNotPermitted},
		{"team lead, other team", teamLead, 9, false, ErrTeamAgentNotPermitted},
		{"member, org agent", member, 0, false, ErrOrgAgentNotPermitted},
		{"member, team agent", member, 7, false, ErrTeamAgentNotPermitted},
		{"negative team id", teamLead, -7, false, ErrTeamAgentNotPermitted},
	} {
		if got := tc.a.CanCreateIn(tc.team); got != tc.allowed {
			t.Fatalf("%s: CanCreateIn(%d) = %v", tc.name, tc.team, got)
		}
		if got := tc.a.CanManage(Account{TeamID: tc.team}); got != tc.allowed {
			t.Fatalf("%s: CanManage = %v", tc.name, got)
		}
		if err := tc.a.Refusal(tc.team); !errors.Is(err, tc.refusal) || (tc.refusal == nil) != (err == nil) {
			t.Fatalf("%s: Refusal = %v, want %v", tc.name, err, tc.refusal)
		}
	}
	if !orgAdmin.Any() || !teamLead.Any() || member.Any() {
		t.Fatal("Any: org admin and team lead may create somewhere, a member nowhere")
	}
}

func TestNormalizeCaptureMode(t *testing.T) {
	for raw, want := range map[string]string{"": "inherit", "inherit": "inherit", "Metadata_Only": "metadata_only", " off ": "off"} {
		got, err := NormalizeCaptureMode(raw)
		if err != nil || string(got) != want {
			t.Fatalf("NormalizeCaptureMode(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"full", "metadata", "disabled"} {
		if _, err := NormalizeCaptureMode(raw); !errors.Is(err, ErrInvalidCaptureMode) {
			t.Fatalf("NormalizeCaptureMode(%q) err = %v", raw, err)
		}
	}
}
