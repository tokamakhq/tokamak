// FROZEN CONTRACT: ~/.tokamak/config.json — field names, the v5 migration
// ladder (including the DEPRECATED_ENDPOINTS rewrites and their order), the
// TOKAMAK_API_KEY/TOKAMAK_BASE_URL env bypass, 2-space JSON, and mode 0600
// must match the TS CLI exactly or existing users' configs break.
// Port of lib/tokamak-config.ts.

use std::path::PathBuf;

use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};

use crate::platform::home_dir;

pub const CURRENT_CONFIG_VERSION: i64 = 5;

#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct ClaudeModelMetadata {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub context_length: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub supports_tools: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub validated_at: Option<String>,
    /// "api" | "builtin"
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source: Option<String>,
}

// Field order mirrors the TS interface so saved files keep the familiar key
// order. Option fields are omitted when absent, matching JSON.stringify's
// treatment of `undefined`.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct TokamakConfig {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub config_version: Option<i64>,
    #[serde(default)]
    pub api_endpoint: String,
    #[serde(default)]
    pub api_key: String,
    /// Server-side id of the CLI API key, so logout can revoke it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub key_id: Option<String>,
    /// ISO expiry of the CLI API key, so expiry warnings beat mid-launch 401s.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub key_expires_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub user_id: Option<String>,
    #[serde(default)]
    pub default_model: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub opus_model: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub sonnet_model: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub haiku_model: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub claude_subagent_model: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub claude_timeout_ms: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub claude_disable_nonessential_traffic: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub claude_disable_experimental_betas: Option<bool>,
    /// Opt-in: launched Claude Code sessions cache the main conversation for
    /// one hour (`promptCacheTtl: "1h"`) while subagents stay at five minutes.
    /// Off (absent or false) by default: a 1h cache write costs more than a 5m
    /// one and only pays off for sessions that pause for more than 5 minutes.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub claude_prompt_cache_1h: Option<bool>,
    /// Opt-in: launched omp sessions ask for long prompt-cache retention
    /// (`PI_CACHE_RETENTION=long`). Off (absent or false) by default.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub omp_cache_retention_long: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub auto_compact_pct: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub model_metadata: Option<Map<String, Value>>,
    /// Tags every launch sends as `X-Tokamak-Tag` when neither `--tag` nor
    /// `TOKAMAK_TAG` is given (`tokamak config set-tag` / `clear-tag`).
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub default_tags: Vec<String>,
    #[serde(default)]
    pub email: String,
    #[serde(default)]
    pub logging_enabled: bool,
    #[serde(default)]
    pub created_at: String,
    /// Fields written by newer CLI versions must survive a load/save cycle.
    #[serde(flatten)]
    pub extra: Map<String, Value>,
}

impl TokamakConfig {
    pub fn model_metadata_for(&self, model_id: &str) -> Option<ClaudeModelMetadata> {
        let value = self.model_metadata.as_ref()?.get(model_id)?;
        serde_json::from_value(value.clone()).ok()
    }

    pub fn set_model_metadata(&mut self, model_id: &str, metadata: &ClaudeModelMetadata) {
        let map = self.model_metadata.get_or_insert_with(Map::new);
        map.insert(
            model_id.to_string(),
            serde_json::to_value(metadata).unwrap_or(Value::Null),
        );
    }
}

pub struct MigrationResult {
    pub migrated: bool,
    pub changes: Vec<String>,
}

// Order matters: entries are checked first to last and the first match wins.
// Note "https://api-dev.example.com" does not start with
// "https://dev.example.com", so a correct endpoint is never rewritten by these
// web-URL self-heal entries.
//
// Matching is on host boundaries, not a bare prefix. The TS original used
// endpoint.startsWith(oldUrl), which also swallowed anything that merely began
// with those characters — "https://dev.example.com.evil.example" is not
// dev.example.com, but it starts with it. See matches_deprecated_endpoint.
const DEPRECATED_ENDPOINTS: [(&str, &str); 3] = [
    // Self-heal configs where the *web* URL leaked into api_endpoint.
    ("http://localhost:3001", "http://localhost:8080"),
    ("https://dev.example.com", "https://api-dev.example.com"),
    ("https://stag.example.com", "https://api-stag.example.com"),
];

/// Does `endpoint` name the same host as the deprecated `old_url`?
///
/// True for the URL itself and for anything below it — a port, a path, a query
/// — but not for a different host that happens to share the leading
/// characters. Without the boundary check a custom endpoint like
/// "https://dev.example.com.evil.example" matched "https://dev.example.com"
/// and was rewritten out from under the user.
fn matches_deprecated_endpoint(endpoint: &str, old_url: &str) -> bool {
    let Some(rest) = endpoint.strip_prefix(old_url) else {
        return false;
    };
    // Exactly the host, or the host followed by something that can only start
    // a new URL component.
    rest.is_empty() || rest.starts_with('/') || rest.starts_with(':') || rest.starts_with('?')
}

