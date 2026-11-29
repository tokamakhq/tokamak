//! Per-invocation provider overrides preserve the user's home, sessions and tools.
use super::telemetry::{self, LAUNCH_HEADER};
use crate::claude::runtime::{encode_uri_component, CLAUDE_OTEL_ENV_KEYS};
use crate::config::TokamakConfig;
use std::path::PathBuf;

pub fn config_home() -> PathBuf {
    std::env::var_os("CODEX_HOME")
        .filter(|v| !v.is_empty())
        .map(PathBuf::from)
        .unwrap_or_else(|| crate::platform::home_dir().join(".codex"))
}

fn quoted(value: &str) -> String {
    // JSON strings are TOML basic strings for these scalar config values.
    serde_json::to_string(value).expect("string serializes")
}

/// Codex's request layer retries 5xx and transport errors (never a 4xx), and
/// its stream layer re-sends the whole turn after any `UnexpectedStatus`,
/// which Codex files 401, 402, 404, 422, 502, 504 and most 403 and 503 under.
/// Its defaults (4 and 5) turn one refusal into up to 30 POSTs. With these a
/// 4xx costs 3 POSTs and a 5xx (1+1)x(1+2) = 6; the gateway and core already
/// retry and fail over between upstreams. Every 429 stays final (one POST).
/// Since Codex 0.158 both layers also sleep until a response's `Retry-After`
/// deadline, so the POST counts hold but a 503 with `Retry-After: 5` now holds
/// a turn about 25 s (reviewed on 0.160.0; `docs/codex-cli.md`).
pub const REQUEST_MAX_RETRIES: u64 = 1;
pub const STREAM_MAX_RETRIES: u64 = 2;
/// Core's `STREAM_IDLE_TIMEOUT` default (300 s): core already cuts an upstream
/// that stays silent this long, so a longer client wait only holds a dead
/// socket and a shorter one would cut streams core still keeps.
pub const STREAM_IDLE_TIMEOUT_MS: u64 = 300_000;

/// `otel.*` switches that export model output or reviewer text. Pinned off.
pub const CONTENT_EXPORT_KEYS: [&str; 2] = ["log_agent_responses", "log_guardian_assessments"];

/// `memories.*` model roles that default to OpenAI-only ids.
pub const MEMORY_MODEL_KEYS: [&str; 2] = ["extract_model", "consolidation_model"];

/// Variables a launch puts in Codex's environment that hold the Tokamak key.
/// Codex passes its whole environment to shell tools by default
/// (`shell_environment_policy.ignore_default_excludes` defaults to true), so
/// a model running `env` would read the key into the conversation, the
/// session files and the `codex.tool_result` telemetry.
pub const TOOL_ENV_SECRETS: [&str; 2] = ["TOKAMAK_API_KEY", "OTEL_EXPORTER_OTLP_HEADERS"];

