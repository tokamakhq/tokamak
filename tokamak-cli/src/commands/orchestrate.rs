// `tokamak orchestrate` — run the orchestrator; `orchestrate status` — inspect
// a session. Port of src/commands/orchestrate.ts (the Tokamak-config bridge
// plus the command surface; the TUI/REPL entry points did not survive).

use std::path::{Path, PathBuf};

use crate::claude::runtime::{
    build_claude_env_plan_with, merge_unset_env, ClaudeMode, TOKAMAK_CLAUDE_MODEL_ENV_KEYS,
};
use crate::config::{config_exists, load_tokamak_config};
use crate::orchestrator::checklist::Checklist;
use crate::orchestrator::config::{
    create_session, get_latest_session, init_orchestrator, list_sessions, load_config,
    merge_cli_overrides, CliOverrides, CHECKLIST_FILENAME, METRICS_FILENAME, PLAN_FILENAME,
    RUNS_SUBDIR,
};
use crate::orchestrator::run_file::list_run_files;
use crate::orchestrator::types::{OrchestratorConfig, TaskStatus};
use crate::orchestrator::{Orchestrator, NO_PLAN_ERROR};
use crate::ui::logger::{log_error, log_info, log_success};
use crate::ui::select::{opt, prompt_select, SelectConfig};
use crate::ui::style;

pub struct OrchestrateOptions {
    pub plan: Option<String>,
    pub config_path: Option<String>,
    pub worker_turns: Option<u32>,
    pub no_validators: bool,
    pub no_setup: bool,
    pub max_hours: Option<f64>,
    pub session: Option<String>,
    pub verbose: bool,
    pub default_claude: bool,
}

/// Inject the Tokamak router env (base URL, auth, tuning)
/// into every orchestrator profile that doesn't carry its own auth — the same
/// unpinned env plan `tokamak launch claude` builds. Explicit profile model
/// values override the plan's inherited-environment cleanup in the runner.
fn bridge_tokamak_config(config: &mut OrchestratorConfig) -> Result<(), String> {
    bridge_tokamak_config_with(
        config,
        &crate::claude::routing::ensure_native_routing,
        &crate::claude::runtime::env_lookup,
    )
}

fn bridge_tokamak_config_with(
    config: &mut OrchestratorConfig,
    check_routing: &dyn Fn(&crate::config::TokamakConfig) -> Result<(), String>,
    lookup: &dyn Fn(&str) -> Option<String>,
) -> Result<(), String> {
    if !config_exists() {
        return Err("Not authenticated. Run 'tokamak auth' first.".to_string());
    }
    let tokamak_config = load_tokamak_config()?;
    if config.profiles.values().any(|profile| {
        !profile.env.contains_key("ANTHROPIC_AUTH_TOKEN")
            && !profile.env.contains_key("ANTHROPIC_API_KEY")
            && !TOKAMAK_CLAUDE_MODEL_ENV_KEYS
                .iter()
                .any(|key| profile.env.contains_key(*key))
    }) {
        check_routing(&tokamak_config)?;
    }
    let plan = build_claude_env_plan_with(ClaudeMode::Tokamak, Some(&tokamak_config), lookup);

    for profile in config.profiles.values_mut() {
        if profile.env.contains_key("ANTHROPIC_AUTH_TOKEN")
            || profile.env.contains_key("ANTHROPIC_API_KEY")
        {
            continue;
        }
        profile.reset_model_selection = !TOKAMAK_CLAUDE_MODEL_ENV_KEYS
            .iter()
            .any(|key| profile.env.contains_key(*key));
        // The plan turns tool search on for Claude models only; a profile
        // that pins another model keeps Claude Code's default.
        let pins_other_models = TOKAMAK_CLAUDE_MODEL_ENV_KEYS.iter().any(|key| {
            profile
                .env
                .get(*key)
                .is_some_and(|model| !crate::claude::runtime::discovery_covers_model(model))
        });
        for (key, value) in &plan.env {
            if pins_other_models && key == crate::claude::runtime::TOOL_SEARCH_ENV {
                continue;
            }
            profile
                .env
                .entry(key.clone())
                .or_insert_with(|| value.clone());
        }
        let incoming: Vec<&str> = plan.unset_env.iter().map(String::as_str).collect();
        profile.unset_env = merge_unset_env(std::mem::take(&mut profile.unset_env), &incoming);
    }
    Ok(())
}

