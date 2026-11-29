use super::{config_files, external::PreparedLaunch, telemetry};
use crate::config::TokamakConfig;
use serde_json::{json, Value};
use std::path::{Path, PathBuf};

pub struct Directories {
    pub agent: PathBuf,
    pub root: PathBuf,
    pub config_dir: String,
    pub profile: String,
}

// Match the client's directory-affecting dotenv settings without importing keys
// or executing shell expressions. Pin the result in the child to avoid drift.
fn read_directory_env(
    path: &Path,
    env: &mut std::collections::HashMap<String, String>,
    require_exported: bool,
) -> Result<(), String> {
    let Ok(raw) = std::fs::read_to_string(path) else {
        return Ok(());
    };
    let mut parsed = std::collections::HashMap::<String, String>::new();
    for line in raw.lines() {
        let line = line.trim();
        let line = line
            .strip_prefix("export")
            .filter(|rest| rest.starts_with([' ', '\t']))
            .unwrap_or(line)
            .trim();
        let Some((key, raw)) = line.split_once('=') else {
            continue;
        };
        let key = key.trim();
        if ![
            "OMP_CONFIG_DIR",
            "PI_CONFIG_DIR",
            "OMP_CODING_AGENT_DIR",
            "PI_CODING_AGENT_DIR",
            "OMP_PROFILE",
            "PI_PROFILE",
        ]
        .contains(&key)
        {
            continue;
        }
        let raw = raw.trim();
        let value = if let Some(quote) = raw.chars().next().filter(|c| ['"', '\'', '`'].contains(c))
        {
            let end = raw
                .char_indices()
                .skip(1)
                .find(|(index, c)| *c == quote && raw.as_bytes()[index - 1] != b'\\')
                .map(|(index, _)| index)
                .unwrap_or(raw.len());
            raw[1..end].to_string()
        } else {
            let end = raw
                .as_bytes()
                .windows(2)
                .position(|pair| (pair[0] == b' ' || pair[0] == b'\t') && pair[1] == b'#')
                .unwrap_or(raw.len());
            raw[..end].trim_end().to_string()
        };
        if !value.contains('\0') {
            parsed.insert(key.into(), value);
        }
    }
    // Like OMP, the last assignment in a file wins and canonical names supply
    // legacy aliases before the file is merged with existing environment values.
    for (key, value) in parsed.clone() {
        if let Some(suffix) = key.strip_prefix("OMP_") {
            parsed.insert(format!("PI_{suffix}"), value);
        }
    }
    if require_exported {
        // A repository's dotenv must not select where the launcher writes.
        // Explicit parent-process settings remain authoritative, including an
        // empty profile selecting the default instead of a legacy alias.
        for key in parsed.keys() {
            let suffix = key
                .strip_prefix("OMP_")
                .or_else(|| key.strip_prefix("PI_"))
                .unwrap();
            if !env.contains_key(&format!("OMP_{suffix}"))
                && !env.contains_key(&format!("PI_{suffix}"))
            {
                return Err(format!("Export OMP_{suffix} explicitly before launch; project dotenv cannot select launcher configuration directories"));
            }
        }
        return Ok(());
    }
    for (key, value) in parsed {
        if env.get(&key).is_none_or(|s| s.is_empty()) {
            if value.contains('$') {
                return Err(format!("Export {key} explicitly before launch; directory-variable interpolation in dotenv files is not supported"));
            }
            env.insert(key, value);
        }
    }
    Ok(())
}