/// The retry keys of a Tokamak provider table, shared with the Codex app.
pub fn provider_retry_settings() -> [(&'static str, u64); 3] {
    [
        ("request_max_retries", REQUEST_MAX_RETRIES),
        ("stream_max_retries", STREAM_MAX_RETRIES),
        ("stream_idle_timeout_ms", STREAM_IDLE_TIMEOUT_MS),
    ]
}

/// The `-c key=value` assignments one Codex launch carries. `prompt_capture`
/// is the organization's Insights prompt-summaries decision, fetched from the
/// server by the caller: ON lets Codex put the prompt body on its
/// `codex.user_prompt` log record, OFF keeps prompt text on the machine.
pub fn overrides(config: &TokamakConfig, model: &str, prompt_capture: bool) -> Vec<String> {
    let base = super::agents::normalize_api_endpoint(&config.api_endpoint);
    let retries: String = provider_retry_settings()
        .iter()
        .map(|(key, value)| format!("{key} = {value}, "))
        .collect();
    // Client label, launch id, then the tag / capture headers when this
    // launch carries them.
    let mut headers = format!(
        "\"X-Client-Name\" = \"codex-cli\", \"{LAUNCH_HEADER}\" = {}",
        quoted(telemetry::launch_id())
    );
    for (name, value) in telemetry::attribution_headers() {
        headers.push_str(&format!(", \"{name}\" = {}", quoted(&value)));
    }
    let mut values = vec![
        "model_provider=\"tokamak\"".into(),
        format!(
            "model_providers.tokamak={{ name = \"Tokamak\", base_url = {}, env_key = \"TOKAMAK_API_KEY\", wire_api = \"responses\", requires_openai_auth = false, supports_websockets = false, {retries}http_headers = {{ {headers} }} }}",
            quoted(&format!("{base}/v1")),
        ),
        // On by default, this retries a refused or reset connection forever
        // ("Reconnecting... waiting for network"), so a gateway deploy hangs
        // `codex exec` instead of failing it. The feature is global to Codex,
        // which is why only this per-launch override turns it off; the Codex
        // app's persistent config.toml keeps it (see docs/codex-app.md).
        "features.unbounded_connection_retries=false".into(),
        "otel.environment=\"tokamak\"".into(),
        format!("otel.log_user_prompt={prompt_capture}"),
    ];
    // Codex 0.158 added two opt-in log events that carry content: the final
    // agent answer (up to 64 KiB) and the Guardian reviewer's rationale. Only
    // the organization's prompt-summaries decision may send content to
    // Tokamak, and it covers prompts only, so both stay off whatever the
    // user's own config says. Older Codex ignores the unknown keys.
    for key in CONTENT_EXPORT_KEYS {
        values.push(format!("otel.{key}=false"));
    }
    if !model.trim().is_empty() {
        values.insert(0, format!("model={}", quoted(model)));
        // Memory extraction and consolidation otherwise ask for OpenAI-only
        // ids (`gpt-5.6-luna`, `gpt-5.6-terra`) on this provider.
        for key in MEMORY_MODEL_KEYS {
            values.push(format!("memories.{key}={}", quoted(model)));
        }
    }
    // Logs carry the session events Insights folds and metrics carry token
    // usage; Codex spans carry nothing Insights reads, so that exporter stays off.
    for (field, signal) in [("exporter", "logs"), ("metrics_exporter", "metrics")] {
        let exporter = match config.user_id.as_deref().filter(|id| !id.trim().is_empty()) {
            Some(id) => format!(
                "{{ otlp-http = {{ endpoint = {}, protocol = \"json\", headers = {{}} }} }}",
                quoted(&format!(
                    "{base}/v1/telemetry/users/{}/v1/{signal}",
                    encode_uri_component(id)
                ))
            ),
            None => "\"none\"".into(),
        };
        values.push(format!("otel.{field}={exporter}"));
    }
    values.push("otel.trace_exporter=\"none\"".into());
    values
}

/// The catalog's context window for `model`, from the `/v1/models` listing
/// the launch already fetched: an exact id first, then a case-insensitive one.
pub fn catalog_context_window(
    models: &[crate::claude::runtime::ModelInfo],
    model: &str,
) -> Option<i64> {
    let model = model.trim();
    models
        .iter()
        .find(|row| row.id == model)
        .or_else(|| models.iter().find(|row| row.id.eq_ignore_ascii_case(model)))
        .and_then(|row| row.context_length)
        .filter(|window| *window > 0)
}

/// Keep `TOOL_ENV_SECRETS` out of the environment Codex gives shell tools,
/// without replacing the user's own policy. Codex config layers merge
/// `shell_environment_policy` in one of two mutually exclusive shapes: the
/// `filters` table, or the legacy `exclude` / `include_only` lists. Writing
/// the other shape displaces the user's (codex-rs/config/src/merge.rs, same
/// in 0.155 and 0.160), so this follows whichever shape the user's
/// `config.toml` already uses and, for the legacy list, re-sends their
/// entries with ours appended. A project-level `.codex/config.toml` policy
/// is not read here; see docs/codex-cli.md.
pub fn tool_env_policy(user_config: Option<&str>) -> Vec<String> {
    let policy = user_config
        .and_then(|raw| raw.parse::<toml_edit::DocumentMut>().ok())
        .and_then(|doc| doc.get("shell_environment_policy").cloned());
    let policy = policy.as_ref().and_then(|item| item.as_table_like());
    if policy.is_some_and(|table| table.contains_key("filters")) {
        return TOOL_ENV_SECRETS
            .iter()
            .map(|name| format!("shell_environment_policy.filters.{name}=\"exclude\""))
            .collect();
    }
    let mut exclude: Vec<String> = policy
        .and_then(|table| table.get("exclude"))
        .and_then(|item| item.as_array())
        .map(|array| {
            array
                .iter()
                .filter_map(|value| value.as_str().map(str::to_string))
                .collect()
        })
        .unwrap_or_default();
    for name in TOOL_ENV_SECRETS {
        if !exclude.iter().any(|entry| entry.eq_ignore_ascii_case(name)) {
            exclude.push(name.to_string());
        }
    }
    let list = exclude
        .iter()
        .map(|entry| quoted(entry))
        .collect::<Vec<_>>()
        .join(", ");
    vec![format!("shell_environment_policy.exclude=[{list}]")]
}

/// Codex has no metadata for most Tokamak catalog ids and falls back to a
/// 272,000-token window, so it compacts too late for a smaller model (and
/// warns). An id whose last path segment matches a built-in model
/// (`openai/gpt-5.5`) instead inherits that model's metadata and limit: Codex
/// matches the longest built-in prefix after stripping one `namespace/`
/// (models-manager `manager.rs`, 0.156.1–0.160.0). Built-ins change between
/// releases (0.158 dropped `gpt-5.4`). Codex reads `model_context_window` and
/// `model_auto_compact_token_limit` (codex-rs/config/src/config_toml.rs) and
/// applies them on top of either (models-manager `with_config_overrides`),
/// capped at the matched model's maximum. The limit mirrors Codex's own
/// default of 90% of the window. A full `model_catalog_json` would replace
/// the fallback, but every entry must carry Codex's complete base
/// instructions, so Tokamak does not write one.
pub fn model_metadata_overrides(context_window: Option<i64>) -> Vec<String> {
    match context_window.filter(|window| *window > 0) {
        Some(window) => vec![
            format!("model_context_window={window}"),
            format!("model_auto_compact_token_limit={}", window * 9 / 10),
        ],
        None => Vec::new(),
    }
}

/// Where the model a Codex launch requests comes from.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ModelSource {
    /// `-m`/`--model` or `-c model=` after `--`: the user's explicit choice.
    ClientArgs,
    /// The launch's `--model`, picked or saved default model.
    Launch,
    /// `profiles.<name>.model` of Codex's active profile.
    Profile(String),
    /// `model` in Codex's own `config.toml`.
    UserConfig,
}

