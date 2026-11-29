package invitemail

import (
	"context"
	"fmt"
	"net/mail"
	"net/url"
	"strings"
)

// The account emails of the email-and-password sign-in. Each implements part
// of application.AccountMailer.
//
// Links carry their signed token in the URL FRAGMENT, not the query string.
// Browsers never send a fragment to a server, so the token stays out of
// access logs, proxies and Referer headers; the page reads it client-side and
// POSTs it to the auth service.

// SendEmailVerification sends the "confirm your email" link.
func (s *Sender) SendEmailVerification(ctx context.Context, to, name, token string) error {
	link := s.fragmentLink(token, "auth", "verify-email")
	plain := greeting(name) +
		"Confirm your email address to finish creating your Tokamak account:\n" + link + "\n\n" +
		"You will be asked for the password you chose. The link expires in 24 hours.\n\n" +
		"If you did not create a Tokamak account, ignore this email. Nobody can use this address on Tokamak without access to your inbox.\n"
	html, err := renderHTML(s.appURL.String(), "Confirm your email for Tokamak", "verify-body",
		struct{ Name, Link string }{Name: displayName(name), Link: link})
	if err != nil {
		return err
	}
	return s.sendAccountMail(ctx, to, "Confirm your email for Tokamak", plain, html)
}

// SendPasswordReset sends the reset link.
func (s *Sender) SendPasswordReset(ctx context.Context, to, name, token string) error {
	link := s.fragmentLink(token, "auth", "reset-password")
	plain := greeting(name) +
		"Someone asked to set a new password for the Tokamak account " + to + ". Choose one here:\n" + link + "\n\n" +
		"The link works once and expires in 1 hour. Setting a password signs out your other devices.\n\n" +
		"If you did not ask for this, ignore this email. Your password has not changed.\n"
	html, err := renderHTML(s.appURL.String(), "Reset your Tokamak password", "reset-body",
		struct{ Name, Email, Link string }{Name: displayName(name), Email: to, Link: link})
	if err != nil {
		return err
	}
	return s.sendAccountMail(ctx, to, "Reset your Tokamak password", plain, html)
}

// SendAccountExists answers a sign-up for an address that already has an
// account, so the sign-up form itself never has to reveal that.
func (s *Sender) SendAccountExists(ctx context.Context, to, name string) error {
	signIn := s.appURL.JoinPath("login").String()
	plain := greeting(name) +
		"Someone tried to create a Tokamak account with " + to + ", but this address already has one.\n\n" +
		"Sign in here:\n" + signIn + "\n\n" +
		"If you have forgotten your password, or signed up with Google or Microsoft and want a password as well, use \"Forgot password\" on the sign-in page.\n\n" +
		"If this was not you, you can ignore this email. Your account has not changed.\n"
	html, err := renderHTML(s.appURL.String(), "You already have a Tokamak account", "exists-body",
		struct{ Name, Email, SignInLink string }{Name: displayName(name), Email: to, SignInLink: signIn})
	if err != nil {
		return err
	}
	return s.sendAccountMail(ctx, to, "You already have a Tokamak account", plain, html)
}

// SendLoginCode sends a one-time sign-in code and link. Both stop working
// after one use or 10 minutes, and asking again replaces them.
func (s *Sender) SendLoginCode(ctx context.Context, to, code, challengeID, linkSecret string) error {
	link := s.appURL.JoinPath("auth", "email-login").String() +
		"#c=" + url.QueryEscape(challengeID) + "&s=" + url.QueryEscape(linkSecret)
	plain := "Your Tokamak sign-in code is:\n\n" +
		"    " + code[:3] + " " + code[3:] + "\n\n" +
		"Enter it where you asked to sign in, or open this link to sign in on this device:\n" + link + "\n\n" +
		"The code and the link work once and expire in 10 minutes. Asking for a new code cancels this one.\n\n" +
		"If you did not try to sign in, ignore this email. Nobody can sign in without this code.\n"
	html, err := renderHTML(s.appURL.String(), "Your Tokamak sign-in code", "logincode-body",
		struct{ CodeFirst, CodeLast, Link string }{CodeFirst: code[:3], CodeLast: code[3:], Link: link})
	if err != nil {
		return err
	}
	return s.sendAccountMail(ctx, to, "Your Tokamak sign-in code", plain, html)
}

// displayName renders the empty name html/template produces for "Hello," (no
// trailing name) the same way greeting() does for the plain-text body.
func displayName(name string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(strings.TrimSpace(name))
}

func (s *Sender) fragmentLink(token string, path ...string) string {
	return s.appURL.JoinPath(path...).String() + "#token=" + token
}

func greeting(name string) string {
	name = strings.NewReplacer("\r", " ", "\n", " ").Replace(strings.TrimSpace(name))
	if name == "" {
		return "Hello,\n\n"
	}
	return "Hello " + name + ",\n\n"
}

func (s *Sender) sendAccountMail(ctx context.Context, rawTo, subject, plainBody, htmlBody string) error {
	to, err := mail.ParseAddress(rawTo)
	if err != nil || strings.ContainsAny(rawTo, "\r\n") {
		return fmt.Errorf("invalid account email recipient")
	}
	return s.sendMultipart(ctx, to, subject, plainBody, htmlBody)
}