/// `~/.tokamak` for the prod band, `~/.tokamak-dev` / `~/.tokamak-stag` for the
/// others (see band.rs). Everything per-user the CLI persists lives under here,
/// which is what keeps the bands isolated from one another.
pub fn config_dir() -> PathBuf {
    home_dir().join(crate::band::current().config_dir_name())
}

pub fn config_file() -> PathBuf {
    config_dir().join("config.json")
}

pub fn ensure_config_dir() -> Result<(), String> {
    let dir = config_dir();
    if !dir.exists() {
        std::fs::create_dir_all(&dir)
            .map_err(|err| format!("Could not create {}: {err}", dir.display()))?;
    }
    Ok(())
}

pub fn config_exists() -> bool {
    config_file().exists()
}

/// True when both `TOKAMAK_API_KEY` and `TOKAMAK_BASE_URL` are set and
/// non-empty: the pair `load_tokamak_config` accepts in place of the saved file.
pub fn env_credentials_active() -> bool {
    env_trimmed("TOKAMAK_API_KEY").is_some() && env_trimmed("TOKAMAK_BASE_URL").is_some()
}

fn env_trimmed(name: &str) -> Option<String> {
    std::env::var(name)
        .ok()
        .map(|value| value.trim().to_string())
        .filter(|value| !value.is_empty())
}

pub fn now_iso() -> String {
    chrono::Utc::now()
        .format("%Y-%m-%dT%H:%M:%S%.3fZ")
        .to_string()
}

/// Load the effective config. Sandbox / CI path: when both TOKAMAK_API_KEY and
/// TOKAMAK_BASE_URL are present, skip the config file entirely (for
/// sandboxes and CI that cannot run `tokamak auth`). Either env var individually overrides the corresponding file field.
pub fn load_tokamak_config() -> Result<TokamakConfig, String> {
    let env_key = env_trimmed("TOKAMAK_API_KEY");
    let env_base = env_trimmed("TOKAMAK_BASE_URL");
    if let (Some(key), Some(base)) = (&env_key, &env_base) {
        return Ok(TokamakConfig {
            config_version: Some(CURRENT_CONFIG_VERSION),
            api_endpoint: base.clone(),
            api_key: key.clone(),
            default_model: env_trimmed("TOKAMAK_DEFAULT_MODEL").unwrap_or_default(),
            email: env_trimmed("TOKAMAK_USER_EMAIL").unwrap_or_default(),
            logging_enabled: false,
            created_at: now_iso(),
            ..Default::default()
        });
    }

    let path = config_file();
    if !path.exists() {
        return Err("Not authenticated. Run 'tokamak auth' first.".to_string());
    }
    let began = std::time::Instant::now();
    let raw = std::fs::read_to_string(&path)
        .map_err(|err| format!("Could not read {}: {err}", path.display()))?;
    crate::launch::timing::record("config file read", began);
    let mut config: TokamakConfig = serde_json::from_str(&raw)
        .map_err(|_| "Invalid configuration. Run 'tokamak auth' to re-authenticate.".to_string())?;
    // Saved identity belongs to the saved credential/endpoint pair. A partial
    // override must resolve identity again before configuring client telemetry.
    if env_key.as_ref().is_some_and(|key| key != &config.api_key)
        || env_base
            .as_ref()
            .is_some_and(|base| base != &config.api_endpoint)
    {
        config.user_id = None;
    }
    if let Some(key) = env_key {
        config.api_key = key;
    }
    if let Some(base) = env_base {
        config.api_endpoint = base;
    }
    if config.api_endpoint.is_empty() || config.api_key.is_empty() {
        return Err("Invalid configuration. Run 'tokamak auth' to re-authenticate.".to_string());
    }
    Ok(config)
}

/// Load exactly what ~/.tokamak/config.json holds — no env shortcut and no env
/// overrides. For code that mutates the saved file (logout): writing back an
/// env-synthesized config would destroy the user's real saved credentials.
pub fn load_saved_tokamak_config() -> Result<TokamakConfig, String> {
    load_saved_tokamak_config_for_band(crate::band::current())
}