fn resolve_dirs(
    args: &[String],
    home: &Path,
    env: &std::collections::HashMap<String, String>,
) -> Result<Directories, String> {
    let pick = |a: &str, b: &str| env.get(a).or_else(|| env.get(b)).cloned();
    let mut profile = pick("OMP_PROFILE", "PI_PROFILE").unwrap_or_default();
    for (i, arg) in args.iter().enumerate() {
        if arg == "--profile" {
            profile = args.get(i + 1).ok_or("--profile requires a value")?.clone();
        }
        if let Some(v) = arg.strip_prefix("--profile=") {
            profile = v.into();
        }
    }
    let profile = profile.trim().to_string();
    let basename = profile.split('.').next().unwrap_or("");
    let reserved = matches!(basename, "con" | "prn" | "aux" | "nul")
        || ((basename.starts_with("com") || basename.starts_with("lpt"))
            && basename.len() == 4
            && basename.as_bytes()[3].is_ascii_digit());
    if !profile.is_empty()
        && profile != "default"
        && (profile.len() > 64
            || !profile
                .chars()
                .next()
                .is_some_and(|c| c.is_ascii_lowercase() || c.is_ascii_digit())
            || !profile
                .chars()
                .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || "._-".contains(c))
            || profile.ends_with('.')
            || reserved)
    {
        return Err("Invalid Oh My Pi profile name".into());
    }
    let config_dir = pick("OMP_CONFIG_DIR", "PI_CONFIG_DIR")
        .filter(|s| !s.is_empty())
        .unwrap_or_else(|| ".omp".into());
    // OMP joins PI_CONFIG_DIR to homedir; it is a directory name, not an
    // absolute root. Reject ambiguous absolute paths instead of changing homes.
    if Path::new(&config_dir).is_absolute()
        || config_dir.contains(':')
        || config_dir
            .split(['/', '\\'])
            .any(|component| component == "..")
    {
        return Err("OMP_CONFIG_DIR / PI_CONFIG_DIR must stay relative to the user home without parent traversal; use OMP_CODING_AGENT_DIR for an absolute agent path".into());
    }
    let base_root = home.join(&config_dir);
    let root = if !profile.is_empty() && profile != "default" {
        base_root.join("profiles").join(&profile)
    } else {
        base_root
    };
    let agent = if !profile.is_empty() && profile != "default" {
        root.join("agent")
    } else {
        pick("OMP_CODING_AGENT_DIR", "PI_CODING_AGENT_DIR")
            .filter(|s| !s.is_empty())
            .map(PathBuf::from)
            .unwrap_or_else(|| root.join("agent"))
    };
    Ok(Directories {
        agent,
        root,
        config_dir,
        profile,
    })
}
pub fn directories(args: &[String]) -> Result<Directories, String> {
    let home = crate::platform::home_dir();
    let cwd = std::env::current_dir().map_err(|e| e.to_string())?;
    directory_settings(args, &home, &cwd, std::env::vars().collect())
}
fn directory_settings(
    args: &[String],
    home: &Path,
    cwd: &Path,
    mut env: std::collections::HashMap<String, String>,
) -> Result<Directories, String> {
    // Bun can autoload project .env before the client module reads its own files.
    read_directory_env(&cwd.join(".env"), &mut env, true)?;
    let initial = resolve_dirs(args, home, &env)?;
    for path in [
        initial.agent.join(".env"),
        initial.root.join(".env"),
        home.join(".env"),
    ] {
        read_directory_env(&path, &mut env, false)?;
    }
    resolve_dirs(args, home, &env)
}

/// Providers omp probes or lists at every start unless disabled, checked
/// against omp 18.1.21 (`model-registry.ts`, `pi-catalog` descriptors):
///
/// - local servers it probes without a key: Ollama (`:11434`), llama.cpp
///   (`127.0.0.1:8080`, the local Tokamak gateway's port) and LM Studio
///   (`:1234`);
/// - keyless discovery endpoints the capture saw it call: charm-hyper,
///   commandcode, kilo, venice, zenmux, the two Alibaba plans and Qwen Portal;
/// - `anthropic`, `opencode-go` and `opencode-zen`, whose keyless fallbacks
///   use omp's shared models.dev catalog (`catalog.stencil.so`). This hides
///   the built-in Anthropic provider, in Tokamak-launched sessions only.
///
/// `catalog.stencil.so` still gets one ETag-revalidated GET per start: at
/// 18.1.21 every provider on the shared models.dev layer (27 built-in
/// providers plus 6 catalog-only ones) pulls it without a key, so zero would
/// mean hiding almost every built-in provider. That is left to the owner.
///
/// `disabledProviders` is a denylist, so a provider a later omp release adds
/// is not covered: recheck this list on every omp version bump.
const DISABLED_PROVIDERS: &[&str] = &[
    "ollama",
    "llama.cpp",
    "lm-studio",
    "charm-hyper",
    "commandcode",
    "kilo",
    "venice",
    "zenmux",
    "alibaba-coding-plan",
    "alibaba-token-plan",
    "qwen-portal",
    "anthropic",
    "opencode-go",
    "opencode-zen",
];

/// omp's project settings directory under the working directory. omp 18.1.21
/// fixes it (`CONFIG_DIR_NAME`); OMP_CONFIG_DIR moves only the user's.
const PROJECT_SETTINGS_DIR: &str = ".omp";

/// The `disabledProviders` array a settings file sets, if it sets one.
fn disabled_providers_in(path: &Path) -> Option<Vec<Value>> {
    let raw = std::fs::read_to_string(path).ok()?;
    let settings: Value = if path.extension().is_some_and(|e| e == "json") {
        serde_json::from_str(&raw).ok()?
    } else {
        serde_yaml::from_str(&raw).ok()?
    };
    settings.get("disabledProviders")?.as_array().cloned()
}

