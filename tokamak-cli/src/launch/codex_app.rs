use super::config_files;
use super::config_files::ConfigError;
use super::telemetry::{self, LAUNCH_HEADER};
use crate::config::TokamakConfig;
use serde_json::json;
use sha2::{Digest, Sha256};
use std::path::{Path, PathBuf};
use toml_edit::{value, DocumentMut};

pub fn provider_token(args: &[String]) -> Result<String, String> {
    if args.len() != 3 {
        return Err(
            "Provider credential helper requires its configured endpoint, band and key fingerprint"
                .into(),
        );
    }
    let band = crate::band::Band::from_token(&args[1]).ok_or("Invalid provider band")?;
    let config = crate::config::load_saved_tokamak_config_for_band(band)?;
    if super::agents::normalize_api_endpoint(&config.api_endpoint) != args[0]
        || config.api_key.trim().is_empty()
        || key_fingerprint(&config.api_key) != args[2]
    {
        return Err(
            "Tokamak key, account or endpoint changed; run tokamak launch codex-app again".into(),
        );
    }
    Ok(config.api_key)
}

fn key_fingerprint(key: &str) -> String {
    format!("{:x}", Sha256::digest(key.as_bytes()))
}

/// Render Codex's config.toml with the Tokamak provider and telemetry values.
/// `prompt_capture` is the organization's Insights prompt-summaries decision the
/// caller fetched from the server; it becomes `otel.log_user_prompt`.
#[cfg(test)]
pub fn render(
    raw: &str,
    config: &TokamakConfig,
    model: &str,
    executable: &Path,
    prompt_capture: bool,
) -> Result<String, String> {
    render_for(raw, config, model, executable, prompt_capture, None)
}

/// `render` plus the selected model's catalog context window, when the
/// launch's `/v1/models` probe returned one. The app gets the same
/// `model_context_window` / `model_auto_compact_token_limit` pair as the CLI
/// launch; without a window both keys are left unset so a previous model's
/// window never carries over.
pub fn render_for(
    raw: &str,
    config: &TokamakConfig,
    model: &str,
    executable: &Path,
    prompt_capture: bool,
    context_window: Option<i64>,
) -> Result<String, String> {
    if model.trim().is_empty() {
        return Err("Select a model with --model <catalog-id>".into());
    }
    let mut doc = raw
        .parse::<DocumentMut>()
        .map_err(|_| "Invalid Codex TOML; file left untouched")?;
    for field in ["model_providers", "otel", "memories"] {
        if doc.get(field).is_some_and(|v| !v.is_table_like()) {
            return Err(format!(
                "Codex {field} must be a table; file left untouched"
            ));
        }
    }
    let base = super::agents::normalize_api_endpoint(&config.api_endpoint);
    // A separately named provider avoids altering other custom providers or auth.json.
    let mut provider = DocumentMut::new();
    provider["name"] = value("Tokamak");
    provider["base_url"] = value(format!("{base}/v1"));
    provider["wire_api"] = value("responses");
    provider["requires_openai_auth"] = value(false);
    provider["supports_websockets"] = value(false);
    // Same bounded retries as the CLI launch. The CLI's other half,
    // `features.unbounded_connection_retries = false`, is global to Codex and
    // would change the user's other providers too, so the app keeps Codex's
    // endless reconnect on refused connections.
    for (key, retries) in super::codex::provider_retry_settings() {
        provider[key] = value(retries as i64);
    }
    provider["http_headers"]["X-Client-Name"] = value("codex-app");
    provider["http_headers"][LAUNCH_HEADER] = value(telemetry::launch_id());
    for (name, header) in telemetry::attribution_headers() {
        provider["http_headers"][name] = value(header);
    }
    provider["auth"]["command"] = value(executable.to_string_lossy().to_string());
    let mut args = toml_edit::Array::new();
    args.push("__provider-token");
    args.push(base.as_str());
    args.push(crate::band::current().token());
    args.push(key_fingerprint(&config.api_key));
    provider["auth"]["args"] = value(args);
    provider["auth"]["refresh_interval_ms"] = value(300000_i64);
    doc["model_providers"]["tokamak-app"] = value(provider.as_table().clone().into_inline_table());
    doc["model_provider"] = value("tokamak-app");
    doc["model"] = value(model);
    // Memory extraction and consolidation otherwise ask this provider for
    // OpenAI-only ids (`gpt-5.6-luna`, `gpt-5.6-terra`).
    for key in super::codex::MEMORY_MODEL_KEYS {
        doc["memories"][key] = value(model);
    }
    let metadata = super::codex::model_metadata_overrides(context_window);
    for key in ["model_context_window", "model_auto_compact_token_limit"] {
        let assigned = metadata
            .iter()
            .find_map(|assignment| assignment.strip_prefix(&format!("{key}=")))
            .and_then(|number| number.parse::<i64>().ok());
        match assigned {
            Some(number) => doc[key] = value(number),
            None => {
                doc.remove(key);
            }
        }
    }
    // App launches do not reliably inherit the terminal environment. OTLP headers
    // live in the private user config, never argv or logs.
    let overrides = super::codex::overrides(config, model, prompt_capture);
    for assignment in overrides.iter().filter(|v| v.starts_with("otel.")) {
        let parsed = assignment
            .parse::<DocumentMut>()
            .map_err(|_| "Cannot serialize Codex telemetry")?;
        for (key, item) in parsed["otel"]
            .as_table_like()
            .ok_or("Invalid telemetry table")?
            .iter()
        {
            doc["otel"][key] = item.clone();
        }
    }
    if config
        .user_id
        .as_deref()
        .is_some_and(|id| !id.trim().is_empty())
    {
        // Spans stay off (trace_exporter = "none"); only the two live exporters
        // carry credentials and identity.
        for exporter in ["exporter", "metrics_exporter"] {
            let headers = &mut doc["otel"][exporter]["otlp-http"]["headers"];
            headers["x-api-key"] = value(config.api_key.clone());
            headers["X-Client-Name"] = value("codex-app");
            headers[LAUNCH_HEADER] = value(telemetry::launch_id());
            for (name, header) in telemetry::attribution_headers() {
                headers[name] = value(header);
            }
        }
    }
    Ok(doc.to_string())
}