pub fn load_saved_tokamak_config_for_band(
    band: crate::band::Band,
) -> Result<TokamakConfig, String> {
    let path = home_dir().join(band.config_dir_name()).join("config.json");
    if !path.exists() {
        return Err("Not authenticated. Run 'tokamak auth' first.".to_string());
    }
    let began = std::time::Instant::now();
    let raw = std::fs::read_to_string(&path)
        .map_err(|err| format!("Could not read {}: {err}", path.display()))?;
    crate::launch::timing::record("config file read (saved)", began);
    serde_json::from_str(&raw)
        .map_err(|_| "Invalid configuration. Run 'tokamak auth' to re-authenticate.".to_string())
}

/// Persist the config. Errors are returned rather than swallowed: this file
/// holds the API key, so a silent no-op on a full disk or a permission problem
/// would let `auth` report a successful login (and `logout` a successful
/// sign-out) that never reached disk.
pub fn save_tokamak_config(config: &TokamakConfig) -> Result<(), String> {
    ensure_config_dir()?;
    let json = serde_json::to_string_pretty(config).expect("config serializes");
    let path = config_file();
    write_private_file(&path, json.as_bytes())
        .map_err(|err| format!("Could not write {}: {err}", path.display()))
}

/// Write via a private temp file and rename into place, so an ENOSPC or a kill
/// mid-write leaves the previous credentials intact instead of a truncated
/// file with the old key gone and the new one absent.
fn write_private_file(path: &std::path::Path, contents: &[u8]) -> std::io::Result<()> {
    use std::io::Write;
    let parent = path
        .parent()
        .ok_or_else(|| std::io::Error::other("config has no parent directory"))?;
    let mut temporary = tempfile::NamedTempFile::new_in(parent)?;
    temporary.write_all(contents)?;
    temporary.as_file().sync_all()?;
    temporary.persist(path).map_err(|e| e.error)?;
    if let Ok(dir) = std::fs::File::open(parent) {
        let _ = dir.sync_all();
    }
    Ok(())
}

pub struct SaveFullConfigParams {
    pub api_endpoint: String,
    pub api_key: String,
    pub key_id: Option<String>,
    pub key_expires_at: Option<String>,
    pub user_id: Option<String>,
    pub model: String,
    pub email: String,
}

#[cfg(test)]
pub fn save_full_config(params: SaveFullConfigParams) -> Result<TokamakConfig, String> {
    let config = build_full_config(params);
    save_tokamak_config(&config)?;
    Ok(config)
}

pub fn build_full_config(params: SaveFullConfigParams) -> TokamakConfig {
    TokamakConfig {
        config_version: Some(CURRENT_CONFIG_VERSION),
        api_endpoint: params.api_endpoint,
        api_key: params.api_key,
        key_id: params.key_id,
        key_expires_at: params.key_expires_at,
        user_id: params.user_id,
        default_model: params.model.clone(),
        opus_model: Some(params.model.clone()),
        sonnet_model: Some(params.model.clone()),
        haiku_model: Some(params.model.clone()),
        claude_subagent_model: Some(params.model),
        claude_timeout_ms: Some(3_000_000),
        claude_disable_nonessential_traffic: Some(false),
        claude_disable_experimental_betas: Some(false),
        // The 1h/long cache opt-ins stay absent (off) on a fresh config.
        claude_prompt_cache_1h: None,
        omp_cache_retention_long: None,
        auto_compact_pct: Some(80),
        model_metadata: None,
        default_tags: Vec::new(),
        email: params.email,
        logging_enabled: true,
        created_at: now_iso(),
        extra: Map::new(),
    }
}

