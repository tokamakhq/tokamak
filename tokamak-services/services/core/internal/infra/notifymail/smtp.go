// Package notifymail sends notification email (budget alerts today) through a
// configured SMTP server. It owns transport only; what to send and to whom is
// the domain's decision. The transport rules mirror auth's invitation mailer:
// STARTTLS whenever the server offers it, required unless explicitly relaxed,
// and credentials only over TLS.
package notifymail

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"tokamak/core/internal/domain/budgetalerts"
)

type Config struct {
	Host, Username, Password, From string
	Port                           int
	RequireTLS                     bool
}

type Sender struct {
	config Config
	from   *mail.Address
}

var _ budgetalerts.Mailer = (*Sender)(nil)

// New returns nil, nil when no host is configured: email is off and the
// dispatcher records deliveries as skipped.
func New(config Config) (*Sender, error) {
	if strings.TrimSpace(config.Host) == "" {
		if config.From != "" || config.Username != "" || config.Password != "" {
			return nil, fmt.Errorf("notification SMTP host is required when email settings are supplied")
		}
		return nil, nil
	}
	if strings.ContainsAny(config.Host, "\r\n") || config.Port < 1 || config.Port > 65535 {
		return nil, fmt.Errorf("invalid notification SMTP host or port")
	}
	from, err := mail.ParseAddress(config.From)
	if err != nil || strings.ContainsAny(config.From, "\r\n") {
		return nil, fmt.Errorf("invalid notification email sender")
	}
	if (config.Username == "") != (config.Password == "") {
		return nil, fmt.Errorf("notification SMTP username and password must be supplied together")
	}
	if config.Username != "" && !config.RequireTLS {
		return nil, fmt.Errorf("notification SMTP credentials require TLS")
	}
	return &Sender{config: config, from: from}, nil
}

func (s *Sender) render(msg budgetalerts.Message) ([]byte, string, error) {
	to, err := mail.ParseAddress(msg.To)
	if err != nil || strings.ContainsAny(msg.To, "\r\n") {
		return nil, "", fmt.Errorf("invalid notification recipient")
	}
	subject := strings.NewReplacer("\r", " ", "\n", " ").Replace(msg.Subject)
	var out bytes.Buffer
	fmt.Fprintf(&out, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n",
		s.from.String(), to.String(), mime.QEncoding.Encode("utf-8", subject), time.Now().UTC().Format(time.RFC1123Z))
	writer := quotedprintable.NewWriter(&out)
	if _, err := writer.Write([]byte(msg.Body)); err != nil {
		return nil, "", err
	}
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return out.Bytes(), to.Address, nil
}

func (s *Sender) Send(ctx context.Context, msg budgetalerts.Message) error {
	message, recipient, err := s.render(msg)
	if err != nil {
		return err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(s.config.Host, strconv.Itoa(s.config.Port)))
	if err != nil {
		return fmt.Errorf("connect notification SMTP: %w", err)
	}
	defer conn.Close()
	deadline := time.Now().Add(10 * time.Second)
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
		return fmt.Errorf("initialize notification SMTP: %w", err)
	}
	defer client.Close()
	if ok, _ := client.Extension("STARTTLS"); ok {
		if err := client.StartTLS(&tls.Config{ServerName: s.config.Host, MinVersion: tls.VersionTLS12}); err != nil {
			return fmt.Errorf("secure notification SMTP: %w", err)
		}
	} else if s.config.RequireTLS {
		return fmt.Errorf("notification SMTP server does not offer required TLS")
	}
	if s.config.Username != "" {
		if err := client.Auth(smtp.PlainAuth("", s.config.Username, s.config.Password, s.config.Host)); err != nil {
			return fmt.Errorf("authenticate notification SMTP: %w", err)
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
	// DATA acknowledgement confirms acceptance; quitting cannot undo it.
	_ = client.Quit()
	return nil
}