fn read_optional(path: &Path) -> Result<Option<String>, String> {
    match std::fs::read_to_string(path) {
        Ok(s) => Ok(Some(s)),
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(None),
        Err(e) => Err(e.to_string()),
    }
}

fn backup_path(path: &Path) -> PathBuf {
    let mut name = path.as_os_str().to_os_string();
    name.push(".tokamak-backup");
    PathBuf::from(name)
}

fn validate_state(state: &serde_json::Value) -> Result<(), String> {
    if state
        .get("restored")
        .is_some_and(|v| !v.is_null() && !v.is_string())
        || !state["applied"].is_string()
        || !state
            .get("original")
            .is_some_and(|v| v.is_null() || v.is_string())
    {
        return Err("Invalid Codex restore journal; reconcile tokamak-app-state.json and the backup before continuing".into());
    }
    Ok(())
}

// Only these values are owned by the desktop adapter. Compare parsed values so
// native TOML formatting changes do not become conflicts.
// Keys added after a journal was written are absent from both its `applied`
// copy and the file that launch wrote, so older journals still match.
const OWNED: &[&[&str]] = &[
    &["model"],
    &["model_provider"],
    &["model_providers", "tokamak-app"],
    &["model_context_window"],
    &["model_auto_compact_token_limit"],
    &["memories", "extract_model"],
    &["memories", "consolidation_model"],
    &["otel", "environment"],
    &["otel", "log_user_prompt"],
    &["otel", "log_agent_responses"],
    &["otel", "log_guardian_assessments"],
    &["otel", "exporter"],
    &["otel", "metrics_exporter"],
    &["otel", "trace_exporter"],
];

/// How closely `configure` inspects the settings it is about to manage.
#[derive(Clone, Copy, PartialEq)]
enum Preflight {
    /// Refuse to write over drift, so the caller can ask the user first.
    Strict,
    /// The file was just rebuilt from its baseline; adopt what is on disk.
    Reconcile,
}

fn managed_matches(current: Option<&str>, expected: Option<&str>) -> Result<bool, String> {
    let parse = |raw: Option<&str>| {
        toml_edit::de::from_str::<serde_json::Value>(raw.unwrap_or(""))
            .map_err(|_| "Invalid Codex TOML; file left untouched".to_string())
    };
    let current = parse(current)?;
    let expected = parse(expected)?;
    Ok(OWNED.iter().all(|path| {
        let get =
            |doc: &serde_json::Value| path.iter().try_fold(doc, |v, key| v.get(*key)).cloned();
        get(&current) == get(&expected)
    }))
}

fn restore_managed(current: &str, original: Option<&str>) -> Result<String, String> {
    let mut doc = current.parse::<DocumentMut>().map_err(|e| e.to_string())?;
    let baseline = original
        .unwrap_or("")
        .parse::<DocumentMut>()
        .map_err(|e| e.to_string())?;
    for path in OWNED {
        if path.len() == 1 {
            if let Some(item) = baseline.get(path[0]) {
                doc[path[0]] = item.clone();
            } else {
                doc.remove(path[0]);
            }
        } else {
            let item = baseline.get(path[0]).and_then(|v| v.get(path[1]));
            if let Some(item) = item {
                doc[path[0]][path[1]] = item.clone();
            } else if let Some(table) = doc.get_mut(path[0]).and_then(|v| v.as_table_like_mut()) {
                table.remove(path[1]);
                if table.is_empty() && baseline.get(path[0]).is_none() {
                    doc.remove(path[0]);
                }
            }
        }
    }
    Ok(doc.to_string())
}

/// String-shaped `configure` with prompt capture off, for tests that only
/// assert on the message or the routing values.
#[cfg(test)]
pub fn configure(
    path: &Path,
    config: &TokamakConfig,
    model: &str,
    executable: &Path,
) -> Result<(), String> {
    configure_checked(path, config, model, executable, false, None)
        .map_err(|e| e.message().to_string())
}

/// Configure, keeping the distinction between drift the launcher can offer to
/// repair and a failure that repairing would not fix.
pub fn configure_checked(
    path: &Path,
    config: &TokamakConfig,
    model: &str,
    executable: &Path,
    prompt_capture: bool,
    context_window: Option<i64>,
) -> Result<(), ConfigError> {
    configure_mode(
        path,
        config,
        model,
        executable,
        (prompt_capture, context_window),
        Preflight::Strict,
    )
}

/// Give Codex its baseline settings back and configure again, so the fresh
/// journal records a true original. Everything Tokamak does not own — other
/// providers, MCP servers, approval policy — survives.
pub fn reconcile(
    path: &Path,
    config: &TokamakConfig,
    model: &str,
    executable: &Path,
    prompt_capture: bool,
    context_window: Option<i64>,
) -> Result<(), String> {
    force_restore(path)?;
    configure_mode(
        path,
        config,
        model,
        executable,
        (prompt_capture, context_window),
        Preflight::Reconcile,
    )
    .map_err(|e| e.message().to_string())
}