pub fn migrate_config() -> MigrationResult {
    if !config_exists() {
        return MigrationResult {
            migrated: false,
            changes: Vec::new(),
        };
    }

    // Migrate the SAVED file, never the env-aware view: with the
    // TOKAMAK_API_KEY/TOKAMAK_BASE_URL bypass active, the env-aware loader
    // returns a synthetic config and saving it back would destroy the real
    // credentials on disk. (The TS loaded env-aware here — a latent clobber
    // this port deliberately does not preserve.)
    let Ok(config) = load_saved_tokamak_config() else {
        return MigrationResult {
            migrated: false,
            changes: Vec::new(),
        };
    };

    let mut changes: Vec<String> = Vec::new();
    let mut updated = config.clone();

    for (old_url, new_url) in DEPRECATED_ENDPOINTS {
        if matches_deprecated_endpoint(&config.api_endpoint, old_url) {
            updated.api_endpoint = new_url.to_string();
            changes.push(format!("api_endpoint: {old_url} -> {new_url}"));
            break;
        }
    }

    match config.config_version {
        None => {
            updated.config_version = Some(CURRENT_CONFIG_VERSION);
            changes.push(format!("config_version: added (v{CURRENT_CONFIG_VERSION})"));
        }
        Some(version) if version < CURRENT_CONFIG_VERSION => {
            updated.config_version = Some(CURRENT_CONFIG_VERSION);
            changes.push(format!(
                "config_version: {version} -> {CURRENT_CONFIG_VERSION}"
            ));
        }
        Some(_) => {}
    }

    if updated.claude_subagent_model.is_none() {
        if let Some(sonnet) = updated
            .sonnet_model
            .clone()
            .filter(|value| !value.is_empty())
        {
            updated.claude_subagent_model = Some(sonnet);
            changes.push("claude_subagent_model: added (mirrors sonnet_model)".to_string());
        }
    }

    if updated.claude_timeout_ms.is_none() {
        updated.claude_timeout_ms = Some(3_000_000);
        changes.push("claude_timeout_ms: added (3000000)".to_string());
    }

    if updated.claude_disable_nonessential_traffic.is_none() {
        updated.claude_disable_nonessential_traffic = Some(false);
        changes.push("claude_disable_nonessential_traffic: added (false)".to_string());
    }

    if updated.claude_disable_experimental_betas.is_none() {
        updated.claude_disable_experimental_betas = Some(false);
        changes.push("claude_disable_experimental_betas: added (false)".to_string());
    }

    if updated.auto_compact_pct.is_none() {
        updated.auto_compact_pct = Some(80);
        changes.push("auto_compact_pct: added (80)".to_string());
    }

    if !changes.is_empty() {
        if let Err(err) = save_tokamak_config(&updated) {
            // Migration is best-effort — the caller carries on with the
            // in-memory config — but never claim a rewrite that did not land.
            crate::ui::logger::log_warning(&format!("Could not persist config migration: {err}"));
            return MigrationResult {
                migrated: false,
                changes: Vec::new(),
            };
        }
        return MigrationResult {
            migrated: true,
            changes,
        };
    }

    MigrationResult {
        migrated: false,
        changes: Vec::new(),
    }
}

/// Merge target for a background write: the saved file, when there is one.
///
/// Code that updates a *field* (caching a user id, persisting refreshed
/// credentials) must never write back the config it happens to be holding —
/// with the TOKAMAK_API_KEY/TOKAMAK_BASE_URL bypass active that config is
/// env-synthesized, so saving it would replace the real credentials and drop
/// the saved model preferences and metadata. `None` means there is nothing on
/// disk to merge into, and the caller should skip persisting rather than
/// create a config the user never had.
pub fn saved_config_for_update() -> Option<TokamakConfig> {
    load_saved_tokamak_config().ok()
}

/// Human warning when the saved API key is expired or expiring within a week.
/// Returns None when no expiry is recorded (pre-v5 configs) or the key has
/// plenty of runway.
pub fn api_key_expiry_warning(
    config: &TokamakConfig,
    now: chrono::DateTime<chrono::Utc>,
) -> Option<String> {
    let expires_at = config.key_expires_at.as_deref()?;
    let expires = crate::fmt::parse_iso_date(expires_at)?;
    let ms_left = (expires - now).num_milliseconds();
    if ms_left <= 0 {
        return Some(
            "Your Tokamak API key has expired — run `tokamak auth` to sign in again.".to_string(),
        );
    }
    let days = (ms_left as f64 / 86_400_000.0).ceil() as i64;
    if days <= 7 {
        return Some(format!(
            "Your Tokamak API key expires in {days} day{} — run `tokamak auth` to renew it.",
            if days == 1 { "" } else { "s" }
        ));
    }
    None
}

#[cfg(test)]
pub mod tests {
    use super::*;
    use std::sync::{Mutex, MutexGuard};

    // Env vars and $HOME are process-global; serialize every test that
    // touches them.
    pub static ENV_LOCK: Mutex<()> = Mutex::new(());

    #[allow(dead_code)] // dir must live for the guard's lifetime
    pub struct HomeGuard {
        _lock: MutexGuard<'static, ()>,
        old_home: Option<std::ffi::OsString>,
        old_userprofile: Option<std::ffi::OsString>,
        pub dir: tempfile::TempDir,
    }

    /// Point every home-dir lookup at a fresh temp dir. Both HOME and
    /// USERPROFILE are overridden: `platform::home_dir()` prefers USERPROFILE
    /// on Windows, and overriding HOME alone let these tests write their
    /// fixtures straight into the developer's real ~/.tokamak/config.json.
    pub fn isolated_home() -> HomeGuard {
        let lock = ENV_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let dir = tempfile::tempdir().unwrap();
        let old_home = std::env::var_os("HOME");
        let old_userprofile = std::env::var_os("USERPROFILE");
        std::env::set_var("HOME", dir.path());
        std::env::set_var("USERPROFILE", dir.path());
        assert_eq!(crate::platform::home_dir(), dir.path());
        for var in [
            "TOKAMAK_API_KEY",
            "TOKAMAK_BASE_URL",
            "TOKAMAK_DEFAULT_MODEL",
            "TOKAMAK_USER_EMAIL",
        ] {
            std::env::remove_var(var);
        }
        HomeGuard {
            _lock: lock,
            old_home,
            old_userprofile,
            dir,
        }
    }

