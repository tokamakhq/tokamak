// Port of commands/config-cmd.ts — `tokamak config show / set / claude / vscode`.

use std::path::{Path, PathBuf};

use serde_json::{json, Map, Value};

use crate::claude::model_selection::run_claude_model_selection;
use crate::claude::runtime::{
    build_claude_shell_exports, shell_quote_for, ClaudeMode, DEFAULT_AUTO_COMPACT_PCT,
    DEFAULT_CLAUDE_TIMEOUT_MS,
};
use crate::commands::auth::mask_key;
use crate::config::{
    config_file, load_saved_tokamak_config, load_tokamak_config, save_tokamak_config, TokamakConfig,
};
use crate::launch::telemetry::{normalize_tags, resolve_attribution, Attribution, MAX_TAGS};
use crate::platform::{ensure_dir, get_shell_name, get_shell_profile};
use crate::ui::logger::{log_error, log_info, log_success, log_warning};
use crate::ui::panel;
use crate::ui::select::{opt, prompt_select, SelectConfig};
use crate::ui::style;

// ── VS Code config helpers ──────────────────────────────────────────

fn read_json_file(file_path: &Path) -> Map<String, Value> {
    if !file_path.exists() {
        return Map::new();
    }
    match std::fs::read_to_string(file_path)
        .ok()
        .and_then(|raw| serde_json::from_str::<Value>(&raw).ok())
    {
        Some(Value::Object(map)) => map,
        _ => {
            log_warning(&format!(
                "Could not parse {}, treating as empty",
                file_path.display()
            ));
            Map::new()
        }
    }
}

fn write_json_file(file_path: &Path, data: &Map<String, Value>, dry_run: bool) {
    let json = format!(
        "{}\n",
        serde_json::to_string_pretty(&Value::Object(data.clone())).expect("json serializes")
    );
    if dry_run {
        println!(
            "{}",
            style::dim(&format!("[dry-run] {}:", file_path.display()))
        );
        println!("{json}");
        return;
    }
    if let Some(dir) = file_path.parent() {
        ensure_dir(dir);
    }
    let _ = std::fs::write(file_path, json);
    log_success(&format!("Wrote {}", file_path.display()));
}

fn merge_array_unique(existing: &[Value], incoming: &[Value]) -> Vec<Value> {
    let mut seen: Vec<String> = existing.iter().map(|v| v.to_string()).collect();
    let mut merged = existing.to_vec();
    for item in incoming {
        let key = item.to_string();
        if !seen.contains(&key) {
            merged.push(item.clone());
            seen.push(key);
        }
    }
    merged
}

pub fn merge_json_objects(
    existing: &Map<String, Value>,
    incoming: &Map<String, Value>,
) -> Map<String, Value> {
    let mut result = existing.clone();
    for (key, value) in incoming {
        match result.get(key) {
            None => {
                result.insert(key.clone(), value.clone());
            }
            Some(Value::Array(existing_items)) if value.is_array() => {
                let merged =
                    merge_array_unique(existing_items, value.as_array().expect("checked is_array"));
                result.insert(key.clone(), Value::Array(merged));
            }
            // Existing scalar/object keys are preserved (not overwritten).
            Some(_) => {}
        }
    }
    result
}

// ── config show ─────────────────────────────────────────────────────

