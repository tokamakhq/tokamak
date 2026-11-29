//! Client-owned execution with Tokamak-owned inference configuration.
use crate::config::TokamakConfig;

/// Tools launched through this module, in the order `tokamak launch` lists them.
pub const SUPPORTED: [&str; 7] = [
    "copilot",
    "deepseek-harness",
    "droid",
    "oh-my-pi",
    "codex-app",
    "claude-desktop",
    "jan-agent",
];

pub fn supported(tool: &str) -> bool {
    SUPPORTED.contains(&tool)
}

pub struct PreparedLaunch {
    pub args: Vec<String>,
    pub env: Vec<(String, String)>,
    pub unset: Vec<String>,
    // Retain private client settings until the child exits (including spawn failure).
    pub temporary: Vec<tempfile::TempDir>,
    pub droid_credentials: Option<(std::path::PathBuf, String)>,
}

impl PreparedLaunch {
    pub fn new(args: &[String]) -> Self {
        Self {
            args: args.to_vec(),
            env: Vec::new(),
            unset: Vec::new(),
            temporary: Vec::new(),
            droid_credentials: None,
        }
    }
    pub fn set(&mut self, key: &str, value: impl Into<String>) {
        self.env.push((key.into(), value.into()));
    }
}

/// Build the child process plan for a client-owned launch. `prompt_capture`
/// is the organization's Insights prompt-summaries decision the caller fetched
/// from the server; only Copilot reads it here (its GenAI content switch),
/// the desktop apps take it through their own `launch`.
pub fn prepare(
    tool: &str,
    config: &TokamakConfig,
    model: &str,
    args: &[String],
    prompt_capture: bool,
) -> Result<PreparedLaunch, String> {
    if model.trim().is_empty() {
        return Err("Select a model with --model <catalog-id>".into());
    }
    let mut plan = PreparedLaunch::new(args);
    match tool {
        "oh-my-pi" => {
            let dirs = super::oh_my_pi::directories(args)?;
            let mut plan = super::oh_my_pi::prepare(config, model, args, &dirs.agent)?;
            for prefix in ["OMP", "PI"] {
                plan.set(&format!("{prefix}_CONFIG_DIR"), dirs.config_dir.clone());
                plan.set(
                    &format!("{prefix}_CODING_AGENT_DIR"),
                    dirs.agent.to_string_lossy().into_owned(),
                );
                plan.set(
                    &format!("{prefix}_PROFILE"),
                    if dirs.profile.is_empty() {
                        "default"
                    } else {
                        &dirs.profile
                    },
                );
            }
            return Ok(plan);
        }
        "droid" => {
            return super::droid::prepare(
                config,
                model,
                args,
                &crate::platform::home_dir().join(".factory/settings.json"),
            )
        }
        "deepseek-harness" => {
            return super::deepseek::prepare(config, model, args, &super::deepseek::dsh_home())
        }
        "copilot" => {
            plan.set(
                "COPILOT_PROVIDER_BASE_URL",
                format!(
                    "{}/v1",
                    super::agents::normalize_api_endpoint(&config.api_endpoint)
                ),
            );
            plan.set("COPILOT_PROVIDER_API_KEY", config.api_key.clone());
            plan.set("COPILOT_PROVIDER_TYPE", "openai");
            plan.set("COPILOT_PROVIDER_WIRE_API", "responses");
            plan.set("COPILOT_MODEL", model);
            plan.unset.extend(
                crate::claude::runtime::CLAUDE_OTEL_ENV_KEYS
                    .iter()
                    .map(|s| s.to_string()),
            );
            plan.unset.extend(
                ["COPILOT_OTEL_FILE_EXPORTER_PATH", "OTEL_TRACES_EXPORTER"].map(String::from),
            );
            if config
                .user_id
                .as_deref()
                .is_some_and(|id| !id.trim().is_empty())
            {
                plan.env
                    .extend(super::agents::build_client_otel_env(config, "copilot"));
                plan.set("COPILOT_OTEL_ENABLED", "true");
                plan.set("OTEL_SERVICE_NAME", "copilot");
                plan.set("COPILOT_OTEL_EXPORTER_TYPE", "otlp-http");
                // GenAI semconv content capture puts the prompt text on the
                // gen_ai events; on only when the organization asked for
                // prompt summaries.
                plan.set(
                    "OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT",
                    if prompt_capture { "true" } else { "false" },
                );
            } else {
                plan.set("COPILOT_OTEL_ENABLED", "false");
            }
            plan.unset
                .retain(|key| !plan.env.iter().any(|(set, _)| set == key));
        }
        _ => return Err(format!("Unsupported integration: {tool}")),
    }
    Ok(plan)
}

