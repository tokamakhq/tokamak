use super::*;
use serde_json::json;
fn config() -> TokamakConfig {
    TokamakConfig {
        api_endpoint: "https://api.example.test".into(),
        api_key: "fixture-secret".into(),
        user_id: Some("user".into()),
        ..Default::default()
    }
}
#[test]
fn inference_headers_use_supported_client_configuration() {
    let cfg = config();
    assert_eq!(
        agents::build_opencode_config(&cfg.api_endpoint, "m")["provider"]["tokamak"]["options"]
            ["headers"]["X-Client-Name"],
        "opencode"
    );
    assert_eq!(
        droid::merge(json!({}), &cfg, "m").unwrap()["customModels"][0]["extraHeaders"]
            ["X-Client-Name"],
        "droid"
    );
    let assignment = codex::overrides(&cfg, "m", false)
        .into_iter()
        .find(|a| a.starts_with("model_providers.tokamak="))
        .unwrap();
    let doc = assignment.parse::<toml_edit::DocumentMut>().unwrap();
    assert_eq!(
        doc["model_providers"]["tokamak"]["http_headers"]["X-Client-Name"].as_str(),
        Some("codex-cli")
    );
    assert!(!assignment.contains("fixture-secret"));
    let p = cowork::profile(json!({}), &cfg, false).unwrap();
    assert_eq!(
        p["inferenceCustomHeaders"]["X-Client-Name"],
        "claude-cowork"
    );
    assert_eq!(p["otlpHeaders"]["X-Client-Name"], "claude-cowork");
    let claude = build_claude_env_plan(ClaudeMode::Tokamak, Some(&cfg));
    assert_eq!(
        claude.env["ANTHROPIC_CUSTOM_HEADERS"],
        format!(
            "X-Client-Name: claude-code\nX-Tokamak-Launch-Id: {}",
            telemetry::launch_id()
        )
    );
}

#[test]
fn every_inference_path_carries_the_same_launch_id() {
    let cfg = config();
    let id = telemetry::launch_id();
    assert_eq!(
        agents::build_opencode_config(&cfg.api_endpoint, "m")["provider"]["tokamak"]["options"]
            ["headers"]["X-Tokamak-Launch-Id"],
        id
    );
    assert_eq!(
        droid::merge(json!({}), &cfg, "m").unwrap()["customModels"][0]["extraHeaders"]
            ["X-Tokamak-Launch-Id"],
        id
    );
    let assignment = codex::overrides(&cfg, "m", false)
        .into_iter()
        .find(|a| a.starts_with("model_providers.tokamak="))
        .unwrap();
    let doc = assignment.parse::<toml_edit::DocumentMut>().unwrap();
    assert_eq!(
        doc["model_providers"]["tokamak"]["http_headers"]["X-Tokamak-Launch-Id"].as_str(),
        Some(id)
    );
    let p = cowork::profile(json!({}), &cfg, false).unwrap();
    assert_eq!(p["inferenceCustomHeaders"]["X-Tokamak-Launch-Id"], id);
    assert_eq!(p["otlpHeaders"]["X-Tokamak-Launch-Id"], id);
    let claude = build_claude_env_plan(ClaudeMode::Tokamak, Some(&cfg));
    assert!(claude.env["ANTHROPIC_CUSTOM_HEADERS"].ends_with(id));
    assert!(
        claude.env["OTEL_EXPORTER_OTLP_HEADERS"].ends_with(&format!("X-Tokamak-Launch-Id={id}"))
    );
    assert!(claude.env["OTEL_RESOURCE_ATTRIBUTES"].ends_with(&format!("tokamak.launch.id={id}")));
}
#[test]
fn file_backed_clients_keep_attribution_and_omp_clears_model_route_overrides() {
    let cfg = config();
    let dir = tempfile::tempdir().unwrap();
    let harness = deepseek::prepare(&cfg, "m", &[], &dir.path().join("missing")).unwrap();
    let data = deepseek::tests::overlay_config(&harness, "llm-pi-ai");
    assert_eq!(
        data["providers"]["tokamak"]["headers"]["X-Client-Name"],
        "deepseek-harness"
    );
    std::fs::write(dir.path().join("models.json"),json!({"providers":{"tokamak":{"models":[{"id":"m","baseUrl":"https://stale.test","headers":{"Authorization":"stale"},"contextWindow":12345}]}}}).to_string()).unwrap();
    let plan = oh_my_pi::prepare_isolated(&cfg, "m", &[], dir.path()).unwrap();
    let data: Value =
        serde_json::from_slice(&std::fs::read(dir.path().join("models.json")).unwrap()).unwrap();
    let provider = &data["providers"]["tokamak"];
    assert_eq!(provider["headers"]["X-Client-Name"], "oh-my-pi");
    // The registry names the variable; the child's environment holds the id,
    // so OMP sends this launch's id and the file never carries one.
    assert_eq!(
        provider["headers"]["X-Tokamak-Launch-Id"],
        telemetry::LAUNCH_ENV
    );
    assert!(plan
        .env
        .contains(&(telemetry::LAUNCH_ENV.into(), telemetry::launch_id().into())));
    assert!(provider["models"][0].get("baseUrl").is_none());
    assert_eq!(provider["models"][0]["contextWindow"], 12345);
}