pub fn run_config_show() {
    let cfg = match load_tokamak_config() {
        Ok(cfg) => cfg,
        Err(err) => {
            log_error(&err);
            std::process::exit(1);
        }
    };
    let logging_status = if cfg.logging_enabled {
        style::green("enabled")
    } else {
        style::red("disabled")
    };

    println!();
    println!("{}", panel::title("Tokamak Configuration"));
    println!();

    const W: usize = 21;
    println!("{}", panel::section("Account"));
    println!(
        "{}",
        panel::row("API Endpoint", &style::cyan(&cfg.api_endpoint), W)
    );
    println!("{}", panel::row("Email", &cfg.email, W));
    println!(
        "{}",
        panel::row("Config File", &config_file().display().to_string(), W)
    );
    println!("{}", panel::row("Logging", &logging_status, W));

    // The model tiers are the config most worth seeing; the old screen
    // omitted them entirely.
    println!();
    println!("{}", panel::section("Models"));
    println!(
        "{}",
        panel::row(
            "Default",
            &if cfg.default_model.trim().is_empty() {
                style::dim("none yet (chosen at first launch)")
            } else {
                style::cyan(&cfg.default_model)
            },
            W
        )
    );
    let tier = |value: &Option<String>| -> String {
        value
            .clone()
            .filter(|model| !model.is_empty())
            .map(|model| style::cyan(&model))
            .unwrap_or_else(|| style::dim("(default)"))
    };
    println!("{}", panel::row("Opus tier", &tier(&cfg.opus_model), W));
    println!("{}", panel::row("Sonnet tier", &tier(&cfg.sonnet_model), W));
    println!("{}", panel::row("Haiku tier", &tier(&cfg.haiku_model), W));

    println!();
    println!("{}", panel::section("Claude runtime"));
    let timeout_ms = cfg.claude_timeout_ms.unwrap_or(DEFAULT_CLAUDE_TIMEOUT_MS);
    // 3000000 ms is a wall of digits; say what it means.
    println!(
        "{}",
        panel::row(
            "API timeout",
            &format!(
                "{} {}",
                style::cyan(&crate::fmt::format_number(timeout_ms)),
                style::dim(&format!("ms ({})", crate::fmt::format_duration(timeout_ms)))
            ),
            W
        )
    );
    println!(
        "{}",
        panel::row(
            "Auto compact",
            &format!(
                "{}%",
                style::cyan(
                    &cfg.auto_compact_pct
                        .unwrap_or(DEFAULT_AUTO_COMPACT_PCT)
                        .to_string()
                )
            ),
            W
        )
    );
    // "Nonessential: disabled" answered a question nobody asked; name the
    // knob the way the setting names it.
    println!(
        "{}",
        panel::row(
            "Nonessential traffic",
            &if cfg.claude_disable_nonessential_traffic.unwrap_or(false) {
                style::dim("blocked")
            } else {
                style::dim("allowed")
            },
            W
        )
    );
    println!(
        "{}",
        panel::row(
            "Experimental betas",
            &if cfg.claude_disable_experimental_betas.unwrap_or(false) {
                style::dim("blocked")
            } else {
                style::dim("allowed")
            },
            W
        )
    );
    println!(
        "{}",
        panel::row(
            "Prompt cache",
            &style::dim(claude_prompt_cache_label(&cfg)),
            W
        )
    );
    println!();
    println!("{}", panel::section("Oh My Pi"));
    println!(
        "{}",
        panel::row(
            "Cache retention",
            &style::dim(omp_cache_retention_label(&cfg)),
            W
        )
    );
    for line in cache_opt_in_notes(&cfg) {
        println!("  {}", style::dim(line));
    }
    println!();
    println!("{}", panel::section("Launch labels"));
    let (effective, warnings) = launch_labels(&cfg);
    println!(
        "{}",
        panel::row(
            "Default tags",
            &if cfg.default_tags.is_empty() {
                style::dim("none (tokamak config set-tag <tag>...)")
            } else {
                style::cyan(&cfg.default_tags.join(", "))
            },
            W
        )
    );
    println!(
        "{}",
        panel::row(
            "Launch tags",
            &if effective.tags.is_empty() {
                style::dim("none")
            } else {
                format!(
                    "{} {}",
                    style::cyan(&effective.tags_label()),
                    style::dim(&format!("({})", launch_tags_source(&cfg)))
                )
            },
            W
        )
    );
    println!(
        "{}",
        panel::row(
            "Capture",
            &match effective.capture {
                Some(mode) => style::cyan(&format!("{} (TOKAMAK_CAPTURE)", mode.as_str())),
                None => style::dim("organization setting (--no-capture to opt out)"),
            },
            W
        )
    );
    for warning in warnings {
        println!("  {}", style::yellow(&warning));
    }
    println!();
}