#[derive(Default)]
struct ClientModelArgs {
    model: Option<String>,
    config_model: Option<String>,
    profile: Option<String>,
    config_profile: Option<String>,
}

/// A `-c key=value` value as Codex reads it: TOML when it parses, otherwise
/// the literal text.
fn override_string(raw: &str) -> String {
    format!("v = {raw}")
        .parse::<toml_edit::DocumentMut>()
        .ok()
        .and_then(|doc| doc.get("v").and_then(|v| v.as_str()).map(str::to_string))
        .unwrap_or_else(|| raw.trim().to_string())
}

/// The model and profile choices in the client arguments after `--`.
fn client_model_args(passthrough: &[String]) -> ClientModelArgs {
    let mut found = ClientModelArgs::default();
    let mut args = passthrough.iter();
    while let Some(arg) = args.next() {
        if arg == "--" {
            break;
        }
        let (name, inline) = match arg.split_once('=') {
            Some((name, value)) if name.starts_with("--") => (name, Some(value.to_string())),
            _ => match arg.get(..2) {
                Some(short @ ("-m" | "-p" | "-c")) if arg.len() > 2 && !arg.starts_with("--") => {
                    (short, Some(arg[2..].trim_start_matches('=').to_string()))
                }
                _ => (arg.as_str(), None),
            },
        };
        if !matches!(
            name,
            "-m" | "--model" | "-p" | "--profile" | "-c" | "--config"
        ) {
            continue;
        }
        let Some(value) = inline.or_else(|| args.next().cloned()) else {
            break;
        };
        match name {
            "-m" | "--model" => found.model = Some(value),
            "-p" | "--profile" => found.profile = Some(value),
            _ => match value.split_once('=') {
                Some((key, raw)) if key.trim() == "model" => {
                    found.config_model = Some(override_string(raw))
                }
                Some((key, raw)) if key.trim() == "profile" => {
                    found.config_profile = Some(override_string(raw))
                }
                _ => {}
            },
        }
    }
    found
}