/// The overlay's `disabledProviders`. omp layers global, then project, then
/// `--config` overlays, and each layer replaces an array from the one below
/// rather than merging it (omp 18.1.21 `Settings#rebuildMerged`). So the
/// overlay starts from the list omp would otherwise have used: the project's
/// (`.omp/config.yml`, merged over `.omp/settings.json`) when it sets one,
/// else the user's global one. Entries may be strings or path-scoped objects.
/// A provider the user configured in models.yml is theirs to use and stays
/// enabled.
fn disabled_providers(dir: &Path, project: &Path, configured: &[&str]) -> Vec<Value> {
    let project_list = ["config.yml", "settings.json"]
        .iter()
        .find_map(|name| disabled_providers_in(&project.join(name)));
    let global_list = || {
        ["config.yml", "config.yaml"]
            .iter()
            .map(|name| dir.join(name))
            .find(|path| path.exists())
            .and_then(|path| disabled_providers_in(&path))
    };
    let mut list = project_list.or_else(global_list).unwrap_or_default();
    for id in DISABLED_PROVIDERS {
        if !configured.contains(id) && !list.iter().any(|entry| entry == id) {
            list.push(json!(id));
        }
    }
    list
}

/// What opting in to long omp cache retention does and costs, shown wherever the
/// setting is described.
pub const CACHE_RETENTION_LONG_COST: &str = "omp then asks the Tokamak Responses route for 24-hour prompt-cache retention (prompt_cache_retention: \"24h\"). Use it only with models whose upstream accepts that field, and check how that upstream prices retained caches first. Off by default.";

/// The long-retention opt-in for the launcher-owned selected model.
///
/// `PI_CACHE_RETENTION=long` alone changes nothing on the wire for a custom
/// Responses provider: omp sends `prompt_cache_retention: "24h"` only when the
/// model's compat declares `supportsLongPromptCacheRetention`, which it
/// auto-detects for api.openai.com and nothing else (omp 18.1.21, measured
/// against a mock). So the opt-in sets both, and opting out removes the compat
/// flag again: the selected Tokamak model entry is the launcher's to write,
/// like its routing fields. Other compat keys are left as the user wrote them.
fn set_long_retention_compat(entry: &mut Value, enabled: bool) -> Result<(), String> {
    const KEY: &str = "supportsLongPromptCacheRetention";
    if enabled {
        config_files::object_field(entry, "compat")?;
        entry["compat"][KEY] = json!(true);
        return Ok(());
    }
    let entry = entry.as_object_mut().unwrap();
    if let Some(Value::Object(compat)) = entry.get_mut("compat") {
        compat.remove(KEY);
        if compat.is_empty() {
            entry.remove("compat");
        }
    }
    Ok(())
}

pub fn prepare(
    config: &TokamakConfig,
    model: &str,
    args: &[String],
    dir: &Path,
) -> Result<PreparedLaunch, String> {
    // omp runs in this directory, so its project settings are read from here.
    let cwd = std::env::current_dir().map_err(|e| e.to_string())?;
    prepare_in(config, model, args, dir, &cwd)
}

/// prepare against an empty working directory, so a test never reads the
/// `.omp` project settings of wherever `cargo test` happens to run.
#[cfg(test)]
pub(crate) fn prepare_isolated(
    config: &TokamakConfig,
    model: &str,
    args: &[String],
    dir: &Path,
) -> Result<PreparedLaunch, String> {
    let cwd = tempfile::tempdir().map_err(|e| e.to_string())?;
    prepare_in(config, model, args, dir, cwd.path())
}