    impl Drop for HomeGuard {
        fn drop(&mut self) {
            match &self.old_home {
                Some(home) => std::env::set_var("HOME", home),
                None => std::env::remove_var("HOME"),
            }
            match &self.old_userprofile {
                Some(profile) => std::env::set_var("USERPROFILE", profile),
                None => std::env::remove_var("USERPROFILE"),
            }
        }
    }

    fn write_config(json: &str) {
        ensure_config_dir().unwrap();
        std::fs::write(config_file(), json).unwrap();
    }

    #[test]
    fn env_bypass_skips_the_config_file_when_both_vars_are_set() {
        let _home = isolated_home();
        std::env::set_var("TOKAMAK_API_KEY", "sk_env");
        std::env::set_var("TOKAMAK_BASE_URL", "https://api.example.com");
        let config = load_tokamak_config().unwrap();
        assert_eq!(config.api_key, "sk_env");
        assert_eq!(config.api_endpoint, "https://api.example.com");
        assert_eq!(config.config_version, Some(CURRENT_CONFIG_VERSION));
        assert!(!config.logging_enabled);
        std::env::remove_var("TOKAMAK_API_KEY");
        std::env::remove_var("TOKAMAK_BASE_URL");
    }

    #[test]
    fn env_credentials_are_active_only_when_both_vars_are_set() {
        let _home = isolated_home();
        assert!(!env_credentials_active());
        std::env::set_var("TOKAMAK_API_KEY", "sk_env");
        assert!(!env_credentials_active());
        std::env::set_var("TOKAMAK_BASE_URL", "  ");
        assert!(!env_credentials_active());
        std::env::set_var("TOKAMAK_BASE_URL", "http://localhost:48080");
        assert!(env_credentials_active());
        std::env::remove_var("TOKAMAK_API_KEY");
        std::env::remove_var("TOKAMAK_BASE_URL");
    }

    #[test]
    fn individual_env_vars_override_file_fields() {
        let _home = isolated_home();
        write_config(
            r#"{"api_endpoint":"https://api-dev.example.com","api_key":"sk_file","user_id":"123","default_model":"m","email":"a@b.c","logging_enabled":true,"created_at":"2026-01-01T00:00:00.000Z"}"#,
        );
        std::env::set_var("TOKAMAK_API_KEY", "sk_env_only");
        let config = load_tokamak_config().unwrap();
        assert_eq!(config.api_key, "sk_env_only");
        assert_eq!(config.user_id, None);
        assert_eq!(config.api_endpoint, "https://api-dev.example.com");
        std::env::remove_var("TOKAMAK_API_KEY");

        std::env::set_var("TOKAMAK_BASE_URL", "https://override.example.test");
        let config = load_tokamak_config().unwrap();
        assert_eq!(config.user_id, None);
        assert_eq!(config.api_key, "sk_file");
        std::env::remove_var("TOKAMAK_BASE_URL");
        assert_eq!(
            load_tokamak_config().unwrap().user_id.as_deref(),
            Some("123")
        );

        // load_saved skips env handling entirely.
        std::env::set_var("TOKAMAK_API_KEY", "sk_env_only");
        let saved = load_saved_tokamak_config().unwrap();
        assert_eq!(saved.api_key, "sk_file");
        std::env::remove_var("TOKAMAK_API_KEY");
    }

    #[test]
    fn missing_config_errors_with_the_auth_hint() {
        let _home = isolated_home();
        let err = load_tokamak_config().unwrap_err();
        assert!(err.contains("Not authenticated"));
    }

