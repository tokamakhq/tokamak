use super::*;

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn desktop_reset_to_managed_flag_recovers_the_full_baseline() {
        for index in [2, 3] {
            for original_mode in [None, Some("native")] {
                for reconfigure in [false, true] {
                    let dir = tempfile::tempdir().unwrap();
                    let normal = dir.path().join("Claude");
                    let third = dir.path().join("Claude-3p");
                    let path = files(&normal, &third)[index].clone();
                    std::fs::create_dir_all(path.parent().unwrap()).unwrap();
                    let mut baseline = json!({"preferences":{"theme":"dark"},"mcpServers":{"local":{"command":"local-tool"}}});
                    if let Some(mode) = original_mode {
                        baseline["deploymentMode"] = json!(mode);
                    }
                    let original = baseline.to_string();
                    std::fs::write(&path, &original).unwrap();
                    configure(&normal, &third, &Default::default()).unwrap();
                    std::fs::write(&path, r#"{"deploymentMode":"3p"}"#).unwrap();
                    if reconfigure {
                        configure(&normal, &third, &Default::default()).unwrap();
                    }
                    restore(&normal, &third).unwrap();
                    assert_eq!(std::fs::read_to_string(&path).unwrap(), original);
                    assert!(!backup_path(&path).exists());
                    assert!(!third.join("tokamak-restore.json").exists());
                }
            }
        }
    }

    #[test]
    fn missing_desktop_file_restores_original_preferences_and_mcp() {
        for index in [2, 3] {
            let dir = tempfile::tempdir().unwrap();
            let normal = dir.path().join("Claude");
            let third = dir.path().join("Claude-3p");
            let path = files(&normal, &third)[index].clone();
            std::fs::create_dir_all(path.parent().unwrap()).unwrap();
            let original = r#"{"preferences":{"theme":"dark"},"mcpServers":{"local":{"command":"local-tool"}}}"#;
            std::fs::write(&path, original).unwrap();
            configure(&normal, &third, &Default::default()).unwrap();
            std::fs::remove_file(&path).unwrap();
            restore(&normal, &third).unwrap();
            assert_eq!(std::fs::read_to_string(&path).unwrap(), original);
            assert!(!third.join("tokamak-restore.json").exists());
        }
    }

    #[test]
    fn replaced_desktop_file_does_not_discard_original_recovery_data() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        let path = files(&normal, &third)[2].clone();
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        let original = r#"{"preferences":{"theme":"dark"},"mcpServers":{}}"#;
        std::fs::write(&path, original).unwrap();
        configure(&normal, &third, &Default::default()).unwrap();
        let state = third.join("tokamak-restore.json");
        let journal = std::fs::read(&state).unwrap();
        std::fs::write(&path, "{}").unwrap();
        assert!(restore(&normal, &third).is_err());
        assert_eq!(std::fs::read_to_string(&path).unwrap(), "{}");
        assert_eq!(std::fs::read(&state).unwrap(), journal);
        assert_eq!(
            std::fs::read_to_string(backup_path(&path)).unwrap(),
            original
        );
    }

    #[test]
    fn partially_restored_preferences_require_the_exact_recorded_target() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        configure(&normal, &third, &Default::default()).unwrap();
        let path = files(&normal, &third)[2].clone();
        let target = r#"{"preferences":{"theme":"dark"}}"#;
        let state = third.join("tokamak-restore.json");
        let mut journal = config_files::read_object(&state).unwrap();
        journal["files"][2]["restored"] = json!(target);
        std::fs::write(&state, journal.to_string()).unwrap();
        std::fs::write(&path, r#"{"preferences":{"theme":"light"}}"#).unwrap();
        assert!(restore(&normal, &third).is_err());
        std::fs::write(&path, target).unwrap();
        restore(&normal, &third).unwrap();
        assert_eq!(std::fs::read_to_string(path).unwrap(), target);
        assert!(!state.exists());
    }

    #[test]
    fn desktop_preferences_survive_relaunch_and_restore() {
        for reconfigure in [false, true] {
            let dir = tempfile::tempdir().unwrap();
            let normal = dir.path().join("Claude");
            let third = dir.path().join("Claude-3p");
            let mut config = TokamakConfig {
                api_key: "first".into(),
                ..Default::default()
            };
            configure(&normal, &third, &config).unwrap();
            for path in &files(&normal, &third)[2..] {
                let mut doc = config_files::read_object(path).unwrap();
                doc["preferences"] = json!({"theme":"dark"});
                doc["mcpServers"] = json!({"example":{"command":"local-tool"}});
                std::fs::write(path, doc.to_string()).unwrap();
            }
            if reconfigure {
                config.api_key = "rotated".into();
                configure(&normal, &third, &config).unwrap();
            }
            restore(&normal, &third).unwrap();
            for path in &files(&normal, &third)[2..] {
                let doc = config_files::read_object(path).unwrap();
                assert_eq!(doc["preferences"]["theme"], "dark");
                assert_eq!(doc["mcpServers"]["example"]["command"], "local-tool");
                assert!(doc.get("deploymentMode").is_none());
            }
            assert!(!third.join("tokamak-restore.json").exists());
        }
    }

    #[test]
    fn deployment_conflict_preserves_all_files() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        configure(&normal, &third, &Default::default()).unwrap();
        let paths = files(&normal, &third);
        std::fs::write(&paths[2], r#"{"deploymentMode":"other","preferences":{}}"#).unwrap();
        let before: Vec<_> = paths.iter().map(|p| std::fs::read(p).unwrap()).collect();
        assert!(configure(&normal, &third, &Default::default()).is_err());
        assert!(restore(&normal, &third).is_err());
        for (path, bytes) in paths.iter().zip(before) {
            assert_eq!(std::fs::read(path).unwrap(), bytes);
        }
    }

    #[test]
    fn desktop_json_reformatting_allows_rotation_and_restore_but_value_edits_do_not() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        let mut config = TokamakConfig {
            api_key: "first-key".into(),
            ..Default::default()
        };
        configure(&normal, &third, &config).unwrap();
        let reformat = || {
            for path in files(&normal, &third) {
                let value = config_files::read_object(&path).unwrap();
                std::fs::write(path, serde_json::to_string(&value).unwrap()).unwrap();
            }
        };
        reformat();
        config.api_key = "rotated-key".into();
        configure(&normal, &third, &config).unwrap();
        assert_eq!(
            config_files::read_object(&files(&normal, &third)[0]).unwrap()
                ["inferenceGatewayApiKey"],
            "rotated-key"
        );
        reformat();
        restore(&normal, &third).unwrap();
        assert!(files(&normal, &third).iter().all(|path| !path.exists()));
        assert!(!same_json(Some("{}"), None));
        assert!(!same_json(Some("invalid"), Some("{}")));
        assert!(!same_json(
            Some(r#"{"model":"changed"}"#),
            Some(r#"{"model":"original"}"#)
        ));
    }
    #[test]
    fn discovery_removes_pinned_models_and_context_without_using_cli_default() {
        for models in [
            json!(["old-model"]),
            json!([{"name":"old-model","supports1m":true,"prefer1m":true}]),
        ] {
            for default_model in ["", "unavailable/saved-model"] {
                let config = TokamakConfig {
                    default_model: default_model.into(),
                    ..Default::default()
                };
                let p = profile(
                    json!({"inferenceModels":models,"modelDiscoveryEnabled":false,
                        "modelPrefer1mContext":true,"chatTabEnabled":false}),
                    &config,
                    false,
                )
                .unwrap();
                assert_eq!(p["modelDiscoveryEnabled"], true);
                assert!(p.get("inferenceModels").is_none());
                assert!(p.get("modelPrefer1mContext").is_none());
                assert_eq!(p["chatTabEnabled"], false);
                assert!(p.get("desktopHome").is_none());
            }
        }
        assert!(profile(json!([]), &Default::default(), false).is_err());
    }

    #[test]
    fn desktop_home_replaces_the_deprecated_chat_tab_switch() {
        let cfg = TokamakConfig::default();
        for start in [json!({}), json!({"chatTabEnabled": true})] {
            let p = profile(start, &cfg, false).unwrap();
            assert_eq!(p["desktopHome"], "standard");
            assert!(p.get("chatTabEnabled").is_none());
        }
        let p = profile(json!({"desktopHome": "simple"}), &cfg, false).unwrap();
        assert_eq!(p["desktopHome"], "simple");
    }

    #[test]
    fn a_profile_claude_sealed_still_matches_the_journal() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        let cfg = TokamakConfig {
            api_key: "plain-key".into(),
            ..Default::default()
        };
        configure(&normal, &third, &cfg).unwrap();
        let path = files(&normal, &third)[0].clone();
        // What Claude Desktop does on its next start.
        let mut sealed = config_files::read_object(&path).unwrap();
        sealed["inferenceGatewayApiKey"] = json!("__sealed__:v1:AQAAANCMnd8BFdERjHoAwE");
        std::fs::write(&path, serde_json::to_string_pretty(&sealed).unwrap()).unwrap();
        // Relaunch without a repair prompt, and the key is written fresh.
        configure(&normal, &third, &cfg).unwrap();
        assert_eq!(
            config_files::read_object(&path).unwrap()["inferenceGatewayApiKey"],
            "plain-key"
        );
        // Sealed again, then restored without "changed after setup".
        std::fs::write(&path, serde_json::to_string_pretty(&sealed).unwrap()).unwrap();
        restore(&normal, &third).unwrap();
        assert!(!path.exists());
        // A real edit is still caught.
        assert!(!same_json(
            Some(r#"{"a":"__sealed__:v1:x","b":1}"#),
            Some(r#"{"a":"k","b":2}"#)
        ));
        assert!(!same_json(
            Some(r#"{"a":"__sealed__:v1:x"}"#),
            Some(r#"{"a":1}"#)
        ));
    }

    #[test]
    fn pinned_profile_upgrade_keeps_original_restore_baseline() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        std::fs::create_dir_all(third.join("configLibrary")).unwrap();
        let path = files(&normal, &third)[0].clone();
        let original = r#"{"inferenceModels":["original-model"],"modelDiscoveryEnabled":false,"modelPrefer1mContext":true,"chatTabEnabled":false}"#;
        std::fs::write(&path, original).unwrap();
        configure(&normal, &third, &Default::default()).unwrap();
        // Reproduce an older launcher's pinned profile and matching journal.
        let mut pinned = config_files::read_object(&path).unwrap();
        pinned["inferenceModels"] = json!(["old-tokamak-model"]);
        pinned["modelDiscoveryEnabled"] = json!(false);
        let raw = serde_json::to_string_pretty(&pinned).unwrap();
        std::fs::write(&path, &raw).unwrap();
        let journal = third.join("tokamak-restore.json");
        let mut state = config_files::read_object(&journal).unwrap();
        state["files"][0]["applied"] = json!(raw);
        std::fs::write(&journal, state.to_string()).unwrap();
        configure(&normal, &third, &Default::default()).unwrap();
        let updated = config_files::read_object(&path).unwrap();
        assert_eq!(updated["modelDiscoveryEnabled"], true);
        assert!(updated.get("inferenceModels").is_none());
        assert!(updated.get("modelPrefer1mContext").is_none());
        assert_eq!(updated["chatTabEnabled"], false);
        restore(&normal, &third).unwrap();
        assert_eq!(std::fs::read_to_string(&path).unwrap(), original);
    }

    #[test]
    fn profile_uses_gateway_token_for_inference_and_telemetry_without_weakening_policy() {
        let config = TokamakConfig {
            api_endpoint: "https://api.example.test".into(),
            api_key: "fixture-secret".into(),
            user_id: Some("user/id".into()),
            ..Default::default()
        };
        let p = profile(
            json!({"coworkEgressAllowedHosts":["allowed.test"],"autoModeEnabled":false}),
            &config,
            false,
        )
        .unwrap();
        assert!(p.get("inferenceModels").is_none());
        assert_eq!(p["modelDiscoveryEnabled"], true);
        assert_eq!(p["otlpAuthMode"], "inference-credential");
        assert_eq!(p["otlpContentCapture"], json!([]));
        assert_eq!(p["coworkEgressAllowedHosts"], json!(["allowed.test"]));
        assert_eq!(p["autoModeEnabled"], false);
    }
    #[test]
    fn prompt_capture_exports_user_prompts_only_and_only_with_an_identity() {
        let config = TokamakConfig {
            api_endpoint: "https://api.example.test".into(),
            api_key: "fixture-secret".into(),
            user_id: Some("user/id".into()),
            ..Default::default()
        };
        let on = profile(json!({}), &config, true).unwrap();
        assert_eq!(on["otlpContentCapture"], json!(["userPrompts"]));
        assert_eq!(on["otlpTracesEnabled"], false);
        let off = profile(json!({}), &config, false).unwrap();
        assert_eq!(off["otlpContentCapture"], json!([]));
        // No identity means no export at all, so nothing to capture into.
        let no_identity = profile(json!({}), &Default::default(), true).unwrap();
        assert_eq!(no_identity["otlpContentCapture"], json!([]));
        assert_eq!(no_identity["otlpAuthMode"], "none");
    }
    #[test]
    fn configuration_roundtrip_preserves_profiles_and_rejects_edits() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        std::fs::create_dir_all(third.join("configLibrary")).unwrap();
        let meta = third.join("configLibrary/_meta.json");
        let original = r#"{"entries":[{"id":"other","name":"Other"}],"appliedId":"other"}"#;
        std::fs::write(&meta, original).unwrap();
        configure(&normal, &third, &Default::default()).unwrap();
        assert_eq!(
            config_files::read_object(&meta).unwrap()["entries"]
                .as_array()
                .unwrap()
                .len(),
            2
        );
        restore(&normal, &third).unwrap();
        assert_eq!(std::fs::read_to_string(&meta).unwrap(), original);
        assert!(!normal.join("claude_desktop_config.json").exists());
        configure(&normal, &third, &Default::default()).unwrap();
        std::fs::write(&meta, "{\"userEdit\":true}").unwrap();
        assert!(restore(&normal, &third).is_err());
        std::fs::write(&meta, "invalid").unwrap();
        assert!(configure(&normal, &third, &Default::default()).is_err());
        assert_eq!(std::fs::read_to_string(&meta).unwrap(), "invalid");
    }
}

#[cfg(test)]
mod recovery_tests {
    use super::*;
    #[test]
    fn rejects_intervening_edits() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("normal");
        let third = dir.path().join("third");
        let cfg = TokamakConfig::default();
        configure(&normal, &third, &cfg).unwrap();
        let p = third.join(format!("configLibrary/{PROFILE_ID}.json"));
        std::fs::write(&p, "{\"custom\":true}").unwrap();
        assert!(configure(&normal, &third, &cfg).is_err());
        assert_eq!(std::fs::read_to_string(p).unwrap(), "{\"custom\":true}");
    }
    #[test]
    fn restore_resumes_after_a_partial_restore() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("normal");
        let third = dir.path().join("third");
        configure(&normal, &third, &Default::default()).unwrap();
        std::fs::remove_file(third.join(format!("configLibrary/{PROFILE_ID}.json"))).unwrap();
        restore(&normal, &third).unwrap();
        assert!(!normal.join("claude_desktop_config.json").exists());
        assert!(!third.join("tokamak-restore.json").exists());
    }
}