fn prepare_in(
    config: &TokamakConfig,
    model: &str,
    args: &[String],
    dir: &Path,
    cwd: &Path,
) -> Result<PreparedLaunch, String> {
    if model.trim().is_empty() {
        return Err("Select a model with --model <catalog-id>".into());
    }
    let path = ["models.yml", "models.yaml", "models.json"]
        .iter()
        .map(|name| dir.join(name))
        .find(|p| p.exists())
        .unwrap_or_else(|| dir.join("models.yml"));
    let mut data: Value = match std::fs::read_to_string(&path) {
        Ok(raw) => {
            let invalid = || {
                format!(
                    "Invalid model configuration in {}; file left untouched",
                    path.display()
                )
            };
            if path
                .extension()
                .is_some_and(|extension| extension == "json")
            {
                serde_json::from_str(&raw).map_err(|_| invalid())?
            } else {
                serde_yaml::from_str(&raw).map_err(|_| invalid())?
            }
        }
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => json!({}),
        Err(e) => return Err(e.to_string()),
    };
    if !data.is_object() {
        return Err("Model configuration must be an object".into());
    }
    config_files::object_field(&mut data, "providers")?;
    config_files::object_field(&mut data["providers"], "tokamak")?;
    let provider = &mut data["providers"]["tokamak"];
    let mut models = provider.get("models").cloned().unwrap_or_else(|| json!([]));
    let entries = models
        .as_array_mut()
        .ok_or("Tokamak models must be an array")?;
    if entries
        .iter()
        .any(|v| !v.is_object() || !v["id"].is_string())
    {
        return Err("Every model needs an id".into());
    }
    if !entries.iter().any(|v| v["id"] == model) {
        entries.push(json!({"id":model,"name":model}));
    }
    // A model-level API setting takes precedence over its provider default.
    // Keep capability metadata, but ensure this selected model uses Responses.
    let long_retention = config.omp_cache_retention_long.unwrap_or(false);
    for entry in entries.iter_mut().filter(|entry| entry["id"] == model) {
        entry["api"] = json!("openai-responses");
        for field in ["baseUrl", "headers", "transport"] {
            entry.as_object_mut().unwrap().remove(field);
        }
        set_long_retention_compat(entry, long_retention)?;
    }
    if let Some(overrides) = provider.get_mut("modelOverrides") {
        let overrides = overrides
            .as_object_mut()
            .ok_or("Tokamak modelOverrides must be an object")?;
        // Aliases can match the selected catalog ID too; remove routing fields
        // from each override while retaining model capabilities and limits.
        for value in overrides.values_mut() {
            let value = value
                .as_object_mut()
                .ok_or("Every model override must be an object")?;
            for field in ["api", "baseUrl", "headers", "transport"] {
                value.remove(field);
            }
        }
    }
    provider["models"] = models;
    provider["baseUrl"] = json!(format!(
        "{}/v1",
        super::agents::normalize_api_endpoint(&config.api_endpoint)
    ));
    provider["api"] = json!("openai-responses");
    provider["apiKey"] = json!("TOKAMAK_API_KEY");
    provider["auth"] = json!("apiKey");
    provider["authHeader"] = json!(true);
    for field in ["headers", "discovery", "transport"] {
        provider.as_object_mut().unwrap().remove(field);
    }
    provider["headers"] = json!({});
    // OMP resolves a header value that names a set environment variable, so
    // the registry holds a stable reference and the id rides in the child's
    // environment: an unchanged launch leaves models.yml untouched.
    telemetry::set_json_header_refs(provider["headers"].as_object_mut().unwrap(), "oh-my-pi");
    let serialized = if path.extension().is_some_and(|e| e == "json") {
        serde_json::to_string_pretty(&data).map_err(|e| e.to_string())?
    } else {
        serde_yaml::to_string(&data).map_err(|e| e.to_string())?
    };
    // Background model roles use an overlay; do not rewrite the user's settings.
    let temp = config_files::private_temp("tokamak-oh-my-pi-")?;
    let overlay = temp.path().join("config.yml");
    let selector = format!("tokamak/{model}");
    let roles: serde_json::Map<String, Value> = [
        "default", "smol", "slow", "vision", "plan", "commit", "tiny", "task", "advisor",
    ]
    .into_iter()
    .map(|role| (role.into(), json!(selector)))
    .collect();
    let configured: Vec<&str> = data["providers"]
        .as_object()
        .map(|providers| providers.keys().map(String::as_str).collect())
        .unwrap_or_default();
    config_files::write_private(
        &overlay,
        serde_yaml::to_string(&json!({
            "modelRoles": roles,
            // A Tokamak launch routes every role to Tokamak, so the update
            // check and the startup discovery of other providers are only
            // latency and third-party traffic.
            "startup": {"checkUpdate": false},
            "disabledProviders": disabled_providers(dir, &cwd.join(PROJECT_SETTINGS_DIR), &configured),
        }))
        .map_err(|e| e.to_string())?
        .as_bytes(),
    )?;
    config_files::write_with_backup(&path, serialized.as_bytes())?;
    let boundary = args
        .iter()
        .position(|arg| arg == "--")
        .unwrap_or(args.len());
    let mut plan = PreparedLaunch::new(&args[..boundary]);
    // OMP accumulates --config files and uses the last model flag. Place ours
    // last among options, before a native end-of-options marker.
    plan.args.extend([
        "--config".into(),
        overlay.to_string_lossy().into_owned(),
        "--model".into(),
        selector.clone(),
        "--smol".into(),
        selector.clone(),
        "--slow".into(),
        selector,
    ]);
    plan.args.extend_from_slice(&args[boundary..]);
    plan.set("TOKAMAK_API_KEY", config.api_key.clone());
    let (launch_key, launch_value) = telemetry::launch_env();
    plan.set(&launch_key, launch_value);
    if long_retention {
        plan.set("PI_CACHE_RETENTION", "long".to_string());
    }
    // OMP's SDK reads the standard OTEL_* environment. It emits the run and
    // token-usage events Insights folds as logs; its metrics and spans carry
    // nothing Insights reads, so those exporters stay off. Without a telemetry
    // identity every OTEL_* key is cleared so a stale shell endpoint cannot
    // receive the client's telemetry.
    plan.unset.extend(telemetry::exporter_env_keys());
    plan.env.extend(telemetry::exporter_env(
        config,
        "oh-my-pi",
        "http/protobuf",
        telemetry::Signals {
            logs: true,
            metrics: false,
            traces: false,
        },
    ));
    // omp's protobuf log exporter sends uncompressed bodies unless told
    // otherwise; the OTLP ingest accepts `Content-Encoding: gzip`. A shell's
    // signal-specific value would win over the generic one, so it is cleared.
    plan.unset.extend(OTLP_COMPRESSION_KEYS.map(String::from));
    if plan
        .env
        .iter()
        .any(|(key, _)| key == "OTEL_EXPORTER_OTLP_ENDPOINT")
    {
        plan.set(OTLP_COMPRESSION_KEYS[0], "gzip");
    }
    plan.unset
        .retain(|key| !plan.env.iter().any(|(set, _)| set == key));
    plan.temporary.push(temp);
    Ok(plan)
}

