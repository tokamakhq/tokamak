//! What `tokamak launch claude` asks the network before Claude Code starts:
//! one `GET /v1/models` shared by every step that needs the catalog, and the
//! organization-features read alongside it. A fake `claude` on PATH records
//! how it was started instead of running anything; a fake `codex` does the
//! same for `tokamak launch codex` and counts its `--version` probes.
#![cfg(unix)]

use serde_json::{json, Value};
use std::collections::BTreeMap;
use std::io::{BufRead, BufReader, Write};
use std::net::TcpListener;
use std::path::{Path, PathBuf};
use std::process::{Command, Output};
use std::sync::{Arc, Mutex};

const PINNED: &str = "2.1.283";

#[derive(Default)]
struct Seen {
    requests: Vec<String>,
    /// Make `/auth/me` answer only after this long.
    auth_me_delay: Option<std::time::Duration>,
}

impl Seen {
    fn count(&self, path: &str) -> usize {
        self.requests.iter().filter(|p| p.as_str() == path).count()
    }
}

/// A keep-alive mock of the few Tokamak routes a launch reads.
fn serve(seen: Arc<Mutex<Seen>>) -> String {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let url = format!("http://{}", listener.local_addr().unwrap());
    std::thread::spawn(move || {
        for stream in listener.incoming() {
            let Ok(stream) = stream else { continue };
            let seen = seen.clone();
            std::thread::spawn(move || {
                let mut writer = stream.try_clone().unwrap();
                let mut reader = BufReader::new(stream);
                loop {
                    let mut line = String::new();
                    if reader.read_line(&mut line).unwrap_or(0) == 0 {
                        return;
                    }
                    loop {
                        let mut header = String::new();
                        if reader.read_line(&mut header).unwrap_or(0) == 0 {
                            return;
                        }
                        if header.trim().is_empty() {
                            break;
                        }
                    }
                    let path = line
                        .split_whitespace()
                        .nth(1)
                        .unwrap_or("")
                        .split('?')
                        .next()
                        .unwrap_or("")
                        .to_string();
                    let auth_me_delay = {
                        let mut seen = seen.lock().unwrap();
                        seen.requests.push(path.clone());
                        seen.auth_me_delay
                    };
                    if path == "/auth/me" {
                        if let Some(delay) = auth_me_delay {
                            std::thread::sleep(delay);
                        }
                    }
                    let (status, extra, body) = match path.as_str() {
                        "/v1/models" => (
                            200,
                            "X-Tokamak-Native-Claude-Routing: configured\r\n",
                            json!({"data":[{"id":"fixture/model","context_length":64000}]}),
                        ),
                        "/v1/me/org-features" => (
                            200,
                            "",
                            json!({"features":{"insights_prompt_summaries":false}}),
                        ),
                        "/auth/me" => (200, "", json!({"id": "7"})),
                        _ => (404, "", json!({"error":"not found"})),
                    };
                    let body = body.to_string();
                    let _ = write!(
                        writer,
                        "HTTP/1.1 {status} X\r\n{extra}Content-Type: application/json\r\nContent-Length: {}\r\n\r\n{body}",
                        body.len()
                    );
                    let _ = writer.flush();
                }
            });
        }
    });
    url
}

struct Fixture {
    home: tempfile::TempDir,
    seen: Arc<Mutex<Seen>>,
}

