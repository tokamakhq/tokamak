use super::config_files;
use super::config_files::ConfigError;
use super::telemetry;
use crate::config::TokamakConfig;
use serde_json::{json, Value};
use std::path::{Path, PathBuf};

// Claude Desktop validates appliedId as a UUID before opening a profile
// (`/^[a-f0-9-]{36}$/`, unchanged from 1.46388.4 through 2.19675.0). Keep the
// human-readable name separate from its on-disk identifier.
const PROFILE_ID: &str = "8b92564c-7eaf-41ab-a34c-68e6b6f412d0";
const LEGACY_PROFILE_ID: &str = "tokamak";
// The only key Tokamak sets in Claude's own preference files. Claude 2.x
// enters third-party mode because the applied profile sets
// `inferenceProvider`, and reads `deploymentMode` only from
// `Claude-3p/claude_desktop_config.json`, where only "1p" changes anything.
const MANAGED_DEPLOYMENT_MODE: &str = "3p";
// The value Claude itself writes when the user switches back to Claude.ai.
const FIRST_PARTY_MODE: &str = "1p";
/// The `X-Client-Name` this launcher sends. It predates the command's rename
/// to `claude-desktop`; the server's client identity, OTLP adapters and
/// Insights key on this value, so it stays as is.
pub const CLIENT_NAME: &str = "claude-cowork";
/// The `desktopHome` that enables chat, file analysis and Cowork.
const DESKTOP_HOME: &str = "standard";
/// Claude Desktop (4.x and later) replaces plaintext secrets in config
/// library profiles with a DPAPI/Keychain-sealed value on every start, so the
/// profile on disk stops matching the text Tokamak wrote within seconds.
const SEALED_PREFIX: &str = "__sealed__:v1:";

/// How closely `configure` inspects the files it is about to manage.
#[derive(Clone, Copy, PartialEq)]
enum Preflight {
    /// Refuse to write when a managed document drifted, so the caller can ask
    /// the user before anything is overwritten.
    Strict,
    /// The files were just rebuilt from their baseline; adopt what is on disk.
    Reconcile,
}

pub fn data_roots() -> Result<(PathBuf, PathBuf), String> {
    let base = if let Some(path) = std::env::var_os("TOKAMAK_CLAUDE_DESKTOP_DATA") {
        PathBuf::from(path)
    } else {
        match std::env::consts::OS {
            "macos" => crate::platform::home_dir().join("Library/Application Support"),
            "windows" => std::env::var_os("LOCALAPPDATA")
                .map(PathBuf::from)
                .unwrap_or_else(|| crate::platform::home_dir().join("AppData/Local")),
            _ => return Err("Claude Desktop launch currently supports macOS and Windows".into()),
        }
    };
    if !base.is_absolute() {
        return Err("Claude Desktop data directory must be an absolute path".into());
    }
    Ok((base.join("Claude"), base.join("Claude-3p")))
}

