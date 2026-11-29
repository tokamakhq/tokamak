package clientidentity

import "testing"

func TestFromUserAgentReadsTheProductTokenOnly(t *testing.T) {
	cases := map[string]string{
		"claude-cli/2.1.274 (external, cli)":     "claude-code",
		"claude-cli/2.1.198 (external, sdk-cli)": "claude-code",
		"omp/18.2.3":                             "oh-my-pi",
		"opencode/1.18.22 ai-sdk/provider-utils": "opencode",
		"deepseek-harness/0.1.5-rc.2":            "deepseek-harness",
		"pi (linux 6.8.0-79-generic; x64)":       "pi",
		"codex_cli_rs/0.154.0":                   "codex-cli",
		// Real Codex wire forms: the product is the originator.
		"codex-tui/0.160.0 (Windows 10.0.26200; x86_64) WindowsTerminal (codex-tui; 0.160.0)":          "codex-cli",
		"codex-tui/0.154.0 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.154.0)":               "codex-cli",
		"codex_exec/0.160.0 (Linux 6.8.0; x86_64) unknown (codex_exec; 0.160.0)":                       "codex-cli",
		"Codex Desktop/0.155.0-alpha.9.2 (Windows 10.0.26200; x86_64) unknown (Codex Desktop; 26.915)": "codex-app",
		"codex_vscode/0.160.0 (Windows 10.0.26200; x86_64) vscode/1.105.0":                             "unknown",
		// Claude Desktop's third-party deployment marks Cowork in the comment.
		"claude-cli/2.1.287 (external, claude-desktop-3p)":      "claude-cowork",
		"claude-cli/2.1.286 (external, local-agent, agent-sdk)": "claude-cowork",
		"claude-cli/2.1.287 (external, claude-desktop)":         "claude-code",
		"Jan-Agent/0.8.4-55 (linux; x86_64)":                    "jan-agent",
		"Jan-Agent/0.8.5 (windows; aarch64)":                    "jan-agent",
		"Jan/0.7.6":                                             "unknown",
		"jan":                                                   "unknown",
		"curl/7.81.0":                                           "unknown",
		"Mozilla/5.0 (Windows NT 10.0)":                         "unknown",
		"":                                                      "unknown",
		"OpenAI/Go 2.1.0":                                       "unknown",
	}
	for ua, want := range cases {
		if got := FromUserAgent(ua); got != want {
			t.Errorf("FromUserAgent(%q) = %q, want %q", ua, got, want)
		}
	}
}

func TestReconcilePrefersTheRunningCodexBinary(t *testing.T) {
	cli := "codex-tui/0.160.0 (Windows 10.0.26200; x86_64) WindowsTerminal (codex-tui; 0.160.0)"
	app := "Codex Desktop/0.155.0-alpha.9.2 (Windows 10.0.26200; x86_64) unknown (Codex Desktop; 26.915)"
	cases := []struct{ declared, ua, want string }{
		// The app launcher's header on a plain CLI request (shared config).
		{"codex-app", cli, "codex-cli"},
		{"codex-cli", app, "codex-app"},
		{"codex-app", app, "codex-app"},
		// An unrecognised User-Agent never overrides the declaration.
		{"codex-app", "curl/8.0", "codex-app"},
		// Only the two Codex labels are reconciled.
		{"claude-code", cli, "claude-code"},
		{"unknown", cli, "unknown"},
	}
	for _, tc := range cases {
		if got := Reconcile(tc.declared, tc.ua); got != tc.want {
			t.Errorf("Reconcile(%q, %q) = %q, want %q", tc.declared, tc.ua, got, tc.want)
		}
	}
}