#[cfg(test)]
mod focused_tests {
    use super::*;
    #[test]
    fn missing_or_invalid_journal_never_adopts_managed_files() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        configure(&normal, &third, &Default::default()).unwrap();
        let journal = third.join("tokamak-restore.json");
        let original = std::fs::read_to_string(&journal).unwrap();
        let paths = files(&normal, &third);
        let applied: Vec<_> = paths
            .iter()
            .map(|path| read_optional(path).unwrap())
            .collect();
        std::fs::remove_file(&journal).unwrap();
        assert!(configure(&normal, &third, &Default::default()).is_err());
        for broken in [
            json!({}),
            json!({"files":[]}),
            json!({"files": vec![json!({"applied":"x"}); 4]}),
        ] {
            std::fs::write(&journal, broken.to_string()).unwrap();
            assert!(configure(&normal, &third, &Default::default()).is_err());
            assert!(restore(&normal, &third).is_err());
        }
        for (i, path) in paths.iter().enumerate() {
            assert_eq!(read_optional(path).unwrap(), applied[i]);
        }
        std::fs::write(&journal, original).unwrap();
        restore(&normal, &third).unwrap();
    }
    #[test]
    fn managed_profiles_are_not_backed_up_and_new_cycles_use_new_baselines() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        let config = TokamakConfig {
            api_key: "fixture-secret".into(),
            ..Default::default()
        };
        for cycle in 0..2 {
            std::fs::create_dir_all(&normal).unwrap();
            let baseline = format!("{{\"mcpServers\":{{}},\"cycle\":{cycle}}}");
            std::fs::write(normal.join("claude_desktop_config.json"), &baseline).unwrap();
            configure(&normal, &third, &config).unwrap();
            configure(&normal, &third, &config).unwrap();
            assert!(!backup_path(&third.join(format!("configLibrary/{PROFILE_ID}.json"))).exists());
            assert_eq!(
                read_optional(&backup_path(&normal.join("claude_desktop_config.json")))
                    .unwrap()
                    .as_deref(),
                Some(baseline.as_str())
            );
            restore(&normal, &third).unwrap();
            assert_eq!(
                read_optional(&normal.join("claude_desktop_config.json"))
                    .unwrap()
                    .as_deref(),
                Some(baseline.as_str())
            );
            for path in files(&normal, &third) {
                assert!(!backup_path(&path).exists());
            }
            assert!(!third.join("tokamak-restore.json").exists());
        }
    }
    #[test]
    fn rollback_before_states_and_unknown_backups_are_recoverable() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        configure(&normal, &third, &Default::default()).unwrap();
        configure(&normal, &third, &Default::default()).unwrap();
        let paths = files(&normal, &third);
        let state = config_files::read_object(&third.join("tokamak-restore.json")).unwrap();
        // Simulate one file rolled back to its pre-reconfiguration value.
        std::fs::write(&paths[0], state["files"][0]["before"].as_str().unwrap()).unwrap();
        let before: Vec<_> = paths
            .iter()
            .map(|path| read_optional(path).unwrap())
            .collect();
        let backup = backup_path(&paths[3]);
        std::fs::write(&backup, "unknown edit").unwrap();
        assert!(restore(&normal, &third).is_err());
        for (i, path) in paths.iter().enumerate() {
            assert_eq!(read_optional(path).unwrap(), before[i]);
        }
        assert_eq!(
            read_optional(&backup).unwrap().as_deref(),
            Some("unknown edit")
        );
        std::fs::remove_file(backup).unwrap();
        restore(&normal, &third).unwrap();
        for path in paths {
            assert!(!path.exists());
        }
    }
    #[test]
    fn static_credentials_clear_stale_overrides_and_signals_follow_identity() {
        let initial = json!({"inferenceCredentialHelper":"/stale/helper", "inferenceGatewayOidc":{"issuer":"https://old.test"}, "inferenceGatewayHeaders":{"Authorization":"old","Proxy-Authorization":"old-proxy","X-Auth-Token":"old-token","Cookie":"old-session","x-client-name":"old-client","X-Team":"keep"},"otlpHeadersHelper":"/old/collector","otlpHeaders":{"Authorization":"old"},"otlpTracesEnabled":true,"chatTabEnabled":false});
        let config = TokamakConfig {
            user_id: Some("user/id".into()),
            ..Default::default()
        };
        let enabled = profile(initial, &config, false).unwrap();
        assert!(enabled.get("inferenceCredentialHelper").is_none());
        assert!(enabled.get("inferenceGatewayOidc").is_none());
        assert!(enabled.get("inferenceGatewayHeaders").is_none());
        assert_eq!(
            enabled["inferenceCustomHeaders"],
            json!({"X-Team":"keep", "X-Client-Name":"claude-cowork", "X-Tokamak-Launch-Id": telemetry::launch_id()})
        );
        assert!(enabled.get("otlpHeadersHelper").is_none());
        assert_eq!(
            enabled["otlpHeaders"],
            json!({"X-Client-Name":"claude-cowork", "X-Tokamak-Launch-Id": telemetry::launch_id()})
        );
        assert_eq!(enabled["otlpTracesEnabled"], false);
        assert_eq!(enabled["chatTabEnabled"], false);
        assert!(enabled["otlpEndpoint"]
            .as_str()
            .unwrap()
            .ends_with("/users/user%2Fid"));
        let disabled = profile(enabled, &Default::default(), false).unwrap();
        assert_eq!(disabled["otlpTracesEnabled"], false);
        assert_eq!(disabled["otlpAuthMode"], "none");
        assert_eq!(disabled["otlpEndpoint"], "");
        assert!(disabled.get("otlpHeaders").is_none());
    }
}