/// `launch` is the organization's prompt-capture decision and the selected
/// model's catalog context window.
fn configure_mode(
    path: &Path,
    config: &TokamakConfig,
    model: &str,
    executable: &Path,
    launch: (bool, Option<i64>),
    preflight: Preflight,
) -> Result<(), ConfigError> {
    let (prompt_capture, context_window) = launch;
    let raw = read_optional(path)?;
    let rendered = render_for(
        raw.as_deref().unwrap_or(""),
        config,
        model,
        executable,
        prompt_capture,
        context_window,
    )?;
    let state_path = path.with_file_name("tokamak-app-state.json");
    // A reconcile has just cleared the journal; read nothing back from it.
    let (state_exists, state) = match preflight {
        Preflight::Reconcile => (false, json!({})),
        Preflight::Strict => (
            state_path.try_exists().map_err(|e| e.to_string())?,
            config_files::read_object(&state_path)?,
        ),
    };
    if state_exists {
        validate_state(&state)?;
        if !managed_matches(raw.as_deref(), state["applied"].as_str())? {
            return Err("Codex settings changed since launch; restore or reconcile those edits before reconfiguring".into());
        }
    } else if preflight == Preflight::Strict {
        let doc = raw
            .as_deref()
            .unwrap_or("")
            .parse::<DocumentMut>()
            .map_err(|_| "Invalid Codex TOML; file left untouched")?;
        if doc.get("model_provider").and_then(|v| v.as_str()) == Some("tokamak-app")
            || doc
                .get("model_providers")
                .and_then(|v| v.get("tokamak-app"))
                .is_some()
        {
            return Err("Codex already contains Tokamak app settings but its restore journal is missing; recover the original settings from config.toml.tokamak-backup before configuring again".into());
        }
        if let Some(backup) = read_optional(&backup_path(path))? {
            if raw.as_deref() != Some(backup.as_str()) {
                return Err("Existing Codex backup differs from the current settings; reconcile config.toml.tokamak-backup before configuring again".into());
            }
        }
    }
    let original = state.get("original").cloned().unwrap_or_else(|| json!(raw));
    config_files::write_private(
        &state_path,
        &serde_json::to_vec(&json!({"original": original, "applied": rendered}))
            .map_err(|e| e.to_string())?,
    )?;
    // Only back up the true baseline. Reconfiguration must not copy a managed
    // config (including its exporter credentials) into another backup file.
    let write = if state_exists {
        config_files::write_private(path, rendered.as_bytes())
    } else {
        config_files::write_with_backup(path, rendered.as_bytes())
    };
    if let Err(error) = write {
        if state_exists {
            config_files::write_private(
                &state_path,
                &serde_json::to_vec(&state).map_err(|e| e.to_string())?,
            )?;
        } else {
            std::fs::remove_file(&state_path).map_err(|e| e.to_string())?;
        }
        // Rebuilding cannot make a failed write succeed.
        return Err(ConfigError::Fatal(error));
    }
    Ok(())
}

/// Give every Tokamak-owned value back to its recorded baseline without asking
/// whether the settings still look like the ones Tokamak wrote. `restore`
/// refuses on drift by design; this runs only after the user accepts a repair.
pub fn force_restore(path: &Path) -> Result<(), String> {
    let state_path = path.with_file_name("tokamak-app-state.json");
    let state = config_files::read_object(&state_path).unwrap_or_else(|_| json!({}));
    let current = read_optional(path)?;
    let backup = read_optional(&backup_path(path))?;
    // The journal holds the first settings Tokamak ever saw; its private backup
    // says the same thing, and covers a journal that went missing.
    let baseline = match state.get("original") {
        Some(serde_json::Value::String(original)) => Some(original.clone()),
        Some(serde_json::Value::Null) => None,
        _ => backup.clone(),
    };
    let parses = |raw: &str| raw.parse::<DocumentMut>().is_ok();
    let target = match current.as_deref() {
        // Settings nothing can parse hold no unrelated edits worth merging.
        Some(current) if parses(current) && baseline.as_deref().is_none_or(parses) => {
            let restored = restore_managed(current, baseline.as_deref())?;
            let unrelated = restore_managed(current, None)?;
            // Only Tokamak's own values were left, so there is nothing live to
            // preserve; recover the whole baseline instead of an empty file.
            let bare = toml_edit::de::from_str::<serde_json::Value>(&unrelated)
                .is_ok_and(|doc| doc.as_object().is_some_and(serde_json::Map::is_empty));
            if bare {
                baseline.clone()
            } else {
                Some(restored)
            }
        }
        _ => baseline.clone(),
    };
    match target.as_deref() {
        Some(target) => config_files::write_private(path, target.as_bytes())?,
        None => config_files::remove_optional(path)?,
    }
    // Drop the backup once the settings it protects are back; a backup saying
    // something else is content nobody else holds, so it stays put.
    if backup.is_some() && (backup == baseline || backup == target) {
        config_files::remove_optional(&backup_path(path))?;
    }
    config_files::remove_optional(&state_path)
}