/// What a `tokamak launch` without `--tag`/`--capture` would send from this
/// shell: `TOKAMAK_TAG` over `default_tags`, and `TOKAMAK_CAPTURE`.
fn launch_labels(cfg: &TokamakConfig) -> (Attribution, Vec<String>) {
    resolve_attribution(
        &[],
        None,
        std::env::var("TOKAMAK_TAG").ok().as_deref(),
        std::env::var("TOKAMAK_CAPTURE").ok().as_deref(),
        &cfg.default_tags,
    )
}

fn launch_tags_source(cfg: &TokamakConfig) -> &'static str {
    if std::env::var("TOKAMAK_TAG").is_ok_and(|v| !v.trim().is_empty()) {
        "TOKAMAK_TAG; --tag overrides"
    } else if !cfg.default_tags.is_empty() {
        "default_tags; TOKAMAK_TAG or --tag override"
    } else {
        "none"
    }
}

// ── config set-tag / clear-tag ──────────────────────────────────────

/// Replace the saved `default_tags` with `values`, normalised exactly as the
/// server will (comma lists split, lower-cased, shape-checked, sorted, ≤ 16).
/// The saved file only: an env-synthesized config must never be written back.
pub fn run_config_set_tag(values: &[String]) {
    let (tags, dropped) = normalize_tags(values);
    if !dropped.is_empty() {
        log_warning(&format!(
            "Dropped {} value(s) the server would ignore: {} (tags are lower-case [a-z0-9._:/@-], at most 64 characters, at most {MAX_TAGS})",
            dropped.len(),
            dropped.join(", ")
        ));
    }
    if tags.is_empty() {
        log_error("No valid tag given. Example: tokamak config set-tag exp-42 team:robotics");
        std::process::exit(1);
    }
    update_saved_config(|config| config.default_tags = tags.clone());
    log_success(&format!("Default launch tags: {}", tags.join(", ")));
    log_info("Every launch sends them unless --tag or TOKAMAK_TAG is given. Clear with: tokamak config clear-tag");
}

pub fn run_config_clear_tag() {
    update_saved_config(|config| config.default_tags.clear());
    log_success("Default launch tags cleared");
}

fn update_saved_config(change: impl FnOnce(&mut TokamakConfig)) {
    match load_saved_tokamak_config() {
        Ok(mut config) => {
            change(&mut config);
            if let Err(err) = save_tokamak_config(&config) {
                log_error(&err);
                std::process::exit(1);
            }
        }
        Err(err) => {
            log_error(&err);
            std::process::exit(1);
        }
    }
}

/// `config show`'s value for the Claude Code prompt-cache opt-in.
fn claude_prompt_cache_label(cfg: &crate::config::TokamakConfig) -> &'static str {
    if cfg.claude_prompt_cache_1h.unwrap_or(false) {
        "1h main loop, 5m subagents (opted in)"
    } else {
        "5m (default; set claude_prompt_cache_1h to opt in)"
    }
}

/// `config show`'s value for the omp cache-retention opt-in.
fn omp_cache_retention_label(cfg: &crate::config::TokamakConfig) -> &'static str {
    if cfg.omp_cache_retention_long.unwrap_or(false) {
        "long (opted in)"
    } else {
        "default (set omp_cache_retention_long to opt in)"
    }
}

/// What each enabled cache opt-in costs, so the choice is visible where it
/// is reviewed.
fn cache_opt_in_notes(cfg: &crate::config::TokamakConfig) -> Vec<&'static str> {
    let mut notes = Vec::new();
    if cfg.claude_prompt_cache_1h.unwrap_or(false) {
        notes.push(crate::claude::runtime::PROMPT_CACHE_1H_COST);
    }
    if cfg.omp_cache_retention_long.unwrap_or(false) {
        notes.push(crate::launch::oh_my_pi::CACHE_RETENTION_LONG_COST);
    }
    notes
}

// ── config set ──────────────────────────────────────────────────────

