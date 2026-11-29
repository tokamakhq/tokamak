// Port of program.ts — the command tree, help texts, and dispatch. `launch`
// is registered here only for help and completions; main.rs pre-dispatches it
// to launch::run before clap ever parses (the passthrough semantics live in
// launch/args.rs).

use clap::builder::{IntoResettable, StyledStr};
use clap::{Arg, ArgAction, Command};

use crate::ui::banner::banner_text;
use crate::version::{CLI_DESCRIPTION, CLI_VERSION};

/// Root help trailer. Spelled with the running band's own command name and
/// config dir, so `tokamak-stag --help` documents `tokamak-stag auth` and
/// `~/.tokamak-stag/config.json` rather than the prod paths.
fn root_after_help() -> String {
    let band = crate::band::current();
    let name = band.cli_name();
    let dir = band.config_dir_name();
    let pad = " ".repeat(name.len().saturating_sub("tokamak".len()));
    let band_note = if band == crate::band::Band::Prod {
        String::new()
    } else {
        format!(
            "\n\nThis binary is bound to the {} environment ({}). Its config, sessions and\n\
             self-updates are isolated from the other bands; `tokamak` (prod) and\n\
             `tokamak-dev` keep their own ~/.tokamak and ~/.tokamak-dev.",
            band.token(),
            band.api_url()
        )
    };
    format!(
        "
Typical workflow:
  1. {name} auth                        {pad}# Authenticate (creates ~/{dir}/config.json)
  2. {name} status                      {pad}# Verify API URL, auth, and connectivity
  3. {name} config                      {pad}# Review/change the default model and settings
  4. {name} launch claude               {pad}# Start Claude Code against the Tokamak router
     {name} launch claude --model <id>  {pad}# Or pin a catalog model for this run
     {name} launch claude --native      {pad}# Or use Claude auth from this machine
  5. {name} usage                       {pad}# Review token usage and spend

Config is stored at ~/{dir}/config.json{band_note}"
    )
}

const LAUNCH_AFTER_HELP: &str = "
Extra arguments after the tool name are passed through to the agent.

Agents launch against the Tokamak API router using your Tokamak API key
(ANTHROPIC_BASE_URL / OPENAI_BASE_URL point at your Tokamak endpoint).