/// Whether the client arguments after `--` already choose a model.
pub fn names_model(passthrough: &[String]) -> bool {
    let client = client_model_args(passthrough);
    [client.model, client.config_model]
        .iter()
        .flatten()
        .any(|model| !model.trim().is_empty())
}

/// A profile name `-c` can address: Codex splits override keys on dots.
fn bare_key(name: &str) -> bool {
    !name.is_empty()
        && name
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_')
}

struct ModelResolution {
    requested: Option<(String, ModelSource)>,
    profile_override: Option<String>,
}

/// Codex picks its model as `--model` > the active profile's `model` > the
/// merged `model` key, where `-c` overrides beat `config.toml`
/// (codex-rs core config, 0.150–0.160). An active profile with a `model`
/// would therefore beat the launch's own `-c model=`, so the launch also
/// overrides that profile's model unless the user chose one after `--`.
fn resolve_model(
    launch_model: &str,
    passthrough: &[String],
    user_config: Option<&str>,
) -> ModelResolution {
    let client = client_model_args(passthrough);
    let doc = user_config.and_then(|raw| raw.parse::<toml_edit::DocumentMut>().ok());
    let doc_str = |item: Option<&toml_edit::Item>| {
        item.and_then(|v| v.as_str())
            .map(str::to_string)
            .filter(|v| !v.trim().is_empty())
    };
    let profile = client
        .profile
        .clone()
        .or(client.config_profile.clone())
        .or_else(|| doc_str(doc.as_ref().and_then(|d| d.get("profile"))));
    let profile_model = profile.and_then(|name| {
        let model = doc_str(
            doc.as_ref()
                .and_then(|d| d.get("profiles"))
                .and_then(|p| p.get(name.as_str()))
                .and_then(|p| p.get("model")),
        )?;
        Some((name, model))
    });
    let launch = launch_model.trim();
    let mut profile_override = None;
    let requested = if let Some(model) = client.model.filter(|m| !m.trim().is_empty()) {
        Some((model, ModelSource::ClientArgs))
    } else if let Some((name, model)) = profile_model {
        if !launch.is_empty() && client.config_model.is_none() && bare_key(&name) {
            profile_override = Some(name);
            Some((launch.to_string(), ModelSource::Launch))
        } else {
            Some((model, ModelSource::Profile(name)))
        }
    } else if let Some(model) = client.config_model.filter(|m| !m.trim().is_empty()) {
        Some((model, ModelSource::ClientArgs))
    } else if !launch.is_empty() {
        Some((launch.to_string(), ModelSource::Launch))
    } else {
        doc_str(doc.as_ref().and_then(|d| d.get("model"))).map(|m| (m, ModelSource::UserConfig))
    };
    ModelResolution {
        requested,
        profile_override,
    }
}

/// The model this Codex launch will actually request and where it comes
/// from; `None` leaves Codex on its built-in default.
pub fn requested_model(
    launch_model: &str,
    passthrough: &[String],
    user_config: Option<&str>,
) -> Option<(String, ModelSource)> {
    resolve_model(launch_model, passthrough, user_config).requested
}

/// Why a launch refuses a model Codex would take from a saved setting the
/// catalog no longer lists: every request would answer "model not found".
pub fn unlisted_model_message(model: &str, source: &ModelSource) -> String {
    let config = config_home().join("config.toml");
    let origin = match source {
        ModelSource::Profile(name) => format!("profile '{name}' in {}", config.display()),
        ModelSource::UserConfig => config.display().to_string(),
        ModelSource::Launch | ModelSource::ClientArgs => "your saved default model".to_string(),
    };
    format!(
        "Codex would request '{model}' (from {origin}), which is not in the Tokamak model catalog; \
         every request would fail with \"model not found\". Pass --model <catalog-id>, or run \
         `tokamak launch codex` in an interactive terminal to choose a new default."
    )
}

pub type LaunchPlan = (Vec<String>, Vec<(String, String)>, Vec<String>);