/// The saved settings `tokamak config set` changes. Each is a boolean the
/// launcher already reads; `claude_disable_experimental_betas` can join later.
pub const SETTABLE_KEYS: [&str; 1] = ["claude_disable_nonessential_traffic"];

/// `config set` never creates a config: without a login there is nothing
/// for the setting to belong to.
pub const NO_SAVED_CONFIG: &str = "No saved config; run `tokamak auth` first.";

/// What opting in gives up, per Claude Code 2.1.283. Shown in the help and
/// after `config set … true`.
pub const NONESSENTIAL_OPT_IN_COST: &str = "Opting in drops Claude Code's release notes, auto-generated session titles and usage metrics, along with its telemetry, error reports, feature flags, auto-update, the MCP registry, and feedback and transcript sharing. Off by default.";

/// Write one setting to the saved config file and nothing else.
///
/// The env-aware loader can return a synthetic config (the
/// TOKAMAK_API_KEY/TOKAMAK_BASE_URL bypass), so this reads and writes the
/// saved file directly. It holds the credentials lock across the load and the
/// save, as the launcher re-auth does: `tokamak auth` holds that lock through
/// the browser login and then saves a copy it read earlier, so an unlocked
/// write made meanwhile would be lost. The lock creates the config directory
/// and `credentials.lock`; a missing or unreadable `config.json` is reported
/// and never created or rewritten.
pub fn set_saved_setting(key: &str, value: &str) -> Result<bool, String> {
    if !SETTABLE_KEYS.contains(&key) {
        return Err(format!(
            "Unknown setting {key}. Settable: {}",
            SETTABLE_KEYS.join(", ")
        ));
    }
    let enabled = match value {
        "true" => true,
        "false" => false,
        _ => return Err(format!("{key} takes true or false, not {value}")),
    };
    let _lock = crate::organizations::lock()?;
    // The loader's missing-file error is an untyped string, so the file is
    // checked here to give this command its own message.
    if !config_file().exists() {
        return Err(NO_SAVED_CONFIG.into());
    }
    let mut config = load_saved_tokamak_config()?;
    config.claude_disable_nonessential_traffic = Some(enabled);
    save_tokamak_config(&config)?;
    Ok(enabled)
}

pub fn run_config_set(key: &str, value: &str) {
    let enabled = set_saved_setting(key, value).unwrap_or_else(|err| {
        log_error(&err);
        std::process::exit(1);
    });
    log_success(&format!("Saved {key} = {enabled}"));
    if enabled {
        log_info(NONESSENTIAL_OPT_IN_COST);
    }
    if std::env::var_os("TOKAMAK_API_KEY").is_some_and(|v| !v.is_empty())
        && std::env::var_os("TOKAMAK_BASE_URL").is_some_and(|v| !v.is_empty())
    {
        log_warning("TOKAMAK_API_KEY and TOKAMAK_BASE_URL are set, so this shell ignores the saved config and keeps the default.");
    }
    log_info("Launched Claude Code sessions use the new value. If `tokamak config claude` wrote Tokamak into your shell profile, rerun it so a plain `claude` uses it too.");
}

// ── config claude ───────────────────────────────────────────────────

fn remove_tokamak_block(content: &str) -> String {
    // Equivalent of /# tokamak-config-start[\s\S]*?# tokamak-config-end\n?/g.
    const START: &str = "# tokamak-config-start";
    const END: &str = "# tokamak-config-end";
    let mut result = content.to_string();
    while let Some(start) = result.find(START) {
        let Some(end_offset) = result[start..].find(END) else {
            break;
        };
        let mut end = start + end_offset + END.len();
        if result[end..].starts_with('\n') {
            end += 1;
        }
        result.replace_range(start..end, "");
    }
    result
}

fn claude_shell_exports_with_routing(
    mode: ClaudeMode,
    config: &crate::config::TokamakConfig,
    shell: &str,
    token_expression: &str,
    check_routing: &dyn Fn(&crate::config::TokamakConfig) -> Result<(), String>,
) -> Result<Vec<String>, String> {
    if mode == ClaudeMode::Tokamak {
        check_routing(config)?;
    }
    Ok(build_claude_shell_exports(
        mode,
        config,
        shell,
        token_expression,
    ))
}

