package invitemail

import (
	"bufio"
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/textproto"
	"strconv"
	"strings"
	"testing"
	"time"

	"tokamak/auth/internal/domain/invite"
)

func TestInvitationSMTPValidatesConfiguration(t *testing.T) {
	if sender, err := New(Config{}); sender != nil || err != nil {
		t.Fatal("unconfigured mail should be explicit and disabled")
	}
	valid := Config{Host: "localhost", Port: 1025, From: "Tokamak <mail@example.invalid>", AppURL: "http://localhost:33001"}
	for _, change := range []func(*Config){
		func(c *Config) { c.AppURL = "http://untrusted.example" },
		func(c *Config) { c.From = "mail@example.invalid\r\nBcc: other@example.invalid" },
		func(c *Config) { c.Username = "user"; c.Password = "local-test" },
		func(c *Config) { c.AppURL = "https://user:password@example.invalid" },
	} {
		bad := valid
		change(&bad)
		if _, err := New(bad); err == nil {
			t.Fatal("invalid mail configuration accepted")
		}
	}
}

// localSMTPSink starts a minimal, single-message SMTP fixture on 127.0.0.1
// and returns the configured Sender plus a channel receiving each raw
// message its DATA command carries. Shared by every test in this package
// that needs to inspect what actually gets sent over the wire.
func localSMTPSink(t *testing.T, appURL string) (*Sender, <-chan string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	messages := make(chan string, 4)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				reader := textproto.NewReader(bufio.NewReader(conn))
				writer := textproto.NewWriter(bufio.NewWriter(conn))
				_ = writer.PrintfLine("220 local fixture")
				for {
					line, err := reader.ReadLine()
					if err != nil {
						return
					}
					switch {
					case strings.HasPrefix(line, "EHLO"), strings.HasPrefix(line, "HELO"), strings.HasPrefix(line, "MAIL"), strings.HasPrefix(line, "RCPT"):
						_ = writer.PrintfLine("250 OK")
					case line == "DATA":
						_ = writer.PrintfLine("354 Send message")
						data, err := reader.ReadDotBytes()
						if err != nil {
							return
						}
						messages <- string(data)
						_ = writer.PrintfLine("250 Accepted")
					case line == "QUIT":
						_ = writer.PrintfLine("221 Bye")
						return
					default:
						_ = writer.PrintfLine("500 Unsupported")
					}
				}
			}()
		}
	}()
	_, portText, _ := net.SplitHostPort(listener.Addr().String())
	port, _ := strconv.Atoi(portText)
	sender, err := New(Config{Host: "127.0.0.1", Port: port, From: "Tokamak <mail@example.invalid>", AppURL: appURL})
	if err != nil {
		t.Fatal(err)
	}
	return sender, messages
}

// mailParts is the two decoded bodies of a multipart/alternative message
// this package sent, plus its headers.
type mailParts struct {
	header      mail.Header
	plain, html string
}

func receiveMultipart(t *testing.T, messages <-chan string) mailParts {
	t.Helper()
	select {
	case raw := <-messages:
		msg, err := mail.ReadMessage(strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		mediaType, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
		if err != nil || !strings.HasPrefix(mediaType, "multipart/") {
			t.Fatalf("expected a multipart message, got Content-Type %q (err %v)", msg.Header.Get("Content-Type"), err)
		}
		reader := multipart.NewReader(msg.Body, params["boundary"])
		var out mailParts
		out.header = msg.Header
		for {
			part, err := reader.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := io.ReadAll(quotedprintable.NewReader(part))
			if err != nil {
				t.Fatal(err)
			}
			switch part.Header.Get("Content-Type") {
			case "text/plain; charset=UTF-8":
				out.plain = string(decoded)
			case "text/html; charset=UTF-8":
				out.html = string(decoded)
			default:
				t.Fatalf("unexpected part Content-Type %q", part.Header.Get("Content-Type"))
			}
		}
		if out.plain == "" || out.html == "" {
			t.Fatal("message is missing its plain or html part")
		}
		return out
	case <-time.After(time.Second):
		t.Fatal("local sink received no message")
		return mailParts{}
	}
}

func TestInvitationSMTPDeliversBothPartsToLocalSink(t *testing.T) {
	sender, messages := localSMTPSink(t, "http://localhost:33001")
	expires := time.Now().Add(time.Hour)
	err := sender.SendInvitation(context.Background(), invite.Invite{
		Email: "recipient@example.invalid", InviteToken: "fixture-token",
		OrganizationName: "Atlas\r\nTeam", RoleName: invite.RoleMember,
		TeamIDs: []int64{1}, ExpiresAt: &expires,
	})
	if err != nil {
		t.Fatal(err)
	}
	parts := receiveMultipart(t, messages)
	if parts.header.Get("To") != "<recipient@example.invalid>" {
		t.Fatalf("unexpected recipient header %q", parts.header.Get("To"))
	}
	const link = "http://localhost:33001/invites/fixture-token"
	if !strings.Contains(parts.plain, link) || !strings.Contains(parts.plain, "recipient@example.invalid") {
		t.Fatal("plain part missing invitation context")
	}
	if !strings.Contains(parts.html, link) || !strings.Contains(parts.html, "recipient@example.invalid") {
		t.Fatal("html part missing invitation context")
	}
	if strings.Contains(parts.html, "Atlas\r\nTeam") || strings.Contains(parts.html, "Atlas\nTeam") || strings.Contains(parts.html, "Atlas\rTeam") {
		t.Fatal("html part leaked an unsanitized organization name")
	}
	if !strings.Contains(parts.html, "Atlas") || !strings.Contains(parts.html, "Team") {
		t.Fatal("html part is missing the organization name")
	}
}

// TestInvitationSMTPEscapesHostileOrganizationName is the actual regression
// test for the thing that matters: a prior version of this package only
// ever sent plain text, so an organization name could contain anything
// without consequence. The HTML part must html-escape it instead of
// rendering it as markup.
func TestInvitationSMTPEscapesHostileOrganizationName(t *testing.T) {
	sender, messages := localSMTPSink(t, "http://localhost:33001")
	err := sender.SendInvitation(context.Background(), invite.Invite{
		Email: "recipient@example.invalid", InviteToken: "fixture-token",
		OrganizationName: `<script>alert(1)</script>`, RoleName: invite.RoleMember,
	})
	if err != nil {
		t.Fatal(err)
	}
	parts := receiveMultipart(t, messages)
	if strings.Contains(parts.html, "<script>") {
		t.Fatal("html part rendered an organization name as unescaped markup")
	}
	if !strings.Contains(parts.html, "&lt;script&gt;") {
		t.Fatal("html part did not html-escape the organization name")
	}
}