/// Build the Tokamak Cowork profile. `prompt_capture` is the organization's
/// Insights prompt-summaries decision the caller fetched from the server: ON asks
/// Cowork to include user prompts in its OTLP content capture, OFF exports no
/// content at all. Tool details and assistant responses are never captured.
pub fn profile(
    mut data: Value,
    config: &TokamakConfig,
    prompt_capture: bool,
) -> Result<Value, String> {
    if !data.is_object() {
        return Err("Cowork profile must be an object".into());
    }
    data["inferenceProvider"] = json!("gateway");
    data["inferenceGatewayBaseUrl"] =
        json!(super::agents::normalize_api_endpoint(&config.api_endpoint));
    data["inferenceGatewayApiKey"] = json!(config.api_key);
    data["inferenceGatewayAuthScheme"] = json!("bearer");
    data["inferenceCredentialKind"] = json!("static");
    data["deploymentDisplayName"] = json!("Tokamak");
    // An explicit list overrides discovery even when discovery is enabled.
    // Let the gateway catalog own model IDs and context capabilities.
    data.as_object_mut().unwrap().remove("inferenceModels");
    data.as_object_mut().unwrap().remove("modelPrefer1mContext");
    data["modelDiscoveryEnabled"] = json!(true);
    // `desktopHome` replaces `chatTabEnabled` (deprecated in 5.x, no longer
    // accepted from 2026-12-17); "standard" turns on chat, file analysis and
    // Cowork. Earlier launchers wrote `chatTabEnabled: true`, which is that
    // default, so it goes. A user's `chatTabEnabled: false` is kept as their
    // choice and no `desktopHome` is added to contradict it.
    let object = data.as_object_mut().unwrap();
    if object.get("chatTabEnabled") == Some(&json!(true)) {
        object.remove("chatTabEnabled");
    }
    if !object.contains_key("chatTabEnabled") {
        object.entry("desktopHome").or_insert(json!(DESKTOP_HOME));
    }
    // Every other credential source the profile can name. The 2.x additions
    // (helper args/Windows variant from 2.110/2.2553, IdP OIDC from 2.7032)
    // are ignored under the static kind, but would come back into play if a
    // user later changed it, carrying a stale helper or identity provider.
    for key in [
        "inferenceCredentialHelper",
        "inferenceCredentialHelperArgs",
        "inferenceCredentialHelperWindows",
        "inferenceCredentialHelperTtlSec",
        "inferenceCredentialHelperTimeoutSec",
        "inferenceCredentialHelperSilentRefreshEnabled",
        "inferenceGatewayOidc",
        "inferenceGatewayOidcAuthFlow",
        "inferenceIdpOidc",
        "inferenceIdpAuthFlow",
    ] {
        data.as_object_mut().unwrap().remove(key);
    }
    let headers = data
        .get("inferenceCustomHeaders")
        .or_else(|| data.get("inferenceGatewayHeaders"))
        .cloned();
    data.as_object_mut()
        .unwrap()
        .remove("inferenceGatewayHeaders");
    if let Some(headers) = headers {
        let mut headers = headers
            .as_object()
            .ok_or("Cowork inference headers must be an object")?
            .clone();
        headers.retain(|key, _| {
            ![
                "authorization",
                "proxy-authorization",
                "x-api-key",
                "api-key",
                "x-auth-token",
                "x-access-token",
                "cookie",
            ]
            .contains(&key.to_ascii_lowercase().as_str())
        });
        data["inferenceCustomHeaders"] = json!(headers);
    }
    config_files::set_client_header(&mut data, "inferenceCustomHeaders", CLIENT_NAME)?;
    for key in ["otlpHeadersHelper", "otlpHeaders"] {
        data.as_object_mut().unwrap().remove(key);
    }
    // Cowork logs and metrics are what Insights folds; its spans carry nothing
    // Insights reads, so trace export stays off in both branches.
    data["otlpTracesEnabled"] = json!(false);
    if let Some(id) = config.user_id.as_deref().filter(|id| !id.trim().is_empty()) {
        data["otlpEndpoint"] = json!(format!(
            "{}/v1/telemetry/users/{}",
            super::agents::normalize_api_endpoint(&config.api_endpoint),
            crate::claude::runtime::encode_uri_component(id)
        ));
        data["otlpProtocol"] = json!("http/protobuf");
        data["otlpHeaders"] = json!({});
        telemetry::set_json_headers(data["otlpHeaders"].as_object_mut().unwrap(), CLIENT_NAME);
        data["otlpAuthMode"] = json!("inference-credential");
        data["otlpContentCapture"] = if prompt_capture {
            json!(["userPrompts"])
        } else {
            json!([])
        };
        set_tags_resource_attribute(&mut data)?;
    } else {
        data["otlpEndpoint"] = json!("");
        data["otlpAuthMode"] = json!("none");
        data["otlpContentCapture"] = json!([]);
    }
    Ok(data)
}

/// Claude Desktop drops an OTLP header whose value contains a comma ("value
/// contains a comma; omitted from CLI exporter env", 2.9939–2.19675), so a
/// multi-tag `X-Tokamak-Tag` never reaches Cowork's telemetry. The tags also
/// ride as the `tokamak.tags=a;b` resource attribute, which the server reads
/// the same way. Other resource attributes the user set are kept.
fn set_tags_resource_attribute(data: &mut Value) -> Result<(), String> {
    let attributes = data
        .as_object_mut()
        .ok_or("Cowork profile must be an object")?
        .entry("otlpResourceAttributes")
        .or_insert_with(|| json!({}));
    let attributes = attributes
        .as_object_mut()
        .ok_or("Cowork otlpResourceAttributes must be an object")?;
    let tags = telemetry::attribution().tags;
    if tags.is_empty() {
        attributes.remove(telemetry::TAGS_RESOURCE_ATTRIBUTE);
    } else {
        attributes.insert(
            telemetry::TAGS_RESOURCE_ATTRIBUTE.into(),
            json!(tags.join(";")),
        );
    }
    if attributes.is_empty() {
        data.as_object_mut()
            .unwrap()
            .remove("otlpResourceAttributes");
    }
    Ok(())
}