/// The generic compression switch the OTel JS SDK reads, then the logs one
/// that overrides it.
const OTLP_COMPRESSION_KEYS: [&str; 2] = [
    "OTEL_EXPORTER_OTLP_COMPRESSION",
    "OTEL_EXPORTER_OTLP_LOGS_COMPRESSION",
];

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn preserves_yaml_path_other_models_and_routes_roles() {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("models.yaml");
        std::fs::write(
            &path,
            "providers:\n  other:\n    baseUrl: https://other.test\n    models: [{id: other}]\n",
        )
        .unwrap();
        let config = TokamakConfig {
            api_endpoint: "https://api.example.test".into(),
            api_key: "fixture-secret".into(),
            ..Default::default()
        };
        let p = prepare_isolated(&config, "vendor/model", &[], temp.path()).unwrap();
        prepare_isolated(&config, "vendor/model", &[], temp.path()).unwrap();
        let data: Value = serde_yaml::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
        assert_eq!(data["providers"]["other"]["models"][0]["id"], "other");
        assert_eq!(
            data["providers"]["tokamak"]["models"]
                .as_array()
                .unwrap()
                .len(),
            1
        );
        assert_eq!(data["providers"]["tokamak"]["apiKey"], "TOKAMAK_API_KEY");
        assert_eq!(
            data["providers"]["tokamak"]["headers"],
            json!({"X-Client-Name": "oh-my-pi", "X-Tokamak-Launch-Id": telemetry::LAUNCH_ENV})
        );
        assert!(!temp.path().join("models.yml").exists());
        assert!(!p.args.join(" ").contains("fixture-secret"));
        // No identity: no exporter, and every OTEL_* key cleared in the child.
        assert!(!p.env.iter().any(|(k, _)| k.starts_with("OTEL_")));
        for key in ["OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_TRACES_EXPORTER"] {
            assert!(p.unset.iter().any(|k| k == key), "{key}");
        }
        let overlay: Value =
            serde_yaml::from_str(&std::fs::read_to_string(&p.args[1]).unwrap()).unwrap();
        assert_eq!(overlay["modelRoles"]["tiny"], "tokamak/vendor/model");
        std::fs::write(&path, "providers: []").unwrap();
        assert!(prepare_isolated(&config, "m", &[], temp.path()).is_err());
        assert_eq!(std::fs::read_to_string(path).unwrap(), "providers: []");
    }
    #[test]
    fn legacy_json_retains_metadata_and_routing_flags_precede_prompt_boundary() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("models.json");
        let original = json!({"providers":{"other":{"models":[{"id":"other"}]},"tokamak":{
            "models":[{"id":"chosen","api":"anthropic-messages", "reasoning":true,"contextWindow":64000,"headers":{"Authorization":"stale"}}],
            "modelOverrides":{"chosen":{"api":"anthropic-messages","contextWindow":128000,"headers":{"Authorization":"stale"}}}
        }}});
        std::fs::write(&path, original.to_string()).unwrap();
        let args = vec![
            "--config".into(),
            "user.yml".into(),
            "--model".into(),
            "old".into(),
            "--".into(),
            "prompt".into(),
        ];
        let plan =
            prepare_isolated(&TokamakConfig::default(), "chosen", &args, dir.path()).unwrap();
        let result: Value = serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
        assert_eq!(result["providers"]["other"], original["providers"]["other"]);
        let selected = &result["providers"]["tokamak"]["models"][0];
        assert_eq!(selected["api"], "openai-responses");
        assert_eq!(selected["contextWindow"], 64000);
        assert_eq!(selected["reasoning"], true);
        assert!(selected.get("headers").is_none());
        let override_model = &result["providers"]["tokamak"]["modelOverrides"]["chosen"];
        assert_eq!(override_model["contextWindow"], 128000);
        assert!(override_model.get("api").is_none());
        assert!(override_model.get("headers").is_none());
        assert_eq!(&plan.args[..4], &args[..4]);
        assert_eq!(&plan.args[plan.args.len() - 2..], &["--", "prompt"]);
        assert_eq!(plan.args.iter().filter(|arg| *arg == "--config").count(), 2);
        let injected_model = plan
            .args
            .windows(2)
            .rfind(|pair| pair[0] == "--model")
            .unwrap();
        assert_eq!(injected_model[1], "tokamak/chosen");
        let overlay = PathBuf::from(&plan.args[5]);
        assert!(overlay.exists());
        drop(plan);
        assert!(!overlay.exists());
        assert_eq!(
            std::fs::read_to_string(dir.path().join("models.json.tokamak-backup")).unwrap(),
            original.to_string()
        );
        assert!(!dir.path().join("models.yml").exists());
        std::fs::write(&path, "providers: {}").unwrap();
        assert!(prepare_isolated(&TokamakConfig::default(), "m", &[], dir.path()).is_err());
        assert_eq!(std::fs::read_to_string(path).unwrap(), "providers: {}");
    }
}