/// A second launch with the same inputs must leave an agent's persistent
/// config untouched (same bytes, same mtime), so the agent's file watcher
/// does not reload. OMP resolves its launch header from the environment, so
/// its registry is stable; agents that cannot (Codex App, Cowork, Droid, Pi)
/// still carry the literal id and are rewritten on every launch.
#[test]
fn an_unchanged_omp_launch_does_not_rewrite_the_registry() {
    let cfg = config();
    let dir = tempfile::tempdir().unwrap();
    let registry = dir.path().join("models.yml");
    std::fs::write(
        &registry,
        "providers:\n  other:\n    baseUrl: https://other.test\n    models: [{id: other}]\n",
    )
    .unwrap();
    oh_my_pi::prepare_isolated(&cfg, "m", &[], dir.path()).unwrap();
    let first = std::fs::read(&registry).unwrap();
    assert!(!String::from_utf8_lossy(&first).contains(telemetry::launch_id()));
    let old = std::time::UNIX_EPOCH + std::time::Duration::from_secs(1_000_000_000);
    std::fs::File::options()
        .write(true)
        .open(&registry)
        .unwrap()
        .set_modified(old)
        .unwrap();
    oh_my_pi::prepare_isolated(&cfg, "m", &[], dir.path()).unwrap();
    assert_eq!(std::fs::read(&registry).unwrap(), first);
    assert_eq!(
        std::fs::metadata(&registry).unwrap().modified().unwrap(),
        old
    );
    // A different model is a real change and is written.
    oh_my_pi::prepare_isolated(&cfg, "other-model", &[], dir.path()).unwrap();
    assert_ne!(std::fs::read(&registry).unwrap(), first);
}

#[test]
fn telemetry_headers_attribute_claude_and_pi_without_changing_credentials() {
    let cfg = config();
    let claude = build_claude_env_plan(ClaudeMode::Tokamak, Some(&cfg));
    let pi = agents::build_client_otel_env(&cfg, "pi");
    for (headers, client) in [
        (&claude.env["OTEL_EXPORTER_OTLP_HEADERS"], "claude-code"),
        (&pi["OTEL_EXPORTER_OTLP_HEADERS"], "pi"),
    ] {
        assert_eq!(
            headers,
            &format!(
                "x-api-key=fixture-secret,X-Client-Name={client},X-Tokamak-Launch-Id={}",
                telemetry::launch_id()
            )
        );
    }
    assert_eq!(
        pi["OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE"],
        "delta"
    );
    let mut no_identity = cfg;
    no_identity.user_id = None;
    assert!(agents::build_client_otel_env(&no_identity, "pi").is_empty());
}