fn files(normal: &Path, third_party: &Path) -> Vec<PathBuf> {
    files_for_profile(normal, third_party, PROFILE_ID)
}

/// The journal records all four files. The last one,
/// `<data root>/Claude/claude_desktop_config.json`, is what Claude 1.x read for
/// `deploymentMode`; 2.x keeps its normal-mode data under `%APPDATA%\Claude`
/// (or the MSIX-virtualized copy) and never reads this file, so writing it is
/// inert there. It stays in the set so existing journals keep validating.
fn files_for_profile(normal: &Path, third_party: &Path, id: &str) -> Vec<PathBuf> {
    vec![
        third_party.join(format!("configLibrary/{id}.json")),
        third_party.join("configLibrary/_meta.json"),
        third_party.join("claude_desktop_config.json"),
        normal.join("claude_desktop_config.json"),
    ]
}

fn read_optional(path: &Path) -> Result<Option<String>, String> {
    match std::fs::read_to_string(path) {
        Ok(raw) => Ok(Some(raw)),
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(None),
        Err(e) => Err(e.to_string()),
    }
}

/// Equal JSON, except that a string Claude Desktop sealed matches any string
/// in the same place: sealing changes only how the value is stored, and each
/// seal produces a different ciphertext.
fn same_value(actual: &Value, expected: &Value) -> bool {
    match (actual, expected) {
        (Value::String(a), Value::String(_)) if a.starts_with(SEALED_PREFIX) => true,
        (Value::Object(a), Value::Object(e)) => {
            a.len() == e.len()
                && a.iter()
                    .all(|(key, value)| e.get(key).is_some_and(|other| same_value(value, other)))
        }
        (Value::Array(a), Value::Array(e)) => {
            a.len() == e.len() && a.iter().zip(e).all(|(a, e)| same_value(a, e))
        }
        _ => actual == expected,
    }
}

fn same_json(actual: Option<&str>, expected: Option<&str>) -> bool {
    if actual == expected {
        return true;
    }
    match (actual, expected) {
        (Some(actual), Some(expected)) => {
            match (
                serde_json::from_str::<Value>(actual),
                serde_json::from_str::<Value>(expected),
            ) {
                (Ok(actual), Ok(expected)) => same_value(&actual, &expected),
                _ => false,
            }
        }
        _ => false,
    }
}

fn backup_path(path: &Path) -> PathBuf {
    let mut name = path.as_os_str().to_os_string();
    name.push(".tokamak-backup");
    PathBuf::from(name)
}

fn validate_state(state: &Value, count: usize) -> Result<&Vec<Value>, String> {
    let entries = state["files"].as_array().filter(|entries| entries.len() == count)
        .ok_or("Invalid Cowork restore state; reconcile tokamak-restore.json and backups before continuing")?;
    for entry in entries {
        if entry
            .get("restored")
            .is_some_and(|v| !v.is_null() && !v.is_string())
            || !entry["applied"].is_string()
            || ["original", "before"].iter().any(|field| {
                !entry
                    .get(field)
                    .is_some_and(|value| value.is_null() || value.is_string())
            })
        {
            return Err(
                "Invalid Cowork restore entry; reconcile the journal before continuing".into(),
            );
        }
    }
    Ok(entries)
}

// Desktop preference files belong to Claude; Tokamak owns only deploymentMode.
// Keep the profile and selection metadata checks strict.
fn desktop_matches(actual: Option<&str>, expected: Option<&str>) -> bool {
    let parse = |raw: Option<&str>| serde_json::from_str::<Value>(raw.unwrap_or("{}"));
    match (parse(actual), parse(expected)) {
        (Ok(a), Ok(b)) if a.is_object() && b.is_object() => {
            a.get("deploymentMode") == b.get("deploymentMode")
        }
        _ => false,
    }
}