pub fn run_config_claude(remove: bool, model_selection: bool) {
    let profile_file = get_shell_profile();
    let shell_name = get_shell_name();

    // A profile that exists but cannot be read must never be overwritten —
    // rewriting it from an empty string would destroy the user's shell config.
    let read_profile = || -> String {
        match std::fs::read_to_string(&profile_file) {
            Ok(content) => content,
            Err(err) if profile_file.exists() => {
                log_error(&format!(
                    "Could not read {}: {err}. Not modifying it.",
                    profile_file.display()
                ));
                std::process::exit(1);
            }
            Err(_) => String::new(),
        }
    };

    if remove {
        let existing = read_profile();
        if profile_file.exists() && existing.contains("# tokamak-config-start") {
            let cleaned = remove_tokamak_block(&existing);
            let _ = std::fs::write(&profile_file, cleaned);
            log_success(&format!(
                "Removed Tokamak env vars from {}",
                profile_file.display()
            ));
            println!(
                "Running {} will now use your own Anthropic subscription.",
                style::cyan("claude")
            );
        } else {
            log_info(&format!(
                "No Tokamak env vars found in {}",
                profile_file.display()
            ));
        }
        return;
    }

    println!();
    log_warning("This will permanently set ANTHROPIC env vars in your shell profile.");
    log_warning("Running 'claude' directly will use Tokamak API instead of your own Anthropic subscription.");
    log_warning("To undo, run: tokamak config claude --remove");
    println!();

    let confirm = prompt_select(SelectConfig {
        current_value: Some("No".to_string()),
        default_index: 1,
        ..SelectConfig::new(
            "Continue?",
            vec![
                opt("Yes, continue and write the shell profile", true),
                opt("No, cancel", false),
            ],
        )
    })
    .unwrap_or(false);

    if !confirm {
        println!("Cancelled.");
        return;
    }

    let mut cfg = match load_tokamak_config() {
        Ok(cfg) => cfg,
        Err(err) => {
            log_error(&err);
            std::process::exit(1);
        }
    };
    if model_selection {
        cfg = run_claude_model_selection(&cfg);
    }

    // The config path lands inside a shell profile that every new shell
    // re-reads, so quote it the same way the env values are quoted rather than
    // interpolating it into a double-quoted string — $HOME is not ours to
    // assume is free of quotes, spaces or $.
    let cfg_file_path = config_file();
    let quoted_cfg_path = shell_quote_for(&shell_name, &cfg_file_path.display().to_string());
    let token_expression = if shell_name == "fish" {
        format!("(jq -r '.api_key' {quoted_cfg_path})")
    } else {
        format!("\"$(jq -r '.api_key' {quoted_cfg_path})\"")
    };
    let mut block_lines = vec!["# tokamak-config-start".to_string()];
    let exports = match claude_shell_exports_with_routing(
        if model_selection {
            ClaudeMode::TokamakModels
        } else {
            ClaudeMode::Tokamak
        },
        &cfg,
        &shell_name,
        &token_expression,
        &crate::claude::routing::ensure_native_routing,
    ) {
        Ok(exports) => exports,
        Err(err) => {
            log_error(&err);
            std::process::exit(1);
        }
    };
    block_lines.extend(exports);
    block_lines.push("# tokamak-config-end".to_string());
    let block = block_lines.join("\n");

    // Remove any existing block, then append the new one.
    let existing = read_profile();
    let cleaned = if existing.contains("# tokamak-config-start") {
        remove_tokamak_block(&existing)
    } else {
        existing
    };
    if let Some(dir) = profile_file.parent() {
        ensure_dir(dir);
    }
    let _ = std::fs::write(&profile_file, format!("{cleaned}\n{block}\n"));

    let key_preview = mask_key(&cfg.api_key);

    log_success(&format!(
        "Claude Code env vars saved to {}",
        profile_file.display()
    ));
    println!();
    println!("{}", style::bold("Saved variables:"));
    println!(
        "  ANTHROPIC_BASE_URL             = {}",
        style::cyan(&cfg.api_endpoint)
    );
    println!(
        "  ANTHROPIC_AUTH_TOKEN            = {} (read from config)",
        style::cyan(&key_preview)
    );
    println!(
        "  API_TIMEOUT_MS                  = {}",
        style::cyan(
            &cfg.claude_timeout_ms
                .unwrap_or(DEFAULT_CLAUDE_TIMEOUT_MS)
                .to_string()
        )
    );
    if model_selection {
        println!(
            "  CLAUDE_AUTOCOMPACT_PCT_OVERRIDE = {}",
            style::cyan(
                &cfg.auto_compact_pct
                    .unwrap_or(DEFAULT_AUTO_COMPACT_PCT)
                    .to_string()
            )
        );
    }
    if cfg.claude_disable_nonessential_traffic.unwrap_or(false) {
        println!(
            "  CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC = {}",
            style::cyan("1")
        );
    }
    if cfg.claude_disable_experimental_betas.unwrap_or(false) {
        println!(
            "  CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS   = {}",
            style::cyan("1")
        );
    }
    println!();
    println!(
        "Run {} or restart your terminal to apply.",
        style::cyan(&format!("source {}", profile_file.display()))
    );
}

