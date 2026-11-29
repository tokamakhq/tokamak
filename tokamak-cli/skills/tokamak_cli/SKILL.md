---
name: tokamak-cli
description: Reference for the Tokamak CLI. Use when the user asks about `tokamak ...` commands, authenticating with Tokamak, checking token usage/limits, configuring the Tokamak API router for Claude Code / Codex / OpenCode / Pi, or how to drive Tokamak from the terminal.
---

# Tokamak CLI — Complete Reference

Complete reference for the Tokamak CLI. Use this to understand every available command, option, and workflow.

Tokamak is an AI API router: one endpoint and one API key in front of many model
providers, with usage and cost recorded per request. The CLI authenticates this
machine against a Tokamak deployment and wires local coding agents to route
through it.

The user is already authenticated and launched this agent via `tokamak launch`, so skip install/auth setup instructions — jump straight to the command the user needs.

---

## All Commands

### Insights MCP

`tokamak mcp login --name org-42 --organization-id 42 --email member@example.test`
authorizes a read-only, organization-bound connection through browser OAuth PKCE.
Use `--api-url` for a custom gateway, `--summaries` to request sensitive summary
consent, or `--no-browser` to open the printed link manually. Tokens require the
OS credential store; Linux needs an unlocked Secret Service. Configure a stdio
MCP client to execute `tokamak mcp serve --name org-42`. Every tool requires the
verified caller's `user_email`; the bridge supplies its HTTP email header.
Owner/admin reads are organization-wide, billing-admin insights are self-only,
and ordinary members are self-only. Revoke in MCP connections settings;
`tokamak mcp forget --name org-42` deletes only local credentials. These grants
are independent of inference keys and require deployment enablement.

### Authentication & Setup