/// Tokamak owns exactly one key in Claude's own preference files, so a file
/// that does not claim a different deployment is simply ours to write again.
/// Claude Desktop rewrites, resets and deletes this file on its own; treating
/// that as an unresolvable conflict stranded users who had changed nothing.
/// Claude 2.x also writes "1p" itself when the user switches back to Claude.ai
/// sign-in; an explicit Tokamak launch is the user switching again.
fn desktop_reapplyable(actual: Option<&str>) -> bool {
    let Some(raw) = actual else {
        return true;
    };
    serde_json::from_str::<Value>(raw)
        .ok()
        .and_then(|value| value.as_object().cloned())
        .is_some_and(|doc| {
            doc.get("deploymentMode").is_none_or(|mode| {
                [MANAGED_DEPLOYMENT_MODE, FIRST_PARTY_MODE].contains(&mode.as_str().unwrap_or(""))
            })
        })
}

/// A desktop file Claude itself switched to Claude.ai ("1p"), keeping every
/// other key it holds.
fn claude_switched_to_first_party(actual: Option<&str>) -> bool {
    actual
        .and_then(|raw| serde_json::from_str::<Value>(raw).ok())
        .is_some_and(|doc| doc.is_object() && doc["deploymentMode"] == FIRST_PARTY_MODE)
}

/// Whether Claude has switched itself back to Claude.ai since the last launch.
pub fn switched_to_first_party(third_party: &Path) -> bool {
    let raw = read_optional(&third_party.join("claude_desktop_config.json"))
        .ok()
        .flatten();
    claude_switched_to_first_party(raw.as_deref())
}

/// Content no JSON tool can merge carries nothing worth preserving, so a
/// reconcile falls back to the recorded baseline instead of failing.
fn parsable(raw: Option<&str>) -> Option<String> {
    let raw = raw?;
    serde_json::from_str::<Value>(raw)
        .is_ok_and(|value| value.is_object())
        .then(|| raw.to_string())
}

/// Only a document Tokamak plainly wrote may be deleted outright.
fn is_tokamak_profile(raw: &str) -> bool {
    serde_json::from_str::<Value>(raw).is_ok_and(|doc| {
        doc["inferenceProvider"] == "gateway" && doc["deploymentDisplayName"] == "Tokamak"
    })
}

fn restore_desktop(
    current: Option<&str>,
    original: Option<&str>,
) -> Result<Option<String>, String> {
    if current.is_none() || same_json(current, original) {
        return Ok(original.map(str::to_string));
    }
    let mut doc: Value =
        serde_json::from_str(current.unwrap_or("{}")).map_err(|e| e.to_string())?;
    let baseline: Value =
        serde_json::from_str(original.unwrap_or("{}")).map_err(|e| e.to_string())?;
    let object = doc.as_object_mut().ok_or("Invalid desktop preferences")?;
    // A reset desktop file can retain only our flag. There are no live user
    // preferences to preserve in that case; recover the complete baseline.
    if object.keys().all(|key| key == "deploymentMode") {
        return Ok(original.map(str::to_string));
    }
    if let Some(mode) = baseline.get("deploymentMode") {
        object.insert("deploymentMode".into(), mode.clone());
    } else {
        object.remove("deploymentMode");
    }
    if doc == baseline {
        return Ok(original.map(str::to_string));
    }
    if doc.as_object().is_some_and(|v| v.is_empty()) && original.is_none() {
        return Ok(None);
    }
    serde_json::to_string_pretty(&doc)
        .map(Some)
        .map_err(|e| e.to_string())
}

/// String-shaped `configure` with prompt capture off, for tests that only
/// assert on the message or the routing values.
#[cfg(test)]
pub fn configure(normal: &Path, third_party: &Path, config: &TokamakConfig) -> Result<(), String> {
    configure_checked(normal, third_party, config, false).map_err(|e| e.message().to_string())
}

/// Configure, keeping the distinction between drift the launcher can offer to
/// repair and a failure that repairing would not fix.
pub fn configure_checked(
    normal: &Path,
    third_party: &Path,
    config: &TokamakConfig,
    prompt_capture: bool,
) -> Result<(), ConfigError> {
    configure_mode(
        normal,
        third_party,
        config,
        prompt_capture,
        Preflight::Strict,
    )
}