// ── config vscode ───────────────────────────────────────────────────

pub fn run_config_vscode(dry_run: bool, force: bool, agents: &str) {
    let agents_list: Vec<String> = agents
        .split(',')
        .map(|agent| agent.trim().to_lowercase())
        .collect();
    let include_all = agents_list.iter().any(|agent| agent == "all");

    let valid_agents = ["all", "claude", "copilot", "codex", "opencode"];
    for agent in &agents_list {
        if !valid_agents.contains(&agent.as_str()) {
            log_error(&format!(
                "Unknown agent: {agent}. Valid: claude, copilot, codex, opencode"
            ));
            std::process::exit(1);
        }
    }
    let includes = |agent: &str| include_all || agents_list.iter().any(|a| a == agent);

    println!();
    println!(
        "{}",
        style::bold("Configuring VS Code for AI development...")
    );
    println!();

    // 1. .vscode/extensions.json
    let mut recommendations: Vec<Value> = Vec::new();
    if includes("claude") {
        recommendations.push(Value::String("anthropic.claude-code".to_string()));
    }
    if includes("copilot") {
        recommendations.push(Value::String("GitHub.copilot".to_string()));
        recommendations.push(Value::String("GitHub.copilot-chat".to_string()));
    }
    if !recommendations.is_empty() {
        let ext_path = PathBuf::from(".vscode").join("extensions.json");
        let mut incoming = Map::new();
        incoming.insert("recommendations".to_string(), Value::Array(recommendations));
        if force {
            write_json_file(&ext_path, &incoming, dry_run);
        } else {
            let existing = read_json_file(&ext_path);
            let merged = merge_json_objects(&existing, &incoming);
            write_json_file(&ext_path, &merged, dry_run);
        }
    }

    // 2. .vscode/settings.json
    let mut settings = Map::new();
    settings.insert(
        "editor.inlineSuggest.enabled".to_string(),
        Value::Bool(true),
    );
    settings.insert(
        "editor.inlineSuggest.showToolbar".to_string(),
        Value::String("onHover".to_string()),
    );
    if includes("copilot") {
        settings.insert("github.copilot.enable".to_string(), json!({ "*": true }));
        settings.insert(
            "github.copilot.editor.enableAutoCompletions".to_string(),
            Value::Bool(true),
        );
    }
    {
        let settings_path = PathBuf::from(".vscode").join("settings.json");
        if force {
            write_json_file(&settings_path, &settings, dry_run);
        } else {
            let existing = read_json_file(&settings_path);
            let merged = merge_json_objects(&existing, &settings);
            write_json_file(&settings_path, &merged, dry_run);
        }
    }

    // 3. .github/copilot-instructions.md (from AGENTS.md)
    if includes("copilot") {
        let agents_path = PathBuf::from("AGENTS.md");
        if agents_path.exists() {
            let content = std::fs::read_to_string(&agents_path).unwrap_or_default();
            let header = "<!-- Generated by tokamak config vscode from AGENTS.md -->\n\n";
            let output_path = PathBuf::from(".github").join("copilot-instructions.md");
            if dry_run {
                println!(
                    "{}",
                    style::dim(&format!("[dry-run] {}:", output_path.display()))
                );
                println!("{header}{content}");
            } else {
                ensure_dir(Path::new(".github"));
                let _ = std::fs::write(&output_path, format!("{header}{content}"));
                log_success(&format!("Wrote {}", output_path.display()));
            }
        } else {
            log_info("No AGENTS.md found. Skipping .github/copilot-instructions.md");
        }
    }

    // 4. .codex/AGENTS.md (copy for Codex CLI discovery)
    if includes("codex") {
        let agents_path = PathBuf::from("AGENTS.md");
        if agents_path.exists() {
            let output_path = PathBuf::from(".codex").join("AGENTS.md");
            if dry_run {
                println!(
                    "{}",
                    style::dim(&format!(
                        "[dry-run] {}: (copy of AGENTS.md)",
                        output_path.display()
                    ))
                );
            } else {
                ensure_dir(Path::new(".codex"));
                let _ = std::fs::copy(&agents_path, &output_path);
                log_success(&format!("Wrote {}", output_path.display()));
            }
        }
    }

    println!();
    if dry_run {
        log_info("Dry run complete. No files were written.");
    } else {
        log_success("VS Code configuration complete!");
        println!();
        println!("  Restart VS Code or run:");
        println!(
            "{}",
            style::cyan(
                "    code --install-extension anthropic.claude-code && code --install-extension GitHub.copilot"
            )
        );
    }
    println!();
}