/// `context_window` is the selected model's catalog context length when the
/// launch's `/v1/models` probe returned it; `None` keeps Codex's fallback.
/// `user_config` is the user's `CODEX_HOME/config.toml`, read to merge the
/// tool-environment exclusion into their own policy and to keep an active
/// profile's `model` from replacing the launch model.
///
/// Every launch carries non-`features.*` `-c` keys. Since Codex 0.157 the TUI
/// attaches to a shared background app-server unless an override like these
/// is present (codex-rs/tui/src/daemon_startup.rs); that exclusion is what
/// keeps this launch's provider, telemetry and headers in its own process.
pub fn launch_plan(
    config: &TokamakConfig,
    model: &str,
    passthrough: &[String],
    prompt_capture: bool,
    context_window: Option<i64>,
    user_config: Option<&str>,
) -> LaunchPlan {
    let mut args = Vec::new();
    let mut assignments = overrides(config, model, prompt_capture);
    if !model.trim().is_empty() {
        assignments.extend(model_metadata_overrides(context_window));
    }
    let resolution = resolve_model(model, passthrough, user_config);
    if let Some(profile) = resolution.profile_override {
        assignments.push(format!("profiles.{profile}.model={}", quoted(model.trim())));
    }
    assignments.extend(tool_env_policy(user_config));
    for value in assignments {
        args.extend(["-c".into(), value]);
    }
    // Explicit `-c` values after `--` come later and win.
    args.extend_from_slice(passthrough);
    let env = vec![
        ("TOKAMAK_API_KEY".into(), config.api_key.clone()),
        // The OTLP SDK reads these at runtime; secrets never enter argv or files.
        (
            "OTEL_EXPORTER_OTLP_HEADERS".into(),
            telemetry::otlp_headers(&config.api_key, "codex-cli"),
        ),
        (
            "OTEL_RESOURCE_ATTRIBUTES".into(),
            telemetry::resource_attributes_from_env(),
        ),
        // The server folds delta points only. Codex 0.150+ hard-codes delta
        // temporality in its metrics exporter, so this is a no-op there; it
        // stays for older builds whose SDK read the standard preference.
        (
            "OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE".into(),
            "delta".into(),
        ),
    ];
    let mut unset: Vec<String> = CLAUDE_OTEL_ENV_KEYS
        .iter()
        .filter(|key| !env.iter().any(|(set, _)| set == *key))
        .map(|s| s.to_string())
        .collect();
    unset.extend(
        [
            "OPENAI_API_KEY",
            "OPENAI_BASE_URL",
            "OPENAI_MODEL",
            "CODEX_API_KEY",
            // Loaded as OpenAI auth at startup, over the network, even though
            // this provider authenticates with TOKAMAK_API_KEY.
            "CODEX_ACCESS_TOKEN",
            "OTEL_TRACES_EXPORTER",
        ]
        .map(String::from),
    );
    (args, env, unset)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn preserves_home_and_resume_with_distinct_signal_paths_and_no_argv_secrets() {
        let config = TokamakConfig {
            api_endpoint: "https://api.example.test/".into(),
            api_key: "fixture-secret".into(),
            user_id: Some("user/42".into()),
            ..Default::default()
        };
        let pass = vec!["resume".into(), "session-42".into()];
        let (args, env, unset) = launch_plan(&config, "vendor/model", &pass, false, None, None);
        assert!(args.ends_with(&pass));
        for signal in ["logs", "metrics"] {
            assert!(args
                .iter()
                .any(|a| a.contains(&format!("users/user%2F42/v1/{signal}"))));
        }
        assert!(args.contains(&"otel.trace_exporter=\"none\"".to_string()));
        assert!(!args.join(" ").contains("fixture-secret"));
        let env_map: std::collections::HashMap<_, _> = env.iter().cloned().collect();
        assert_eq!(
            env_map["OTEL_EXPORTER_OTLP_HEADERS"],
            telemetry::otlp_headers("fixture-secret", "codex-cli")
        );
        assert!(env_map["OTEL_RESOURCE_ATTRIBUTES"].contains(telemetry::launch_id()));
        assert_eq!(
            env_map["OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE"],
            "delta"
        );
        assert!(unset.iter().all(|k| !env_map.contains_key(k)));
        for key in ["HOME", "USERPROFILE", "CODEX_HOME"] {
            assert!(!env.iter().any(|(k, _)| k == key));
            assert!(!unset.iter().any(|k| k == key));
        }
        assert!(unset.iter().any(|k| k == "OTEL_EXPORTER_OTLP_LOGS_HEADERS"));
        assert!(unset.iter().any(|k| k == "OTEL_TRACES_EXPORTER"));
    }

    #[test]
    fn missing_identity_disables_client_exporters_without_disabling_inference() {
        let values = overrides(&TokamakConfig::default(), "vendor/model", false);
        assert!(values.contains(&"otel.exporter=\"none\"".into()));
        assert!(values.contains(&"otel.metrics_exporter=\"none\"".into()));
        assert!(values.contains(&"model_provider=\"tokamak\"".into()));
    }

    #[test]
    fn prompt_capture_follows_the_organization_decision_only() {
        for (capture, expected) in [
            (false, "otel.log_user_prompt=false"),
            (true, "otel.log_user_prompt=true"),
        ] {
            let values = overrides(&TokamakConfig::default(), "vendor/model", capture);
            assert!(values.contains(&expected.to_string()), "{values:?}");
        }
    }

    #[test]
    fn inference_headers_carry_the_launch_id() {
        let assignment = overrides(&TokamakConfig::default(), "m", false)
            .into_iter()
            .find(|a| a.starts_with("model_providers.tokamak="))
            .unwrap();
        let doc = assignment.parse::<toml_edit::DocumentMut>().unwrap();
        let headers = &doc["model_providers"]["tokamak"]["http_headers"];
        assert_eq!(headers["X-Client-Name"].as_str(), Some("codex-cli"));
        assert_eq!(
            headers[LAUNCH_HEADER].as_str(),
            Some(telemetry::launch_id())
        );
    }
}

