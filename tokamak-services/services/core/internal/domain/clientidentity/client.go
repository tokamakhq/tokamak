// Package clientidentity bounds caller-declared analytics labels. These labels
// are never authorization, pricing, quota or executable-attestation inputs.
package clientidentity

import "strings"

// aliases maps every accepted X-Client-Name / service.name spelling, lower-case
// and trimmed, onto its canonical label; every canonical label is also an alias
// of itself. It is the one list Normalize reads, and the tokenusagerepo SQL
// mirror (clientExpr) is checked against it in both directions, so an alias
// added here and not there fails a test.
//
// Bare "jan" is deliberately absent: it would also claim a future Jan Desktop
// label. Only the agent's own name (its service.name and User-Agent product)
// is accepted.
var aliases = map[string]string{
	"claude":           "claude-code",
	"claude-code":      "claude-code",
	"claude_code":      "claude-code",
	"claude-cli":       "claude-code",
	"codex":            "codex-cli",
	"codex-cli":        "codex-cli",
	"codex_cli":        "codex-cli",
	"codex_cli_rs":     "codex-cli",
	"codex-tui":        "codex-cli",
	"codex_exec":       "codex-cli",
	"codex-app":        "codex-app",
	"tokamak-app":      "codex-app",
	"claude-cowork":    "claude-cowork",
	"cowork":           "claude-cowork",
	"opencode":         "opencode",
	"deepseek-harness": "deepseek-harness",
	"dsh":              "deepseek-harness",
	"copilot":          "copilot",
	"copilot-cli":      "copilot",
	"droid":            "droid",
	"oh-my-pi":         "oh-my-pi",
	"omp":              "oh-my-pi",
	"pi":               "pi",
	"jan-agent":        "jan-agent",
}

// Normalize folds a declared client name onto the bounded vocabulary; anything
// it does not know is "unknown".
func Normalize(raw string) string {
	if label, ok := aliases[strings.ToLower(strings.TrimSpace(raw))]; ok {
		return label
	}
	return "unknown"
}

// Aliases returns a copy of the accepted spellings and the label each maps to,
// for the drift tests of the vocabulary's mirrors.
func Aliases() map[string]string {
	out := make(map[string]string, len(aliases))
	for k, v := range aliases {
		out[k] = v
	}
	return out
}