pub fn restore(path: &Path) -> Result<(), String> {
    let state_path = path.with_file_name("tokamak-app-state.json");
    let state = config_files::read_object(&state_path)?;
    validate_state(&state)?;
    let expected = state["applied"]
        .as_str()
        .expect("validated applied settings");
    let original = state["original"].as_str();
    let current = read_optional(path)?;
    if managed_matches(current.as_deref(), Some(expected))? {
        let restored = restore_managed(current.as_deref().unwrap_or(""), original)?;
        let parsed = |raw: &str| {
            toml_edit::de::from_str::<serde_json::Value>(raw).map_err(|e| e.to_string())
        };
        // Preserve the exact baseline when there are no unrelated edits, while
        // retaining edits even after a successful reconfiguration journaled them.
        // A reset file containing only Tokamak-owned values has no live
        // preferences to preserve. Recover the original rather than emptying it.
        let unrelated = restore_managed(current.as_deref().unwrap_or(""), None)?;
        let target = if parsed(&restored)? == parsed(original.unwrap_or(""))?
            || parsed(&unrelated)?
                .as_object()
                .is_some_and(|v| v.is_empty())
        {
            original
        } else {
            Some(restored.as_str())
        };
        // Record the exact destination before writing it. A retry may accept
        // that file, but never just an absence of managed keys.
        let mut restoring = state.clone();
        restoring["restored"] = json!(target);
        config_files::write_private(
            &state_path,
            &serde_json::to_vec(&restoring).map_err(|e| e.to_string())?,
        )?;
        if let Some(target) = target {
            config_files::write_private(path, target.as_bytes())?;
        } else if current.is_some() {
            std::fs::remove_file(path).map_err(|e| e.to_string())?;
        }
    } else if state
        .get("restored")
        .map_or(current.as_deref() != original, |target| {
            target.as_str() != current.as_deref()
        })
    {
        return Err("Codex managed settings changed since launch; reconcile routing/model/telemetry edits before restoring".into());
    }
    // Accept an already restored config so cleanup can be retried after an I/O
    // failure. Keep unknown backup edits and the journal for manual recovery.
    let backup_path = backup_path(path);
    if let Some(backup) = read_optional(&backup_path)? {
        if Some(backup.as_str()) != original && backup != expected {
            return Err("Codex settings restored, but the backup differs from the journal; reconcile config.toml.tokamak-backup and retry --restore to finish cleanup".into());
        }
        std::fs::remove_file(backup_path).map_err(|e| e.to_string())?;
    }
    std::fs::remove_file(state_path).map_err(|e| e.to_string())
}

/// The installed `OpenAI.Codex` package (Windows) or `com.openai.codex` bundle
/// (macOS, now named ChatGPT.app), for the launch-time drift note.
pub fn installed_version() -> Option<String> {
    super::client_versions::desktop_version(
        "OpenAI.Codex",
        "com.openai.codex",
        &["/Applications/ChatGPT.app", "/Applications/Codex.app"],
    )
}