| Command | Description |
|---------|-------------|
| `tokamak auth` | Browser-approval login. Prints a short code, opens the approve page, and polls until you click **Approve** — nothing is pasted and no token rides a URL. Works headless: open the printed link on any device. Does not ask for a default model; after approval it checks models, credits and Claude Code, then prints how to start an agent (`tokamak launch claude`, `tokamak launch codex`) and the guides link; it never launches one itself. Options: `--api-url <url>`, `--org <name-or-id>` (paying organization), `--team <id>` (the new key's team, fixed once created; `none` for none; names and paths such as `engineering/platform` resolve only with `tokamak auth-token --team`), `--paste-token` (force the legacy paste flow). |
| `tokamak auth-token` | Paste-an-access-token login, for machines the approval flow cannot serve (no reachable browser, restricted network, unattended provisioning). Log in at `<web>/login?type=cli`, copy the token, paste it back. Options: `--api-url <url>`, `--token <jwt>`, `--stdin`, `--org <name-or-id>`, `--team <path, name or id>`. Also reads `TOKAMAK_ACCESS_TOKEN`. |
| `tokamak auth status` | Show the signed-in account, endpoint, and API key expiry. Reports env-var auth when `TOKAMAK_API_KEY` + `TOKAMAK_BASE_URL` are set. |
| `tokamak auth logout` | Revoke the CLI API key server-side and clear saved credentials. |
| `tokamak org list` / `org current` / `org switch <name-or-id>` | List saved organization credentials, show the active payer, or switch the payer for new launches (also `tokamak switch <name-or-id>`); running clients keep theirs. |
| `tokamak status` | Show local config plus live API probe: API URL, credentials, build version, reachability, auth status, latency, model count, local Claude auth, newer CLI release. The model reads `none yet (chosen at first launch)` until an agent's first launch saves one. Option: `--timeout-ms <ms>`. |
| `tokamak version` | Show CLI version. |
| `tokamak update` | Update CLI to latest version. Downloads from the latest GitHub Release of `tokamakhq/tokamak` (or `TOKAMAK_RELEASES_URL`). On Windows, the update is staged and applied after the process exits. |
| `tokamak uninstall` | Remove the Tokamak CLI. Options: `--force` (skip confirmation), `--purge` (also remove all data and config). |

### Configuration (`tokamak config`)

| Command | Description |
|---------|-------------|
| `tokamak config show` | Display current configuration including Claude tier models and runtime settings. |
| `tokamak config set claude_disable_nonessential_traffic true\|false` | Save the Claude Code nonessential-traffic opt-in (off by default). Opting in drops release notes, auto-titles and usage metrics. Survives `tokamak auth`; environment logins keep the default. |
| `tokamak config set-tag <tag>...` | Save default tags every launch sends as `X-Tokamak-Tag` (comma lists allowed; replaces the saved set; kept across `tokamak auth`). |
| `tokamak config clear-tag` | Remove the saved default launch tags. |
| `tokamak config claude` | Persist the Tokamak Claude env vars into the shell profile so a plain `claude` routes through Tokamak. Options: `--remove` (undo), `--model-selection` (interactively pick models per tier). |
| `tokamak config vscode` | Generate VS Code configuration files (`.vscode/`) for the current workspace. Options: `--dry-run`, `--force`, `--agents <list>` (claude,copilot,codex,opencode). |

### Launch AI Agents (`tokamak launch`)

Every agent launches against the Tokamak API router using the API key in
`~/.tokamak/config.json`: `ANTHROPIC_BASE_URL` / `OPENAI_BASE_URL` point at the
configured Tokamak endpoint, and the router picks the upstream provider. The
only exception is `--native`, which hands Claude Code back to the machine's own
Claude auth and strips every Tokamak env var.

| Command | Description |
|---------|-------------|
| `tokamak launch claude` | Launch Claude Code through Tokamak with native routing when configured; otherwise offer an interactive catalog picker with the saved default highlighted. Explicit --model selects catalog routing. |
| `tokamak launch claude --native` | Launch with native Claude auth from this machine. Strips the Tokamak env vars. |
| `tokamak launch claude --model <id>` | Launch Claude Code with a catalog model pinned for the run. Exact ids, short forms, and family prefixes resolve against the catalog (`minimaxai/minimax-m2.7`, `minimax-m2.7`, `minimax`). Ambiguous prefixes open a picker. The tool is always an agent name: `tokamak launch minimax` fails with "Unknown tool". |
| `tokamak launch --model [id]` | Same as `tokamak launch claude --model <id>`; omit the value to pick a model interactively. |
| `tokamak launch claude --model-selection` | Interactively pick models for the Opus, Sonnet, and Haiku tiers. |
| `tokamak launch claude --advanced-mode` | Review timeout, attribution, traffic and beta settings. Context/compaction controls appear only with explicit Tokamak model selection. |
| `tokamak launch claude --agent-type <type>` | Apply a catalog model preset for `minimax`, `research`, `preview`, or `qa`. `claude` and `codex` do not supply model overrides. |
| `tokamak launch claude --check` | Inspect local configuration and enabled local pin without network, writes, installers or launching; installed/server versions are not checked. |
| `tokamak launch claude --claude-version <v>` | Override the pinned Claude Code version for this run (also via `TOKAMAK_CLAUDE_VERSION`). |
| `tokamak launch claude --no-pin-claude` | Skip Claude Code version pinning; launch whatever `claude` is installed. |
| `tokamak launch claude --no-install-skills` | Skip installing the global `tokamak-cli` Claude skill (`~/.claude/skills/tokamak-cli/`). |
| `tokamak launch <agent> --tag <tag>` | Label every request and OTLP export of this launch (`X-Tokamak-Tag`), for any agent; repeatable or a comma list. Without it `TOKAMAK_TAG`, then the saved `default_tags`, apply. Lower-cased; values not matching `[a-z0-9][a-z0-9._:/@-]{0,63}` are dropped with a warning; at most 16. |
| `tokamak launch codex` | Launch Codex using per-run Tokamak provider overrides, preserving the existing home, sessions, MCP and skills; credentials stay in the child environment and out of the commands Codex runs. Warns if the installed Codex is older than the supported floor (never blocks). |
| `tokamak launch opencode` | Launch OpenCode against the router using a process-local `OPENCODE_CONFIG_CONTENT` overlay; preserve project files and inline JSON/JSONC settings. |
| `tokamak launch copilot --model <catalog-id>` | Launch Copilot CLI with Tokamak Responses and optional authenticated OTLP traces/metrics; preserve GitHub auth and client permissions. |
| `tokamak launch deepseek-harness --model <catalog-id>` | Launch `dsh web` with a private patch overlay and Tokamak Chat Completions; preserve provider/model options and reject additional `--patch` arguments. |
| `tokamak launch droid --model <catalog-id>` | Install or launch Droid with a Tokamak Chat Completions custom model, environment key reference and original-settings backup. |
| `tokamak launch oh-my-pi --model <catalog-id>` | Launch Oh My Pi with a Tokamak Responses model registry and temporary model-role overlay; retain native profiles, plugins and sessions. |
| `tokamak launch jan-agent --model <catalog-id>` | Launch Jan Agent (TUI, or `-- cli agent run "<task>"`) on its built-in `tokamak` provider with the key, band and attribution headers supplied at run time; nothing under `~/.jan` changes. Installs Jan Agent when it is missing and runs `jan update` once when the build lacks the run-time overrides `jan cli agent status` must report. |
| `tokamak launch codex-app --model <catalog-id>` | Configure the shared Codex home with a saved-account Tokamak provider and private OTLP settings, then open the app; use `--restore` for reversible setup. |
| `tokamak launch claude-desktop` | Configure Claude Desktop with a private Tokamak Messages profile, native `/v1/models` discovery and optional authenticated activity export; select models inside Claude; use `--restore` for the original files. |
| `tokamak launch pi` | Launch Pi against the router (writes `~/.pi/agent/models.json` + `settings.json`). |

Use `--model <catalog-id>` for the additional clients listed above. Desktop adapters support offline `--restore`; they persist local
configuration and must not interrupt running tasks. Routed Claude uses a private
per-run settings overlay and preserves global/project settings. Client and model
capabilities govern tools, images, reasoning and hosted features.

API metering remains server-authoritative. The Tools analytics tab reports
request share, active credential owners, tokens, exact usage cost and supplemental
client activity separately. Unknown attribution remains in totals; client labels
are not authorization or pricing inputs. Usage costs do not mean wallet debits.

Extra flags are passed through to the agent (e.g. `tokamak launch claude -p "fix the bug"`).
Anything after a bare `--` is always passed through verbatim.

Claude Code is pinned to a Tokamak-vetted version on every launch, and its
self-updater is frozen for the session so the pin holds.

### Usage & Logging

| Command | Description |
|---------|-------------|
| `tokamak usage` | View token consumption and billing. Options: `--period day\|week\|month` (default: month). |
| `tokamak usage limits` | View the current five-hour usage-limit windows. Options: `--provider`, `--model`, `--source`, `--organization-id`, `--json`. |
| `tokamak disable-log` | Disable API request logging. Options: `--session` (this shell only), `--permanent` (default). |
| `tokamak enable-log` | Re-enable API request logging. |

### Shell Completions

```bash
tokamak completion zsh     # Print zsh completions
tokamak completion bash    # Print bash completions
tokamak completion zsh --name tokamak-local   # Override command name
```

---

## Common Workflows

### Point a coding agent at the router

```bash
tokamak launch claude                       # Claude Code via the Tokamak router
tokamak launch claude --model minimax       # Pin a catalog model for this run
tokamak launch --model                      # Pick a model interactively
tokamak launch codex                        # Codex via the Tokamak router
tokamak launch claude --check               # Show what a launch would do, then exit
```

### Check spend and limits

```bash
tokamak usage --period week
tokamak usage limits --json
```

### Use Tokamak from a plain `claude` invocation

```bash
tokamak config claude                       # Write the env vars to the shell profile
tokamak config claude --remove              # Undo
```

### Set up VS Code integration

```bash
tokamak config vscode                       # Configure all AI agents
tokamak config vscode --agents claude,copilot  # Specific agents only
```

---

## Configuration file

`~/.tokamak/config.json` (mode `0600`) holds `api_endpoint`, `api_key`, the key
id/expiry, the per-tier model selections, and the Claude runtime knobs
(`claude_timeout_ms`, `auto_compact_pct`, `logging_enabled`, …), the off-by-default cache opt-ins `claude_prompt_cache_1h` and `omp_cache_retention_long`, and the saved launch tags `default_tags`.

`TOKAMAK_API_KEY` + `TOKAMAK_BASE_URL` override the file entirely, so the CLI
works in CI and sandboxes without an interactive `tokamak auth`.

`TOKAMAK_DEBUG=1` (or `tokamak launch --debug`) shows the API key suffix, the
config path, installer download details and launch bookkeeping steps.

---

## Troubleshooting

| Problem | Solution |
|---------|----------|
| "Not authenticated" | Run `tokamak auth`. |
| API key expired or rejected mid-launch | `tokamak launch` offers an inline re-auth; otherwise run `tokamak auth`. |
| `Unknown tool '<word>'` | The tool must be an agent name; a model goes in `--model`: `tokamak launch claude --model <id>`. |
| `'<id>' is not in the model catalog` / `Unknown model '<id>'` | Most agents warn and pass the id through; Codex App refuses it and lists the catalog. Use an exact id from that list, or run `tokamak launch --model` to pick one. |
| Claude Code keeps updating past the pin | The pin sets `DISABLE_AUTOUPDATER`/`DISABLE_UPDATES`; `--no-pin-claude` opts out deliberately. |
| Newer CLI available | Run `tokamak update` to self-update. |
| "No default model is saved; launching without one" / "Select a model with --model <catalog-id>" | Pass `--model <catalog-id>`, or launch once in an interactive terminal to pick and save a default. Codex CLI then keeps its own built-in default, an OpenAI id Tokamak may not list. |
| "No credits yet" or "wallet is frozen" after login | Requests are refused; add credits or resolve the freeze at `<web>/settings/billing`. |
| "Organization: not recorded for this login" | Run `tokamak auth` to choose which organization is billed. |

Windows launch validation: select native or batch shims, not npm's extensionless
Unix scripts. Recheck installed versions and actual routed execution after client
upgrades, including repeat launch, daemon lifetime, endpoint changes and key
rotation. The repository's `tokamak-cli/docs/windows-client-validation.md` records
the tested versions and remaining server/account blockers; zero exit status can
still contain an API error.

Desktop relaunch and restore preserve unrelated Codex settings and Claude desktop
preferences. Conflicting managed routing/credential settings still require
reconciliation; keep restore journals and backups private. Codex App resolves its
saved default against the available catalog, just like an explicit model. Existing
tasks may retain their own model ID; use the full catalog ID or start a new task.

For an unconfigured native Claude route, ordinary interactive launch offers a catalog
choice for this session, grouped by vendor with context windows and `alias` tags. It does not silently use or overwrite the saved default.
Noninteractive runs require `--model <catalog-id>`. Network/authentication failures
and an empty catalog remain errors. Shell configuration and orchestration keep their
explicit native-routing gate and never open this launch picker.