#[cfg(test)]
mod retry_tests {
    use super::*;

    #[test]
    fn provider_bounds_retries_and_turns_off_the_endless_reconnect() {
        let values = overrides(&TokamakConfig::default(), "m", false);
        let assignment = values
            .iter()
            .find(|a| a.starts_with("model_providers.tokamak="))
            .unwrap();
        let doc = assignment.parse::<toml_edit::DocumentMut>().unwrap();
        let provider = &doc["model_providers"]["tokamak"];
        assert_eq!(provider["request_max_retries"].as_integer(), Some(1));
        assert_eq!(provider["stream_max_retries"].as_integer(), Some(2));
        assert_eq!(
            provider["stream_idle_timeout_ms"].as_integer(),
            Some(300_000)
        );
        // The WebSocket transport stays off and the headers survive.
        assert_eq!(provider["supports_websockets"].as_bool(), Some(false));
        assert_eq!(
            provider["http_headers"]["X-Client-Name"].as_str(),
            Some("codex-cli")
        );
        let feature = values.iter().find(|a| a.starts_with("features.")).unwrap();
        let doc = feature.parse::<toml_edit::DocumentMut>().unwrap();
        assert_eq!(
            doc["features"]["unbounded_connection_retries"].as_bool(),
            Some(false)
        );
    }
}

#[cfg(test)]
mod model_metadata_tests {
    use super::*;
    use crate::claude::runtime::ModelInfo;

    fn row(id: &str, context_length: Option<i64>) -> ModelInfo {
        ModelInfo {
            id: id.into(),
            context_length,
            ..Default::default()
        }
    }

    #[test]
    fn catalog_window_matches_the_selected_id() {
        let models = [
            row("anthropic/claude-sonnet", Some(200_000)),
            row("openai/unknown", None),
            row("openai/zero", Some(0)),
        ];
        assert_eq!(
            catalog_context_window(&models, "anthropic/claude-sonnet"),
            Some(200_000)
        );
        assert_eq!(
            catalog_context_window(&models, "Anthropic/Claude-Sonnet"),
            Some(200_000)
        );
        assert_eq!(catalog_context_window(&models, "openai/unknown"), None);
        assert_eq!(catalog_context_window(&models, "openai/zero"), None);
        assert_eq!(catalog_context_window(&models, "missing"), None);
    }

