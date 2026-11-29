use super::{config_files, external::PreparedLaunch};
use crate::config::TokamakConfig;
use serde_json::{json, Value};
use std::path::Path;

fn managed(entry: &Value) -> bool {
    entry["displayName"] == "Tokamak"
        && (entry["apiKey"] == "${TOKAMAK_API_KEY}"
            || (entry["provider"] == "generic-chat-completion-api"
                && entry["extraHeaders"].as_object().is_some_and(|headers| {
                    headers.iter().any(|(name, value)| {
                        name.eq_ignore_ascii_case("X-Client-Name") && value == "droid"
                    })
                })))
}

pub fn merge(mut settings: Value, config: &TokamakConfig, model: &str) -> Result<Value, String> {
    if !settings.is_object() {
        return Err("Droid settings must be an object".into());
    }
    if model.trim().is_empty() {
        return Err("Select a model with --model <catalog-id>".into());
    }
    config_files::object_field(&mut settings, "sessionDefaultSettings")?;
    if settings.get("customModels").is_none() {
        settings["customModels"] = json!([]);
    }
    let models = settings["customModels"]
        .as_array_mut()
        .ok_or("customModels must be an array")?;
    if models.iter().any(|m| !m.is_object()) {
        return Err("Every customModels entry must be an object".into());
    }
    if models.iter().filter(|entry| managed(entry)).count() > 1 {
        return Err(
            "Multiple Tokamak Droid entries found; resolve the duplicate settings before launching"
                .into(),
        );
    }
    let index = models.iter().position(managed).unwrap_or_else(|| {
        models.push(json!({}));
        models.len() - 1
    });
    if models
        .iter()
        .enumerate()
        .any(|(other, entry)| other != index && entry["model"] == model)
    {
        return Err("Another Droid custom model already uses this model ID; choose a distinct Tokamak catalog ID to avoid ambiguous routing".into());
    }
    // Droid derives IDs from display name and its occurrence count. Reserve
    // one unambiguous label rather than guessing which invalid/legacy entries
    // the native loader will filter before counting duplicate names.
    if models.iter().enumerate().any(|(other, entry)| {
        other != index
            && entry["displayName"]
                .as_str()
                .or_else(|| entry["model"].as_str())
                .is_some_and(|name| name.trim() == "Tokamak")
    }) {
        return Err("Another Droid custom model already uses the Tokamak display name; rename that entry before launching".into());
    }
    let id = "custom:Tokamak-0";
    let entry = &mut models[index];
    entry["model"] = json!(model);
    entry["displayName"] = json!("Tokamak");
    entry["baseUrl"] = json!(format!(
        "{}/v1",
        super::agents::normalize_api_endpoint(&config.api_endpoint)
    ));
    entry["apiKey"] = json!("${TOKAMAK_API_KEY}");
    entry["provider"] = json!("generic-chat-completion-api");
    // A previous authentication helper or cloud provider must not supersede this key.
    for field in [
        "apiKeyHelper",
        "apiKeyHelperTtlMs",
        "bedrock",
        "authMode",
        "id",
        "index",
    ] {
        entry.as_object_mut().unwrap().remove(field);
    }
    if let Some(headers) = entry.get_mut("extraHeaders") {
        let headers = headers
            .as_object_mut()
            .ok_or("Droid extraHeaders must be an object")?;
        headers.retain(|key, _| {
            !["authorization", "api-key", "x-api-key"]
                .iter()
                .any(|auth| key.eq_ignore_ascii_case(auth))
        });
    }
    config_files::set_client_header(entry, "extraHeaders", "droid")?;
    // Current documented default plus the older session-default shape used by
    // existing clients. Invocation also passes --model to avoid default drift.
    settings["model"] = json!(id);
    settings["sessionDefaultSettings"]["model"] = json!(id);
    Ok(settings)
}