pub fn launch(
    config: &TokamakConfig,
    model: &str,
    args: &[String],
    prompt_capture: bool,
    context_window: Option<i64>,
) -> ! {
    if !args.is_empty() {
        super::exit_with(
            "Codex App accepts --model, --check and --restore; other flags belong to Codex CLI",
        );
    }
    let saved = crate::config::load_saved_tokamak_config().unwrap_or_else(|e| super::exit_with(&e));
    if saved.api_key != config.api_key || saved.api_endpoint != config.api_endpoint {
        super::exit_with("Codex App requires the saved Tokamak account; authenticate it with tokamak auth before launch");
    }
    let (command, args) = super::desktop::startup(
        super::desktop::App::Codex,
        std::env::consts::OS,
        std::env::var_os("TOKAMAK_CODEX_APP").map(PathBuf::from),
    )
    .unwrap_or_else(|e| super::exit_with(&e));
    super::client_versions::log(
        &super::client_versions::CODEX_APP,
        installed_version().as_deref(),
    );
    let executable = std::env::current_exe().unwrap_or_else(|e| super::exit_with(&e.to_string()));
    let settings = super::codex::config_home().join("config.toml");
    if let Err(error) = configure_checked(
        &settings,
        config,
        model,
        &executable,
        prompt_capture,
        context_window,
    ) {
        match error {
            ConfigError::Fatal(message) => super::exit_with(&message),
            ConfigError::Conflict(message) => super::Repair {
                detail: &message,
                question: "Rebuild the Tokamak Codex settings and launch?",
                accept: "Yes — restore your saved baseline, reapply Tokamak, then launch",
                done: "Codex settings rebuilt from your saved baseline.",
                remedy: "TOKAMAK_AUTO_RECONCILE=1 tokamak launch codex-app",
            }
            .resolve(|| {
                reconcile(
                    &settings,
                    config,
                    model,
                    &executable,
                    prompt_capture,
                    context_window,
                )
            }),
        }
    }
    // New tasks re-read the provider and model; the telemetry exporter is
    // built once at app start (codex-rs app-server `otel_reloader`).
    eprintln!("Tokamak provider configured. New Codex tasks use it; fully quit and reopen Codex to apply telemetry changes. Choose models with tokamak launch codex-app --model: the app's own picker lists Codex's built-in OpenAI models, not Tokamak's catalog. Restore with: tokamak launch codex-app --restore");
    let status = super::desktop::command(&command, &args)
        .status()
        .unwrap_or_else(|e| super::exit_with(&e.to_string()));
    std::process::exit(status.code().unwrap_or(1));
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn config_reset_to_only_managed_values_recovers_the_full_baseline() {
        for original in [
            "approval_policy = 'on-request'\n[mcp_servers.local]\ncommand = 'local-tool'\n",
            "model = 'original'\napproval_policy = 'on-request'\n",
        ] {
            let dir = tempfile::tempdir().unwrap();
            let path = dir.path().join("config.toml");
            let config = Default::default();
            std::fs::write(&path, original).unwrap();
            configure(&path, &config, "m", Path::new("tokamak")).unwrap();
            let reset = render("", &config, "m", Path::new("tokamak"), false).unwrap();
            std::fs::write(&path, reset).unwrap();
            restore(&path).unwrap();
            assert_eq!(std::fs::read_to_string(&path).unwrap(), original);
            assert!(!backup_path(&path).exists());
            assert!(!dir.path().join("tokamak-app-state.json").exists());
        }
    }

    #[test]
    fn missing_or_replaced_config_keeps_the_recovery_files() {
        for replacement in [None, Some("# fresh config\napproval_policy = 'never'\n")] {
            let dir = tempfile::tempdir().unwrap();
            let path = dir.path().join("config.toml");
            let original = "# original\napproval_policy = 'on-request'\n[mcp_servers.local]\ncommand = 'local-tool'\n";
            std::fs::write(&path, original).unwrap();
            configure(&path, &Default::default(), "m", Path::new("tokamak")).unwrap();
            let state = dir.path().join("tokamak-app-state.json");
            let journal = std::fs::read(&state).unwrap();
            if let Some(raw) = replacement {
                std::fs::write(&path, raw).unwrap();
            } else {
                std::fs::remove_file(&path).unwrap();
            }
            assert!(restore(&path).is_err());
            assert_eq!(read_optional(&path).unwrap().as_deref(), replacement);
            assert_eq!(std::fs::read(&state).unwrap(), journal);
            assert_eq!(
                read_optional(&backup_path(&path)).unwrap().as_deref(),
                Some(original)
            );
        }
    }

    #[test]
    fn retry_after_cleanup_failure_uses_the_exact_recorded_target() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.toml");
        std::fs::write(&path, "approval_policy = 'on-request'\n").unwrap();
        configure(&path, &Default::default(), "m", Path::new("tokamak")).unwrap();
        let mut doc = std::fs::read_to_string(&path)
            .unwrap()
            .parse::<DocumentMut>()
            .unwrap();
        doc["approval_policy"] = value("never");
        std::fs::write(&path, doc.to_string()).unwrap();
        std::fs::write(backup_path(&path), "# unknown backup edit").unwrap();
        assert!(restore(&path).is_err());
        let restored = std::fs::read_to_string(&path).unwrap();
        assert!(restored.contains("never"));
        let journal_path = dir.path().join("tokamak-app-state.json");
        let journal = std::fs::read(&journal_path).unwrap();
        std::fs::remove_file(&path).unwrap();
        assert!(restore(&path).is_err());
        assert_eq!(std::fs::read(&journal_path).unwrap(), journal);
        std::fs::write(&path, &restored).unwrap();
        std::fs::remove_file(backup_path(&path)).unwrap();
        restore(&path).unwrap();
        assert_eq!(std::fs::read_to_string(path).unwrap(), restored);
        assert!(!journal_path.exists());
    }

    #[test]
    fn native_preferences_survive_rotation_and_restore() {
        for reconfigure in [false, true] {
            let dir = tempfile::tempdir().unwrap();
            let path = dir.path().join("config.toml");
            let original = "# baseline\nmodel = 'original'\napproval_policy = 'on-request'\n";
            std::fs::write(&path, original).unwrap();
            let mut config = TokamakConfig {
                api_key: "first".into(),
                ..Default::default()
            };
            configure(&path, &config, "openai/example", Path::new("tokamak")).unwrap();
            let raw = std::fs::read_to_string(&path).unwrap();
            // Native app edits, including a new unrelated OTEL setting.
            let mut doc = raw.parse::<DocumentMut>().unwrap();
            doc["approval_policy"] = value("never");
            doc["model_reasoning_effort"] = value("high");
            doc["otel"]["custom"] = value(true);
            std::fs::write(&path, doc.to_string()).unwrap();
            if reconfigure {
                config.api_key = "rotated".into();
                configure(&path, &config, "openai/other", Path::new("tokamak")).unwrap();
            }
            restore(&path).unwrap();
            let raw = std::fs::read_to_string(&path).unwrap();
            let restored = raw.parse::<DocumentMut>().unwrap();
            assert_eq!(restored["model"].as_str(), Some("original"));
            assert_eq!(restored["approval_policy"].as_str(), Some("never"));
            assert_eq!(restored["model_reasoning_effort"].as_str(), Some("high"));
            assert_eq!(restored["otel"]["custom"].as_bool(), Some(true));
            assert!(!raw.contains("rotated"));
            assert!(restored.get("model_provider").is_none());
            assert!(!dir.path().join("tokamak-app-state.json").exists());
        }
        assert!(
            managed_matches(Some("model='m'\n"), Some("# rewritten\nmodel = \"m\"\n")).unwrap()
        );
        assert!(!managed_matches(Some("model='different'"), Some("model='m'")).unwrap());
    }

    #[test]
    fn routing_conflicts_leave_config_and_journal_untouched() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.toml");
        configure(&path, &Default::default(), "m", Path::new("tokamak")).unwrap();
        let state = dir.path().join("tokamak-app-state.json");
        let journal = std::fs::read(&state).unwrap();
        let mut doc = std::fs::read_to_string(&path)
            .unwrap()
            .parse::<DocumentMut>()
            .unwrap();
        doc["model_providers"]["tokamak-app"]["base_url"] = value("https://changed.example.test");
        let edited = doc.to_string();
        std::fs::write(&path, &edited).unwrap();
        assert!(configure(&path, &Default::default(), "other", Path::new("tokamak")).is_err());
        assert!(restore(&path).is_err());
        assert_eq!(std::fs::read_to_string(&path).unwrap(), edited);
        assert_eq!(std::fs::read(&state).unwrap(), journal);
    }

    #[test]
    fn missing_or_invalid_journal_never_adopts_managed_settings() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.toml");
        let state = dir.path().join("tokamak-app-state.json");
        let config = TokamakConfig::default();
        std::fs::write(&path, "model = 'original'\n").unwrap();
        configure(&path, &config, "m", Path::new("/bin/tokamak")).unwrap();
        let managed = std::fs::read_to_string(&path).unwrap();
        let journal = std::fs::read_to_string(&state).unwrap();
        std::fs::remove_file(&state).unwrap();
        assert!(configure(&path, &config, "new-model", Path::new("/bin/tokamak")).is_err());
        assert_eq!(std::fs::read_to_string(&path).unwrap(), managed);
        assert!(!state.exists());
        for broken in [
            "{}",
            r#"{"applied":"settings"}"#,
            r#"{"original":123,"applied":"settings"}"#,
        ] {
            std::fs::write(&state, broken).unwrap();
            assert!(configure(&path, &config, "m", Path::new("/bin/tokamak")).is_err());
            assert!(restore(&path).is_err());
            assert_eq!(std::fs::read_to_string(&path).unwrap(), managed);
        }
        std::fs::write(&state, journal).unwrap();
        restore(&path).unwrap();
    }

    #[test]
    fn restore_cleans_owned_files_and_new_cycles_use_current_baseline() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.toml");
        let config = TokamakConfig::default();
        for original in [
            None,
            Some("# first baseline\n"),
            Some("# changed baseline\n"),
        ] {
            if let Some(raw) = original {
                std::fs::write(&path, raw).unwrap();
            }
            configure(&path, &config, "m", Path::new("/bin/tokamak")).unwrap();
            configure(&path, &config, "new-model", Path::new("/bin/tokamak")).unwrap();
            assert_eq!(
                read_optional(&backup_path(&path)).unwrap().as_deref(),
                original
            );
            restore(&path).unwrap();
            assert_eq!(read_optional(&path).unwrap().as_deref(), original);
            assert!(!backup_path(&path).exists());
            assert!(!dir.path().join("tokamak-app-state.json").exists());
        }
    }

    #[test]
    fn partial_restore_is_retryable_and_unknown_backup_edits_are_preserved() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.toml");
        let config = TokamakConfig::default();
        std::fs::write(&path, "# original\n").unwrap();
        configure(&path, &config, "m", Path::new("/bin/tokamak")).unwrap();
        std::fs::write(backup_path(&path), "# external edit\n").unwrap();
        assert!(restore(&path).is_err());
        assert_eq!(std::fs::read_to_string(&path).unwrap(), "# original\n");
        assert_eq!(
            std::fs::read_to_string(backup_path(&path)).unwrap(),
            "# external edit\n"
        );
        assert!(dir.path().join("tokamak-app-state.json").exists());
        std::fs::remove_file(backup_path(&path)).unwrap();
        restore(&path).unwrap();
        assert!(!dir.path().join("tokamak-app-state.json").exists());
        std::fs::write(backup_path(&path), "# stale cycle\n").unwrap();
        assert!(configure(&path, &config, "m", Path::new("/bin/tokamak")).is_err());
        assert_eq!(std::fs::read_to_string(&path).unwrap(), "# original\n");
    }

    #[test]
    fn preserves_comments_auth_and_permissions_and_restores_exactly() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.toml");
        let raw = "# user settings\nmodel = 'old'\napproval_policy = 'on-request'\n[mcp_servers.local]\ncommand = 'my-mcp'\n";
        std::fs::write(&path, raw).unwrap();
        let config = TokamakConfig {
            api_endpoint: "https://api.example.test".into(),
            api_key: "fixture-secret".into(),
            user_id: Some("user".into()),
            ..Default::default()
        };
        configure(&path, &config, "vendor/model", Path::new("/bin/tokamak")).unwrap();
        let updated = std::fs::read_to_string(&path).unwrap();
        let doc = updated.parse::<DocumentMut>().unwrap();
        assert_eq!(doc["model_provider"].as_str(), Some("tokamak-app"));
        assert_eq!(doc["approval_policy"].as_str(), Some("on-request"));
        assert!(updated.contains("# user settings"));
        assert!(doc["model_providers"]["tokamak-app"]
            .get("env_key")
            .is_none());
        assert_eq!(
            doc["otel"]["exporter"]["otlp-http"]["headers"]["x-api-key"].as_str(),
            Some("fixture-secret")
        );
        restore(&path).unwrap();
        assert_eq!(std::fs::read_to_string(&path).unwrap(), raw);
        configure(&path, &config, "m", Path::new("/bin/tokamak")).unwrap();
        std::fs::write(&path, "# user edit").unwrap();
        assert!(restore(&path).is_err());
        assert!(configure(&path, &config, "m", Path::new("/bin/tokamak")).is_err());
        assert_eq!(std::fs::read_to_string(&path).unwrap(), "# user edit");
    }
    #[test]
    fn startup_clears_inherited_telemetry_and_keeps_native_home() {
        let command = super::super::desktop::command("codex-app", &[]);
        let env: std::collections::HashMap<_, _> = command.get_envs().collect();
        for key in crate::claude::runtime::CLAUDE_OTEL_ENV_KEYS {
            assert_eq!(env.get(std::ffi::OsStr::new(key)), Some(&None));
        }
        assert_eq!(
            env.get(std::ffi::OsStr::new("OTEL_TRACES_EXPORTER")),
            Some(&None)
        );
        for key in ["HOME", "USERPROFILE", "CODEX_HOME"] {
            assert!(!env.contains_key(std::ffi::OsStr::new(key)));
        }
    }
    #[test]
    fn inline_tables_and_missing_identity_keep_other_settings() {
        let raw = "model_providers = { custom = { name = 'Other', base_url = 'https://other.test' } }\notel = { exporter = 'statsig', metrics_exporter = 'statsig', trace_exporter = 'statsig', log_user_prompt = true }\n";
        let rendered = render(
            raw,
            &TokamakConfig::default(),
            "m",
            Path::new("/bin/tokamak"),
            false,
        )
        .unwrap();
        let doc = rendered.parse::<DocumentMut>().unwrap();
        assert_eq!(
            doc["model_providers"]["custom"]["name"].as_str(),
            Some("Other")
        );
        for signal in ["exporter", "metrics_exporter", "trace_exporter"] {
            assert_eq!(doc["otel"][signal].as_str(), Some("none"));
        }
        assert_eq!(doc["otel"]["log_user_prompt"].as_bool(), Some(false));
        assert!(render(
            "otel = 42",
            &Default::default(),
            "m",
            Path::new("/bin/tokamak"),
            false,
        )
        .is_err());
    }
    #[test]
    fn app_provider_bounds_retries_without_touching_global_features() {
        let raw = "[features]\nunbounded_connection_retries = true\n";
        let rendered = render(
            raw,
            &TokamakConfig::default(),
            "m",
            Path::new("/bin/tokamak"),
            false,
        )
        .unwrap();
        let doc = rendered.parse::<DocumentMut>().unwrap();
        let provider = &doc["model_providers"]["tokamak-app"];
        assert_eq!(provider["request_max_retries"].as_integer(), Some(1));
        assert_eq!(provider["stream_max_retries"].as_integer(), Some(2));
        assert_eq!(
            provider["stream_idle_timeout_ms"].as_integer(),
            Some(300_000)
        );
        // The feature is global: the user's own value stays as it was.
        assert_eq!(
            doc["features"]["unbounded_connection_retries"].as_bool(),
            Some(true)
        );
        let without = render(
            "",
            &TokamakConfig::default(),
            "m",
            Path::new("/bin/tokamak"),
            false,
        )
        .unwrap();
        assert!(without
            .parse::<DocumentMut>()
            .unwrap()
            .get("features")
            .is_none());
    }
    #[test]
    fn prompt_capture_and_launch_id_are_written_to_the_private_config() {
        let config = TokamakConfig {
            api_endpoint: "https://api.example.test".into(),
            api_key: "fixture-secret".into(),
            user_id: Some("user".into()),
            ..Default::default()
        };
        for capture in [false, true] {
            let rendered = render("", &config, "m", Path::new("/bin/tokamak"), capture).unwrap();
            let doc = rendered.parse::<DocumentMut>().unwrap();
            assert_eq!(doc["otel"]["log_user_prompt"].as_bool(), Some(capture));
            assert_eq!(doc["otel"]["trace_exporter"].as_str(), Some("none"));
            assert_eq!(
                doc["model_providers"]["tokamak-app"]["http_headers"][LAUNCH_HEADER].as_str(),
                Some(telemetry::launch_id())
            );
            for exporter in ["exporter", "metrics_exporter"] {
                let headers = &doc["otel"][exporter]["otlp-http"]["headers"];
                assert_eq!(headers["X-Client-Name"].as_str(), Some("codex-app"));
                assert_eq!(
                    headers[LAUNCH_HEADER].as_str(),
                    Some(telemetry::launch_id())
                );
            }
        }
    }
    #[test]
    fn platform_startup_is_explicit_and_bad_toml_is_rejected() {
        assert_eq!(
            super::super::desktop::startup(super::super::desktop::App::Codex, "macos", None)
                .unwrap()
                .1,
            ["-b", "com.openai.codex"]
        );
        assert!(
            super::super::desktop::startup(super::super::desktop::App::Codex, "linux", None)
                .is_err()
        );
        assert!(render(
            "model=[",
            &Default::default(),
            "m",
            Path::new("/bin/tokamak"),
            false,
        )
        .is_err());
    }
}

