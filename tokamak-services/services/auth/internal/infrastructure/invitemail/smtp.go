// Package invitemail delivers this service's email through a configured SMTP
// server: organization invitations, and the account emails of the
// email-and-password sign-in (confirmation, password reset). It owns transport
// and message formatting; invitation and account lifecycle remain in
// application.
package invitemail

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"tokamak/auth/internal/domain/invite"
)

type Config struct {
	Host, Username, Password, From, AppURL string
	Port                                   int
	RequireTLS                             bool
}

type Sender struct {
	config Config
	from   *mail.Address
	appURL *url.URL
}

func New(config Config) (*Sender, error) {
	if config.Host == "" {
		if config.From != "" || config.Username != "" || config.Password != "" || config.AppURL != "" {
			return nil, fmt.Errorf("invitation SMTP host is required when email settings are supplied")
		}
		return nil, nil
	}
	if strings.ContainsAny(config.Host, "\r\n") || config.Port < 1 || config.Port > 65535 {
		return nil, fmt.Errorf("invalid invitation SMTP host or port")
	}
	from, err := mail.ParseAddress(config.From)
	if err != nil || strings.ContainsAny(config.From, "\r\n") {
		return nil, fmt.Errorf("invalid invitation email sender")
	}
	appURL, err := url.Parse(config.AppURL)
	if err != nil || appURL.Host == "" || appURL.User != nil || appURL.RawQuery != "" || appURL.Fragment != "" {
		return nil, fmt.Errorf("invitation app URL must be an absolute URL without credentials, query or fragment")
	}
	local := appURL.Hostname() == "localhost" || net.ParseIP(appURL.Hostname()).IsLoopback()
	if appURL.Scheme != "https" && (!local || appURL.Scheme != "http") {
		return nil, fmt.Errorf("invitation app URL requires HTTPS except on loopback")
	}
	if (config.Username == "") != (config.Password == "") {
		return nil, fmt.Errorf("invitation SMTP username and password must be supplied together")
	}
	if config.Username != "" && !config.RequireTLS {
		return nil, fmt.Errorf("invitation SMTP credentials require TLS")
	}
	return &Sender{config: config, from: from, appURL: appURL}, nil
}

func (s *Sender) SendInvitation(ctx context.Context, row invite.Invite) error {
	to, err := mail.ParseAddress(row.Email)
	if err != nil || strings.ContainsAny(row.Email, "\r\n") || row.InviteToken == "" {
		return fmt.Errorf("invalid invitation recipient or token")
	}
	name := strings.NewReplacer("\r", " ", "\n", " ").Replace(row.OrganizationName)
	if name == "" {
		name = "your organization"
	}
	link := s.appURL.JoinPath("invites", row.InviteToken).String()
	role := map[invite.Role]string{invite.RoleMember: "Member", invite.RoleAdmin: "Administrator", invite.RoleBillingAdmin: "Billing administrator"}[row.RoleName]

	plain := fmt.Sprintf("You have been invited to %s on Tokamak as a %s.\n\nAccept while signed in as %s:\n%s\n\n", name, role, to.Address, link)
	if len(row.TeamIDs) > 0 {
		plain += fmt.Sprintf("The organizer selected %d team(s) for you. Review them on the acceptance page.\n", len(row.TeamIDs))
	}
	if row.ExpiresAt != nil {
		plain += "This invitation expires at " + row.ExpiresAt.UTC().Format(time.RFC3339) + ".\n"
	}
	plain += "If you were not expecting this invitation, you can ignore this message.\n"

	data := struct {
		OrgName, Role, Email, Link string
		TeamCount                  int
		Expires                    string
	}{OrgName: name, Role: role, Email: to.Address, Link: link, TeamCount: len(row.TeamIDs)}
	if row.ExpiresAt != nil {
		data.Expires = row.ExpiresAt.UTC().Format(time.RFC3339)
	}
	html, err := renderHTML(s.appURL.String(), "Join "+name+" on Tokamak", "invitation-body", data)
	if err != nil {
		return err
	}
	return s.sendMultipart(ctx, to, "Join "+name+" on Tokamak", plain, html)
}

// sendMultipart builds one multipart/alternative message (plain text first,
// per RFC 2046's least-to-most-preferred ordering, then HTML) and delivers
// it. Shared by every email this service sends.
func (s *Sender) sendMultipart(ctx context.Context, to *mail.Address, subject, plainBody, htmlBody string) error {
	var parts bytes.Buffer
	mw := multipart.NewWriter(&parts)

	plainHeader := textproto.MIMEHeader{}
	plainHeader.Set("Content-Type", "text/plain; charset=UTF-8")
	plainHeader.Set("Content-Transfer-Encoding", "quoted-printable")
	pw, err := mw.CreatePart(plainHeader)
	if err != nil {
		return err
	}
	pqw := quotedprintable.NewWriter(pw)
	if _, err := pqw.Write([]byte(plainBody)); err != nil {
		return err
	}
	if err := pqw.Close(); err != nil {
		return err
	}

	htmlHeader := textproto.MIMEHeader{}
	htmlHeader.Set("Content-Type", "text/html; charset=UTF-8")
	htmlHeader.Set("Content-Transfer-Encoding", "quoted-printable")
	hw, err := mw.CreatePart(htmlHeader)
	if err != nil {
		return err
	}
	hqw := quotedprintable.NewWriter(hw)
	if _, err := hqw.Write([]byte(htmlBody)); err != nil {
		return err
	}
	if err := hqw.Close(); err != nil {
		return err
	}
	if err := mw.Close(); err != nil {
		return err
	}

	var out bytes.Buffer
	fmt.Fprintf(&out, "From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=%s\r\n\r\n",
		s.from.String(), to.String(), mime.QEncoding.Encode("utf-8", subject), mw.Boundary())
	out.Write(parts.Bytes())
	return s.deliver(ctx, to.Address, out.Bytes())
}

// deliver sends one prepared RFC 5322 message to recipient over the configured
// SMTP server. It is shared by every email this service sends.
func (s *Sender) deliver(ctx context.Context, recipient string, message []byte) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(s.config.Host, strconv.Itoa(s.config.Port)))
	if err != nil {
		return fmt.Errorf("connect invitation SMTP: %w", err)
	}
	defer conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	client, err := smtp.NewClient(conn, s.config.Host)
	if err != nil {
		return fmt.Errorf("initialize invitation SMTP: %w", err)
	}
	defer client.Close()
	if ok, _ := client.Extension("STARTTLS"); ok {
		if err := client.StartTLS(&tls.Config{ServerName: s.config.Host, MinVersion: tls.VersionTLS12}); err != nil {
			return fmt.Errorf("secure invitation SMTP: %w", err)
		}
	} else if s.config.RequireTLS {
		return fmt.Errorf("invitation SMTP server does not offer required TLS")
	}
	if s.config.Username != "" {
		if err := client.Auth(smtp.PlainAuth("", s.config.Username, s.config.Password, s.config.Host)); err != nil {
			return fmt.Errorf("authenticate invitation SMTP: %w", err)
		}
	}
	if err := client.Mail(s.from.Address); err != nil {
		return err
	}
	if err := client.Rcpt(recipient); err != nil {
		return err
	}
	writer, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := writer.Write(message); err != nil {
		_ = writer.Close()
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	// DATA acknowledgement confirms acceptance by the configured mail server;
	// quitting the connection cannot undo it and must not trigger another send.
	_ = client.Quit()
	return nil
}