The tool is always an agent name; choose a model with --model. Its value
resolves against the catalog (\"minimaxai/minimax-m2.7\", \"minimax-m2.7\" and
\"minimax\" all work; an ambiguous prefix opens a picker).
Plain Claude launches leave model selection to Claude Code, including Claude Pool
use when enabled by the server. Saved Tokamak models apply only to catalog launches.

--tag labels every request and telemetry export of the run (X-Tokamak-Tag) so
Analytics can break usage down by it; without it TOKAMAK_TAG (comma list), then
the saved default_tags (tokamak config set-tag) apply. Tags are lower-cased and
must match [a-z0-9][a-z0-9._:/@-]{0,63}, at most 16; others are dropped with a
warning. --no-capture / --capture=metadata (or TOKAMAK_CAPTURE) opt the run out
of organization data capture, or keep usage rows without request content.

Examples:
  tokamak launch claude                     # Native routing or a Tokamak model picker
  tokamak launch claude --native            # Use Claude auth from this machine
  tokamak launch claude --model minimaxai/minimax-m2.7 # Pin a catalog model for this run
  tokamak launch claude --model minimax     # Family short form — picks the matching catalog model
  tokamak launch --model                    # Pick a model interactively
  tokamak launch claude --model-selection   # Pick catalog models per tier
  tokamak launch claude --advanced-mode     # Review timeout/compaction/traffic settings
  tokamak launch claude -p \"fix the bug\"    # Pass args through to claude
  tokamak launch claude --check             # Show the launch matrix (incl. pinned Claude version) and exit
  tokamak launch claude --claude-version 2.1.198  # Pin a specific Claude Code version for this run
  tokamak launch claude --no-pin-claude     # Launch whatever 'claude' is installed (skip version pin)
  tokamak launch claude --tag exp-42 --tag team:robotics # Label every request of this run
  tokamak launch codex --tag=exp-42,task:eval # Tags work for every agent; comma lists allowed
  tokamak launch claude --no-capture        # Opt this run out of organization data capture
  tokamak launch codex                      # Codex through the Tokamak router
  tokamak launch opencode                   # Opencode through the Tokamak router
  tokamak launch pi                         # Pi through the Tokamak router
  tokamak launch copilot --model <catalog-id> # Copilot CLI through the Tokamak router
  tokamak launch deepseek-harness --model <catalog-id> # DeepSeek Harness through Tokamak
  tokamak launch droid --model <catalog-id> # Droid through Tokamak
  tokamak launch oh-my-pi --model <catalog-id> # Oh My Pi through Tokamak
  tokamak launch jan-agent --model <catalog-id> # Jan Agent (TUI) through Tokamak
  tokamak launch jan-agent -- cli agent run \"fix the bug\" # Headless Jan Agent run
  tokamak launch codex-app --model <catalog-id> # Configure and open Codex App
  tokamak launch codex-app --restore # Restore prior Codex configuration
  tokamak launch claude-desktop # Claude Desktop gateway with /v1/models discovery
  tokamak launch claude-desktop --restore # Restore prior Claude Desktop configuration";

fn flag(name: &'static str, help: &'static str) -> Arg {
    Arg::new(name)
        .long(name)
        .help(help)
        .action(ArgAction::SetTrue)
}

fn value_arg(
    name: &'static str,
    value_name: &'static str,
    help: impl IntoResettable<StyledStr>,
) -> Arg {
    Arg::new(name).long(name).value_name(value_name).help(help)
}

/// `Override API URL (default: <this band's API>)` — the default named here is
/// the one `auth` actually falls back to (see urls.rs), which differs per band.
fn api_url_arg() -> Arg {
    value_arg(
        "api-url",
        "url",
        format!(
            "Override API URL (default: {})",
            crate::band::current().api_url()
        ),
    )
}

fn launch_command() -> Command {
    Command::new("launch")
        .about("Launch an AI agent against the Tokamak API router (or native Claude auth)")
        .after_help(LAUNCH_AFTER_HELP)
        .disable_help_flag(false)
        .arg(Arg::new("tool").value_name("tool").help(format!(
            "Agent to launch: {}. Choose a model with --model",
            crate::launch::tool_names().join(", ")
        )))
        .arg(flag("model-selection", "Interactively select Tokamak models per Claude tier"))
        .arg(
            flag("advanced-mode", "Interactively review Claude env/settings for this run")
                .alias("advance-mode"),
        )
        .arg(flag("tokamak", "Launch via the Tokamak API router (default)"))
        .arg(flag("native", "Launch Claude Code with Claude auth from this machine"))
        .arg(value_arg(
            "agent-type",
            "type",
            "Agent type: minimax, claude, codex, research, preview, qa",
        ))
        .arg(
            Arg::new("model")
                .long("model")
                .value_name("model")
                .num_args(0..=1)
                .help("Catalog model for the Tokamak router; omit the value to pick interactively"),
        )
        .arg(flag(
            "no-install-skills",
            "Skip installing the namespaced Tokamak CLI skill for Claude or Codex",
        ))
        .arg(flag(
            "check",
            "Print the launch matrix (mode, models, Claude pin) and exit",
        ))
        .arg(value_arg(
            "claude-version",
            "version",
            "Override the pinned Claude Code version for this launch (also via TOKAMAK_CLAUDE_VERSION)",
        ))
        .arg(flag(
            "no-pin-claude",
            "Skip Claude Code version pinning; launch whatever 'claude' is installed",
        ))
        .arg(
            Arg::new("tag")
                .long("tag")
                .value_name("tag")
                .action(ArgAction::Append)
                .help("Label this launch's requests (X-Tokamak-Tag); repeatable or comma list, any agent (also via TOKAMAK_TAG, default_tags)"),
        )
        .arg(flag(
            "no-capture",
            "Opt this launch out of organization data capture (X-Tokamak-Capture: off)",
        ))
        .arg(value_arg(
            "capture",
            "mode",
            "Capture mode for this launch: off, or metadata to keep usage rows without content (also via TOKAMAK_CAPTURE)",
        ))
        .arg(flag("debug", "Verbose debug logging (also enabled via TOKAMAK_DEBUG=1)"))
        .arg(
            Arg::new("passthrough")
                .num_args(0..)
                .trailing_var_arg(true)
                .allow_hyphen_values(true)
                .hide(true),
        )
}

pub fn build_command() -> Command {
    Command::new(crate::band::current().cli_name())
        .about(CLI_DESCRIPTION)
        .before_help(banner_text())
        .after_help(root_after_help())
        .disable_version_flag(true)
        .arg(
            // Commander printed the bare version for -V/--version.
            Arg::new("version-flag")
                .short('V')
                .long("version")
                .help("output the version number")
                .action(ArgAction::SetTrue)
                .global(false),
        )
        .subcommand(Command::new("version").about("Show the CLI version"))
        .subcommand(crate::mcp::command())
        .subcommand(
            Command::new("auth")
                .about("Authenticate with your Tokamak account (approve the login in your browser)")
                .after_help(
                    "
Examples:
  tokamak auth                                  # Authenticate with prod
  tokamak-stag auth                             # Authenticate with staging (own ~/.tokamak-stag)
  tokamak-dev auth                              # Authenticate with dev (own ~/.tokamak-dev)
  tokamak auth --api-url https://api-dev.example.com  # One-off: point THIS binary at dev
  tokamak auth status                           # Show who you are signed in as
  tokamak auth logout                           # Revoke the CLI key and clear credentials

Prefer `tokamak auth-token` on a machine where the approval flow cannot run.",
                )
                .arg(api_url_arg())
                .arg(value_arg("org", "name-or-id", "Organization that pays for requests"))
                .arg(value_arg("team", "name-or-id", "Team this key's usage is attributed to: a path such as engineering/platform, a unique name, or its id (fixed once created; \"none\" for no attribution)"))
                .arg(flag("paste-token", "Use the legacy paste-the-access-token flow"))
                .subcommand(
                    Command::new("status")
                        .about("Show authentication status (account, endpoint, API key expiry)"),
                )
                .subcommand(
                    Command::new("logout")
                        .about("Revoke the CLI API key and clear saved credentials"),
                ),
        )
        .subcommand(
            Command::new("auth-token")
                .about("Authenticate by pasting an access token from the web UI (for servers / restricted environments)")
                .after_help(
                    "
Examples:
  tokamak auth-token                                  # Open the web UI, paste the token back
  tokamak auth-token --api-url http://localhost:3001  # Local stack
  tokamak auth-token --token \"$JWT\"                   # Unattended
  echo \"$JWT\" | tokamak auth-token --stdin            # Unattended, token off the argv

The pasted token is used once to identify you and mint an API key; it is
never written to disk. Only the resulting sk_live_... key is saved.",
                )
                .arg(api_url_arg())
                .arg(value_arg("org", "name-or-id", "Organization that pays for requests"))
                .arg(value_arg("team", "name-or-id", "Team this key's usage is attributed to: a path such as engineering/platform, a unique name, or its id (fixed once created; \"none\" for no attribution)"))
                .arg(value_arg(
                    "token",
                    "token",
                    "Supply the access token directly instead of being prompted",
                ))
                .arg(flag("stdin", "Read the access token from stdin")),
        )
        .subcommand(
            Command::new("status")
                .about("Show Tokamak CLI, API, and upgrade status")
                .after_help(
                    "
Examples:
  tokamak status                         # Show local config + API connectivity
  tokamak status --timeout-ms 5000       # Allow slower API and version probes",
                )
                .arg(
                    Arg::new("timeout-ms")
                        .long("timeout-ms")
                        .value_name("ms")
                        .help("API probe timeout in milliseconds")
                        .default_value("2500"),
                ),
        )
        .subcommand(Command::new("org").about("Manage organization credentials")
            .subcommand_required(true)
            .subcommand(Command::new("list"))
            .subcommand(Command::new("current"))
            .subcommand(Command::new("switch").arg(Arg::new("organization"))))
        .subcommand(Command::new("switch").about("Switch organization for new launches").arg(Arg::new("organization")))
        .subcommand(launch_command())
        .subcommand(
            Command::new("orchestrate")
                .alias("orch")
                .about("AI agent orchestrator with phase-based parallel execution")
                .after_help(
                    "
The orchestrator turns a PLAN.md into phases and tasks (planner + phase
planner agents), runs workers in parallel git worktrees, merges their
branches, and gates each batch/phase with the shell checks and validator
agents the planner chose. Progress checkpoints after every batch, so an
interrupted session resumes with --session (or the interactive picker).

Examples:
  tokamak orchestrate --plan ./PLAN.md    # New session from a plan
  tokamak orchestrate                     # Interactive: new or resume
  tokamak orchestrate --session <dir>     # Resume a specific session
  tokamak orchestrate status              # Progress of the latest session",
                )
                .arg(value_arg("plan", "file", "Path to PLAN.md (copied into a new session)"))
                .arg(
                    Arg::new("config")
                        .short('c')
                        .long("config")
                        .value_name("path")
                        .help("Path to config file"),
                )
                .arg(
                    Arg::new("worker-turns")
                        .long("worker-turns")
                        .value_name("n")
                        .value_parser(clap::value_parser!(u32))
                        .help("Worker turns per phase"),
                )
                .arg(flag("no-validators", "Disable validators (worker-only mode)"))
                .arg(flag("no-setup", "Skip the setup/planning phase"))
                .arg(
                    Arg::new("max-hours")
                        .long("max-hours")
                        .value_name("n")
                        .value_parser(clap::value_parser!(f64))
                        .help("Max runtime in hours"),
                )
                .arg(value_arg("session", "path", "Resume an existing session directory"))
                .arg(
                    Arg::new("verbose")
                        .short('v')
                        .long("verbose")
                        .action(ArgAction::SetTrue)
                        .help("Verbose output"),
                )
                .arg(flag(
                    "default-claude",
                    "Use the machine's own Claude auth (skip the Tokamak env bridge)",
                ))
                .subcommand(
                    Command::new("status")
                        .about("Session status, progress, and verdicts")
                        .arg(value_arg("session", "path", "Session directory")),
                ),
        )
        .subcommand(Command::new("outcome").about("Report work outcomes").subcommand_required(true)
            .subcommand(Command::new("record").arg(value_arg("file","path","JSON outcome report").required(true))))
        .subcommand(Command::new("run").about("Track server workload runs").subcommand_required(true)
            .subcommand(Command::new("begin").arg(value_arg("external-id","id","Idempotency ID").required(true)).arg(value_arg("workload","name","Workload name").required(true)).arg(value_arg("acceptance","definition","Acceptance definition").required(true)))
            .subcommand(Command::new("show").arg(value_arg("id","uuid","Run ID").required(true)))
            .subcommand(Command::new("end").arg(value_arg("id","uuid","Run ID").required(true)).arg(value_arg("state","state","completed or failed").required(true))))
        .subcommand(
            Command::new("usage")
                .about("View token usage summary")
                .after_help(
                    "
Examples:
  tokamak usage                          # Usage for last 30 days (totals, cost, per-model)
  tokamak usage --period week            # Last 7 days
  tokamak usage --period day             # Last 24 hours
  tokamak usage --json                   # Machine-readable
  tokamak usage limits                   # Current 5-hour usage limit windows
  tokamak usage limits --provider codex  # Filter limit status by provider",
                )
                .arg(
                    Arg::new("period")
                        .long("period")
                        .value_name("period")
                        .help("Time period: day, week, month (default: month)")
                        .default_value("month"),
                )
                .arg(flag("json", "Print the raw /v1/usage/me response"))
                .subcommand(
                    Command::new("limits")
                        .about("View current 5-hour usage limit windows")
                        .after_help(
                            "
Examples:
  tokamak usage limits
  tokamak usage limits --provider codex --source otlp
  tokamak usage limits --organization-id 12 --model claude-sonnet-4-20250514
  tokamak usage limits --json",
                        )
                        .arg(value_arg(
                            "provider",
                            "provider",
                            "Filter by provider, e.g. codex or anthropic",
                        ))
                        .arg(value_arg("model", "model", "Filter by requested model"))
                        .arg(value_arg(
                            "source",
                            "source",
                            "Filter by source, e.g. proxy or otlp",
                        ))
                        .arg(value_arg(
                            "organization-id",
                            "id",
                            "Resolve organization-scoped policies for this organization ID",
                        ))
                        .arg(flag("json", "Print raw JSON response")),
                ),
        )
        .subcommand(
            Command::new("config")
                .about("Configuration management")
                .after_help(format!(
                    "
Examples:
  tokamak config show                    # Display current config
  tokamak config set claude_disable_nonessential_traffic true
                                         # Opt Claude Code out of nonessential traffic
  tokamak config set-tag exp-42 team:ml  # Tag every launch (X-Tokamak-Tag) by default
  tokamak config clear-tag               # Stop sending default tags
  tokamak config claude                  # Set shell env vars to use Tokamak as Claude API
  tokamak config claude --remove         # Remove Tokamak env vars from shell
  tokamak config vscode                  # Generate VS Code config (.vscode/)
  tokamak config vscode --dry-run        # Preview without writing files

Config file: ~/{}/config.json",
                    crate::band::current().config_dir_name()
                ))
                .subcommand(Command::new("show").about("Display current configuration"))
                .subcommand(
                    Command::new("set")
                        .about("Change a saved setting")
                        .after_help(format!(
                            "
Settings:
  claude_disable_nonessential_traffic true|false
      Start launched Claude Code sessions with CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1.
      {}
      Survives `tokamak auth`. Environment logins (TOKAMAK_API_KEY with
      TOKAMAK_BASE_URL) do not read the saved file and keep the default.",
                            crate::commands::config_cmd::NONESSENTIAL_OPT_IN_COST
                        ))
                        .arg(
                            Arg::new("key")
                                .value_name("setting")
                                .help("Setting name")
                                .required(true)
                                .value_parser(crate::commands::config_cmd::SETTABLE_KEYS),
                        )
                        .arg(
                            Arg::new("value")
                                .value_name("value")
                                .help("true or false")
                                .required(true)
                                .value_parser(["true", "false"]),
                        ),
                )
                .subcommand(
                    Command::new("set-tag")
                        .about("Save default tags every launch sends as X-Tokamak-Tag")
                        .arg(
                            Arg::new("tags")
                                .value_name("tag")
                                .num_args(1..)
                                .required(true)
                                .help("One or more tags (comma lists allowed); replaces the saved set"),
                        ),
                )
                .subcommand(Command::new("clear-tag").about("Remove the saved default launch tags"))
                .subcommand(
                    Command::new("claude")
                        .about("Override 'claude' to always use Tokamak API in your shell profile")
                        .arg(flag("remove", "Remove Tokamak env vars from shell profile"))
                        .arg(flag(
                            "model-selection",
                            "Interactively select Tokamak models per Claude tier",
                        )),
                )
                .subcommand(
                    Command::new("vscode")
                        .about("Configure VS Code for AI-assisted development")
                        .arg(flag("dry-run", "Show what would be created without writing"))
                        .arg(flag(
                            "force",
                            "Overwrite existing files instead of merging",
                        ))
                        .arg(
                            Arg::new("agents")
                                .long("agents")
                                .value_name("list")
                                .help("Comma-separated agents to configure (claude,copilot,codex,opencode)")
                                .default_value("all"),
                        ),
                ),
        )
        .subcommand(
            Command::new("update")
                .about("Update the Tokamak CLI to the latest version")
                .arg(
                    Arg::new("force")
                        .long("force")
                        .action(ArgAction::SetTrue)
                        .help("Install what the manifest serves even if it is not newer"),
                ),
        )
        .subcommand(
            Command::new("disable-log")
                .about("Disable API request logging for privacy (requests still work, just not logged)")
                .arg(flag("session", "Disable only for this shell session"))
                .arg(flag("permanent", "Disable permanently (default)")),
        )
        .subcommand(
            Command::new("enable-log")
                .about("Enable API request logging (re-enables after disable-log)"),
        )
        .subcommand(
            Command::new("completion")
                .about("Generate shell completion script")
                .after_help(
                    "
Examples:
  tokamak completion zsh                         # Print zsh completions
  tokamak completion bash                        # Print bash completions
  tokamak completion zsh --name tokamak-local    # For aliases

Setup (add to your shell profile):
  # Zsh — add to ~/.zshrc:
  eval \"$(tokamak completion zsh)\"
  eval \"$(tokamak-local completion zsh --name tokamak-local)\"

  # Bash — add to ~/.bashrc:
  eval \"$(tokamak completion bash)\"",
                )
                .arg(
                    Arg::new("shell")
                        .value_name("shell")
                        .required(true)
                        .help("Shell type: zsh or bash"),
                )
                .arg(value_arg(
                    "name",
                    "name",
                    "Override command name (for aliases like tokamak-local)",
                )),
        )
        .subcommand(
            Command::new("uninstall")
                .about("Remove the Tokamak CLI from this system")
                .arg(flag("force", "Skip confirmation prompt"))
                .arg(flag(
                    "purge",
                    "Also remove all data, sessions, and config (full ~/.tokamak removal)",
                )),
        )
}

pub fn render_launch_help() -> String {
    build_command()
        .find_subcommand_mut("launch")
        .expect("launch subcommand exists")
        .render_help()
        .to_string()
}

pub fn run(argv: Vec<String>) -> ! {
    let mut command = build_command();
    let matches = match command.try_get_matches_from_mut(&argv) {
        Ok(matches) => matches,
        Err(err) => {
            // clap renders its own help/version/error output.
            err.exit();
        }
    };

    if matches.get_flag("version-flag") {
        println!("{CLI_VERSION}");
        std::process::exit(0);
    }

    match matches.subcommand() {
        Some(("mcp", sub)) => {
            if let Err(message) = crate::mcp::run(sub) {
                eprintln!("{message}");
                std::process::exit(1);
            }
        }
        Some(("version", _)) => {
            println!("{CLI_VERSION}");
        }
        Some(("org", sub)) => {
            if let Some((action, args)) = sub.subcommand() {
                let target = if action == "switch" {
                    args.get_one::<String>("organization").map(String::as_str)
                } else {
                    None
                };
                if let Err(e) = crate::organizations::run(action, target) {
                    crate::ui::logger::log_error(&e);
                    std::process::exit(1);
                }
            }
        }
        Some(("switch", sub)) => {
            if let Err(e) = crate::organizations::run(
                "switch",
                sub.get_one::<String>("organization").map(String::as_str),
            ) {
                crate::ui::logger::log_error(&e);
                std::process::exit(1);
            }
        }
        Some(("auth", sub)) => match sub.subcommand() {
            Some(("status", _)) => crate::commands::auth::run_auth_status(),
            Some(("logout", _)) => crate::commands::auth::run_auth_logout(),
            _ => crate::commands::auth::run_auth(
                sub.get_one::<String>("api-url").map(String::as_str),
                sub.get_flag("paste-token"),
                sub.get_one::<String>("org").map(String::as_str),
                sub.get_one::<String>("team").map(String::as_str),
            ),
        },
        Some(("auth-token", sub)) => crate::commands::auth::run_auth_token(
            sub.get_one::<String>("api-url").map(String::as_str),
            sub.get_one::<String>("token").map(String::as_str),
            sub.get_flag("stdin"),
            sub.get_one::<String>("org").map(String::as_str),
            sub.get_one::<String>("team").map(String::as_str),
        ),
        Some(("status", sub)) => {
            let timeout_ms = sub
                .get_one::<String>("timeout-ms")
                .and_then(|value| value.parse::<u64>().ok())
                .filter(|value| *value > 0)
                .unwrap_or(2_500);
            crate::commands::status::run_status(timeout_ms);
        }
        Some(("launch", _)) => {
            // Normally pre-dispatched in main.rs; `tokamak launch` reaching
            // clap means it parsed cleanly (e.g. bare `launch`) — route it.
            crate::launch::run(&argv[2..]);
        }
        Some(("orchestrate", sub)) => match sub.subcommand() {
            Some(("status", status)) => crate::commands::orchestrate::run_orchestrate_status(
                status.get_one::<String>("session").map(String::as_str),
            ),
            _ => crate::commands::orchestrate::run_orchestrate(
                crate::commands::orchestrate::OrchestrateOptions {
                    plan: sub.get_one::<String>("plan").cloned(),
                    config_path: sub.get_one::<String>("config").cloned(),
                    worker_turns: sub.get_one::<u32>("worker-turns").copied(),
                    no_validators: sub.get_flag("no-validators"),
                    no_setup: sub.get_flag("no-setup"),
                    max_hours: sub.get_one::<f64>("max-hours").copied(),
                    session: sub.get_one::<String>("session").cloned(),
                    verbose: sub.get_flag("verbose"),
                    default_claude: sub.get_flag("default-claude"),
                },
            ),
        },
        Some(("outcome" | "run", sub)) => {
            if let Err(err) = crate::commands::economics::command(sub) {
                crate::ui::logger::log_error(&err);
                std::process::exit(1);
            }
        }
        Some(("usage", sub)) => match sub.subcommand() {
            Some(("limits", limits)) => {
                crate::commands::usage::run_usage_limits(
                    &crate::commands::usage::UsageLimitsOptions {
                        provider: limits.get_one::<String>("provider").cloned(),
                        model: limits.get_one::<String>("model").cloned(),
                        source: limits.get_one::<String>("source").cloned(),
                        organization_id: limits.get_one::<String>("organization-id").cloned(),
                        json: limits.get_flag("json"),
                    },
                );
            }
            _ => crate::commands::usage::run_usage(
                sub.get_one::<String>("period")
                    .map(String::as_str)
                    .unwrap_or("month"),
                sub.get_flag("json"),
            ),
        },
        Some(("config", sub)) => match sub.subcommand() {
            Some(("show", _)) => crate::commands::config_cmd::run_config_show(),
            Some(("set", set)) => crate::commands::config_cmd::run_config_set(
                set.get_one::<String>("key")
                    .map(String::as_str)
                    .unwrap_or(""),
                set.get_one::<String>("value")
                    .map(String::as_str)
                    .unwrap_or(""),
            ),
            Some(("set-tag", set)) => crate::commands::config_cmd::run_config_set_tag(
                &set.get_many::<String>("tags")
                    .map(|values| values.cloned().collect::<Vec<_>>())
                    .unwrap_or_default(),
            ),
            Some(("clear-tag", _)) => crate::commands::config_cmd::run_config_clear_tag(),
            Some(("claude", claude)) => crate::commands::config_cmd::run_config_claude(
                claude.get_flag("remove"),
                claude.get_flag("model-selection"),
            ),
            Some(("vscode", vscode)) => crate::commands::config_cmd::run_config_vscode(
                vscode.get_flag("dry-run"),
                vscode.get_flag("force"),
                vscode
                    .get_one::<String>("agents")
                    .map(String::as_str)
                    .unwrap_or("all"),
            ),
            _ => {
                // Bare `tokamak config` prints the group help, like commander.
                let mut command = build_command();
                let config = command
                    .find_subcommand_mut("config")
                    .expect("config subcommand exists");
                print!("{}", config.render_help());
            }
        },
        Some(("update", sub)) => crate::commands::update::run_update(sub.get_flag("force")),
        Some(("disable-log", sub)) => {
            crate::commands::log_toggle::run_disable_log(sub.get_flag("session"))
        }
        Some(("enable-log", _)) => crate::commands::log_toggle::run_enable_log(),
        Some(("completion", sub)) => crate::commands::completion::run_completion(
            sub.get_one::<String>("shell")
                .map(String::as_str)
                .unwrap_or(""),
            sub.get_one::<String>("name").map(String::as_str),
        ),
        Some(("uninstall", sub)) => {
            crate::commands::uninstall::run_uninstall(sub.get_flag("force"), sub.get_flag("purge"))
        }
        _ => {
            // No subcommand: print help like commander did (exit 1).
            let mut command = build_command();
            let _ = command.print_help();
            println!();
            std::process::exit(1);
        }
    }
    std::process::exit(0);
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_command_tree_parses_and_carries_every_command() {
        let command = build_command();
        command.clone().debug_assert();
        for name in [
            "version",
            "auth",
            "auth-token",
            "status",
            "launch",
            "usage",
            "config",
            "update",
            "disable-log",
            "enable-log",
            "completion",
            "uninstall",
        ] {
            assert!(
                command.find_subcommand(name).is_some(),
                "missing subcommand {name}"
            );
        }
        let status = command.find_subcommand("status").unwrap();
        assert!(status
            .get_arguments()
            .any(|arg| arg.get_long() == Some("timeout-ms")));
        let usage = command.find_subcommand("usage").unwrap();
        let limits = usage.find_subcommand("limits").unwrap();
        assert!(limits
            .get_arguments()
            .any(|arg| arg.get_long() == Some("provider")));
        // --team-id was removed with the team plumbing.
        assert!(!limits
            .get_arguments()
            .any(|arg| arg.get_long() == Some("team-id")));
        assert!(limits
            .get_arguments()
            .any(|arg| arg.get_long() == Some("json")));
    }

    #[test]
    fn launch_help_renders_with_the_examples() {
        let help = render_launch_help();
        assert!(help.contains("tokamak launch claude --check"));
        assert!(help.contains("--no-pin-claude"));
        // A model is chosen only with --model; the tool is always an agent.
        assert!(help.contains("tokamak launch claude --model minimax "));
        assert!(help.contains(&format!(
            "Agent to launch: {}.",
            crate::launch::tool_names().join(", ")
        )));
        for retired in ["model slug", "tokamak launch minimax", "<model-slug>"] {
            assert!(!help.contains(retired), "{retired}");
        }
        let root = root_after_help();
        assert!(root.contains("launch claude --model <id>"));
        assert!(!root.contains("<model-slug>"));
    }
}