/// `--default-claude`: strip only the Tokamak auth vars so the machine's own
/// Claude auth is used; model env vars in profiles are preserved.
fn strip_tokamak_claude_env(config: &mut OrchestratorConfig) {
    const AUTH_KEYS: [&str; 3] = [
        "ANTHROPIC_BASE_URL",
        "ANTHROPIC_AUTH_TOKEN",
        "ANTHROPIC_API_KEY",
    ];
    for profile in config.profiles.values_mut() {
        profile.unset_env = merge_unset_env(std::mem::take(&mut profile.unset_env), &AUTH_KEYS);
    }
}

fn is_tty() -> bool {
    use std::io::IsTerminal;
    std::io::stdin().is_terminal() && std::io::stdout().is_terminal()
}

fn select_session_interactively(config: &mut OrchestratorConfig) -> Result<(), String> {
    let sessions = list_sessions();
    if sessions.is_empty() {
        let session = create_session()?;
        config.session_dir = Some(session.display().to_string());
        log_info("Starting a new session.");
        return Ok(());
    }

    let choice = prompt_select(SelectConfig::new(
        "What would you like to do?",
        vec![
            opt("Start a new session", "new"),
            opt("Resume a previous session", "resume"),
        ],
    ))
    .map_err(|err| err.to_string())?;

    if choice == "new" {
        let session = create_session()?;
        config.session_dir = Some(session.display().to_string());
        return Ok(());
    }

    let options = sessions
        .iter()
        .map(|s| {
            let plan = if s.has_plan { "has plan" } else { "no plan" };
            let done = if s.completed { " [done]" } else { "" };
            opt(
                format!(
                    "{}  |  {:>3} runs  |  {}  |  {plan}{done}",
                    s.name, s.run_count, s.last_run_at
                ),
                s.path.clone(),
            )
        })
        .collect();
    let selected = prompt_select(SelectConfig::new("Select a session to resume:", options))
        .map_err(|err| err.to_string())?;
    log_success(&format!("Resuming {selected}"));
    config.session_dir = Some(selected);
    Ok(())
}

