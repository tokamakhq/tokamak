// Port of commands/status.ts — `tokamak status`: local config plus live API,
// version, and upgrade probes.

use std::time::{Duration, Instant};

use serde_json::Value;

use crate::config::{
    config_exists, config_file, env_credentials_active, load_tokamak_config, TokamakConfig,
};
use crate::fmt::format_build_timestamp;
use crate::http::{http_get, with_tokamak_client_headers};
use crate::platform::home_dir;
use crate::ui::panel;
use crate::ui::style;
use crate::urls::{get_web_url, resolve_urls};
use crate::version::{CLI_BUILD_DATE, CLI_VERSION};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum AuthStatus {
    Valid,
    Rejected,
    Unknown,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Availability {
    Available,
    Degraded,
    Unreachable,
}

pub struct TokamakApiStatus {
    pub reachable: bool,
    pub connected: bool,
    pub auth_status: AuthStatus,
    pub availability: Availability,
    pub status_code: Option<u16>,
    pub latency_ms: Option<i64>,
    pub model_count: Option<usize>,
    pub error: Option<String>,
}

pub struct TokamakApiVersionStatus {
    pub version: Option<String>,
    pub environment: Option<String>,
    pub reloaded_at: Option<String>,
    pub error: Option<String>,
}

pub struct TokamakCliVersionStatus {
    pub current_version: String,
    pub latest_version: Option<String>,
    pub update_available: Option<bool>,
    pub error: Option<String>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ClaudeAuthSource {
    Env,
    CredentialsFile,
    None,
}

pub struct ClaudeLocalAuthStatus {
    pub detected: bool,
    pub source: ClaudeAuthSource,
}

fn build_status_headers(config: &TokamakConfig) -> Vec<(String, String)> {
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
    with_tokamak_client_headers(headers)
}

fn string_of(value: Option<&Value>) -> Option<String> {
    value.and_then(Value::as_str).map(str::to_string)
}

pub fn detect_claude_local_auth() -> ClaudeLocalAuthStatus {
    for var in ["CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CREDENTIALS_JSON_B64"] {
        if std::env::var(var)
            .map(|v| !v.trim().is_empty())
            .unwrap_or(false)
        {
            return ClaudeLocalAuthStatus {
                detected: true,
                source: ClaudeAuthSource::Env,
            };
        }
    }
    if home_dir()
        .join(".claude")
        .join(".credentials.json")
        .exists()
    {
        return ClaudeLocalAuthStatus {
            detected: true,
            source: ClaudeAuthSource::CredentialsFile,
        };
    }
    ClaudeLocalAuthStatus {
        detected: false,
        source: ClaudeAuthSource::None,
    }
}

pub fn probe_tokamak_api(config: &TokamakConfig, timeout: Duration) -> TokamakApiStatus {
    let started_at = Instant::now();
    let response = http_get(
        &format!("{}/v1/models", config.api_endpoint.trim_end_matches('/')),
        build_status_headers(config),
        Some(timeout),
    );
    let latency_ms = started_at.elapsed().as_millis() as i64;

    match response {
        Ok(response) => {
            let auth_status = if response.status == 401 || response.status == 403 {
                AuthStatus::Rejected
            } else if response.ok() {
                AuthStatus::Valid
            } else {
                AuthStatus::Unknown
            };
            let availability = if response.ok() {
                Availability::Available
            } else if response.status >= 500 {
                Availability::Degraded
            } else {
                Availability::Unreachable
            };
            let model_count = if response.ok() {
                response
                    .json_or_empty()
                    .get("data")
                    .and_then(Value::as_array)
                    .map(|models| models.len())
            } else {
                None
            };
            TokamakApiStatus {
                reachable: true,
                connected: response.ok(),
                auth_status,
                availability,
                status_code: Some(response.status),
                latency_ms: Some(latency_ms),
                model_count,
                error: if response.ok() {
                    None
                } else {
                    Some(format!("HTTP {}", response.status))
                },
            }
        }
        Err(err) => TokamakApiStatus {
            reachable: false,
            connected: false,
            auth_status: AuthStatus::Unknown,
            availability: Availability::Unreachable,
            status_code: None,
            latency_ms: Some(latency_ms),
            model_count: None,
            error: Some(err),
        },
    }
}

pub fn fetch_tokamak_api_version(
    config: &TokamakConfig,
    timeout: Duration,
) -> TokamakApiVersionStatus {
    let response = http_get(
        &format!("{}/v1/version", config.api_endpoint.trim_end_matches('/')),
        build_status_headers(config),
        Some(timeout),
    );
    let response = match response {
        Ok(response) if response.ok() => response,
        Ok(response) => {
            return TokamakApiVersionStatus {
                version: None,
                environment: None,
                reloaded_at: None,
                error: Some(format!("HTTP {}", response.status)),
            }
        }
        Err(err) => {
            return TokamakApiVersionStatus {
                version: None,
                environment: None,
                reloaded_at: None,
                error: Some(err),
            }
        }
    };
    let payload = response.json_or_empty();
    let version = crate::commands::update::normalize_version(
        string_of(payload.get("version"))
            .or_else(|| string_of(payload.get("api_version")))
            .or_else(|| string_of(payload.get("build_version")))
            .or_else(|| string_of(payload.get("tag")))
            .as_deref(),
    );
    TokamakApiVersionStatus {
        version,
        environment: string_of(payload.get("environment"))
            .or_else(|| string_of(payload.get("env"))),
        reloaded_at: string_of(payload.get("reloaded_at"))
            .or_else(|| string_of(payload.get("reloadedAt")))
            .or_else(|| string_of(payload.get("reload_timestamp"))),
        error: None,
    }
}

pub fn fetch_latest_cli_version(web_url: &str, timeout: Duration) -> TokamakCliVersionStatus {
    use crate::commands::update::{compare_versions, normalize_version};

    let source = format!("{}/cli/manifest.json", web_url.trim_end_matches('/'));
    let current_version =
        normalize_version(Some(CLI_VERSION)).unwrap_or_else(|| CLI_VERSION.to_string());
    let response = http_get(&source, vec![], Some(timeout));
    let payload = match response {
        Ok(response) if response.ok() => response.json_or_empty(),
        Ok(response) => {
            return TokamakCliVersionStatus {
                current_version,
                latest_version: None,
                update_available: None,
                error: Some(format!("HTTP {}", response.status)),
            }
        }
        Err(err) => {
            return TokamakCliVersionStatus {
                current_version,
                latest_version: None,
                update_available: None,
                error: Some(err),
            }
        }
    };

    let latest_version = normalize_version(
        string_of(payload.get("version"))
            .or_else(|| string_of(payload.get("latest_version")))
            .or_else(|| string_of(payload.get("cli_version")))
            .as_deref(),
    );
    let Some(latest_version) = latest_version else {
        return TokamakCliVersionStatus {
            current_version,
            latest_version: None,
            update_available: None,
            error: Some(
                "Latest CLI version metadata is not published by this environment yet".to_string(),
            ),
        };
    };

    match compare_versions(&current_version, &latest_version) {
        Some(ordering) => TokamakCliVersionStatus {
            current_version,
            latest_version: Some(latest_version),
            update_available: Some(ordering == std::cmp::Ordering::Less),
            error: None,
        },
        None => TokamakCliVersionStatus {
            current_version,
            latest_version: Some(latest_version),
            update_available: None,
            error: Some("Unable to compare CLI versions".to_string()),
        },
    }
}

pub fn resolve_status_cli_version_web_url(config: Option<&TokamakConfig>) -> String {
    match config {
        Some(config) => get_web_url(&config.api_endpoint),
        None => resolve_urls(std::env::var("TOKAMAK_BASE_URL").ok().as_deref()).web_url,
    }
}

pub fn run_status(timeout_ms: u64) {
    let timeout = Duration::from_millis(if timeout_ms > 0 { timeout_ms } else { 2_500 });
    let local_claude_auth = detect_claude_local_auth();
    let from_env = env_credentials_active();
    let config = if from_env || config_exists() {
        match load_tokamak_config() {
            Ok(config) => Some(config),
            Err(err) => {
                crate::ui::logger::log_error(&err);
                std::process::exit(1);
            }
        }
    } else {
        None
    };
    let cli_version = fetch_latest_cli_version(
        &resolve_status_cli_version_web_url(config.as_ref()),
        timeout,
    );

    let build_timestamp = format_build_timestamp(CLI_BUILD_DATE);

    println!();
    println!("{}", panel::title("Tokamak Status"));
    println!();

    const W: usize = 13;

    // ── CLI ──────────────────────────────────────────────────────────
    println!("{}", panel::section("CLI"));
    let built = build_timestamp
        .map(|ts| style::dim(&format!("(built {ts})")))
        .unwrap_or_else(|| style::dim("(dev build)"));
    println!(
        "{}",
        panel::row(
            "Version",
            &format!("{} {built}", style::cyan(&cli_version.current_version)),
            W
        )
    );
    // One line owns the whole update story: latest version, whether an
    // upgrade applies, and what to type — the old screen said it three times
    // ("Latest CLI", "Upgrade: yes", "Upgrade Note").
    let latest = match (&cli_version.latest_version, cli_version.update_available) {
        (Some(latest), Some(true)) => format!(
            "{} — {}",
            style::cyan(latest),
            style::yellow("update available: run `tokamak update`")
        ),
        (Some(latest), Some(false)) => {
            format!("{} {}", style::cyan(latest), style::green("(up to date)"))
        }
        (Some(latest), None) => style::cyan(latest),
        (None, _) => style::dim("(unknown)"),
    };
    println!("{}", panel::row("Latest", &latest, W));
    if let Some(error) = &cli_version.error {
        println!("{}", panel::row("Note", &style::yellow(error), W));
    }

    let claude_local_label = if local_claude_auth.detected {
        let source = match local_claude_auth.source {
            ClaudeAuthSource::Env => "env",
            ClaudeAuthSource::CredentialsFile => "credentials_file",
            ClaudeAuthSource::None => "none",
        };
        panel::state_good(&format!("detected ({source})"))
    } else {
        style::dim("not detected")
    };

    // ── Account ──────────────────────────────────────────────────────
    println!();
    println!("{}", panel::section("Account"));
    // With the environment pair the saved file is not read at all; say so
    // instead of printing a path that may not exist.
    let config_source = if from_env {
        "environment (TOKAMAK_BASE_URL + TOKAMAK_API_KEY)".to_string()
    } else {
        config_file().display().to_string()
    };
    println!("{}", panel::row("Config", &config_source, W));

    let Some(config) = config else {
        println!(
            "{}",
            panel::row("Credentials", &panel::state_bad("none stored"), W)
        );
        println!("{}", panel::row("Claude local", &claude_local_label, W));
        println!();
        println!(
            "  {} Run {} to connect this machine to Tokamak.",
            style::yellow("→"),
            style::cyan(&format!("{} auth", crate::band::current().cli_name()))
        );
        println!();
        return;
    };

    let active_model = config
        .sonnet_model
        .clone()
        .filter(|model| !model.is_empty())
        .unwrap_or_else(|| config.default_model.clone());

    let credentials = if from_env {
        panel::state_good("from environment")
    } else {
        panel::state_good("stored")
    };
    println!("{}", panel::row("Credentials", &credentials, W));
    if !config.email.is_empty() {
        println!("{}", panel::row("Email", &config.email, W));
    }
    // No default until a launcher asks for one; say so instead of a blank.
    let model_cell = if active_model.trim().is_empty() {
        style::dim("none yet (chosen at first launch)")
    } else {
        style::cyan(&active_model)
    };
    println!("{}", panel::row("Model", &model_cell, W));
    println!("{}", panel::row("Claude local", &claude_local_label, W));

    // Probe the API and its version in parallel (the TS Promise.all).
    let (probe, api_version) = std::thread::scope(|scope| {
        let probe_handle = scope.spawn(|| probe_tokamak_api(&config, timeout));
        let version_handle = scope.spawn(|| fetch_tokamak_api_version(&config, timeout));
        (
            probe_handle.join().expect("probe thread"),
            version_handle.join().expect("version thread"),
        )
    });

    // ── API ──────────────────────────────────────────────────────────
    println!();
    println!(
        "{}  {}",
        panel::section("API"),
        style::cyan(&config.api_endpoint)
    );

    // Reachability, HTTP status and latency are one fact about one request —
    // print them as one line instead of three rows.
    let reachable = if probe.reachable {
        let mut extras = Vec::new();
        if let Some(code) = probe.status_code {
            extras.push(format!("HTTP {code}"));
        }
        if let Some(ms) = probe.latency_ms {
            extras.push(format!("{ms} ms"));
        }
        // connected = the probe got a 2xx; reachable-but-erroring is amber.
        let state = if probe.connected {
            panel::state_good("reachable")
        } else {
            panel::state_warn("reachable, erroring")
        };
        if extras.is_empty() {
            state
        } else {
            format!(
                "{state} {}",
                style::dim(&format!("({})", extras.join(", ")))
            )
        }
    } else {
        panel::state_bad("unreachable")
    };
    println!("{}", panel::row("Reachable", &reachable, W));

    let auth = match probe.auth_status {
        AuthStatus::Valid => panel::state_good("valid"),
        AuthStatus::Rejected => format!(
            "{} — run {}",
            panel::state_bad("rejected"),
            style::cyan(&format!("{} auth", crate::band::current().cli_name()))
        ),
        AuthStatus::Unknown => panel::state_warn("unknown"),
    };
    println!("{}", panel::row("Auth", &auth, W));

    let availability = match probe.availability {
        Availability::Available => panel::state_good("available"),
        Availability::Degraded => panel::state_warn("degraded"),
        Availability::Unreachable => panel::state_bad("unreachable"),
    };
    println!("{}", panel::row("Availability", &availability, W));

    if let Some(count) = probe.model_count {
        println!(
            "{}",
            panel::row("Models", &style::cyan(&count.to_string()), W)
        );
    }

    // Server version + environment (+ reload time) are one identity.
    let server = match (&api_version.version, &api_version.environment) {
        (Some(version), Some(environment)) => format!(
            "{} {}",
            style::cyan(version),
            style::dim(&format!("({environment})"))
        ),
        (Some(version), None) => style::cyan(version),
        (None, _) => style::dim("(unknown)"),
    };
    let server = match &api_version.reloaded_at {
        Some(reloaded_at) => format!(
            "{server} {}",
            style::dim(&format!("· reloaded {reloaded_at}"))
        ),
        None => server,
    };
    println!("{}", panel::row("Server", &server, W));

    if let Some(error) = &probe.error {
        println!("{}", panel::row("Error", &style::yellow(error), W));
    }
    if let Some(error) = &api_version.error {
        println!("{}", panel::row("Version", &style::yellow(error), W));
    }

    println!();
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testutil::{json, serve};

    fn make_config(api_endpoint: &str) -> TokamakConfig {
        TokamakConfig {
            api_endpoint: api_endpoint.to_string(),
            api_key: "tok_test_key".to_string(),
            default_model: "minimaxai/minimax-m2.7".to_string(),
            email: "user@example.com".to_string(),
            logging_enabled: true,
            created_at: crate::config::now_iso(),
            ..Default::default()
        }
    }

    #[test]
    fn probe_returns_available_when_the_models_endpoint_succeeds() {
        let server = serve(|req| {
            assert_eq!(req.path, "/v1/models");
            json(
                200,
                r#"{"data":[{"id":"minimaxai/minimax-m2.7"},{"id":"minimaxai/minimax-m2.1"}]}"#,
            )
        });
        let result = probe_tokamak_api(&make_config(&server.url), Duration::from_secs(2));
        assert!(result.reachable);
        assert!(result.connected);
        assert_eq!(result.auth_status, AuthStatus::Valid);
        assert_eq!(result.availability, Availability::Available);
        assert_eq!(result.status_code, Some(200));
        assert_eq!(result.model_count, Some(2));
        assert!(result.error.is_none());
    }

    #[test]
    fn probe_returns_unreachable_when_the_request_fails() {
        let result = probe_tokamak_api(&make_config("http://127.0.0.1:1"), Duration::from_secs(1));
        assert!(!result.reachable);
        assert!(!result.connected);
        assert_eq!(result.auth_status, AuthStatus::Unknown);
        assert_eq!(result.availability, Availability::Unreachable);
        assert_eq!(result.status_code, None);
        assert!(result.error.is_some());
    }

    #[test]
    fn probe_maps_auth_rejections_and_server_errors() {
        let unauthorized = serve(|_| json(401, "{}"));
        let result = probe_tokamak_api(&make_config(&unauthorized.url), Duration::from_secs(2));
        assert_eq!(result.auth_status, AuthStatus::Rejected);
        assert_eq!(result.availability, Availability::Unreachable);

        let degraded = serve(|_| json(500, "{}"));
        let result = probe_tokamak_api(&make_config(&degraded.url), Duration::from_secs(2));
        assert_eq!(result.availability, Availability::Degraded);
        assert_eq!(result.error.as_deref(), Some("HTTP 500"));
    }

    #[test]
    fn extracts_api_version_fields_from_v1_version() {
        let server = serve(|req| {
            assert_eq!(req.path, "/v1/version");
            json(
                200,
                r#"{"version":"1.9.4","environment":"prod","reloaded_at":"2026-03-16T08:30:00Z"}"#,
            )
        });
        let result = fetch_tokamak_api_version(&make_config(&server.url), Duration::from_secs(2));
        assert_eq!(result.version.as_deref(), Some("1.9.4"));
        assert_eq!(result.environment.as_deref(), Some("prod"));
        assert_eq!(result.reloaded_at.as_deref(), Some("2026-03-16T08:30:00Z"));
        assert!(result.error.is_none());
    }

    #[test]
    fn reports_upgrade_available_when_the_manifest_version_is_newer() {
        let server = serve(|req| {
            assert_eq!(req.path, "/cli/manifest.json");
            json(200, r#"{"version":"99.0.0","tokamak-linux-x64":6}"#)
        });
        let result = fetch_latest_cli_version(&server.url, Duration::from_secs(2));
        // Compares against the real baked-in CLI version, so a published
        // 99.0.0 is always an available upgrade.
        assert_eq!(result.current_version, CLI_VERSION);
        assert_eq!(result.latest_version.as_deref(), Some("99.0.0"));
        assert_eq!(result.update_available, Some(true));
        assert!(result.error.is_none());
    }

    #[test]
    fn reports_unknown_upgrade_state_without_version_metadata() {
        let server = serve(|_| json(200, r#"{"tokamak-linux-x64":6}"#));
        let result = fetch_latest_cli_version(&server.url, Duration::from_secs(2));
        assert_eq!(result.latest_version, None);
        assert_eq!(result.update_available, None);
        assert!(result.error.unwrap().contains("not published"));
    }

    #[test]
    fn compares_multi_part_release_versions_correctly() {
        let server = serve(|_| json(200, r#"{"version":"99.0.0.102","tokamak-linux-x64":6}"#));
        let result = fetch_latest_cli_version(&server.url, Duration::from_secs(2));
        assert_eq!(result.latest_version.as_deref(), Some("99.0.0.102"));
        assert_eq!(result.update_available, Some(true));
    }

    #[test]
    fn resolves_the_status_web_url_from_config_or_default() {
        assert_eq!(
            resolve_status_cli_version_web_url(Some(&make_config("http://localhost:8080"))),
            "http://localhost:3001"
        );
        let _guard = crate::config::tests::isolated_home();
        std::env::remove_var("TOKAMAK_BASE_URL");
        assert_eq!(
            resolve_status_cli_version_web_url(None),
            "https://tokamak.sh"
        );
    }
}