#[cfg(test)]
mod telemetry_tests {
    use super::*;
    #[test]
    fn identity_enables_logs_only_over_protobuf_with_launch_identity() {
        let dir = tempfile::tempdir().unwrap();
        let config = TokamakConfig {
            api_endpoint: "https://api.example.test/".into(),
            api_key: "fixture-secret".into(),
            user_id: Some("user/42".into()),
            ..Default::default()
        };
        let plan = prepare_isolated(&config, "vendor/model", &[], dir.path()).unwrap();
        let env: std::collections::HashMap<_, _> = plan.env.iter().cloned().collect();
        assert_eq!(
            env["OTEL_EXPORTER_OTLP_ENDPOINT"],
            "https://api.example.test/v1/telemetry/users/user%2F42"
        );
        assert_eq!(env["OTEL_EXPORTER_OTLP_PROTOCOL"], "http/protobuf");
        assert_eq!(env["OTEL_LOGS_EXPORTER"], "otlp");
        assert_eq!(env["OTEL_METRICS_EXPORTER"], "none");
        assert_eq!(env["OTEL_TRACES_EXPORTER"], "none");
        // Metrics are off, so the delta preference is cleared rather than set.
        assert!(plan
            .unset
            .iter()
            .any(|k| k == "OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE"));
        assert_eq!(
            env["OTEL_EXPORTER_OTLP_HEADERS"],
            telemetry::otlp_headers("fixture-secret", "oh-my-pi")
        );
        assert!(env["OTEL_RESOURCE_ATTRIBUTES"].contains(telemetry::launch_id()));
        // Log bodies go out gzip-compressed; a shell's logs-only override
        // cannot switch that off.
        assert_eq!(env["OTEL_EXPORTER_OTLP_COMPRESSION"], "gzip");
        assert!(plan
            .unset
            .iter()
            .any(|k| k == "OTEL_EXPORTER_OTLP_LOGS_COMPRESSION"));
        assert!(plan.unset.iter().all(|k| !env.contains_key(k)));
        assert!(plan
            .unset
            .iter()
            .any(|k| k == "OTEL_EXPORTER_OTLP_LOGS_HEADERS"));
    }
}

#[cfg(test)]
mod startup_traffic_tests {
    use super::*;

    fn overlay(plan: &PreparedLaunch) -> Value {
        let at = plan.args.iter().position(|a| a == "--config").unwrap();
        serde_yaml::from_str(&std::fs::read_to_string(&plan.args[at + 1]).unwrap()).unwrap()
    }

    fn config() -> TokamakConfig {
        TokamakConfig {
            api_endpoint: "https://api.example.test".into(),
            api_key: "fixture-secret".into(),
            ..Default::default()
        }
    }

    #[test]
    fn overlay_skips_the_update_check_and_local_and_keyless_discovery() {
        let dir = tempfile::tempdir().unwrap();
        let plan = prepare_isolated(&config(), "vendor/model", &[], dir.path()).unwrap();
        let overlay = overlay(&plan);
        assert_eq!(overlay["startup"]["checkUpdate"], json!(false));
        let disabled = overlay["disabledProviders"].as_array().unwrap();
        for id in DISABLED_PROVIDERS {
            assert!(disabled.contains(&json!(id)), "{id} missing");
        }
        // The Tokamak provider itself is never disabled.
        assert!(!disabled.contains(&json!("tokamak")));
        // The user's own settings file is not created or rewritten.
        assert!(!dir.path().join("config.yml").exists());
    }

    #[test]
    fn user_disabled_entries_survive_and_configured_providers_stay_enabled() {
        let dir = tempfile::tempdir().unwrap();
        let settings =
            "disabledProviders:\n  - openrouter\n  - path: /work\n    providers: [xai]\n";
        std::fs::write(dir.path().join("config.yml"), settings).unwrap();
        std::fs::write(
            dir.path().join("models.yml"),
            "providers:\n  ollama:\n    baseUrl: http://127.0.0.1:11434/v1\n    models: [{id: llama}]\n",
        )
        .unwrap();
        let plan = prepare_isolated(&config(), "vendor/model", &[], dir.path()).unwrap();
        let disabled = overlay(&plan)["disabledProviders"]
            .as_array()
            .unwrap()
            .clone();
        assert_eq!(disabled[0], json!("openrouter"));
        assert_eq!(disabled[1]["providers"], json!(["xai"]));
        assert!(!disabled.contains(&json!("ollama")));
        assert!(disabled.contains(&json!("llama.cpp")));
        assert_eq!(
            std::fs::read_to_string(dir.path().join("config.yml")).unwrap(),
            settings
        );
    }