pub fn run_orchestrate(opts: OrchestrateOptions) {
    if let Err(err) = init_orchestrator() {
        log_error(&format!("Failed to initialize orchestrator: {err}"));
        std::process::exit(1);
    }

    let mut config = load_config(opts.config_path.as_deref().map(Path::new));

    if opts.default_claude {
        strip_tokamak_claude_env(&mut config);
    } else if let Err(err) = bridge_tokamak_config(&mut config) {
        log_error(&err);
        std::process::exit(1);
    }

    merge_cli_overrides(
        &mut config,
        &CliOverrides {
            worker_turns: opts.worker_turns,
            no_validators: opts.no_validators,
            no_planning: opts.no_setup,
            max_hours: opts.max_hours,
            verbose: opts.verbose,
            plan_path: opts.plan.clone(),
        },
    );

    // Session selection: --session wins; --plan creates a fresh session and
    // copies the plan in; otherwise a TTY gets the new/resume picker.
    if let Some(session) = &opts.session {
        config.session_dir = Some(session.clone());
    } else if let Some(plan) = &opts.plan {
        let session = match create_session() {
            Ok(session) => session,
            Err(err) => {
                log_error(&format!("Failed to create session: {err}"));
                std::process::exit(1);
            }
        };
        let plan_src = Path::new(plan);
        if plan_src.exists() {
            let _ = std::fs::copy(plan_src, session.join(PLAN_FILENAME));
            config.plan_path = Some(PLAN_FILENAME.to_string());
        }
        config.session_dir = Some(session.display().to_string());
    } else if is_tty() {
        if let Err(err) = select_session_interactively(&mut config) {
            log_error(&err);
            std::process::exit(1);
        }
    }

    let reporting = if opts.default_claude {
        None
    } else {
        match crate::commands::economics::begin_orchestration() {
            Ok((account, id)) => {
                for profile in config.profiles.values_mut() {
                    if profile.env.get("ANTHROPIC_AUTH_TOKEN") == Some(&account.api_key) {
                        let headers = profile
                            .env
                            .entry("ANTHROPIC_CUSTOM_HEADERS".into())
                            .or_default();
                        if !headers.is_empty() {
                            headers.push('\n');
                        }
                        headers.push_str(&format!("X-Tokamak-Run-Id: {id}"));
                        // The run's tags ride next to its run id.
                        *headers = crate::launch::telemetry::merge_attribution_lines(headers);
                    }
                }
                std::env::set_var("TOKAMAK_RUN_ID", &id);
                log_info(&format!("Workload run: {id}"));
                Some((account, id))
            }
            Err(err) => {
                log_error(&format!("Cannot start workload reporting: {err}"));
                std::process::exit(1);
            }
        }
    };
    let mut orchestrator = Orchestrator::new(config);
    let result = orchestrator.run();
    if let Some((account, id)) = reporting {
        if let Err(err) =
            crate::commands::economics::end_orchestration(&account, &id, result.is_ok())
        {
            log_error(&format!("Run {id} needs reconciliation: {err}"));
        }
    }
    if let Err(err) = result {
        log_error(&err);
        if err == NO_PLAN_ERROR {
            println!();
            println!("  A plan is a short markdown brief of what to build:");
            println!("    tokamak orchestrate --plan ./PLAN.md");
        }
        std::process::exit(1);
    }
}

// ── orchestrate status ───────────────────────────────────────────────

fn session_runs_dir(session: Option<&str>) -> Option<PathBuf> {
    if let Some(session) = session {
        let path = Path::new(session);
        if path.exists() {
            return Some(path.join(RUNS_SUBDIR));
        }
    }
    if let Some(latest) = get_latest_session() {
        return Some(latest.join(RUNS_SUBDIR));
    }
    let local = Path::new(RUNS_SUBDIR);
    local.exists().then(|| local.to_path_buf())
}