    #[test]
    fn known_window_sets_codex_context_and_compaction_before_passthrough() {
        let pass = vec!["-c".to_string(), "model_context_window=1".to_string()];
        let (args, _, _) = launch_plan(
            &TokamakConfig::default(),
            "anthropic/claude-sonnet",
            &pass,
            false,
            Some(200_000),
            None,
        );
        let window = args
            .iter()
            .position(|a| a == "model_context_window=200000")
            .expect("window override");
        assert_eq!(args[window - 1], "-c");
        assert!(args.contains(&"model_auto_compact_token_limit=180000".to_string()));
        // The user's own override comes last, so Codex applies it.
        assert!(args.ends_with(&pass));
        for value in [&args[..window], &args[window + 1..]] {
            assert!(!value
                .iter()
                .any(|a| a.starts_with("model_context_window=2")));
        }
    }

    #[test]
    fn unknown_window_or_model_keeps_codex_defaults() {
        for (model, window) in [("m", None), ("", Some(200_000))] {
            let (args, _, _) =
                launch_plan(&TokamakConfig::default(), model, &[], false, window, None);
            assert!(!args.iter().any(|a| a.starts_with("model_context_window")
                || a.starts_with("model_auto_compact_token_limit")));
        }
    }
}

#[cfg(test)]
mod requested_model_tests {
    use super::*;

    fn requested(launch: &str, pass: &[&str], user: &str) -> Option<(String, ModelSource)> {
        let pass: Vec<String> = pass.iter().map(|a| a.to_string()).collect();
        requested_model(launch, &pass, Some(user))
    }

    #[test]
    fn follows_codex_precedence() {
        let user = "model = \"old\"\n";
        assert_eq!(
            requested("", &[], user),
            Some(("old".into(), ModelSource::UserConfig))
        );
        assert_eq!(
            requested("live", &[], user),
            Some(("live".into(), ModelSource::Launch))
        );
        assert_eq!(requested("", &[], ""), None);
        for pass in [
            &["-m", "mine"][..],
            &["--model=mine"],
            &["-mmine"],
            &["-c", "model=\"mine\""],
            &["--config", "model=mine"],
            &["resume", "--last", "-m", "mine"],
        ] {
            assert_eq!(
                requested("live", pass, user),
                Some(("mine".into(), ModelSource::ClientArgs)),
                "{pass:?}"
            );
        }
    }

    #[test]
    fn an_active_profile_model_is_overridden_by_the_launch_model() {
        let user = "profile = \"work\"\nmodel = \"x\"\n[profiles.work]\nmodel = \"old\"\n";
        assert_eq!(
            requested("", &[], user),
            Some(("old".into(), ModelSource::Profile("work".into())))
        );
        assert_eq!(
            requested("live", &[], user),
            Some(("live".into(), ModelSource::Launch))
        );
        let (args, _, _) = launch_plan(
            &TokamakConfig::default(),
            "live",
            &[],
            false,
            None,
            Some(user),
        );
        assert!(args.contains(&"profiles.work.model=\"live\"".to_string()));
        // A profile chosen after `--` is followed too.
        let user = "[profiles.other]\nmodel = \"old\"\n";
        assert_eq!(
            requested("", &["-p", "other"], user),
            Some(("old".into(), ModelSource::Profile("other".into())))
        );
        let pass = vec!["--profile".to_string(), "other".to_string()];
        let (args, _, _) = launch_plan(
            &TokamakConfig::default(),
            "live",
            &pass,
            false,
            None,
            Some(user),
        );
        assert!(args.contains(&"profiles.other.model=\"live\"".to_string()));
        // Without a launch model nothing is overridden.
        let (args, _, _) = launch_plan(
            &TokamakConfig::default(),
            "",
            &pass,
            false,
            None,
            Some(user),
        );
        assert!(!args.iter().any(|a| a.starts_with("profiles.")));
    }
}

#[cfg(test)]
mod empty_model_tests {
    #[test]
    fn empty_model_preserves_client_default() {
        assert!(!super::overrides(&Default::default(), "", false)
            .iter()
            .any(|v| v.starts_with("model=")));
    }
}

#[cfg(test)]
mod version_alignment_tests {
    use super::*;