    #[test]
    fn migration_rewrites_deprecated_endpoints_and_backfills_v5_defaults() {
        let _home = isolated_home();
        write_config(
            r#"{"api_endpoint":"https://dev.example.com","api_key":"sk","default_model":"m","sonnet_model":"sonnet-x","email":"a@b.c","logging_enabled":true,"created_at":"2026-01-01T00:00:00.000Z"}"#,
        );
        let result = migrate_config();
        assert!(result.migrated);
        assert!(result.changes.contains(
            &"api_endpoint: https://dev.example.com -> https://api-dev.example.com".to_string()
        ));
        assert!(result
            .changes
            .contains(&"config_version: added (v5)".to_string()));
        assert!(result
            .changes
            .contains(&"claude_subagent_model: added (mirrors sonnet_model)".to_string()));
        assert!(result
            .changes
            .contains(&"claude_timeout_ms: added (3000000)".to_string()));
        assert!(result
            .changes
            .contains(&"claude_disable_nonessential_traffic: added (false)".to_string()));
        assert!(result
            .changes
            .contains(&"claude_disable_experimental_betas: added (false)".to_string()));
        assert!(result
            .changes
            .contains(&"auto_compact_pct: added (80)".to_string()));

        let migrated = load_saved_tokamak_config().unwrap();
        assert_eq!(migrated.api_endpoint, "https://api-dev.example.com");
        assert_eq!(migrated.config_version, Some(5));
        assert_eq!(migrated.claude_subagent_model.as_deref(), Some("sonnet-x"));
        assert_eq!(migrated.claude_timeout_ms, Some(3_000_000));
        assert_eq!(migrated.auto_compact_pct, Some(80));

        // A second run is a no-op.
        let second = migrate_config();
        assert!(!second.migrated);
        assert!(second.changes.is_empty());
    }

    #[test]
    fn migration_operates_on_the_saved_file_even_under_the_env_bypass() {
        let _home = isolated_home();
        write_config(
            r#"{"api_endpoint":"https://dev.example.com","api_key":"sk_saved","default_model":"m","email":"a@b.c","logging_enabled":true,"created_at":"2026-01-01T00:00:00.000Z"}"#,
        );
        std::env::set_var("TOKAMAK_API_KEY", "sk_env");
        std::env::set_var("TOKAMAK_BASE_URL", "https://api.example.com");
        let result = migrate_config();
        std::env::remove_var("TOKAMAK_API_KEY");
        std::env::remove_var("TOKAMAK_BASE_URL");
        assert!(result.migrated);
        let migrated = load_saved_tokamak_config().unwrap();
        // The saved credentials and endpoint migration are intact — nothing
        // env-synthesized leaked to disk.
        assert_eq!(migrated.api_key, "sk_saved");
        assert_eq!(migrated.api_endpoint, "https://api-dev.example.com");
    }

    #[test]
    fn migration_self_heals_a_leaked_web_url_but_never_a_correct_endpoint() {
        let _home = isolated_home();
        write_config(
            r#"{"config_version":5,"api_endpoint":"https://dev.example.com","api_key":"sk","default_model":"m","claude_subagent_model":"m","claude_timeout_ms":3000000,"claude_disable_nonessential_traffic":true,"claude_disable_experimental_betas":true,"auto_compact_pct":80,"email":"a@b.c","logging_enabled":true,"created_at":"2026-01-01T00:00:00.000Z"}"#,
        );
        let result = migrate_config();
        assert!(result.migrated);
        assert_eq!(
            result.changes,
            vec![
                "api_endpoint: https://dev.example.com -> https://api-dev.example.com".to_string()
            ]
        );

        // Correct endpoint untouched.
        let noop = migrate_config();
        assert!(!noop.migrated);
    }

    #[test]
    fn unknown_keys_survive_a_load_save_cycle() {
        let _home = isolated_home();
        write_config(
            r#"{"config_version":5,"api_endpoint":"https://api-dev.example.com","api_key":"sk","default_model":"m","claude_subagent_model":"m","claude_timeout_ms":1,"claude_disable_nonessential_traffic":true,"claude_disable_experimental_betas":true,"auto_compact_pct":80,"email":"a@b.c","logging_enabled":true,"created_at":"2026-01-01T00:00:00.000Z","future_field":{"nested":true}}"#,
        );
        let config = load_saved_tokamak_config().unwrap();
        save_tokamak_config(&config).unwrap();
        let raw = std::fs::read_to_string(config_file()).unwrap();
        let value: Value = serde_json::from_str(&raw).unwrap();
        assert_eq!(value["future_field"]["nested"], Value::Bool(true));
    }

    #[test]
    fn update_target_is_the_saved_file_even_under_the_env_bypass() {
        let _home = isolated_home();
        write_config(
            r#"{"config_version":5,"api_endpoint":"https://api-dev.example.com","api_key":"sk_saved","key_id":"key_real","default_model":"saved/model","email":"real@example.com","logging_enabled":true,"created_at":"2026-01-01T00:00:00.000Z"}"#,
        );
        std::env::set_var("TOKAMAK_API_KEY", "sk_env");
        std::env::set_var("TOKAMAK_BASE_URL", "https://api.example.com");

        // The env-aware view is synthetic — no key_id, no model preferences.
        let env_view = load_tokamak_config().unwrap();
        assert_eq!(env_view.api_key, "sk_env");
        assert!(env_view.key_id.is_none());

        // A field update must merge into the real saved config instead.
        let target = saved_config_for_update().unwrap();
        std::env::remove_var("TOKAMAK_API_KEY");
        std::env::remove_var("TOKAMAK_BASE_URL");
        assert_eq!(target.api_key, "sk_saved");
        assert_eq!(target.key_id.as_deref(), Some("key_real"));
        assert_eq!(target.default_model, "saved/model");
        assert_eq!(target.email, "real@example.com");
    }