pub fn run_orchestrate_status(session: Option<&str>) {
    let Some(runs_dir) = session_runs_dir(session).filter(|d| d.exists()) else {
        log_error("No runs directory found. Run tokamak orchestrate first.");
        std::process::exit(1);
    };

    let run_files = list_run_files(&runs_dir);
    if run_files.is_empty() {
        log_error("No runs found.");
        std::process::exit(1);
    }

    println!("{}   {}", style::bold("Runs:"), run_files.len());
    let last = run_files.last().unwrap();
    println!(
        "{}   {} (#{}, {})",
        style::bold("Last:"),
        last.file_path
            .file_name()
            .map(|n| n.to_string_lossy().to_string())
            .unwrap_or_default(),
        last.run_id,
        last.template
    );

    // Checklist progress.
    let checklist_path = runs_dir.join(CHECKLIST_FILENAME);
    if let Ok(checklist) = Checklist::from_file(&checklist_path) {
        let progress = checklist.progress();
        println!(
            "{} {}/{} verified",
            style::bold("Tasks:"),
            progress.verified,
            progress.total
        );
        for phase in &checklist.data.phases {
            let done = phase
                .tasks
                .iter()
                .filter(|t| t.status == TaskStatus::Verified)
                .count();
            println!(
                "  {} {} — {}/{} tasks",
                style::dim(&phase.id),
                phase.name,
                done,
                phase.tasks.len()
            );
        }
    }

    // Checkpoint: overall state.
    let checkpoint_path = runs_dir.join("checkpoint.json");
    if let Ok(text) = std::fs::read_to_string(&checkpoint_path) {
        if let Ok(cp) = serde_json::from_str::<serde_json::Value>(&text) {
            let completed = cp.get("completed").and_then(serde_json::Value::as_bool) == Some(true)
                || cp.get("exitApproved").and_then(serde_json::Value::as_bool) == Some(true);
            let status = if completed {
                style::green("COMPLETE")
            } else {
                style::yellow("IN PROGRESS")
            };
            println!("{} {status}", style::bold("Status:"));
            if let Some(elapsed) = cp.get("elapsedSeconds").and_then(serde_json::Value::as_f64) {
                println!("{}   {}s", style::bold("Time:"), elapsed.round() as u64);
            }
        }
    }

    // Legacy metrics.jsonl from TS-era sessions, when present.
    if let Ok(text) = std::fs::read_to_string(runs_dir.join(METRICS_FILENAME)) {
        let metrics: Vec<serde_json::Value> = text
            .lines()
            .filter(|l| !l.trim().is_empty())
            .filter_map(|l| serde_json::from_str(l).ok())
            .collect();
        if let Some(last) = metrics.last() {
            println!("{} {}", style::bold("Cycles:"), metrics.len());
            if let Some(verdicts) = last.get("verdicts").and_then(serde_json::Value::as_object) {
                println!("{}", style::bold("\nLast cycle verdicts:"));
                for (name, passed) in verdicts {
                    let icon = if passed.as_bool() == Some(true) {
                        style::green("PASS")
                    } else {
                        style::red("FAIL")
                    };
                    let detail = last
                        .get("verdictDetails")
                        .and_then(|d| d.get(name))
                        .and_then(serde_json::Value::as_str)
                        .unwrap_or("");
                    println!("  {name}: {icon} {}", style::dim(detail));
                }
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::config::{save_tokamak_config, tests::isolated_home, TokamakConfig};
    use crate::orchestrator::{config::default_config, runner::build_command};

    #[test]
    fn bridge_gates_ordinary_profiles_and_preserves_every_explicit_model_key() {
        let _home = isolated_home();
        save_tokamak_config(&TokamakConfig {
            api_endpoint: "https://gateway.example.com".into(),
            api_key: "test-only".into(),
            default_model: "catalog/saved".into(),
            ..Default::default()
        })
        .unwrap();
        let mut config = default_config();
        let err = bridge_tokamak_config_with(
            &mut config,
            &|_| Err("routing unavailable".into()),
            &|_| None,
        )
        .unwrap_err();
        assert_eq!(err, "routing unavailable");
        assert!(config.profiles["default"].env.is_empty());
        for key in TOKAMAK_CLAUDE_MODEL_ENV_KEYS {
            let mut config = default_config();
            config
                .profiles
                .get_mut("default")
                .unwrap()
                .env
                .insert(key.into(), "explicit-profile-value".into());
            bridge_tokamak_config_with(
                &mut config,
                &|_| panic!("explicit profiles must bypass the gate"),
                &|_| None,
            )
            .unwrap();
            let profile = &config.profiles["default"];
            assert!(!profile.reset_model_selection, "{key}");
            let command = build_command(profile, Path::new("."), None);
            assert!(!command.get_args().any(|arg| arg == "--model"));
            let value = command.get_envs().find(|(k, _)| *k == key).unwrap().1;
            assert_eq!(value.unwrap(), "explicit-profile-value");
        }
    }

    #[test]
    fn bridge_and_spawn_reset_saved_models_but_preserve_explicit_profiles() {
        let home = isolated_home();
        save_tokamak_config(&TokamakConfig {
            api_endpoint: "https://gateway.example.com".into(),
            api_key: "test-key".into(),
            default_model: "catalog/old-model".into(),
            opus_model: Some("catalog/old-opus".into()),
            auto_compact_pct: Some(30),
            ..Default::default()
        })
        .unwrap();
        for explicit_key in [
            None,
            Some("ANTHROPIC_MODEL"),
            Some("ANTHROPIC_DEFAULT_MODEL"),
        ] {
            let mut config = default_config();
            if let Some(key) = explicit_key {
                config
                    .profiles
                    .get_mut("default")
                    .unwrap()
                    .env
                    .insert(key.into(), "catalog/chosen-model".into());
            }
            bridge_tokamak_config_with(&mut config, &|_| Ok(()), &|_| None).unwrap();
            let profile = &config.profiles["default"];
            let command = build_command(profile, home.dir.path(), None);
            let args: Vec<_> = command.get_args().map(|v| v.to_str().unwrap()).collect();
            assert_eq!(
                args.windows(2).any(|p| p == ["--model", "default"]),
                explicit_key.is_none()
            );
            let env: std::collections::BTreeMap<_, _> = command
                .get_envs()
                .map(|(k, v)| (k.to_str().unwrap(), v.map(|v| v.to_str().unwrap())))
                .collect();
            assert_eq!(env["ANTHROPIC_AUTH_TOKEN"], Some("test-key"));
            for key in [
                "ANTHROPIC_MODEL",
                "ANTHROPIC_DEFAULT_MODEL",
                "ANTHROPIC_DEFAULT_OPUS_MODEL",
                "CLAUDE_CODE_AUTO_COMPACT_WINDOW",
                "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE",
            ] {
                assert_eq!(
                    env[key],
                    if explicit_key == Some(key) {
                        Some("catalog/chosen-model")
                    } else {
                        None
                    },
                    "{key}"
                );
            }
        }
        assert_eq!(
            load_tokamak_config().unwrap().default_model,
            "catalog/old-model"
        );
    }

    #[test]
    fn bridged_profiles_get_hint_headers_and_tool_search_only_for_claude_models() {
        let _home = isolated_home();
        save_tokamak_config(&TokamakConfig {
            api_endpoint: "https://gateway.example.com".into(),
            api_key: "test-key".into(),
            ..Default::default()
        })
        .unwrap();
        for (model, tool_search) in [
            (None, Some("true")),
            (Some("anthropic/claude-sonnet-5"), Some("true")),
            (Some("minimaxai/minimax-m2.7"), None),
        ] {
            let mut config = default_config();
            if let Some(model) = model {
                config
                    .profiles
                    .get_mut("default")
                    .unwrap()
                    .env
                    .insert("ANTHROPIC_MODEL".into(), model.into());
            }
            bridge_tokamak_config_with(&mut config, &|_| Ok(()), &|_| None).unwrap();
            let profile = &config.profiles["default"];
            assert_eq!(
                profile
                    .env
                    .get(crate::claude::runtime::TOOL_SEARCH_ENV)
                    .map(String::as_str),
                tool_search,
                "{model:?}"
            );
            assert_eq!(
                profile.env[crate::claude::runtime::GATEWAY_HINT_HEADERS_ENV],
                "1"
            );
        }
    }

    #[test]
    fn bridge_leaves_profiles_with_their_own_auth_untouched() {
        let _home = isolated_home();
        save_tokamak_config(&TokamakConfig {
            api_key: "test-router-key".into(),
            api_endpoint: "https://gateway.example.com".into(),
            default_model: "catalog/old-model".into(),
            ..Default::default()
        })
        .unwrap();
        for auth in ["ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"] {
            let mut config = default_config();
            let profile = config.profiles.get_mut("default").unwrap();
            profile.env.insert(auth.into(), "test-own-key".into());
            profile
                .env
                .insert("ANTHROPIC_MODEL".into(), "own-model".into());
            let original = profile.env.clone();
            bridge_tokamak_config_with(&mut config, &|_| Ok(()), &|_| None).unwrap();
            let profile = &config.profiles["default"];
            assert_eq!(profile.env, original);
            assert!(profile.unset_env.is_empty());
            assert!(!profile.reset_model_selection);
        }
    }
}