/// Rebuild the managed settings from the recorded baseline and configure again,
/// so the fresh journal records a true original. Everything Tokamak does not
/// own — MCP servers, other desktop profiles, unrelated preferences — survives.
pub fn reconcile(
    normal: &Path,
    third_party: &Path,
    config: &TokamakConfig,
    prompt_capture: bool,
) -> Result<(), String> {
    force_restore(normal, third_party)?;
    configure_mode(
        normal,
        third_party,
        config,
        prompt_capture,
        Preflight::Reconcile,
    )
    .map_err(|e| e.message().to_string())
}

fn configure_mode(
    normal: &Path,
    third_party: &Path,
    config: &TokamakConfig,
    prompt_capture: bool,
    preflight: Preflight,
) -> Result<(), ConfigError> {
    let state_path = third_party.join("tokamak-restore.json");
    // A reconcile has just cleared the journal; read nothing back from it.
    let (state_exists, previous) = match preflight {
        Preflight::Reconcile => (false, json!({})),
        Preflight::Strict => (
            state_path.try_exists().map_err(|e| e.to_string())?,
            config_files::read_object(&state_path)?,
        ),
    };
    if state_exists && journal_profile_id(&previous)? == LEGACY_PROFILE_ID {
        // Restore using the OLD filename before configuring the UUID profile.
        // The existing journal validates all files/backups before any mutation.
        restore(normal, third_party)?;
        return configure_mode(normal, third_party, config, prompt_capture, preflight);
    }
    let paths = files(normal, third_party);
    let raw = paths
        .iter()
        .map(|path| read_optional(path))
        .collect::<Result<Vec<_>, _>>()?;
    let mut docs = raw
        .iter()
        .map(|raw| {
            let value: Value = match serde_json::from_str(raw.as_deref().unwrap_or("{}")) {
                Ok(value) => value,
                Err(_) if preflight == Preflight::Reconcile => json!({}),
                Err(_) => return Err("Invalid Cowork JSON; files left untouched"),
            };
            match value {
                value if value.is_object() => Ok(value),
                _ if preflight == Preflight::Reconcile => Ok(json!({})),
                _ => Err("Cowork configuration must contain objects"),
            }
        })
        .collect::<Result<Vec<_>, _>>()?;
    if state_exists {
        let entries = validate_state(&previous, paths.len())?;
        for (i, path) in paths.iter().enumerate() {
            if !(if i >= 2 {
                desktop_matches(raw[i].as_deref(), entries[i]["applied"].as_str())
                    || desktop_reapplyable(raw[i].as_deref())
            } else {
                same_json(raw[i].as_deref(), entries[i]["applied"].as_str())
            }) {
                return Err(format!(
                    "{} changed since setup; restore or reconcile edits before reconfiguring",
                    path.display()
                )
                .into());
            }
        }
    } else if preflight == Preflight::Strict {
        if (docs[0]["inferenceProvider"] == "gateway"
            && docs[0]["deploymentDisplayName"] == "Tokamak")
            || [PROFILE_ID, LEGACY_PROFILE_ID]
                .iter()
                .any(|id| docs[1]["appliedId"] == *id)
            || docs[1]["entries"].as_array().is_some_and(|entries| {
                entries.iter().any(|entry| {
                    [PROFILE_ID, LEGACY_PROFILE_ID]
                        .iter()
                        .any(|id| entry["id"] == *id)
                })
            })
        {
            return Err("Cowork contains Tokamak profile settings but its restore journal is missing; recover the original files from their backups before configuring again".into());
        }
        for (i, path) in paths.iter().enumerate() {
            if let Some(backup) = read_optional(&backup_path(path))? {
                if raw[i].as_deref() != Some(backup.as_str()) {
                    return Err(format!("Existing backup for {} differs from current settings; reconcile it before configuring again", path.display()).into());
                }
            }
        }
    }
    docs[0] = match profile(docs[0].clone(), config, prompt_capture) {
        Ok(profile) => profile,
        // A profile document we cannot read holds no settings worth keeping.
        Err(_) if preflight == Preflight::Reconcile => profile(json!({}), config, prompt_capture)?,
        Err(error) => return Err(error.into()),
    };
    if docs[1].get("entries").is_none()
        || (preflight == Preflight::Reconcile && !docs[1]["entries"].is_array())
    {
        docs[1]["entries"] = json!([]);
    }
    let entries = docs[1]["entries"]
        .as_array_mut()
        .ok_or("Cowork config library entries must be an array")?;
    if preflight == Preflight::Reconcile {
        entries.retain(Value::is_object);
    }
    if entries.iter().any(|entry| !entry.is_object()) {
        return Err("Cowork config library has invalid entries".into());
    }
    entries.retain(|entry| entry["id"] != PROFILE_ID);
    entries.push(json!({"id":PROFILE_ID,"name":"Tokamak"}));
    docs[1]["appliedId"] = json!(PROFILE_ID);
    // A bootstrap pointer wins over appliedId in the desktop loader.
    docs[1].as_object_mut().unwrap().remove("hybridPointer");
    for doc in &mut docs[2..] {
        doc["deploymentMode"] = json!(MANAGED_DEPLOYMENT_MODE);
    }
    let mut state = Vec::new();
    for (i, original) in raw.iter().enumerate() {
        let first = previous["files"]
            .get(i)
            .and_then(|entry| entry.get("original"))
            .cloned()
            .unwrap_or_else(|| json!(original));
        state.push(json!({"original": first,"before": original,"applied": serde_json::to_string_pretty(&docs[i]).map_err(|e| e.to_string())?}));
    }
    // Journal before the first write so a crash/partial rollback remains recoverable.
    config_files::write_private(
        &state_path,
        &serde_json::to_vec_pretty(&json!({"profileId": PROFILE_ID, "files": state}))
            .map_err(|e| e.to_string())?,
    )?;
    for (i, path) in paths.iter().enumerate() {
        let bytes = state[i]["applied"].as_str().unwrap().as_bytes();
        let write = if state_exists {
            config_files::write_private(path, bytes)
        } else {
            config_files::write_with_backup(path, bytes)
        };
        if let Err(error) = write {
            for (j, written) in paths.iter().enumerate().take(i) {
                if let Some(raw) = state[j]["before"].as_str() {
                    let _ = config_files::write_private(written, raw.as_bytes());
                } else {
                    let _ = std::fs::remove_file(written);
                }
            }
            return Err(ConfigError::Fatal(format!(
                "Cowork configuration failed: {error}; run --restore to recover before retrying"
            )));
        }
    }
    Ok(())
}

