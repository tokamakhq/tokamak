package invitemail

import (
	"bytes"
	"html/template"
)

// The HTML half of every account/invitation email. html/template escapes
// every non-template.HTML value by context, so a hostile organization name,
// email address or display name cannot inject markup: only the fixed markup
// written in these template strings is ever treated as trusted.
//
// Table layout and inline styles only: most mail clients strip <style>
// blocks and ignore @font-face, so this must render correctly without
// either. No remote images — a logo would be blocked by default in most
// inboxes and would leak open-tracking information we do not want anyway.
type buttonFields struct{ Href, Label string }

func buttonData(href, label string) buttonFields { return buttonFields{Href: href, Label: label} }

var emailTemplates = template.Must(template.New("shell").Funcs(template.FuncMap{"buttonData": buttonData}).Parse(`
{{define "shell"}}<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
</head>
<body style="margin:0; padding:0; background-color:#FFFDF6; font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, Helvetica, Arial, sans-serif;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="background-color:#FFFDF6;">
<tr><td align="center" style="padding: 48px 16px;">
<table role="presentation" width="600" cellpadding="0" cellspacing="0" style="max-width:600px; width:100%;">
<tr><td style="padding-bottom: 32px;"><span style="font-size:22px; font-weight:700; color:#000000; letter-spacing:-0.3px;">Tokamak</span></td></tr>
{{.Body}}
<tr><td style="padding-top:28px; font-size:14px; line-height:22px; color:#000000;">Best,<br>The Tokamak team</td></tr>
<tr><td style="padding-top:36px; padding-bottom:20px;"><hr style="border:none; border-top:1px solid #ECEADE; margin:0;"></td></tr>
<tr><td style="font-size:13px; line-height:20px; color:#6B7280;">
<span style="font-weight:700; color:#000000; font-size:14px;">Tokamak</span><br><br>
<a href="{{.AppURL}}" style="color:#6B7280; text-decoration:underline;">Tokamak</a><br>
<a href="{{.AppURL}}/docs" style="color:#6B7280; text-decoration:underline;">Help center</a>
</td></tr>
</table>
</td></tr>
</table>
</body>
</html>
{{end}}

{{define "button"}}<tr><td style="padding: 8px 0 4px;">
<table role="presentation" cellpadding="0" cellspacing="0"><tr>
<td style="background-color:#FF5C00; border-radius:10px;">
<a href="{{.Href}}" style="display:inline-block; padding:14px 28px; font-size:15px; font-weight:700; color:#FFFFFF; text-decoration:none; border-radius:10px;">{{.Label}}</a>
</td></tr></table>
</td></tr>{{end}}

{{define "greeting"}}<tr><td style="font-size:15px; line-height:22px; color:#000000;">Hello{{if .}} {{.}}{{end}},</td></tr>{{end}}

{{define "verify-body"}}
{{template "greeting" .Name}}
<tr><td style="padding-top:20px; font-size:15px; line-height:22px; color:#000000;">Confirm your email address to finish creating your Tokamak account:</td></tr>
{{template "button" (buttonData .Link "Confirm email address")}}
<tr><td style="padding-top:16px; font-size:13px; line-height:20px; color:#6B7280;">This link expires in 24 hours. You'll be asked for the password you chose.</td></tr>
<tr><td style="padding-top:12px; font-size:13px; line-height:20px; color:#6B7280;">If you did not create a Tokamak account, you can safely ignore this email &mdash; nobody can use this address on Tokamak without access to your inbox.</td></tr>
{{end}}

{{define "reset-body"}}
{{template "greeting" .Name}}
<tr><td style="padding-top:20px; font-size:15px; line-height:22px; color:#000000;">Someone asked to set a new password for the Tokamak account <strong>{{.Email}}</strong>:</td></tr>
{{template "button" (buttonData .Link "Reset password")}}
<tr><td style="padding-top:16px; font-size:13px; line-height:20px; color:#6B7280;">This link works once and expires in 1 hour. Setting a new password signs out your other devices.</td></tr>
<tr><td style="padding-top:12px; font-size:13px; line-height:20px; color:#6B7280;">If you did not ask for this, you can safely ignore this email &mdash; your password has not changed.</td></tr>
{{end}}

{{define "exists-body"}}
{{template "greeting" .Name}}
<tr><td style="padding-top:20px; font-size:15px; line-height:22px; color:#000000;">Someone tried to create a Tokamak account with <strong>{{.Email}}</strong>, but this address already has one.</td></tr>
{{template "button" (buttonData .SignInLink "Sign in to Tokamak")}}
<tr><td style="padding-top:16px; font-size:13px; line-height:20px; color:#6B7280;">If you have forgotten your password, or signed up with Google or Microsoft and want a password as well, use &ldquo;Forgot password&rdquo; on the sign-in page.</td></tr>
<tr><td style="padding-top:12px; font-size:13px; line-height:20px; color:#6B7280;">If this was not you, you can safely ignore this email &mdash; your account has not changed.</td></tr>
{{end}}

{{define "logincode-body"}}
<tr><td style="font-size:15px; line-height:22px; color:#000000;">Enter this temporary code to sign in:</td></tr>
<tr><td style="background-color:#ECEADE; border-radius:12px; padding: 28px 24px; text-align:center;">
<span style="font-family: 'SF Mono', 'Courier New', monospace; font-size:34px; font-weight:700; letter-spacing:6px; color:#000000;">{{.CodeFirst}}&nbsp;{{.CodeLast}}</span>
</td></tr>
<tr><td style="padding-top:16px; font-size:13px; line-height:20px; color:#6B7280;">This code works once and expires in 10 minutes. Asking for a new code cancels this one.</td></tr>
<tr><td style="padding-top:24px; font-size:14px; line-height:22px; color:#000000;">Or sign in on this device with one tap: <a href="{{.Link}}" style="color:#FF5C00; text-decoration:none; font-weight:600;">Sign in to Tokamak &rarr;</a></td></tr>
<tr><td style="padding-top:28px; font-size:13px; line-height:20px; color:#6B7280;">If you did not try to sign in, you can safely ignore this email &mdash; nobody can sign in without this code.</td></tr>
{{end}}

{{define "invitation-body"}}
<tr><td style="background-color:#ECEADE; border-radius:12px; padding: 20px 24px;">
<span style="font-size:17px; font-weight:700; color:#000000;">{{.OrgName}}</span><br>
<span style="font-size:13px; color:#6B7280;">invited you as <strong style="color:#000000;">{{.Role}}</strong></span>
</td></tr>
<tr><td style="padding-top:20px; font-size:15px; line-height:22px; color:#000000;">Accept while signed in as <strong>{{.Email}}</strong>:</td></tr>
{{template "button" (buttonData .Link "Accept invitation")}}
{{if .TeamCount}}<tr><td style="padding-top:16px; font-size:13px; line-height:20px; color:#6B7280;">The organizer selected {{.TeamCount}} team(s) for you. Review them on the acceptance page.</td></tr>{{end}}
{{if .Expires}}<tr><td style="padding-top:12px; font-size:13px; line-height:20px; color:#6B7280;">This invitation expires at {{.Expires}}.</td></tr>{{end}}
<tr><td style="padding-top:12px; font-size:13px; line-height:20px; color:#6B7280;">If you were not expecting this invitation, you can ignore this message.</td></tr>
{{end}}
`))

// renderHTML executes the named body template with data, then wraps the
// result in the shared shell. The body's own output is produced by
// html/template from the same escaping rules, so passing it to the shell as
// template.HTML does not reopen any injection: it was never attacker data to
// begin with, only its already-escaped rendering.
func renderHTML(appURL, title, bodyTemplate string, data any) (string, error) {
	var body bytes.Buffer
	if err := emailTemplates.ExecuteTemplate(&body, bodyTemplate, data); err != nil {
		return "", err
	}
	var page bytes.Buffer
	err := emailTemplates.ExecuteTemplate(&page, "shell", struct {
		Title  string
		AppURL string
		Body   template.HTML
	}{Title: title, AppURL: appURL, Body: template.HTML(body.String())}) //nolint:gosec // G203: body was already rendered through html/template, which escaped its data
	return page.String(), err
}
