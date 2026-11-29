package clientidentity

import "strings"

// FromUserAgent derives the client label from a User-Agent when the request
// carried no X-Client-Name. It exists because several launchers can only
// place headers in a provider configuration the client does not forward
// (OpenCode, Pi, DeepSeek Harness), so their requests arrived unlabelled while
// their User-Agent named them unambiguously. Only the product token is read:
// the text before the first slash or parenthesis, which may contain a space
// ("Codex Desktop/0.155.0 …"), then its first word as a fallback. Versions and
// platforms are ignored; the Claude comment is read only for its entrypoint.
// Unknown agents stay "unknown" — a label is never invented.
func FromUserAgent(ua string) string {
	ua = strings.TrimSpace(ua)
	if ua == "" {
		return "unknown"
	}
	lower := strings.ToLower(ua)
	product := lower
	if i := strings.IndexAny(product, "/("); i >= 0 {
		product = product[:i]
	}
	product = strings.TrimSpace(product)
	if label := productLabel(product, lower); label != "unknown" {
		return label
	}
	if i := strings.IndexByte(product, ' '); i >= 0 {
		return productLabel(product[:i], lower)
	}
	return "unknown"
}

func productLabel(product, ua string) string {
	switch product {
	case "claude-cli":
		// Claude Code, its SDK entrypoints and Cowork all present claude-cli;
		// the comment carries the entrypoint. Claude Desktop's third-party
		// deployment sets `claude-desktop-3p` for Cowork sessions and
		// `local-agent` for Cowork's background sampler (2.9939–2.19675);
		// Claude Code itself says `cli`, its SDK `sdk-cli`.
		if cowork := claudeEntrypoint(ua); cowork == "claude-desktop-3p" || cowork == "local-agent" {
			return "claude-cowork"
		}
		return "claude-code"
	case "omp", "oh-my-pi":
		return "oh-my-pi"
	case "opencode":
		return "opencode"
	case "deepseek-harness", "dsh":
		return "deepseek-harness"
	case "pi":
		return "pi"
	case "codex_cli_rs", "codex-cli", "codex", "codex-tui", "codex_exec":
		// Codex names the product after its originator: `codex-tui` for the
		// interactive client, `codex_exec` for `codex exec`, `codex_cli_rs`
		// only when nothing set one (codex-rs login/src/auth/default_client.rs).
		return "codex-cli"
	case "codex desktop", "codex_desktop":
		// The desktop app runs its bundled CLI with the originator
		// `Codex Desktop` (26.915–26.930). The VS Code extension, the SDK and
		// the app's helper originators stay unknown until labels are agreed.
		return "codex-app"
	case "droid":
		return "droid"
	case "copilot", "github-copilot", "copilot-cli":
		return "copilot"
	case "jan-agent":
		// Jan Agent sends `Jan-Agent/<ver> (<os>; <arch>)`. Jan Desktop's
		// `Jan/<ver>` is a different product token and stays unknown.
		return "jan-agent"
	}
	return "unknown"
}

// claudeEntrypoint is the second field of a Claude Code User-Agent comment:
// `claude-cli/<ver> (<user type>, <entrypoint>[, …])`.
func claudeEntrypoint(ua string) string {
	open := strings.IndexByte(ua, '(')
	if open < 0 {
		return ""
	}
	comment := ua[open+1:]
	if end := strings.IndexByte(comment, ')'); end >= 0 {
		comment = comment[:end]
	}
	fields := strings.Split(comment, ",")
	if len(fields) < 2 {
		return ""
	}
	return strings.TrimSpace(fields[1])
}

// Reconcile corrects one known mislabel: Codex CLI and the Codex app read the
// same ~/.codex/config.toml, so the provider header one launcher wrote also
// rides on the other client's requests. When the declared label and the
// User-Agent both name a Codex client and disagree, the User-Agent — which
// Codex derives from the running binary's originator — wins. Every other
// declared label is returned unchanged.
func Reconcile(declared, ua string) string {
	if declared != "codex-cli" && declared != "codex-app" {
		return declared
	}
	if derived := FromUserAgent(ua); derived == "codex-cli" || derived == "codex-app" {
		return derived
	}
	return declared
}