    #[test]
    fn no_saved_file_means_nothing_to_merge_into() {
        let _home = isolated_home();
        std::env::set_var("TOKAMAK_API_KEY", "sk_env");
        std::env::set_var("TOKAMAK_BASE_URL", "https://api.example.com");
        let target = saved_config_for_update();
        std::env::remove_var("TOKAMAK_API_KEY");
        std::env::remove_var("TOKAMAK_BASE_URL");
        // Pure env run: skip persisting rather than materialise a config file.
        assert!(target.is_none());
    }

    #[test]
    fn save_surfaces_write_failures_instead_of_dropping_them() {
        let _home = isolated_home();
        ensure_config_dir().unwrap();
        // A directory where config.json belongs makes the write fail. The save
        // path must report that rather than let `auth` claim a login that
        // never reached disk. (A directory — not a read-only parent — so the
        // test still fails the write when the suite runs as root.)
        std::fs::create_dir_all(config_file()).unwrap();

        let config = TokamakConfig {
            api_endpoint: "https://api-dev.example.com".to_string(),
            api_key: "sk".to_string(),
            default_model: "m".to_string(),
            email: "a@b.c".to_string(),
            created_at: now_iso(),
            ..Default::default()
        };
        let err = save_tokamak_config(&config).unwrap_err();
        assert!(err.contains("Could not write"), "unexpected error: {err}");

        assert!(save_full_config(SaveFullConfigParams {
            api_endpoint: "https://api-dev.example.com".to_string(),
            api_key: "sk".to_string(),
            key_id: None,
            key_expires_at: None,
            user_id: None,
            model: "m".to_string(),
            email: "a@b.c".to_string(),
        })
        .is_err());
    }