impl Fixture {
    fn new() -> Fixture {
        let home = tempfile::tempdir().unwrap();
        let seen = Arc::new(Mutex::new(Seen::default()));
        let endpoint = serve(seen.clone());
        let config = json!({
            "config_version": 5,
            "api_endpoint": endpoint,
            "api_key": "fixture-key",
            "user_id": "7",
            "email": "fixture@example.invalid",
            "default_model": "",
            "organization_id": 1,
            "organization_name": "One",
            "logging_enabled": true,
            "created_at": "2026-01-01T00:00:00.000Z"
        });
        let path = home.path().join(".tokamak/config.json");
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        std::fs::write(&path, serde_json::to_vec(&config).unwrap()).unwrap();

        let bin = home.path().join("bin");
        std::fs::create_dir_all(&bin).unwrap();
        let script = bin.join("claude");
        std::fs::write(
            &script,
            format!(
                r#"#!/bin/sh
if [ "$1" = "--version" ]; then echo "{PINNED} (Claude Code)"; exit 0; fi
out="$HOME/claude-run"
mkdir -p "$out"
printf '%s\n' "$@" > "$out/args"
if [ "$1" = "--settings" ]; then cp "$2" "$out/settings.json"; fi
exit 0
"#
            ),
        )
        .unwrap();
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&script, std::fs::Permissions::from_mode(0o755)).unwrap();
        let codex = bin.join("codex");
        std::fs::write(
            &codex,
            r#"#!/bin/sh
if [ "$1" = "--version" ]; then
  echo probe >> "$HOME/codex-version-probes"
  echo "codex-cli 0.162.1"
  exit 0
fi
out="$HOME/codex-run"
mkdir -p "$out"
printf '%s\n' "$@" > "$out/args"
exit 0
"#,
        )
        .unwrap();
        std::fs::set_permissions(&codex, std::fs::Permissions::from_mode(0o755)).unwrap();
        Fixture { home, seen }
    }

    /// A login that never cached its user id: the launch asks `/auth/me`.
    fn without_user_id(self) -> Fixture {
        let path = self.home.path().join(".tokamak/config.json");
        let mut config: Value = serde_json::from_slice(&std::fs::read(&path).unwrap()).unwrap();
        config.as_object_mut().unwrap().remove("user_id");
        std::fs::write(&path, serde_json::to_vec(&config).unwrap()).unwrap();
        self
    }

    fn saved_user_id(&self) -> Option<String> {
        let path = self.home.path().join(".tokamak/config.json");
        let config: Value = serde_json::from_slice(&std::fs::read(path).unwrap()).unwrap();
        config["user_id"].as_str().map(str::to_string)
    }

    fn codex_version_probes(&self) -> usize {
        std::fs::read_to_string(self.home.path().join("codex-version-probes"))
            .map(|text| text.lines().count())
            .unwrap_or(0)
    }

    fn launch(&self, args: &[&str]) -> Output {
        self.launch_with(args, &[])
    }

    fn launch_with(&self, args: &[&str], env: &[(&str, &str)]) -> Output {
        let path = format!("{}:/usr/bin:/bin", self.home.path().join("bin").display());
        let mut command = Command::new(env!("CARGO_BIN_EXE_tokamak"));
        for key in [
            "CLAUDE_CODE_GATEWAY_HINT_HEADERS",
            "ENABLE_TOOL_SEARCH",
            "TOKAMAK_LAUNCH_TIMING",
        ] {
            command.env_remove(key);
        }
        command.envs(env.iter().copied());
        command
            .arg("launch")
            .args(args)
            .env("HOME", self.home.path())
            .env("USERPROFILE", self.home.path())
            .env("PATH", path)
            .env("TOKAMAK_BAND", "prod")
            .env("TOKAMAK_DISABLE_AUTO_UPDATE", "1")
            // An explicit pin: no manifest request to the public site.
            .env("TOKAMAK_CLAUDE_VERSION", PINNED)
            .env_remove("TOKAMAK_API_KEY")
            .env_remove("TOKAMAK_BASE_URL")
            .env_remove("TOKAMAK_SKIP_CLAUDE_PIN")
            .env_remove("CODEX_HOME")
            .output()
            .unwrap()
    }

    fn run_dir(&self) -> PathBuf {
        self.home.path().join("claude-run")
    }

    fn settings_env(&self) -> BTreeMap<String, Value> {
        let settings: Value =
            serde_json::from_slice(&std::fs::read(self.run_dir().join("settings.json")).unwrap())
                .unwrap();
        settings["env"]
            .as_object()
            .unwrap()
            .iter()
            .map(|(k, v)| (k.clone(), v.clone()))
            .collect()
    }
}

fn assert_launched(output: &Output, dir: &Path) {
    assert!(
        output.status.success(),
        "stdout: {}\nstderr: {}",
        String::from_utf8_lossy(&output.stdout),
        String::from_utf8_lossy(&output.stderr)
    );
    assert!(dir.join("args").exists(), "the fake claude never ran");
}

#[test]
fn a_router_launch_reads_the_model_list_once() {
    let fixture = Fixture::new();
    let output = fixture.launch(&["claude", "--no-install-skills", "--", "-p", "hi"]);
    assert_launched(&output, &fixture.run_dir());
    let seen = fixture.seen.lock().unwrap();
    // The access probe and the native-routing probe used to make one request
    // each; they now share it.
    assert_eq!(seen.count("/v1/models"), 1, "{:?}", seen.requests);
    assert_eq!(seen.count("/v1/me/org-features"), 1, "{:?}", seen.requests);
    assert_eq!(seen.requests.len(), 2, "{:?}", seen.requests);
}

#[test]
fn a_model_launch_takes_the_context_window_from_the_same_listing() {
    let fixture = Fixture::new();
    let output = fixture.launch(&[
        "claude",
        "--model",
        "fixture/model",
        "--no-install-skills",
        "--",
        "-p",
        "hi",
    ]);
    assert_launched(&output, &fixture.run_dir());
    let seen = fixture.seen.lock().unwrap();
    // The catalog row 404s, so the metadata hydrate falls back to the model
    // listing: the probe's answer, not a new request.
    assert_eq!(seen.count("/v1/models"), 1, "{:?}", seen.requests);
    assert_eq!(
        seen.count("/v1/models/catalogs/fixture%2Fmodel")
            + seen.count("/v1/models/catalogs/fixture/model"),
        1,
        "{:?}",
        seen.requests
    );
    drop(seen);
    assert_eq!(
        fixture.settings_env()["CLAUDE_CODE_AUTO_COMPACT_WINDOW"],
        "64000"
    );
}