/// Codex owns a handful of routing and telemetry values. When one of them
/// drifts the launcher offers to rebuild them from the recorded baseline
/// rather than leaving the user with an error and no way forward.
#[cfg(test)]
mod reconcile_tests {
    use super::*;

    const TOKAMAK: &str = "tokamak";

    #[test]
    fn drifted_routing_is_rebuilt_while_unrelated_settings_survive() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.toml");
        let config = Default::default();
        let original =
            "model = 'original'\napproval_policy = 'on-request'\n[mcp_servers.local]\ncommand = 'local-tool'\n";
        std::fs::write(&path, original).unwrap();
        configure(&path, &config, "m", Path::new(TOKAMAK)).unwrap();
        let mut doc = std::fs::read_to_string(&path)
            .unwrap()
            .parse::<DocumentMut>()
            .unwrap();
        doc["model_provider"] = value("somewhere-else");
        doc["approval_policy"] = value("never");
        std::fs::write(&path, doc.to_string()).unwrap();
        // Someone repointed Codex; the launcher must ask, not decide.
        assert!(configure(&path, &config, "m", Path::new(TOKAMAK)).is_err());
        assert!(restore(&path).is_err());
        reconcile(&path, &config, "m", Path::new(TOKAMAK), false, None).unwrap();
        let doc = std::fs::read_to_string(&path)
            .unwrap()
            .parse::<DocumentMut>()
            .unwrap();
        assert_eq!(doc["model_provider"].as_str(), Some("tokamak-app"));
        assert_eq!(doc["approval_policy"].as_str(), Some("never"));
        assert_eq!(
            doc["mcp_servers"]["local"]["command"].as_str(),
            Some("local-tool")
        );
        restore(&path).unwrap();
        let doc = std::fs::read_to_string(&path)
            .unwrap()
            .parse::<DocumentMut>()
            .unwrap();
        // The baseline model comes back; the edit made since it does not.
        assert_eq!(doc["model"].as_str(), Some("original"));
        assert_eq!(doc["approval_policy"].as_str(), Some("never"));
        assert!(doc.get("model_providers").is_none());
        assert!(!backup_path(&path).exists());
        assert!(!dir.path().join("tokamak-app-state.json").exists());
    }

    #[test]
    fn reconcile_recovers_a_missing_journal_without_losing_the_baseline() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.toml");
        let config = Default::default();
        let original = "model = 'original'\napproval_policy = 'on-request'\n";
        std::fs::write(&path, original).unwrap();
        configure(&path, &config, "m", Path::new(TOKAMAK)).unwrap();
        std::fs::remove_file(dir.path().join("tokamak-app-state.json")).unwrap();
        // Managed settings with no journal: the backup still knows the baseline.
        assert!(configure(&path, &config, "m", Path::new(TOKAMAK)).is_err());
        reconcile(&path, &config, "m", Path::new(TOKAMAK), false, None).unwrap();
        assert_eq!(
            std::fs::read_to_string(&path)
                .unwrap()
                .parse::<DocumentMut>()
                .unwrap()["model_provider"]
                .as_str(),
            Some("tokamak-app")
        );
        restore(&path).unwrap();
        assert_eq!(std::fs::read_to_string(&path).unwrap(), original);
        assert!(!backup_path(&path).exists());
    }

    #[test]
    fn a_config_that_was_never_there_is_removed_again_by_a_reconcile() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.toml");
        let config = Default::default();
        configure(&path, &config, "m", Path::new(TOKAMAK)).unwrap();
        std::fs::write(&path, "model_provider = 'somewhere-else'\n").unwrap();
        assert!(configure(&path, &config, "m", Path::new(TOKAMAK)).is_err());
        force_restore(&path).unwrap();
        assert!(!path.exists());
        assert!(!dir.path().join("tokamak-app-state.json").exists());
    }

    #[test]
    fn unparseable_settings_fall_back_to_the_recorded_baseline() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.toml");
        let config = Default::default();
        let original = "model = 'original'\napproval_policy = 'on-request'\n";
        std::fs::write(&path, original).unwrap();
        configure(&path, &config, "m", Path::new(TOKAMAK)).unwrap();
        std::fs::write(&path, "model = [").unwrap();
        assert!(configure(&path, &config, "m", Path::new(TOKAMAK)).is_err());
        reconcile(&path, &config, "m", Path::new(TOKAMAK), false, None).unwrap();
        assert_eq!(
            std::fs::read_to_string(&path)
                .unwrap()
                .parse::<DocumentMut>()
                .unwrap()["model_provider"]
                .as_str(),
            Some("tokamak-app")
        );
        restore(&path).unwrap();
        assert_eq!(std::fs::read_to_string(&path).unwrap(), original);
    }
}