pub fn prepare(
    config: &TokamakConfig,
    model: &str,
    args: &[String],
    path: &Path,
) -> Result<PreparedLaunch, String> {
    let settings = merge(config_files::read_object(path)?, config, model)?;
    config_files::write_with_backup(
        path,
        &serde_json::to_vec_pretty(&settings).map_err(|e| e.to_string())?,
    )?;
    let mut plan = PreparedLaunch::new(&[]);
    // Droid dispatches subcommands before parsing their options. Leading
    // --model hides `exec`/--version from that dispatch and opens the TUI.
    let offset = usize::from(args.first().is_some_and(|arg| arg == "exec"));
    plan.args.extend_from_slice(&args[..offset]);
    // Recheck this list against native help on every Droid upgrade. A first
    // positional argument may also be an interactive prompt, so it cannot
    // safely be classified as a subcommand merely because it is not `exec`.
    let native_command = args.first().is_some_and(|arg| {
        matches!(
            arg.as_str(),
            "resume"
                | "daemon"
                | "search"
                | "find"
                | "update"
                | "mcp"
                | "plugin"
                | "computer"
                | "doctor"
                | "help"
        )
    });
    let informational = args
        .iter()
        .take_while(|arg| arg.as_str() != "--")
        .any(|arg| matches!(arg.as_str(), "--help" | "-h" | "--version" | "-V"));
    if !informational && !native_command {
        plan.args
            .extend(["--model".into(), settings["model"].as_str().unwrap().into()]);
    }
    plan.args.extend_from_slice(&args[offset..]);
    plan.set("TOKAMAK_API_KEY", config.api_key.clone());
    plan.droid_credentials = Some((path.to_path_buf(), config.api_key.clone()));
    Ok(plan)
}