#[cfg(test)]
mod set_tests {
    use super::*;
    use crate::claude::runtime::build_claude_env_plan;
    use crate::config::tests::isolated_home;

    const FLAG: &str = "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC";

    fn write_saved() {
        crate::config::ensure_config_dir().unwrap();
        std::fs::write(
            config_file(),
            r#"{"config_version":5,"api_endpoint":"https://api.example.invalid","api_key":"saved-fixture","default_model":"fixture/model","claude_disable_nonessential_traffic":false,"email":"a@b.c","logging_enabled":true,"created_at":"2026-01-01T00:00:00.000Z"}"#,
        )
        .unwrap();
    }

    #[test]
    fn a_config_claude_rerun_after_opting_in_exports_the_flag() {
        let _home = isolated_home();
        write_saved();
        let before = claude_shell_exports_with_routing(
            ClaudeMode::Tokamak,
            &load_tokamak_config().unwrap(),
            "bash",
            "test-token",
            &|_| Ok(()),
        )
        .unwrap();
        assert!(!before.iter().any(|line| line.contains(&format!("{FLAG}="))));
        assert_eq!(set_saved_setting(SETTABLE_KEYS[0], "true"), Ok(true));
        let after = claude_shell_exports_with_routing(
            ClaudeMode::Tokamak,
            &load_tokamak_config().unwrap(),
            "bash",
            "test-token",
            &|_| Ok(()),
        )
        .unwrap();
        assert!(
            after.iter().any(|line| line.contains(&format!("{FLAG}="))),
            "{after:?}"
        );
    }