#[cfg(test)]
mod version_alignment_tests {
    use super::*;

    fn rendered(raw: &str, window: Option<i64>) -> DocumentMut {
        let config = TokamakConfig {
            user_id: Some("7".into()),
            api_key: "fixture-secret".into(),
            ..Default::default()
        };
        render_for(
            raw,
            &config,
            "vendor/model",
            Path::new("tokamak"),
            true,
            window,
        )
        .unwrap()
        .parse::<DocumentMut>()
        .unwrap()
    }

    #[test]
    fn content_export_switches_stay_off_and_are_owned() {
        let doc = rendered("[otel]\nlog_agent_responses = true\n", None);
        for key in super::super::codex::CONTENT_EXPORT_KEYS {
            assert_eq!(doc["otel"][key].as_bool(), Some(false), "{key}");
            assert!(OWNED.contains(&["otel", key].as_slice()));
        }
        // Prompt capture is still the organization's decision.
        assert_eq!(doc["otel"]["log_user_prompt"].as_bool(), Some(true));
    }

    #[test]
    fn memory_roles_use_the_launch_model() {
        let doc = rendered("[memories]\nuse_memories = true\n", None);
        for key in super::super::codex::MEMORY_MODEL_KEYS {
            assert_eq!(doc["memories"][key].as_str(), Some("vendor/model"));
        }
        assert_eq!(doc["memories"]["use_memories"].as_bool(), Some(true));
        assert!(render_for(
            "memories = 1\n",
            &Default::default(),
            "m",
            Path::new("tokamak"),
            false,
            None
        )
        .is_err());
    }