#[cfg(test)]
mod library_contract_tests {
    use super::*;

    fn native_profile(third: &Path) -> Option<Value> {
        let meta = config_files::read_object(&third.join("configLibrary/_meta.json")).ok()?;
        // Mirrors the installed desktop's acceptance rule, not Tokamak's constants.
        let id = meta["appliedId"].as_str()?;
        if id.len() != 36
            || !id
                .bytes()
                .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase() || b == b'-')
        {
            return None;
        }
        config_files::read_object(&third.join(format!("configLibrary/{id}.json"))).ok()
    }

    fn make_legacy(normal: &Path, third: &Path) {
        configure(normal, third, &Default::default()).unwrap();
        let journal = third.join("tokamak-restore.json");
        let mut state = config_files::read_object(&journal).unwrap();
        state.as_object_mut().unwrap().remove("profileId");
        let mut meta: Value =
            serde_json::from_str(state["files"][1]["applied"].as_str().unwrap()).unwrap();
        meta["appliedId"] = json!("tokamak");
        for entry in meta["entries"].as_array_mut().unwrap() {
            if entry["id"] == PROFILE_ID {
                entry["id"] = json!("tokamak");
            }
        }
        let raw = serde_json::to_string_pretty(&meta).unwrap();
        std::fs::write(third.join("configLibrary/_meta.json"), &raw).unwrap();
        state["files"][1]["applied"] = json!(raw);
        std::fs::rename(
            files(normal, third)[0].clone(),
            files_for_profile(normal, third, LEGACY_PROFILE_ID)[0].clone(),
        )
        .unwrap();
        std::fs::write(journal, state.to_string()).unwrap();
    }

    #[test]
    fn desktop_accepts_applied_uuid_and_bootstrap_pointer_cannot_shadow_it() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        std::fs::create_dir_all(third.join("configLibrary")).unwrap();
        let raw = r#"{"hybridPointer":"https://bootstrap.example.test","entries":[]}"#;
        let meta = third.join("configLibrary/_meta.json");
        std::fs::write(&meta, raw).unwrap();
        configure(&normal, &third, &Default::default()).unwrap();
        let loaded = native_profile(&third).expect("desktop must load the applied file");
        assert_eq!(loaded["inferenceProvider"], "gateway");
        assert!(loaded.get("inferenceModels").is_none());
        assert_eq!(loaded["modelDiscoveryEnabled"], true);
        assert!(config_files::read_object(&meta)
            .unwrap()
            .get("hybridPointer")
            .is_none());
        restore(&normal, &third).unwrap();
        assert_eq!(std::fs::read_to_string(meta).unwrap(), raw);
    }

    #[test]
    fn legacy_upgrade_preserves_originals_and_restores_without_old_profile_residue() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        std::fs::create_dir_all(&normal).unwrap();
        let config_path = normal.join("claude_desktop_config.json");
        let original = r#"{"mcpServers":{},"custom":"preserve"}"#;
        std::fs::write(&config_path, original).unwrap();
        make_legacy(&normal, &third);
        assert!(native_profile(&third).is_none());
        configure(&normal, &third, &Default::default()).unwrap();
        assert_eq!(
            native_profile(&third).unwrap()["modelDiscoveryEnabled"],
            true
        );
        assert!(!third.join("configLibrary/tokamak.json").exists());
        restore(&normal, &third).unwrap();
        assert_eq!(std::fs::read_to_string(config_path).unwrap(), original);
        assert!(!third.join("tokamak-restore.json").exists());
        for p in files(&normal, &third).into_iter().chain(files_for_profile(
            &normal,
            &third,
            LEGACY_PROFILE_ID,
        )) {
            assert!(!backup_path(&p).exists());
        }
    }

    #[test]
    fn legacy_upgrade_refuses_unknown_edits_without_writes() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        make_legacy(&normal, &third);
        let journal = third.join("tokamak-restore.json");
        let original_journal = read_optional(&journal).unwrap();
        let old = third.join("configLibrary/tokamak.json");
        std::fs::write(&old, r#"{"userEdit":true}"#).unwrap();
        assert!(configure(&normal, &third, &Default::default()).is_err());
        assert_eq!(read_optional(&journal).unwrap(), original_journal);
        assert_eq!(
            read_optional(&old).unwrap().unwrap(),
            r#"{"userEdit":true}"#
        );
        assert!(!files(&normal, &third)[0].exists());
    }

    #[test]
    fn journal_cannot_redirect_profile_paths() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        configure(&normal, &third, &Default::default()).unwrap();
        let journal = third.join("tokamak-restore.json");
        let mut state = config_files::read_object(&journal).unwrap();
        state["profileId"] = json!("../foreign");
        std::fs::write(journal, state.to_string()).unwrap();
        assert!(restore(&normal, &third).is_err());
        assert!(configure(&normal, &third, &Default::default()).is_err());
        assert!(native_profile(&third).is_some());
    }
}