#[test]
fn a_router_launch_turns_on_gateway_hint_headers_unless_the_operator_chose() {
    let args = ["claude", "--no-install-skills", "--", "-p", "hi"];
    let fixture = Fixture::new();
    assert_launched(&fixture.launch(&args), &fixture.run_dir());
    assert_eq!(
        fixture.settings_env()["CLAUDE_CODE_GATEWAY_HINT_HEADERS"],
        "1"
    );

    let fixture = Fixture::new();
    let output = fixture.launch_with(&args, &[("CLAUDE_CODE_GATEWAY_HINT_HEADERS", "0")]);
    assert_launched(&output, &fixture.run_dir());
    assert_eq!(
        fixture.settings_env()["CLAUDE_CODE_GATEWAY_HINT_HEADERS"],
        "0"
    );
}

#[test]
fn tool_search_is_turned_on_for_claude_models_only() {
    let fixture = Fixture::new();
    let output = fixture.launch(&["claude", "--no-install-skills", "--", "-p", "hi"]);
    assert_launched(&output, &fixture.run_dir());
    assert_eq!(fixture.settings_env()["ENABLE_TOOL_SEARCH"], "true");

    // A pinned catalog model outside Claude keeps Claude Code's default.
    let fixture = Fixture::new();
    let output = fixture.launch(&[
        "claude",
        "--model",
        "fixture/model",
        "--no-install-skills",
        "--",
        "-p",
        "hi",
    ]);
    assert_launched(&output, &fixture.run_dir());
    assert!(!fixture.settings_env().contains_key("ENABLE_TOOL_SEARCH"));

    let fixture = Fixture::new();
    let output = fixture.launch_with(
        &["claude", "--no-install-skills", "--", "-p", "hi"],
        &[("ENABLE_TOOL_SEARCH", "auto:5")],
    );
    assert_launched(&output, &fixture.run_dir());
    assert_eq!(fixture.settings_env()["ENABLE_TOOL_SEARCH"], "auto:5");
}

#[test]
fn a_codex_launch_probes_codex_once_and_asks_each_route_once() {
    let fixture = Fixture::new().without_user_id();
    let output = fixture.launch(&["codex", "--no-install-skills", "--", "exec", "hi"]);
    assert_launched(&output, &fixture.home.path().join("codex-run"));
    // One `codex --version` answers both "is it installed" and "which
    // version"; it used to run twice.
    assert_eq!(fixture.codex_version_probes(), 1);
    let seen = fixture.seen.lock().unwrap();
    assert_eq!(seen.count("/v1/models"), 1, "{:?}", seen.requests);
    assert_eq!(seen.count("/v1/me/org-features"), 1, "{:?}", seen.requests);
    assert_eq!(seen.count("/auth/me"), 1, "{:?}", seen.requests);
    assert_eq!(seen.requests.len(), 3, "{:?}", seen.requests);
    drop(seen);
    // The identity read still caches the user id for the next launch.
    assert_eq!(fixture.saved_user_id().as_deref(), Some("7"));
}

#[test]
fn a_slow_identity_read_is_bounded_and_never_blocks_the_launch() {
    let fixture = Fixture::new().without_user_id();
    fixture.seen.lock().unwrap().auth_me_delay = Some(std::time::Duration::from_secs(30));
    let started = std::time::Instant::now();
    let output = fixture.launch(&["codex", "--no-install-skills", "--", "exec", "hi"]);
    // The read gives up at its own deadline (5 s), not the transport's 60 s.
    assert!(
        started.elapsed() < std::time::Duration::from_secs(15),
        "took {:?}",
        started.elapsed()
    );
    assert_launched(&output, &fixture.home.path().join("codex-run"));
    let stdout = String::from_utf8_lossy(&output.stdout);
    assert!(stdout.contains("Client telemetry unavailable"), "{stdout}");
    assert_eq!(fixture.saved_user_id(), None);
}

#[test]
fn launch_timing_reports_phases_only_when_asked() {
    let fixture = Fixture::new();
    let report = fixture.home.path().join("timing.txt");
    let output = fixture.launch_with(
        &["codex", "--no-install-skills", "--", "exec", "hi"],
        &[("TOKAMAK_LAUNCH_TIMING", report.to_str().unwrap())],
    );
    assert_launched(&output, &fixture.home.path().join("codex-run"));
    let text = std::fs::read_to_string(&report).unwrap();
    for phase in [
        "config load",
        "self-update check",
        "models catalog",
        "org features",
        "client install check",
        "child spawn",
        "total to client start",
    ] {
        assert!(text.contains(phase), "{phase} missing from:\n{text}");
    }
    // Phase names and durations only: never the key or the endpoint.
    assert!(
        !text.contains("fixture-key") && !text.contains("127.0.0.1"),
        "{text}"
    );

    let fixture = Fixture::new();
    let output = fixture.launch(&["codex", "--no-install-skills", "--", "exec", "hi"]);
    assert_launched(&output, &fixture.home.path().join("codex-run"));
    assert!(!String::from_utf8_lossy(&output.stderr).contains("launch timing"));
}