    #[test]
    fn catalog_window_is_written_and_a_previous_one_never_lingers() {
        let doc = rendered("", Some(200_000));
        assert_eq!(doc["model_context_window"].as_integer(), Some(200_000));
        assert_eq!(
            doc["model_auto_compact_token_limit"].as_integer(),
            Some(180_000)
        );
        let doc = rendered(&doc.to_string(), None);
        assert!(doc.get("model_context_window").is_none());
        assert!(doc.get("model_auto_compact_token_limit").is_none());
    }

    #[test]
    fn restore_returns_the_new_owned_keys_to_the_baseline() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.toml");
        let original = "model_context_window = 64000\n[memories]\nuse_memories = true\n";
        std::fs::write(&path, original).unwrap();
        configure_checked(
            &path,
            &Default::default(),
            "m",
            Path::new("tokamak"),
            false,
            Some(200_000),
        )
        .unwrap();
        let applied = std::fs::read_to_string(&path).unwrap();
        assert!(applied.contains("200000") && applied.contains("extract_model"));
        restore(&path).unwrap();
        assert_eq!(std::fs::read_to_string(&path).unwrap(), original);
    }

    #[test]
    fn a_journal_from_before_these_keys_still_matches() {
        // An older launcher wrote neither the window, the memory roles nor
        // the content switches; its journal must not read as drift.
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.toml");
        configure(&path, &Default::default(), "m", Path::new("tokamak")).unwrap();
        let state_path = dir.path().join("tokamak-app-state.json");
        let mut doc = std::fs::read_to_string(&path)
            .unwrap()
            .parse::<DocumentMut>()
            .unwrap();
        doc.remove("memories");
        for key in super::super::codex::CONTENT_EXPORT_KEYS {
            doc["otel"].as_table_like_mut().unwrap().remove(key);
        }
        let older = doc.to_string();
        std::fs::write(&path, &older).unwrap();
        let mut state = config_files::read_object(&state_path).unwrap();
        state["applied"] = json!(older);
        std::fs::write(&state_path, state.to_string()).unwrap();
        configure_checked(
            &path,
            &Default::default(),
            "m",
            Path::new("tokamak"),
            false,
            None,
        )
        .unwrap();
        assert!(std::fs::read_to_string(&path)
            .unwrap()
            .contains("log_agent_responses"));
    }
}