    #[test]
    fn env_logins_keep_the_default_and_ignore_the_setter() {
        let _home = isolated_home();
        write_saved();
        assert_eq!(set_saved_setting(SETTABLE_KEYS[0], "true"), Ok(true));
        std::env::set_var("TOKAMAK_API_KEY", "env-fixture");
        std::env::set_var("TOKAMAK_BASE_URL", "https://env.example.invalid");
        let env_view = load_tokamak_config();
        std::env::remove_var("TOKAMAK_API_KEY");
        std::env::remove_var("TOKAMAK_BASE_URL");
        let env_view = env_view.unwrap();
        assert_eq!(env_view.claude_disable_nonessential_traffic, None);
        let plan = build_claude_env_plan(ClaudeMode::Tokamak, Some(&env_view));
        assert!(!plan.env.contains_key(FLAG));
        // A shell export does not leak in either: the launcher unsets it.
        assert!(plan.unset_env.iter().any(|key| key == FLAG));
        // The saved file carries the opt-in for non-env launches.
        let saved = crate::config::load_saved_tokamak_config().unwrap();
        assert_eq!(saved.claude_disable_nonessential_traffic, Some(true));
        let plan = build_claude_env_plan(ClaudeMode::Tokamak, Some(&saved));
        assert_eq!(plan.env[FLAG], "1");
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn config_show_names_the_cache_opt_ins_and_what_they_cost() {
        let off = crate::config::TokamakConfig::default();
        assert!(claude_prompt_cache_label(&off).starts_with("5m (default"));
        assert!(omp_cache_retention_label(&off).starts_with("default"));
        assert!(cache_opt_in_notes(&off).is_empty());

        let on = crate::config::TokamakConfig {
            claude_prompt_cache_1h: Some(true),
            omp_cache_retention_long: Some(true),
            ..Default::default()
        };
        assert!(claude_prompt_cache_label(&on).contains("opted in"));
        assert!(omp_cache_retention_label(&on).contains("opted in"));
        let notes = cache_opt_in_notes(&on);
        assert_eq!(notes.len(), 2);
        assert!(notes[0].contains("Off by default") && notes[0].contains("5-minute"));
        assert!(notes[1].contains("Off by default"));
    }

    #[test]
    fn shell_exports_require_native_routing_only_for_ordinary_pool_mode() {
        let config = crate::config::TokamakConfig {
            api_endpoint: "https://gateway.example.com".into(),
            api_key: "test-only".into(),
            default_model: "catalog/chosen".into(),
            ..Default::default()
        };
        let result = claude_shell_exports_with_routing(
            ClaudeMode::Tokamak,
            &config,
            "bash",
            "test-token",
            &|_| Err("routing unavailable".into()),
        );
        assert_eq!(result.unwrap_err(), "routing unavailable");
        let exports = claude_shell_exports_with_routing(
            ClaudeMode::Tokamak,
            &config,
            "bash",
            "test-token",
            &|_| Ok(()),
        )
        .unwrap()
        .join("\n");
        assert!(!exports.contains("catalog/chosen"));
        let exports = claude_shell_exports_with_routing(
            ClaudeMode::TokamakModels,
            &config,
            "bash",
            "test-token",
            &|_| panic!("explicit catalog mode must not require native routing"),
        )
        .unwrap()
        .join("\n");
        assert!(exports.contains("catalog/chosen"));
    }

    #[test]
    fn merges_json_objects_preserving_existing_keys_and_uniquing_arrays() {
        let existing = match json!({
            "recommendations": ["a", "b"],
            "keep": "existing",
        }) {
            Value::Object(map) => map,
            _ => unreachable!(),
        };
        let incoming = match json!({
            "recommendations": ["b", "c"],
            "keep": "incoming",
            "new": 1,
        }) {
            Value::Object(map) => map,
            _ => unreachable!(),
        };
        let merged = merge_json_objects(&existing, &incoming);
        assert_eq!(merged["recommendations"], json!(["a", "b", "c"]));
        assert_eq!(merged["keep"], "existing");
        assert_eq!(merged["new"], 1);
    }

    #[test]
    fn removes_the_tokamak_block_from_shell_profiles() {
        let content = "before\n# tokamak-config-start\nexport A=1\n# tokamak-config-end\nafter\n";
        assert_eq!(remove_tokamak_block(content), "before\nafter\n");
        assert_eq!(remove_tokamak_block("no block"), "no block");
        // Multiple blocks are all removed (the TS regex was /g).
        let doubled = "x\n# tokamak-config-start\nA\n# tokamak-config-end\ny\n# tokamak-config-start\nB\n# tokamak-config-end\nz\n";
        assert_eq!(remove_tokamak_block(doubled), "x\ny\nz\n");
    }
}