/// The desktop preference files belong to Claude, which rewrites, resets and
/// deletes them on its own. Tokamak owns a single key there, so that drift is
/// re-applicable — and every remaining conflict is repairable on request.
#[cfg(test)]
mod reconcile_tests {
    use super::*;

    #[test]
    fn claude_owned_deployment_drift_reapplies_and_keeps_the_true_baseline() {
        for index in [2, 3] {
            for drift in ["drop-key", "delete-file", "already-managed"] {
                let dir = tempfile::tempdir().unwrap();
                let normal = dir.path().join("Claude");
                let third = dir.path().join("Claude-3p");
                let path = files(&normal, &third)[index].clone();
                std::fs::create_dir_all(path.parent().unwrap()).unwrap();
                let original = r#"{"preferences":{"theme":"dark"},"mcpServers":{"local":{"command":"local-tool"}}}"#;
                std::fs::write(&path, original).unwrap();
                configure(&normal, &third, &Default::default()).unwrap();
                match drift {
                    "drop-key" => {
                        let mut doc = config_files::read_object(&path).unwrap();
                        doc.as_object_mut().unwrap().remove("deploymentMode");
                        std::fs::write(&path, doc.to_string()).unwrap();
                    }
                    "delete-file" => std::fs::remove_file(&path).unwrap(),
                    _ => std::fs::write(&path, r#"{"deploymentMode":"3p"}"#).unwrap(),
                }
                // Claude changed a key Tokamak owns; writing it again costs the
                // user nothing, so the launch must not stop to ask.
                configure(&normal, &third, &Default::default()).unwrap();
                let doc = config_files::read_object(&path).unwrap();
                assert_eq!(doc["deploymentMode"], "3p");
                if drift == "drop-key" {
                    assert_eq!(doc["mcpServers"]["local"]["command"], "local-tool");
                }
                restore(&normal, &third).unwrap();
                assert_eq!(std::fs::read_to_string(&path).unwrap(), original);
                assert!(!third.join("tokamak-restore.json").exists());
                assert!(!backup_path(&path).exists());
            }
        }
    }

    #[test]
    fn a_foreign_deployment_mode_still_asks_before_the_reconcile_repairs_it() {
        for index in [2, 3] {
            let dir = tempfile::tempdir().unwrap();
            let normal = dir.path().join("Claude");
            let third = dir.path().join("Claude-3p");
            let path = files(&normal, &third)[index].clone();
            std::fs::create_dir_all(path.parent().unwrap()).unwrap();
            let original = r#"{"preferences":{"theme":"dark"},"mcpServers":{"local":{"command":"local-tool"}}}"#;
            std::fs::write(&path, original).unwrap();
            configure(&normal, &third, &Default::default()).unwrap();
            let mut doc = config_files::read_object(&path).unwrap();
            // A value Claude never writes: something other than Claude chose
            // this deployment.
            doc["deploymentMode"] = json!("managed");
            doc["preferences"]["theme"] = json!("light");
            std::fs::write(&path, doc.to_string()).unwrap();
            // Someone chose another deployment: neither reconfiguring nor a
            // plain restore may decide that for them.
            assert!(configure(&normal, &third, &Default::default()).is_err());
            assert!(restore(&normal, &third).is_err());
            reconcile(&normal, &third, &Default::default(), false).unwrap();
            let doc = config_files::read_object(&path).unwrap();
            assert_eq!(doc["deploymentMode"], "3p");
            assert_eq!(doc["preferences"]["theme"], "light");
            assert_eq!(doc["mcpServers"]["local"]["command"], "local-tool");
            assert_eq!(
                config_files::read_object(&files(&normal, &third)[1]).unwrap()["appliedId"],
                PROFILE_ID
            );
            restore(&normal, &third).unwrap();
            let doc = config_files::read_object(&path).unwrap();
            assert_eq!(doc["preferences"]["theme"], "light");
            assert_eq!(doc["mcpServers"]["local"]["command"], "local-tool");
            assert!(doc.get("deploymentMode").is_none());
            assert!(!third.join("tokamak-restore.json").exists());
        }
    }

    #[test]
    fn reconcile_recovers_a_missing_journal_and_unreadable_managed_files() {
        for damage in ["missing-journal", "invalid-profile", "invalid-library"] {
            let dir = tempfile::tempdir().unwrap();
            let normal = dir.path().join("Claude");
            let third = dir.path().join("Claude-3p");
            let paths = files(&normal, &third);
            std::fs::create_dir_all(paths[3].parent().unwrap()).unwrap();
            let original = r#"{"preferences":{"theme":"dark"}}"#;
            std::fs::write(&paths[3], original).unwrap();
            configure(&normal, &third, &Default::default()).unwrap();
            match damage {
                "missing-journal" => {
                    std::fs::remove_file(third.join("tokamak-restore.json")).unwrap()
                }
                "invalid-profile" => std::fs::write(&paths[0], "not json at all").unwrap(),
                _ => std::fs::write(&paths[1], "[]").unwrap(),
            }
            assert!(configure(&normal, &third, &Default::default()).is_err());
            reconcile(&normal, &third, &Default::default(), false).unwrap();
            assert_eq!(
                config_files::read_object(&paths[0]).unwrap()["inferenceProvider"],
                "gateway"
            );
            assert_eq!(
                config_files::read_object(&paths[1]).unwrap()["appliedId"],
                PROFILE_ID
            );
            assert_eq!(
                config_files::read_object(&paths[3]).unwrap()["deploymentMode"],
                "3p"
            );
            restore(&normal, &third).unwrap();
            assert_eq!(std::fs::read_to_string(&paths[3]).unwrap(), original);
            assert!(!paths[0].exists());
            assert!(!paths[1].exists());
        }
    }

    #[test]
    fn reconcile_keeps_desktop_profiles_the_user_added_beside_ours() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        let paths = files(&normal, &third);
        configure(&normal, &third, &Default::default()).unwrap();
        let mut library = config_files::read_object(&paths[1]).unwrap();
        library["entries"]
            .as_array_mut()
            .unwrap()
            .push(json!({"id":"mine","name":"Mine"}));
        std::fs::write(&paths[1], library.to_string()).unwrap();
        std::fs::write(&paths[2], r#"{"deploymentMode":"1p"}"#).unwrap();
        assert!(configure(&normal, &third, &Default::default()).is_err());
        reconcile(&normal, &third, &Default::default(), false).unwrap();
        let library = config_files::read_object(&paths[1]).unwrap();
        let entries = library["entries"].as_array().unwrap();
        assert!(entries.iter().any(|entry| entry["id"] == "mine"));
        assert_eq!(
            entries
                .iter()
                .filter(|entry| entry["id"] == PROFILE_ID)
                .count(),
            1
        );
        assert_eq!(library["appliedId"], PROFILE_ID);
        restore(&normal, &third).unwrap();
        // Their profile outlives ours; nothing of Tokamak's is left behind.
        let library = config_files::read_object(&paths[1]).unwrap();
        assert_eq!(library["entries"], json!([{"id":"mine","name":"Mine"}]));
        assert!(library.get("appliedId").is_none());
        assert!(!paths[0].exists());
        assert!(!third.join("tokamak-restore.json").exists());
    }

    #[test]
    fn reconcile_after_a_legacy_journal_leaves_no_profile_document_behind() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        configure(&normal, &third, &Default::default()).unwrap();
        // Rewrite the journal as the pre-UUID release wrote it, then strand the
        // UUID document beside it so both ids are present.
        let state_path = third.join("tokamak-restore.json");
        let mut state = config_files::read_object(&state_path).unwrap();
        state.as_object_mut().unwrap().remove("profileId");
        let legacy = files_for_profile(&normal, &third, LEGACY_PROFILE_ID)[0].clone();
        std::fs::copy(&files(&normal, &third)[0], &legacy).unwrap();
        state["files"][0]["original"] = json!(null);
        std::fs::write(&state_path, state.to_string()).unwrap();
        std::fs::write(&files(&normal, &third)[2], r#"{"deploymentMode":"1p"}"#).unwrap();
        reconcile(&normal, &third, &Default::default(), false).unwrap();
        assert!(!legacy.exists());
        assert_eq!(
            config_files::read_object(&files(&normal, &third)[0]).unwrap()["inferenceProvider"],
            "gateway"
        );
        restore(&normal, &third).unwrap();
        assert!(files(&normal, &third).iter().all(|path| !path.exists()));
        assert!(!legacy.exists());
    }

    #[test]
    fn only_tokamaks_own_key_makes_a_desktop_file_reapplyable() {
        assert!(desktop_reapplyable(None));
        assert!(desktop_reapplyable(Some("{}")));
        assert!(desktop_reapplyable(Some(r#"{"deploymentMode":"3p"}"#)));
        assert!(desktop_reapplyable(Some(r#"{"mcpServers":{}}"#)));
        // Claude 2.x writes "1p" itself when the user switches to Claude.ai.
        assert!(desktop_reapplyable(Some(r#"{"deploymentMode":"1p"}"#)));
        assert!(!desktop_reapplyable(Some(
            r#"{"deploymentMode":"managed"}"#
        )));
        assert!(!desktop_reapplyable(Some(r#"{"deploymentMode":null}"#)));
        assert!(!desktop_reapplyable(Some("not json")));
        assert!(!desktop_reapplyable(Some("[]")));
    }

    #[test]
    fn claude_switching_itself_to_claude_ai_is_reapplied_and_restorable() {
        let dir = tempfile::tempdir().unwrap();
        let normal = dir.path().join("Claude");
        let third = dir.path().join("Claude-3p");
        let path = files(&normal, &third)[2].clone();
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        let original = r#"{"preferences":{"theme":"dark"}}"#;
        std::fs::write(&path, original).unwrap();
        configure(&normal, &third, &Default::default()).unwrap();
        assert!(!switched_to_first_party(&third));
        // What Claude 2.x writes when the user picks Claude.ai sign-in.
        let mut doc = config_files::read_object(&path).unwrap();
        doc["deploymentMode"] = json!("1p");
        doc["preferences"]["theme"] = json!("light");
        std::fs::write(&path, doc.to_string()).unwrap();
        assert!(switched_to_first_party(&third));
        // An explicit launch switches back without asking.
        configure(&normal, &third, &Default::default()).unwrap();
        let doc = config_files::read_object(&path).unwrap();
        assert_eq!(doc["deploymentMode"], "3p");
        assert_eq!(doc["preferences"]["theme"], "light");
        // A plain restore accepts Claude's own switch and keeps the newer edit.
        let mut doc = config_files::read_object(&path).unwrap();
        doc["deploymentMode"] = json!("1p");
        std::fs::write(&path, doc.to_string()).unwrap();
        restore(&normal, &third).unwrap();
        let doc = config_files::read_object(&path).unwrap();
        assert!(doc.get("deploymentMode").is_none());
        assert_eq!(doc["preferences"]["theme"], "light");
        assert!(!third.join("tokamak-restore.json").exists());
    }

    #[test]
    fn stale_credential_sources_from_newer_desktops_are_removed() {
        let mut existing = json!({});
        for key in [
            "inferenceCredentialHelperArgs",
            "inferenceCredentialHelperWindows",
            "inferenceIdpOidc",
            "inferenceIdpAuthFlow",
        ] {
            existing[key] = json!("stale");
        }
        existing["inferenceGatewayManagedClaudeCode"] = json!(true);
        let data = profile(existing, &Default::default(), false).unwrap();
        for key in [
            "inferenceCredentialHelperArgs",
            "inferenceCredentialHelperWindows",
            "inferenceIdpOidc",
            "inferenceIdpAuthFlow",
        ] {
            assert!(data.get(key).is_none(), "{key}");
        }
        // A feature flag, not a credential source: the user's choice stays.
        assert_eq!(data["inferenceGatewayManagedClaudeCode"], true);
    }

    #[test]
    fn multi_tag_launches_carry_tags_as_a_resource_attribute() {
        let config = TokamakConfig {
            user_id: Some("7".into()),
            ..Default::default()
        };
        telemetry::set_test_attribution(telemetry::Attribution {
            tags: vec!["exp-42".into(), "team:robotics".into()],
            capture: None,
        });
        let existing = json!({"otlpResourceAttributes": {"enduser.id": "kept"}});
        let data = profile(existing, &config, false).unwrap();
        assert_eq!(
            data["otlpResourceAttributes"]["tokamak.tags"],
            "exp-42;team:robotics"
        );
        assert_eq!(data["otlpResourceAttributes"]["enduser.id"], "kept");
        // An untagged relaunch removes the stale tags, and an empty map.
        telemetry::set_test_attribution(telemetry::Attribution::default());
        let data = profile(data, &config, false).unwrap();
        assert!(data["otlpResourceAttributes"].get("tokamak.tags").is_none());
        let bare = profile(
            json!({"otlpResourceAttributes": {"tokamak.tags": "old"}}),
            &config,
            false,
        )
        .unwrap();
        assert!(bare.get("otlpResourceAttributes").is_none());
    }
}