fn journal_profile_id(state: &Value) -> Result<&str, String> {
    match state.get("profileId") {
        None => Ok(LEGACY_PROFILE_ID),
        Some(Value::String(id)) if id == PROFILE_ID => Ok(PROFILE_ID),
        _ => Err("Invalid Cowork journal profile ID; files left untouched".into()),
    }
}

pub fn restore(normal: &Path, third_party: &Path) -> Result<(), String> {
    let state_path = third_party.join("tokamak-restore.json");
    let state = config_files::read_object(&state_path)?;
    let paths = files_for_profile(normal, third_party, journal_profile_id(&state)?);
    let entries = validate_state(&state, paths.len())?;
    let mut restored = Vec::new();
    for (i, path) in paths.iter().enumerate() {
        let current = read_optional(path)?;
        let entry = &entries[i];
        let original = entry["original"].as_str();
        let already = entry
            .get("restored")
            .map_or(current.as_deref() == original, |target| {
                target.as_str() == current.as_deref()
            });
        let matches = |expected| {
            if i >= 2 {
                desktop_matches(current.as_deref(), expected)
            } else {
                same_json(current.as_deref(), expected)
            }
        };
        // A desktop file Claude switched to "1p" itself keeps the user's other
        // preferences; restore puts the recorded baseline mode back on it.
        // Any other replacement keeps the journal and backups for recovery.
        if !(already
            || matches(entry["applied"].as_str())
            || same_json(current.as_deref(), entry["before"].as_str())
            || (i >= 2
                && (current.is_none() || claude_switched_to_first_party(current.as_deref()))))
        {
            return Err(format!(
                "{} changed after setup; preserve those edits before restoring",
                path.display()
            ));
        }
        if let Some(backup) = read_optional(&backup_path(path))? {
            if !["original", "before", "applied"]
                .iter()
                .any(|field| entry[field].as_str() == Some(backup.as_str()))
            {
                return Err(format!("Backup for {} differs from the restore journal; preserve those edits before restoring", path.display()));
            }
        }
        let target = if already {
            current
        } else if i >= 2 {
            let missing_baseline = entry
                .get("restored")
                .map_or(original, |target| target.as_str());
            restore_desktop(
                current.as_deref(),
                if current.is_none() {
                    missing_baseline
                } else {
                    original
                },
            )?
        } else {
            original.map(str::to_string)
        };
        restored.push((already, target));
    }
    // Journal exact targets before any file write so interrupted cleanup can
    // resume without accepting a missing or unrelated replacement document.
    let mut restoring = state.clone();
    for (i, (_, target)) in restored.iter().enumerate() {
        restoring["files"][i]["restored"] = json!(target);
    }
    config_files::write_private(
        &state_path,
        &serde_json::to_vec(&restoring).map_err(|e| e.to_string())?,
    )?;
    for (i, path) in paths.iter().enumerate() {
        if !restored[i].0 {
            if let Some(raw) = restored[i].1.as_deref() {
                config_files::write_private(path, raw.as_bytes())?;
            } else {
                match std::fs::remove_file(path) {
                    Ok(()) => (),
                    Err(e) if e.kind() == std::io::ErrorKind::NotFound => (),
                    Err(e) => return Err(e.to_string()),
                }
            }
        }
        match std::fs::remove_file(backup_path(path)) {
            Ok(()) => (),
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => (),
            Err(e) => return Err(e.to_string()),
        }
    }
    std::fs::remove_file(state_path).map_err(|e| e.to_string())
}