    fn plan(user_config: Option<&str>) -> LaunchPlan {
        launch_plan(
            &TokamakConfig {
                api_key: "fixture-secret".into(),
                user_id: Some("7".into()),
                ..Default::default()
            },
            "vendor/model",
            &[],
            false,
            None,
            user_config,
        )
    }

    fn assignments(args: &[String]) -> Vec<&str> {
        args.chunks(2)
            .filter(|pair| pair[0] == "-c")
            .map(|pair| pair[1].as_str())
            .collect()
    }

    #[test]
    fn content_export_switches_stay_off_even_with_prompt_capture() {
        for capture in [false, true] {
            let values = overrides(&TokamakConfig::default(), "m", capture);
            for key in CONTENT_EXPORT_KEYS {
                assert!(values.contains(&format!("otel.{key}=false")), "{key}");
            }
        }
    }

    #[test]
    fn memory_roles_use_the_launch_model_only_when_one_is_chosen() {
        let values = overrides(&TokamakConfig::default(), "vendor/model", false);
        for key in MEMORY_MODEL_KEYS {
            assert!(values.contains(&format!("memories.{key}=\"vendor/model\"")));
        }
        let values = overrides(&TokamakConfig::default(), " ", false);
        assert!(!values.iter().any(|v| v.starts_with("memories.")));
    }

    #[test]
    fn tool_environment_excludes_the_key_without_a_user_policy() {
        let (args, env, unset) = plan(None);
        let policy = assignments(&args)
            .into_iter()
            .find(|a| a.starts_with("shell_environment_policy."))
            .unwrap();
        assert_eq!(
            policy,
            "shell_environment_policy.exclude=[\"TOKAMAK_API_KEY\", \"OTEL_EXPORTER_OTLP_HEADERS\"]"
        );
        // The key is still in Codex's own environment, just not its tools'.
        assert!(env.iter().any(|(k, _)| k == "TOKAMAK_API_KEY"));
        assert!(unset.iter().any(|k| k == "CODEX_ACCESS_TOKEN"));
        assert!(!args.join(" ").contains("fixture-secret"));
    }

    #[test]
    fn tool_environment_keeps_the_users_legacy_exclusions() {
        let user = "[shell_environment_policy]\ninclude_only = ['PATH', 'HOME']\nexclude = ['AWS_*', 'tokamak_api_key']\n";
        let policy = tool_env_policy(Some(user));
        assert_eq!(
            policy,
            vec![
                "shell_environment_policy.exclude=[\"AWS_*\", \"tokamak_api_key\", \"OTEL_EXPORTER_OTLP_HEADERS\"]"
            ]
        );
        let parsed = policy[0].parse::<toml_edit::DocumentMut>().unwrap();
        assert_eq!(
            parsed["shell_environment_policy"]["exclude"]
                .as_array()
                .unwrap()
                .len(),
            3
        );
    }

    #[test]
    fn tool_environment_follows_the_filters_shape_when_the_user_uses_it() {
        let user = "[shell_environment_policy.filters]\n'AWS_*' = 'exclude'\n";
        let policy = tool_env_policy(Some(user));
        assert_eq!(
            policy,
            vec![
                "shell_environment_policy.filters.TOKAMAK_API_KEY=\"exclude\"",
                "shell_environment_policy.filters.OTEL_EXPORTER_OTLP_HEADERS=\"exclude\"",
            ]
        );
        for value in &policy {
            value.parse::<toml_edit::DocumentMut>().unwrap();
        }
    }

    #[test]
    fn unreadable_user_config_still_excludes_the_key() {
        assert_eq!(tool_env_policy(Some("not = [valid")), tool_env_policy(None));
    }

    #[test]
    fn every_launch_carries_a_non_feature_override() {
        // Codex 0.157+ attaches the TUI to a shared background app-server
        // unless a non-`features.*` override is present; ours must always be.
        for model in ["", "vendor/model"] {
            let (args, _, _) =
                launch_plan(&TokamakConfig::default(), model, &[], false, None, None);
            assert!(assignments(&args)
                .iter()
                .any(|a| !a.starts_with("features.")));
            assert!(assignments(&args)
                .iter()
                .any(|a| a.starts_with("model_provider=")));
        }
    }
}