    #[test]
    fn default_tags_round_trip_and_stay_out_of_the_file_when_empty() {
        let empty = serde_json::to_value(TokamakConfig::default()).unwrap();
        assert!(empty.get("default_tags").is_none());
        let tagged: TokamakConfig =
            serde_json::from_str(r#"{"api_endpoint":"e","api_key":"k","default_tags":["exp-42"]}"#)
                .unwrap();
        assert_eq!(tagged.default_tags, vec!["exp-42".to_string()]);
        // A declared field, not swallowed by the forward-compat `extra` map.
        assert!(tagged.extra.is_empty());
        assert_eq!(
            serde_json::to_value(&tagged).unwrap()["default_tags"],
            serde_json::json!(["exp-42"])
        );
    }

    #[cfg(unix)]
    #[test]
    fn config_file_is_written_with_mode_0600() {
        use std::os::unix::fs::PermissionsExt;
        let _home = isolated_home();
        save_full_config(SaveFullConfigParams {
            api_endpoint: "https://api-dev.example.com".to_string(),
            api_key: "sk".to_string(),
            key_id: None,
            key_expires_at: None,
            user_id: None,
            model: "m".to_string(),
            email: "a@b.c".to_string(),
        })
        .unwrap();
        let mode = std::fs::metadata(config_file())
            .unwrap()
            .permissions()
            .mode();
        assert_eq!(mode & 0o777, 0o600);
    }

    /// A write that was killed mid-flight leaves config.json.tmp behind.
    /// `OpenOptions::mode` is the *creation* mode, so reopening that leftover
    /// keeps whatever bits it had, and the rename would carry them onto the
    /// live config — which holds the plaintext API key.
    #[cfg(unix)]
    #[test]
    fn a_leftover_temp_file_cannot_loosen_the_config_mode() {
        use std::os::unix::fs::PermissionsExt;
        let _home = isolated_home();
        ensure_config_dir().unwrap();

        // Simulate the orphan, world-readable.
        let tmp = config_file().with_extension("json.tmp");
        std::fs::write(&tmp, b"{}").unwrap();
        std::fs::set_permissions(&tmp, std::fs::Permissions::from_mode(0o644)).unwrap();
        assert_eq!(
            std::fs::metadata(&tmp).unwrap().permissions().mode() & 0o777,
            0o644
        );

        save_full_config(SaveFullConfigParams {
            api_endpoint: "https://api-dev.example.com".to_string(),
            api_key: "sk".to_string(),
            key_id: None,
            key_expires_at: None,
            user_id: None,
            model: "m".to_string(),
            email: "a@b.c".to_string(),
        })
        .unwrap();

        let mode = std::fs::metadata(config_file())
            .unwrap()
            .permissions()
            .mode();
        assert_eq!(
            mode & 0o777,
            0o600,
            "the live config must be 0600 even when it came from a reused temp file"
        );
    }

    /// The TS original matched with a bare startsWith, so a custom endpoint
    /// that merely began with a deprecated host was rewritten out from under
    /// the user — contradicting this module's own claim that "a correct
    /// endpoint is never rewritten".
    #[test]
    fn only_the_deprecated_host_itself_is_rewritten() {
        // The deprecated hosts, and anything genuinely below them.
        assert!(matches_deprecated_endpoint(
            "https://dev.example.com",
            "https://dev.example.com"
        ));
        assert!(matches_deprecated_endpoint(
            "https://dev.example.com/v1",
            "https://dev.example.com"
        ));
        assert!(matches_deprecated_endpoint(
            "https://dev.example.com:8080",
            "https://dev.example.com"
        ));
        assert!(matches_deprecated_endpoint(
            "https://dev.example.com?x=1",
            "https://dev.example.com"
        ));

        // Different hosts that share the leading characters.
        assert!(!matches_deprecated_endpoint(
            "https://dev.example.com.evil.example",
            "https://dev.example.com"
        ));
        assert!(!matches_deprecated_endpoint(
            "https://api-dev.example.com",
            "https://dev.example.com"
        ));

        // And end to end through the migration: a lookalike host survives.
        let _home = isolated_home();
        write_config(
            r#"{"config_version":5,"api_endpoint":"https://dev.example.com.evil.example","api_key":"sk","default_model":"m","claude_subagent_model":"m","claude_timeout_ms":3000000,"claude_disable_nonessential_traffic":true,"claude_disable_experimental_betas":true,"auto_compact_pct":80,"email":"a@b.c","logging_enabled":true,"created_at":"2026-01-01T00:00:00.000Z"}"#,
        );
        let result = migrate_config();
        assert!(
            !result.migrated,
            "a host that only looks like dev.example.com must be left alone, got {:?}",
            result.changes
        );
        assert_eq!(
            load_saved_tokamak_config().unwrap().api_endpoint,
            "https://dev.example.com.evil.example"
        );

        // While the real deprecated host is still healed.
        write_config(
            r#"{"config_version":5,"api_endpoint":"https://dev.example.com","api_key":"sk","default_model":"m","claude_subagent_model":"m","claude_timeout_ms":3000000,"claude_disable_nonessential_traffic":true,"claude_disable_experimental_betas":true,"auto_compact_pct":80,"email":"a@b.c","logging_enabled":true,"created_at":"2026-01-01T00:00:00.000Z"}"#,
        );
        let result = migrate_config();
        assert!(result.migrated);
        assert_eq!(
            load_saved_tokamak_config().unwrap().api_endpoint,
            "https://api-dev.example.com"
        );
    }

    #[test]
    fn expiry_warning_matches_the_ts_thresholds() {
        let base = TokamakConfig {
            api_endpoint: "https://api-dev.example.com".to_string(),
            api_key: "sk_live_x".to_string(),
            default_model: "m".to_string(),
            email: "dev@tokamak.local".to_string(),
            created_at: "2026-01-01T00:00:00Z".to_string(),
            ..Default::default()
        };
        let now = crate::fmt::parse_iso_date("2026-08-20T00:00:00Z").unwrap();

        assert!(api_key_expiry_warning(&base, now).is_none());
        let mut plenty = base.clone();
        plenty.key_expires_at = Some("2026-12-01T00:00:00Z".to_string());
        assert!(api_key_expiry_warning(&plenty, now).is_none());
        let mut invalid = base.clone();
        invalid.key_expires_at = Some("not-a-date".to_string());
        assert!(api_key_expiry_warning(&invalid, now).is_none());

        let mut four_days = base.clone();
        four_days.key_expires_at = Some("2026-08-23T12:00:00Z".to_string());
        assert!(api_key_expiry_warning(&four_days, now)
            .unwrap()
            .contains("expires in 4 days"));
        let mut one_day = base.clone();
        one_day.key_expires_at = Some("2026-08-20T06:00:00Z".to_string());
        assert!(api_key_expiry_warning(&one_day, now)
            .unwrap()
            .contains("expires in 1 day"));
        let mut expired = base;
        expired.key_expires_at = Some("2026-08-19T00:00:00Z".to_string());
        assert!(api_key_expiry_warning(&expired, now)
            .unwrap()
            .contains("has expired"));
    }
}