#[test]
fn jan_carries_the_client_and_launch_id_on_inference_and_telemetry() {
    let cfg = config();
    let (env, _) = jan::child_env(
        jan::inference_env(
            &cfg,
            Some(
                "x-client-name: stale
X-Feature: keep",
            ),
        ),
        jan::telemetry_env(&cfg, true, false),
    );
    let get = |k: &str| {
        env.iter()
            .find(|(key, _)| key == k)
            .map(|(_, v)| v.as_str())
    };
    assert_eq!(
        get("JAN_CUSTOM_HEADERS"),
        Some(
            format!(
                "X-Feature: keep
X-Client-Name: jan-agent
X-Tokamak-Launch-Id: {}",
                telemetry::launch_id()
            )
            .as_str()
        )
    );
    assert_eq!(
        get("OTEL_EXPORTER_OTLP_HEADERS"),
        Some(
            format!(
                "x-api-key=fixture-secret,X-Client-Name=jan-agent,X-Tokamak-Launch-Id={}",
                telemetry::launch_id()
            )
            .as_str()
        )
    );
    assert!(get("OTEL_RESOURCE_ATTRIBUTES")
        .unwrap()
        .ends_with(&format!("tokamak.launch.id={}", telemetry::launch_id())));
    // The key travels in the environment Jan reads it from, never in argv.
    assert_eq!(get("TOKAMAK_API_KEY"), Some("fixture-secret"));
}