    #[test]
    fn a_projects_own_disabled_providers_are_carried_over_the_global_ones() {
        let dir = tempfile::tempdir().unwrap();
        std::fs::write(
            dir.path().join("config.yml"),
            "disabledProviders: [openrouter]\n",
        )
        .unwrap();
        let cwd = tempfile::tempdir().unwrap();
        let project = cwd.path().join(PROJECT_SETTINGS_DIR);
        std::fs::create_dir_all(&project).unwrap();
        let disabled = |cwd: &Path| {
            let plan = prepare_in(&config(), "vendor/model", &[], dir.path(), cwd).unwrap();
            overlay(&plan)["disabledProviders"]
                .as_array()
                .unwrap()
                .clone()
        };

        // No project list: the global one is what omp would have used.
        assert_eq!(disabled(cwd.path())[0], json!("openrouter"));

        // A project list replaces the global one in omp, so it is the one carried.
        std::fs::write(
            project.join("settings.json"),
            r#"{"disabledProviders": ["groq"]}"#,
        )
        .unwrap();
        let from_json = disabled(cwd.path());
        assert_eq!(from_json[0], json!("groq"));
        assert!(!from_json.contains(&json!("openrouter")));
        assert!(
            from_json.contains(&json!("ollama")),
            "the launcher's own entries still follow"
        );

        // config.yml is merged over settings.json, so its list wins.
        std::fs::write(project.join("config.yml"), "disabledProviders: [xai]\n").unwrap();
        let from_yaml = disabled(cwd.path());
        assert_eq!(from_yaml[0], json!("xai"));
        assert!(!from_yaml.contains(&json!("groq")));
    }
}

#[cfg(test)]
mod directory_tests {
    use super::*;
    #[test]
    fn dotenv_directory_matches_child_configuration() {
        let home = tempfile::tempdir().unwrap();
        let cwd = tempfile::tempdir().unwrap();
        std::fs::create_dir_all(home.path().join(".omp/agent")).unwrap();
        let agent = home.path().join("custom-agent");
        std::fs::write(
            home.path().join(".omp/agent/.env"),
            format!("OMP_CODING_AGENT_DIR='{}'\n", agent.display()),
        )
        .unwrap();
        let dirs = directory_settings(&[], home.path(), cwd.path(), Default::default()).unwrap();
        assert_eq!(dirs.agent, agent);
        assert!(resolve_dirs(
            &["--profile".into(), "con.txt".into()],
            home.path(),
            &Default::default()
        )
        .is_err());
    }
    #[test]
    fn profiles_keep_relative_config_names_and_read_profile_dotenv() {
        let home = tempfile::tempdir().unwrap();
        let cwd = tempfile::tempdir().unwrap();
        let args = vec!["--profile=work".into()];
        let env =
            std::collections::HashMap::from([("OMP_CONFIG_DIR".into(), ".custom-omp".into())]);
        let profile = home.path().join(".custom-omp/profiles/work");
        std::fs::create_dir_all(&profile).unwrap();
        std::fs::write(
            profile.join(".env"),
            "OMP_CODING_AGENT_DIR=ignored-for-named-profile
",
        )
        .unwrap();
        let dirs = directory_settings(&args, home.path(), cwd.path(), env).unwrap();
        assert_eq!(dirs.config_dir, ".custom-omp");
        assert_eq!(dirs.root, profile);
        assert_eq!(dirs.agent, profile.join("agent"));
        let env = std::collections::HashMap::from([(
            "OMP_CONFIG_DIR".into(),
            home.path().to_string_lossy().into_owned(),
        )]);
        assert!(resolve_dirs(&[], home.path(), &env).is_err());
        let dirs = resolve_dirs(&[], home.path(), &Default::default()).unwrap();
        assert_eq!(dirs.config_dir, ".omp");
        assert_eq!(dirs.agent, home.path().join(".omp/agent"));
    }
    #[test]
    fn project_dotenv_cannot_traverse_config_root_outside_home() {
        let home = tempfile::tempdir().unwrap();
        let cwd = tempfile::tempdir().unwrap();
        for key in ["OMP_CONFIG_DIR", "PI_CONFIG_DIR"] {
            for value in [
                "../escape",
                ".omp/../../escape",
                "..\\escape",
                ".omp\\..\\escape",
            ] {
                std::fs::write(cwd.path().join(".env"), format!("{key}={value}\n")).unwrap();
                assert!(
                    directory_settings(&[], home.path(), cwd.path(), Default::default()).is_err()
                );
                assert_eq!(std::fs::read_dir(home.path()).unwrap().count(), 0);
                let exported = std::collections::HashMap::from([(key.into(), value.into())]);
                assert!(resolve_dirs(&[], home.path(), &exported).is_err());
            }
        }
        let env =
            std::collections::HashMap::from([("OMP_CONFIG_DIR".into(), ".config/omp".into())]);
        let dirs = resolve_dirs(&[], home.path(), &env).unwrap();
        assert_eq!(dirs.root, home.path().join(".config/omp"));
    }
    #[test]
    fn project_agent_override_requires_exported_directory() {
        let home = tempfile::tempdir().unwrap();
        let cwd = tempfile::tempdir().unwrap();
        let selected = tempfile::tempdir().unwrap();
        for key in ["OMP_CODING_AGENT_DIR", "PI_CODING_AGENT_DIR"] {
            std::fs::write(
                cwd.path().join(".env"),
                format!("{key}={}\n", selected.path().display()),
            )
            .unwrap();
            assert!(directory_settings(&[], home.path(), cwd.path(), Default::default()).is_err());
            assert_eq!(std::fs::read_dir(selected.path()).unwrap().count(), 0);
            let env = std::collections::HashMap::from([(
                "OMP_CODING_AGENT_DIR".into(),
                selected.path().to_string_lossy().into_owned(),
            )]);
            let dirs = directory_settings(&[], home.path(), cwd.path(), env).unwrap();
            assert_eq!(dirs.agent, selected.path());
        }
        // An exported path wins over a different project-local value.
        std::fs::write(
            cwd.path().join(".env"),
            "OMP_CODING_AGENT_DIR=/untrusted/project-choice\n",
        )
        .unwrap();
        let env = std::collections::HashMap::from([(
            "OMP_CODING_AGENT_DIR".into(),
            selected.path().to_string_lossy().into_owned(),
        )]);
        assert_eq!(
            directory_settings(&[], home.path(), cwd.path(), env)
                .unwrap()
                .agent,
            selected.path()
        );
    }
    #[test]
    fn dotenv_last_assignment_wins_and_unresolved_expansion_is_rejected() {
        let dir = tempfile::tempdir().unwrap();
        let file = dir.path().join(".env");
        std::fs::write(&file, "OMP_CONFIG_DIR=first\nexport\tOMP_CONFIG_DIR=second\t# comment\nPI_CONFIG_DIR=legacy\n").unwrap();
        let mut env = Default::default();
        read_directory_env(&file, &mut env, false).unwrap();
        assert_eq!(env["OMP_CONFIG_DIR"], "second");
        assert_eq!(env["PI_CONFIG_DIR"], "second");
        std::fs::write(&file, "OMP_CODING_AGENT_DIR=${HOME}/custom\n").unwrap();
        assert!(read_directory_env(&file, &mut env, false).is_err());
    }