/// Hand the profile library back to its baseline while keeping profiles the
/// user added alongside ours. `None` means the document held nothing but
/// Tokamak's own bookkeeping and should go away entirely.
fn strip_profile_entries(
    current: Option<String>,
    baseline: Option<&str>,
) -> Result<Option<String>, String> {
    let Some(current) = current else {
        return Ok(baseline.map(str::to_string));
    };
    let mut doc: Value = serde_json::from_str(&current).map_err(|e| e.to_string())?;
    let base: Value = serde_json::from_str(baseline.unwrap_or("{}")).map_err(|e| e.to_string())?;
    let object = doc.as_object_mut().ok_or("Invalid Cowork config library")?;
    if let Some(entries) = object.get_mut("entries").and_then(Value::as_array_mut) {
        entries.retain(|entry| {
            ![PROFILE_ID, LEGACY_PROFILE_ID]
                .iter()
                .any(|id| entry["id"] == *id)
        });
    }
    // Profile selection is Tokamak's to give back, not to guess at.
    for key in ["appliedId", "hybridPointer"] {
        match base.get(key) {
            Some(value) => object.insert(key.into(), value.clone()),
            None => object.remove(key),
        };
    }
    let empty = object.is_empty()
        || (object.len() == 1
            && object
                .get("entries")
                .and_then(Value::as_array)
                .is_some_and(Vec::is_empty));
    if empty || doc == base {
        return Ok(baseline.map(str::to_string));
    }
    serde_json::to_string_pretty(&doc)
        .map(Some)
        .map_err(|e| e.to_string())
}