/// Some Droid versions persist the expanded environment key during startup.
/// Restore only this invocation's exact credential on our marked entry, leaving
/// native normalization and unrelated/user-edited fields intact.
pub fn cleanup_credentials(path: &Path, key: &str) -> Result<(), String> {
    if key.is_empty() || !path.exists() {
        return Ok(());
    }
    let mut settings = config_files::read_object(path)?;
    let mut changed = false;
    if let Some(models) = settings["customModels"].as_array_mut() {
        for entry in models {
            if managed(entry) && entry["apiKey"] == key {
                entry["apiKey"] = json!("${TOKAMAK_API_KEY}");
                changed = true;
            }
        }
    }
    if changed {
        config_files::write_private(
            path,
            &serde_json::to_vec_pretty(&settings).map_err(|e| e.to_string())?,
        )?;
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn native_normalization_does_not_duplicate_the_managed_model_or_keep_expanded_key() {
        let config = TokamakConfig {
            api_key: "rotated-key".into(),
            ..Default::default()
        };
        let mut settings = merge(json!({}), &config, "old").unwrap();
        settings["customModels"][0]["apiKey"] = json!("previous-key");
        settings["customModels"][0]["id"] = json!("custom:Tokamak-0");
        settings["customModels"][0]["index"] = json!(0);
        let mut refreshed = merge(settings, &config, "new").unwrap();
        assert_eq!(refreshed["customModels"].as_array().unwrap().len(), 1);
        assert_eq!(refreshed["customModels"][0]["model"], "new");
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("settings.json");
        refreshed["customModels"][0]["apiKey"] = json!("rotated-key");
        refreshed["customModels"][0]["id"] = json!("custom:Tokamak-0");
        refreshed["customModels"]
            .as_array_mut()
            .unwrap()
            .push(json!({"displayName":"Personal","apiKey":"rotated-key"}));
        config_files::write_private(&path, refreshed.to_string().as_bytes()).unwrap();
        cleanup_credentials(&path, &config.api_key).unwrap();
        let cleaned = config_files::read_object(&path).unwrap();
        assert_eq!(cleaned["customModels"][0]["apiKey"], "${TOKAMAK_API_KEY}");
        assert_eq!(cleaned["customModels"][0]["id"], "custom:Tokamak-0");
        assert_eq!(cleaned["customModels"][1]["apiKey"], "rotated-key");
        // A concurrent credential edit is not overwritten.
        cleanup_credentials(&path, "another-key").unwrap();
        assert_eq!(config_files::read_object(&path).unwrap(), cleaned);
    }

    #[test]
    fn informational_flags_reach_native_dispatch_and_duplicate_markers_are_refused() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("settings.json");
        for args in [
            vec!["--version".into()],
            vec!["exec".into(), "--help".into()],
            vec!["mcp".into(), "list".into()],
            vec!["resume".into(), "saved-session".into()],
        ] {
            assert_eq!(
                prepare(&Default::default(), "m", &args, &path)
                    .unwrap()
                    .args,
                args
            );
        }
        let entry = json!({"displayName":"Tokamak","apiKey":"${TOKAMAK_API_KEY}"});
        assert!(merge(
            json!({"customModels":[entry.clone(),entry]}),
            &Default::default(),
            "m"
        )
        .is_err());
        assert!(merge(
            json!({"customModels":[{"model":"other","displayName":"Tokamak"}]}),
            &Default::default(),
            "m",
        )
        .is_err());
    }
    #[test]
    fn merge_keeps_user_models_and_settings_and_updates_once() {
        let config = TokamakConfig {
            api_endpoint: "https://api.example.test".into(),
            api_key: "fixture-secret".into(),
            ..Default::default()
        };
        let original = json!({"customModels":[{"model":"other","extraArgs":{"temperature":0.2}}],"sessionDefaultSettings":{"reasoningEffort":"high"},"permissions":{"mode":"ask"}});
        let first = merge(original.clone(), &config, "vendor/model").unwrap();
        let second = merge(first.clone(), &config, "vendor/model").unwrap();
        assert_eq!(first, second);
        assert!(first["customModels"][1].get("index").is_none());
        assert!(first["customModels"][1].get("id").is_none());
        assert_eq!(first["customModels"][0], original["customModels"][0]);
        assert_eq!(first["sessionDefaultSettings"]["model"], "custom:Tokamak-0");
        assert_eq!(first["sessionDefaultSettings"]["reasoningEffort"], "high");
        assert_eq!(first["permissions"], original["permissions"]);
        assert!(!first.to_string().contains("fixture-secret"));
        assert!(merge(json!({"customModels":{}}), &config, "m").is_err());
    }
    #[test]
    fn backup_retains_original_and_bad_config_is_not_replaced() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("settings.json");
        std::fs::write(&path, "{\"theme\":\"dark\"}").unwrap();
        prepare(&Default::default(), "m", &[], &path).unwrap();
        prepare(&Default::default(), "n", &[], &path).unwrap();
        assert_eq!(
            std::fs::read_to_string(path.with_extension("json.tokamak-backup")).unwrap(),
            "{\"theme\":\"dark\"}"
        );
        std::fs::write(&path, "invalid").unwrap();
        assert!(prepare(&Default::default(), "m", &[], &path).is_err());
        assert_eq!(std::fs::read_to_string(path).unwrap(), "invalid");
    }
    #[test]
    fn refresh_preserves_capabilities_and_filters_only_stale_auth_headers() {
        let config = TokamakConfig {
            api_key: "fixture-secret".into(),
            api_endpoint: "https://api.example.test".into(),
            ..Default::default()
        };
        let settings = json!({"model":"old", "customModels":[{"displayName":"Tokamak", "apiKey":"${TOKAMAK_API_KEY}", "model":"old", "provider":"anthropic",
            "maxOutputTokens":12345, "noImageSupport":false, "extraArgs":{"reasoning_effort":"high"},
            "extraHeaders":{"Authorization":"stale", "X-API-Key":"stale", "X-CLIENT-NAME":"old-client", "X-Feature":"yes"},
            "apiKeyHelper":"stale-helper", "apiKeyHelperTtlMs":3000, "bedrock":{}, "authMode":"bearer"}],
            "sessionDefaultSettings":{"specModeModel":"custom-spec", "autonomyLevel":"off"}});
        let result = merge(settings.clone(), &config, "new/model").unwrap();
        let model = &result["customModels"][0];
        assert_eq!(
            model["extraHeaders"],
            json!({"X-Feature":"yes", "X-Client-Name":"droid", "X-Tokamak-Launch-Id": super::super::telemetry::launch_id()})
        );
        for key in ["maxOutputTokens", "noImageSupport", "extraArgs"] {
            assert_eq!(model[key], settings["customModels"][0][key]);
        }
        for key in ["apiKeyHelper", "apiKeyHelperTtlMs", "bedrock", "authMode"] {
            assert!(model.get(key).is_none());
        }
        assert_eq!(result["model"], "custom:Tokamak-0");
        assert_eq!(
            result["sessionDefaultSettings"]["specModeModel"],
            "custom-spec"
        );
        assert_eq!(result["sessionDefaultSettings"]["autonomyLevel"], "off");
        assert!(merge(
            json!({"customModels":[{"model":"new/model", "displayName":"Personal"}]}),
            &config,
            "new/model"
        )
        .is_err());
        assert!(merge(json!([]), &config, "m").is_err());
        assert!(merge(json!({}), &config, " ").is_err());
        assert!(merge(json!({"customModels":[false]}), &config, "m").is_err());
    }

    #[test]
    fn launch_passes_selected_model_and_keeps_native_arguments() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("settings.json");
        let args = vec![
            "exec".into(),
            "--auto".into(),
            "low".into(),
            "explain code".into(),
        ];
        let config = TokamakConfig {
            api_key: "fixture-secret".into(),
            ..Default::default()
        };
        let plan = prepare(&config, "chosen", &args, &path).unwrap();
        assert_eq!(&plan.args[..3], &["exec", "--model", "custom:Tokamak-0"]);
        assert_eq!(&plan.args[3..], &args[1..]);
        assert_eq!(
            plan.env,
            vec![("TOKAMAK_API_KEY".into(), "fixture-secret".into())]
        );
        assert!(!std::fs::read_to_string(path)
            .unwrap()
            .contains("fixture-secret"));
        assert!(plan.unset.is_empty());
    }
}