#[test]
fn opencode_inline_attribution_replaces_case_variants_and_keeps_feature_headers() {
    let value = agents::merge_opencode_launch_config(
        Some(r#"{"provider":{"tokamak":{"options":{"headers":{"x-client-name":"stale","X-Feature":"keep"}}}}}"#),
        "https://api.example.test", "m"
    ).unwrap();
    assert_eq!(
        value["provider"]["tokamak"]["options"]["headers"],
        json!({"X-Feature":"keep","X-Client-Name":"opencode","X-Tokamak-Launch-Id":telemetry::launch_id()})
    );
}

/// Every header set a launch writes, by path, read back from what the agent
/// would actually see. `None` where the path has no value for that header.
fn inference_header_values(cfg: &TokamakConfig, name: &str) -> Vec<(&'static str, Option<String>)> {
    let dir = tempfile::tempdir().unwrap();
    let str_of = |v: &Value| v.as_str().map(String::from);
    let mut out = Vec::new();
    out.push((
        "opencode",
        str_of(
            &agents::build_opencode_config(&cfg.api_endpoint, "m")["provider"]["tokamak"]
                ["options"]["headers"][name],
        ),
    ));
    out.push((
        "droid",
        str_of(
            &droid::merge(json!({}), cfg, "m").unwrap()["customModels"][0]["extraHeaders"][name],
        ),
    ));
    let assignment = codex::overrides(cfg, "m", false)
        .into_iter()
        .find(|a| a.starts_with("model_providers.tokamak="))
        .unwrap();
    let doc = assignment.parse::<toml_edit::DocumentMut>().unwrap();
    out.push((
        "codex-cli",
        doc["model_providers"]["tokamak"]["http_headers"]
            .get(name)
            .and_then(|v| v.as_str())
            .map(String::from),
    ));
    let app = codex_app::render("", cfg, "m", std::path::Path::new("/bin/tokamak"), false)
        .unwrap()
        .parse::<toml_edit::DocumentMut>()
        .unwrap();
    out.push((
        "codex-app",
        app["model_providers"]["tokamak-app"]["http_headers"]
            .get(name)
            .and_then(|v| v.as_str())
            .map(String::from),
    ));
    out.push((
        "codex-app otlp",
        app["otel"]["exporter"]["otlp-http"]["headers"]
            .get(name)
            .and_then(|v| v.as_str())
            .map(String::from),
    ));
    let p = cowork::profile(json!({}), cfg, false).unwrap();
    out.push(("cowork", str_of(&p["inferenceCustomHeaders"][name])));
    out.push(("cowork otlp", str_of(&p["otlpHeaders"][name])));
    let header_line = |block: &str| {
        block.lines().find_map(|line| {
            let (key, value) = line.split_once(':')?;
            key.trim()
                .eq_ignore_ascii_case(name)
                .then(|| value.trim().to_string())
        })
    };
    let claude = build_claude_env_plan(ClaudeMode::Tokamak, Some(cfg));
    out.push((
        "claude-code",
        header_line(&claude.env["ANTHROPIC_CUSTOM_HEADERS"]),
    ));
    let (jan_env, _) = jan::inference_env(cfg, None);
    out.push((
        "jan-agent",
        jan_env
            .iter()
            .find(|(k, _)| k == "JAN_CUSTOM_HEADERS")
            .and_then(|(_, v)| header_line(v)),
    ));
    let harness = deepseek::prepare(cfg, "m", &[], &dir.path().join("missing")).unwrap();
    let data = deepseek::tests::overlay_config(&harness, "llm-pi-ai");
    out.push((
        "deepseek-harness",
        str_of(&data["providers"]["tokamak"]["headers"][name]),
    ));
    std::fs::write(
        dir.path().join("models.json"),
        json!({"providers":{"tokamak":{"models":[{"id":"m"}]}}}).to_string(),
    )
    .unwrap();
    let _plan = oh_my_pi::prepare(cfg, "m", &[], dir.path()).unwrap();
    let omp: Value =
        serde_json::from_slice(&std::fs::read(dir.path().join("models.json")).unwrap()).unwrap();
    out.push((
        "oh-my-pi",
        str_of(&omp["providers"]["tokamak"]["headers"][name]),
    ));
    // OTLP env header lists: `k=v` pairs, the tag list's commas percent-encoded.
    let otlp_value = |list: &str| {
        list.split(',').find_map(|pair| {
            let (key, value) = pair.split_once('=')?;
            key.eq_ignore_ascii_case(name)
                .then(|| value.replace("%2C", ","))
        })
    };
    out.push((
        "claude-code otlp",
        otlp_value(&claude.env["OTEL_EXPORTER_OTLP_HEADERS"]),
    ));
    out.push((
        "pi otlp",
        otlp_value(&agents::build_client_otel_env(cfg, "pi")["OTEL_EXPORTER_OTLP_HEADERS"]),
    ));
    out
}

#[test]
fn every_inference_path_carries_the_tag_header_when_tags_are_set() {
    telemetry::set_test_attribution(telemetry::Attribution {
        tags: vec!["exp-42".into(), "team:robotics".into()],
        capture: Some(telemetry::CaptureMode::Metadata),
    });
    let cfg = config();
    for (path, value) in inference_header_values(&cfg, telemetry::TAG_HEADER) {
        assert_eq!(value.as_deref(), Some("exp-42,team:robotics"), "{path}");
    }
    for (path, value) in inference_header_values(&cfg, telemetry::CAPTURE_HEADER) {
        assert_eq!(value.as_deref(), Some("metadata"), "{path}");
    }
    let claude = build_claude_env_plan(ClaudeMode::Tokamak, Some(&cfg));
    assert!(claude.env["OTEL_RESOURCE_ATTRIBUTES"].ends_with(&format!(
        "tokamak.launch.id={},tokamak.tags=exp-42;team:robotics",
        telemetry::launch_id()
    )));
    // The launch id is still there, and still last-but-labels on Claude.
    assert!(claude.env["ANTHROPIC_CUSTOM_HEADERS"].contains(telemetry::launch_id()));
}

#[test]
fn no_inference_path_carries_a_tag_or_capture_header_when_unset() {
    telemetry::set_test_attribution(telemetry::Attribution::default());
    let cfg = config();
    for header in [telemetry::TAG_HEADER, telemetry::CAPTURE_HEADER] {
        for (path, value) in inference_header_values(&cfg, header) {
            assert_eq!(value, None, "{path} carries {header}");
        }
    }
    let claude = build_claude_env_plan(ClaudeMode::Tokamak, Some(&cfg));
    assert!(!claude.env["OTEL_RESOURCE_ATTRIBUTES"].contains("tokamak.tags"));
}

#[test]
fn a_stale_tag_written_by_an_earlier_launch_is_replaced_not_kept() {
    telemetry::set_test_attribution(telemetry::Attribution::default());
    let cfg = config();
    let merged = droid::merge(
        json!({"model":"m","customModels":[{"displayName":"Tokamak","apiKey":"${TOKAMAK_API_KEY}","model":"m","provider":"anthropic","extraHeaders":{"x-tokamak-tag":"old","X-Tokamak-Capture":"off","X-Feature":"keep"}}]}),
        &cfg,
        "m",
    )
    .unwrap();
    let headers = &merged["customModels"][0]["extraHeaders"];
    assert!(headers.get("x-tokamak-tag").is_none());
    assert!(headers.get("X-Tokamak-Capture").is_none());
    assert_eq!(headers["X-Feature"], "keep");
}