pub fn launch(
    tool: &str,
    config: &TokamakConfig,
    model: &str,
    args: &[String],
    prompt_capture: bool,
) -> ! {
    if tool == "claude-desktop" {
        super::cowork::launch(config, args, prompt_capture);
    }
    if tool == "codex-app" {
        super::codex_app::launch(config, model, args, prompt_capture, None);
    }
    if model.trim().is_empty() {
        super::exit_with("Select a model with --model <catalog-id>");
    }
    if tool == "jan-agent" {
        // Env and argv only: nothing is written, so there is nothing to hold
        // until the child exits.
        super::jan::launch(config, model, args, prompt_capture);
    }
    if tool == "deepseek-harness" {
        super::deepseek::validate_args(args).unwrap_or_else(|e| super::exit_with(&e));
    }
    // Install before creating private configuration: installer exits skip Drop.
    let command = if tool == "oh-my-pi" {
        crate::process::resolve_command_path("omp")
            .unwrap_or_else(|| super::exit_with("Install oh-my-pi: https://omp.sh, then retry."))
    } else {
        let install = match tool {
            "droid" => super::adapter::agent_install(super::adapter::AgentName::Droid),
            "deepseek-harness" => {
                super::adapter::agent_install(super::adapter::AgentName::Deepseek)
            }
            "copilot" => super::adapter::agent_install(super::adapter::AgentName::Copilot),
            _ => super::exit_with("Unsupported integration"),
        };
        crate::process::ensure_agent_installed(install.pkg, &[install.bin], Some(install.version))
    };

    let plan =
        prepare(tool, config, model, args, prompt_capture).unwrap_or_else(|e| super::exit_with(&e));
    if tool == "deepseek-harness" {
        let ssh = super::deepseek::is_ssh_session(&|name| std::env::var(name).ok());
        for line in super::deepseek::web_notice(args, ssh) {
            crate::ui::logger::log_info(&line);
        }
    }
    let temporary = plan.temporary;
    let droid_credentials = plan.droid_credentials;
    crate::process::spawn_agent(
        &command,
        &plan.args,
        &plan.env,
        &plan.unset,
        Some(Box::new(move |_| {
            if let Some((path, key)) = droid_credentials {
                if let Err(error) = super::droid::cleanup_credentials(&path, &key) {
                    crate::ui::logger::log_warning(&error);
                }
            }
            drop(temporary);
        })),
    )
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn copilot_selects_authenticated_responses_without_changing_github_auth_or_permissions() {
        let config = TokamakConfig {
            api_endpoint: "https://api.example.test/".into(),
            api_key: "test-key".into(),
            ..Default::default()
        };
        let args = vec!["-p".into(), "explain 80%PATH% & tests".into()];
        let plan = prepare("copilot", &config, "vendor/model", &args, false).unwrap();
        assert_eq!(plan.args, args);
        let env: std::collections::HashMap<_, _> = plan.env.into_iter().collect();
        assert_eq!(
            env["COPILOT_PROVIDER_BASE_URL"],
            "https://api.example.test/v1"
        );
        assert_eq!(env["COPILOT_PROVIDER_API_KEY"], "test-key");
        assert_eq!(env["COPILOT_PROVIDER_WIRE_API"], "responses");
        assert_eq!(env["COPILOT_MODEL"], "vendor/model");
        assert!(!plan
            .unset
            .iter()
            .any(|k| k.contains("GITHUB") || k == "GH_TOKEN"));
    }

    #[test]
    fn copilot_telemetry_is_authenticated_and_missing_identity_disables_export() {
        let config = TokamakConfig {
            api_endpoint: "https://api.example.test".into(),
            api_key: "fixture-key".into(),
            user_id: Some("user/42".into()),
            ..Default::default()
        };
        let plan = prepare("copilot", &config, "vendor/model", &[], false).unwrap();
        let env: std::collections::HashMap<_, _> = plan.env.iter().cloned().collect();
        assert_eq!(env["COPILOT_OTEL_ENABLED"], "true");
        assert_eq!(env["COPILOT_OTEL_EXPORTER_TYPE"], "otlp-http");
        assert_eq!(
            env["OTEL_EXPORTER_OTLP_HEADERS"],
            format!(
                "x-api-key=fixture-key,X-Client-Name=copilot,X-Tokamak-Launch-Id={}",
                super::super::telemetry::launch_id()
            )
        );
        assert!(env["OTEL_RESOURCE_ATTRIBUTES"].contains(&format!(
            "tokamak.launch.id={}",
            super::super::telemetry::launch_id()
        )));
        assert!(env["OTEL_EXPORTER_OTLP_ENDPOINT"].ends_with("/users/user%2F42"));
        assert_eq!(
            env["OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE"],
            "delta"
        );
        assert_eq!(
            env["OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT"],
            "false"
        );
        let capturing = prepare("copilot", &config, "vendor/model", &[], true).unwrap();
        assert!(capturing.env.iter().any(|(k, v)| {
            k == "OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT" && v == "true"
        }));
        for key in [
            "COPILOT_OTEL_FILE_EXPORTER_PATH",
            "OTEL_EXPORTER_OTLP_TRACES_HEADERS",
            "OTEL_TRACES_EXPORTER",
        ] {
            assert!(plan.unset.iter().any(|k| k == key));
        }
        assert!(plan.unset.iter().all(|k| !env.contains_key(k)));

        let plan = prepare(
            "copilot",
            &TokamakConfig {
                user_id: None,
                ..config
            },
            "vendor/model",
            &[],
            true,
        )
        .unwrap();
        assert!(plan
            .env
            .iter()
            .any(|(k, v)| k == "COPILOT_OTEL_ENABLED" && v == "false"));
        assert!(plan
            .unset
            .iter()
            .any(|k| k == "OTEL_EXPORTER_OTLP_ENDPOINT"));
        assert!(plan
            .unset
            .iter()
            .any(|k| k == "COPILOT_OTEL_FILE_EXPORTER_PATH"));
        // Without an identity nothing exports, so there is nothing to capture into.
        assert!(!plan
            .env
            .iter()
            .any(|(k, _)| k == "OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT"));
        assert!(prepare("copilot", &TokamakConfig::default(), " ", &[], false).is_err());
    }
}
