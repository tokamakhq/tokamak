package invitemail

import (
	"context"
	"strings"
	"testing"
)

func TestAccountMailSendsBothPartsForEveryFlow(t *testing.T) {
	cases := []struct {
		name    string
		send    func(s *Sender) error
		wantAll []string // substrings that must appear in both parts
	}{
		{
			name: "verification",
			send: func(s *Sender) error {
				return s.SendEmailVerification(context.Background(), "person@example.invalid", "Dana", "tok-1")
			},
			wantAll: []string{"verify-email", "tok-1"},
		},
		{
			name: "password reset",
			send: func(s *Sender) error {
				return s.SendPasswordReset(context.Background(), "person@example.invalid", "Dana", "tok-2")
			},
			wantAll: []string{"reset-password", "tok-2"},
		},
		{
			name: "account exists",
			send: func(s *Sender) error {
				return s.SendAccountExists(context.Background(), "person@example.invalid", "Dana")
			},
			wantAll: []string{"/login"},
		},
		{
			name: "login code",
			send: func(s *Sender) error {
				return s.SendLoginCode(context.Background(), "person@example.invalid", "482951", "chal-1", "secret-1")
			},
			wantAll: []string{"482", "951", "chal-1", "secret-1"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sender, messages := localSMTPSink(t, "http://localhost:33001")
			if err := tc.send(sender); err != nil {
				t.Fatal(err)
			}
			parts := receiveMultipart(t, messages)
			for _, want := range tc.wantAll {
				if !strings.Contains(parts.plain, want) {
					t.Errorf("plain part missing %q", want)
				}
				if !strings.Contains(parts.html, want) {
					t.Errorf("html part missing %q", want)
				}
			}
			if !strings.Contains(parts.html, "<!doctype html>") {
				t.Error("html part is not a full HTML document")
			}
		})
	}
}

// TestAccountMailEscapesHostileName is the security regression test: a
// display name is caller-supplied (whatever a user typed as their own
// name), and must never be able to inject markup into the HTML part.
func TestAccountMailEscapesHostileName(t *testing.T) {
	const hostileName = `<img src=x onerror=alert(1)>`
	sender, messages := localSMTPSink(t, "http://localhost:33001")
	if err := sender.SendEmailVerification(context.Background(), "person@example.invalid", hostileName, "tok-1"); err != nil {
		t.Fatal(err)
	}
	parts := receiveMultipart(t, messages)
	if strings.Contains(parts.html, "<img src=x") {
		t.Fatal("html part rendered a display name as unescaped markup")
	}
	if !strings.Contains(parts.html, "&lt;img") {
		t.Fatal("html part did not html-escape the display name")
	}
}

func TestAccountMailRejectsInvalidRecipient(t *testing.T) {
	sender, _ := localSMTPSink(t, "http://localhost:33001")
	if err := sender.SendEmailVerification(context.Background(), "not-an-address", "Dana", "tok-1"); err == nil {
		t.Fatal("expected an error for an invalid recipient address")
	}
	if err := sender.SendEmailVerification(context.Background(), "person@example.invalid\r\nBcc: other@example.invalid", "Dana", "tok-1"); err == nil {
		t.Fatal("expected an error for a recipient carrying a header injection attempt")
	}
}