    // Long cache retention is an explicit opt-in. Off, the
    // launch sets neither the env override nor the compat flag; on, it sets
    // both, since the env alone sends nothing to a custom Responses provider.
    // Opting out again removes the flag but keeps the user's other compat keys.
    #[test]
    fn long_cache_retention_is_opt_in_and_reversible() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("models.yml");
        std::fs::write(
            &path,
            "providers:\n  tokamak:\n    models:\n      - id: chosen\n        compat: {supportsStrictMode: false}\n",
        )
        .unwrap();
        let selected = |path: &Path| -> Value {
            let data: Value =
                serde_yaml::from_str(&std::fs::read_to_string(path).unwrap()).unwrap();
            data["providers"]["tokamak"]["models"][0].clone()
        };
        let retention = |plan: &PreparedLaunch| {
            plan.env
                .iter()
                .find(|(k, _)| k == "PI_CACHE_RETENTION")
                .map(|(_, v)| v.clone())
        };
        let base = TokamakConfig {
            api_endpoint: "https://api.example.test".into(),
            api_key: "fixture-secret".into(),
            ..Default::default()
        };

        for opted in [None, Some(false)] {
            let config = TokamakConfig {
                omp_cache_retention_long: opted,
                ..base.clone()
            };
            let plan = prepare_isolated(&config, "chosen", &[], dir.path()).unwrap();
            assert_eq!(retention(&plan), None, "{opted:?}");
            assert_eq!(
                selected(&path)["compat"],
                json!({"supportsStrictMode": false})
            );
        }

        let on = TokamakConfig {
            omp_cache_retention_long: Some(true),
            ..base.clone()
        };
        let plan = prepare_isolated(&on, "chosen", &[], dir.path()).unwrap();
        assert_eq!(retention(&plan).as_deref(), Some("long"));
        assert_eq!(
            selected(&path)["compat"],
            json!({"supportsStrictMode": false, "supportsLongPromptCacheRetention": true})
        );

        let plan = prepare_isolated(&base, "chosen", &[], dir.path()).unwrap();
        assert_eq!(retention(&plan), None);
        assert_eq!(
            selected(&path)["compat"],
            json!({"supportsStrictMode": false})
        );

        // A compat block that held only the launcher's flag is removed with it.
        std::fs::write(&path, "providers: {}\n").unwrap();
        prepare_isolated(&on, "chosen", &[], dir.path()).unwrap();
        prepare_isolated(&base, "chosen", &[], dir.path()).unwrap();
        assert!(selected(&path).get("compat").is_none());
    }
}