/// Return every managed file to its recorded baseline without asking whether
/// the current contents still look like the ones Tokamak wrote. `restore`
/// refuses on drift by design; this runs only after the user accepts a repair.
pub fn force_restore(normal: &Path, third_party: &Path) -> Result<(), String> {
    let state_path = third_party.join("tokamak-restore.json");
    let state = config_files::read_object(&state_path).unwrap_or_else(|_| json!({}));
    let journal_id = match state.get("profileId") {
        Some(Value::String(id)) => id.clone(),
        _ => LEGACY_PROFILE_ID.to_string(),
    };
    let paths = files_for_profile(normal, third_party, &journal_id);
    for (i, path) in paths.iter().enumerate() {
        let current = read_optional(path)?;
        let backup = read_optional(&backup_path(path))?;
        // The journal holds the first content Tokamak ever saw; its private
        // backup says the same thing, and covers a journal that went missing.
        let baseline = match state["files"]
            .get(i)
            .and_then(|entry| entry.get("original"))
        {
            Some(Value::String(original)) => Some(original.clone()),
            Some(Value::Null) => None,
            _ => backup.clone(),
        };
        let target = match i {
            0 => baseline.clone(),
            1 => strip_profile_entries(parsable(current.as_deref()), baseline.as_deref())?,
            _ => restore_desktop(parsable(current.as_deref()).as_deref(), baseline.as_deref())?,
        };
        match target.as_deref() {
            Some(target) => config_files::write_private(path, target.as_bytes())?,
            None => config_files::remove_optional(path)?,
        }
        // Drop the backup once the file it protects is back; a backup saying
        // something else is content nobody else holds, so it stays put.
        if backup.is_some() && (backup == baseline || backup == target) {
            config_files::remove_optional(&backup_path(path))?;
        }
    }
    // A journal written under the other profile id leaves its document behind.
    for id in [PROFILE_ID, LEGACY_PROFILE_ID] {
        if id == journal_id {
            continue;
        }
        let stranded = third_party.join(format!("configLibrary/{id}.json"));
        let Some(raw) = read_optional(&stranded)? else {
            continue;
        };
        if !is_tokamak_profile(&raw) {
            continue;
        }
        match read_optional(&backup_path(&stranded))? {
            Some(backup) => {
                config_files::write_private(&stranded, backup.as_bytes())?;
                config_files::remove_optional(&backup_path(&stranded))?;
            }
            None => config_files::remove_optional(&stranded)?,
        }
    }
    config_files::remove_optional(&state_path)
}

/// The installed Claude Desktop: the `Claude` MSIX package on Windows, the
/// `com.anthropic.claudefordesktop` bundle on macOS.
pub fn installed_version() -> Option<String> {
    super::client_versions::desktop_version(
        "Claude",
        "com.anthropic.claudefordesktop",
        &["/Applications/Claude.app"],
    )
}

pub fn launch(config: &TokamakConfig, args: &[String], prompt_capture: bool) -> ! {
    if !args.is_empty() {
        super::exit_with(
            "Claude Desktop accepts --check and --restore; native CLI flags belong to Claude Code",
        );
    }
    let (normal, third_party) = data_roots().unwrap_or_else(|e| super::exit_with(&e));
    let override_path = std::env::var_os("TOKAMAK_CLAUDE_DESKTOP").map(PathBuf::from);
    let (command, args) = super::desktop::startup(
        super::desktop::App::Claude,
        std::env::consts::OS,
        override_path,
    )
    .unwrap_or_else(|e| super::exit_with(&e));
    super::client_versions::log(
        &super::client_versions::CLAUDE_DESKTOP,
        installed_version().as_deref(),
    );
    if switched_to_first_party(&third_party) {
        eprintln!("Claude was switched back to Claude.ai sign-in since the last launch; switching it to the Tokamak deployment again.");
    }
    if let Err(error) = configure_checked(&normal, &third_party, config, prompt_capture) {
        match error {
            // Rebuilding cannot undo a write that already failed.
            ConfigError::Fatal(message) => super::exit_with(&message),
            ConfigError::Conflict(message) => super::Repair {
                detail: &message,
                question: "Rebuild the Tokamak Claude Desktop configuration and launch?",
                accept: "Yes — restore your saved baseline, reapply Tokamak, then launch",
                done: "Claude Desktop configuration rebuilt from your saved baseline.",
                remedy: "TOKAMAK_AUTO_RECONCILE=1 tokamak launch claude-desktop",
            }
            .resolve(|| reconcile(&normal, &third_party, config, prompt_capture)),
        }
    }
    eprintln!("Tokamak Claude Desktop profile saved with /v1/models discovery (connection/model compatibility not verified). Select a server model in Claude; previous conversations may retain their saved model. Fully quit and reopen Claude if it is running. Restore with: tokamak launch claude-desktop --restore");
    let mut child = super::desktop::command(&command, &args);
    for key in [
        "ANTHROPIC_API_KEY",
        "ANTHROPIC_AUTH_TOKEN",
        "ANTHROPIC_BASE_URL",
    ]
    .into_iter()
    .chain(crate::claude::runtime::TOKAMAK_CLAUDE_MODEL_ENV_KEYS)
    {
        child.env_remove(key);
    }
    let status = child
        .status()
        .unwrap_or_else(|e| super::exit_with(&e.to_string()));
    std::process::exit(status.code().unwrap_or(1));
}

#[cfg(test)]
#[path = "cowork_tests.rs"]
mod test_suite;
