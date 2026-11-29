//! Jan Agent (`tokamak launch jan-agent`; the binary is `jan`, janhq/jan) on
//! the Tokamak router. The launch name is not bare `jan` because the Jan
//! desktop app is also Jan, and ships a `jan` CLI of its own (`serve`,
//! `launch`, `models`) that prints the same `jan <ver>` version line: the
//! binary is told apart by `jan cli agent`, which only Jan Agent has.
//!
//! Managed mode only. Jan takes a gateway at run time the way Claude Code
//! does, so the launch is argv and environment and nothing else:
//! `--provider tokamak --model tokamak/<id>`, `TOKAMAK_API_KEY` (Jan reads it
//! as `<PROVIDER>_API_KEY` for the named provider), `JAN_BASE_URL` and
//! `JAN_CUSTOM_HEADERS` (the attribution headers, Claude's
//! `ANTHROPIC_CUSTOM_HEADERS` format). Jan keeps a provider configured this
//! way session-scoped: it never writes it to `~/.jan`, and refuses to change
//! the Tokamak sign-in while the key comes from here, so the user's own Jan
//! configuration is untouched and there is nothing to restore.
//!
//! What a build supports is read from `jan cli agent status`, never guessed
//! from its version: the launch runs only when that report shows the
//! run-time overrides and resolves the `tokamak` provider to this band with
//! the key and both headers, and metrics are exported only when it reports
//! `otlp-delta` (delta points that each carry `session.id`).
use std::ffi::OsStr;
use std::io::Read;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::time::{Duration, Instant};

use serde_json::Value;

use crate::config::TokamakConfig;
use crate::launch::agents::normalize_api_endpoint;
use crate::launch::telemetry::{self, Signals};
use crate::ui::logger::{log_error, log_info, log_step, log_steps_done, log_warning, StepStatus};

/// The client label Insights stores Jan Agent under; also Jan's own
/// `service.name` and the product token of its `Jan-Agent/<ver>` User-Agent.
pub const CLIENT: &str = "jan-agent";
/// Jan's built-in provider id for Tokamak.
pub const PROVIDER: &str = "tokamak";
/// Capabilities a build must report for a managed launch.
pub const REQUIRED_CAPABILITIES: [&str; 4] = [
    "provider-overrides",
    "session-overrides",
    "custom-headers",
    "session-scoped-providers",
];
/// Metric points that are delta and each carry `session.id`: what Insights
/// can fold. Without it a launch exports logs only.
pub const METRICS_CAPABILITY: &str = "otlp-delta";

/// The official installers: the latest agent-nightly build, into
/// `$JAN_INSTALL_DIR` or the per-user directory `install_locations` checks.
const INSTALL_SH: &str = "https://delta.jan.ai/jan-cli/install-jan-agent.sh";
const INSTALL_PS1: &str = "https://delta.jan.ai/jan-cli/install-jan-agent.ps1";

const VERSION_TIMEOUT: Duration = Duration::from_secs(5);
const PROBE_TIMEOUT: Duration = Duration::from_secs(10);

/// The telemetry keys this launcher owns beyond the shared exporter block.
const JAN_OTEL_KEYS: [&str; 9] = [
    "JAN_AGENT_ENABLE_TELEMETRY",
    "OTEL_SDK_DISABLED",
    "OTEL_SERVICE_NAME",
    "OTEL_LOG_TOOL_DETAILS",
    "OTEL_METRICS_INCLUDE_SESSION_ID",
    "OTEL_TRACES_EXPORT_INTERVAL",
    "OTEL_EXPORTER_OTLP_TIMEOUT",
    "OTEL_EXPORTER_OTLP_TRACES_HEADERS",
    "TRACEPARENT",
];

/// The inference keys this launcher owns. `JAN_API_KEY` beats
/// `TOKAMAK_API_KEY`; `TOKAMAK_BASE_URL` is the Tokamak CLI's own form
/// (no `/v1`); `TOKAMAK_WEB_URL` would steer Jan's sign-in pages.
const INFERENCE_UNSET: [&str; 3] = ["JAN_API_KEY", "TOKAMAK_BASE_URL", "TOKAMAK_WEB_URL"];

// ─── Argument classification ───────────────────────────────────────────────

/// Where the launch flags go.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Mode {
    /// Bare `jan`: the interactive TUI. Flags go first.
    Tui,
    /// `jan cli agent run|step …`: flags go right after `run`/`step`, the
    /// position clap accepts them in (the TUI's top-level flags are not
    /// global).
    Headless { insert_at: usize },
}

/// A classified passthrough: the arguments to hand Jan (a lone task word
/// already turned into `--task`), where the launch flags go, and the project
/// the agent will run in (for the pre-launch probe).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Invocation {
    pub mode: Mode,
    pub args: Vec<String>,
    pub project: Option<String>,
}

/// Top-level TUI flags that take a value (`--resume` takes one optionally).
const TOP_VALUE_FLAGS: [&str; 3] = ["--project", "--task", "--image"];
/// Flags the launch sets itself; a second copy would be a clap error or
/// would route the session away from Tokamak.
const OWNED_FLAGS: [&str; 4] = ["--model", "--provider", "--api-key", "--base-url"];
/// Native subcommands `tokamak launch jan-agent` does not start: they are not
/// agent sessions, or (RPC) take their provider from their host.
const NATIVE_SUBCOMMANDS: [&str; 9] = [
    "login", "auth", "usage", "config", "plugin", "mcp", "update", "help", "cli",
];

fn owned_flag(arg: &str) -> Option<&'static str> {
    OWNED_FLAGS
        .into_iter()
        .find(|flag| arg == *flag || arg.starts_with(&format!("{flag}=")))
}

fn flag_value(args: &[String], i: usize, flag: &str) -> Option<(String, usize)> {
    let arg = &args[i];
    if let Some(value) = arg.strip_prefix(&format!("{flag}=")) {
        return Some((value.to_string(), 1));
    }
    (arg == flag)
        .then(|| args.get(i + 1).map(|v| (v.clone(), 2)))
        .flatten()
}

/// Classify what follows `tokamak launch jan-agent`. Pure: no process, no I/O.
pub fn classify(args: &[String]) -> Result<Invocation, String> {
    let invocation = classify_mode(args)?;
    // Only agent sessions get here: a native subcommand was already refused
    // with its own message, whatever flags it carried.
    if let Some(flag) = args.iter().find_map(|a| owned_flag(a)) {
        return Err(format!(
            "{flag} is set by tokamak launch; choose the model with `tokamak launch jan-agent --model <catalog-id>`."
        ));
    }
    Ok(invocation)
}

fn classify_mode(args: &[String]) -> Result<Invocation, String> {
    let mut project = None;
    let mut positionals: Vec<usize> = Vec::new();
    let mut i = 0;
    while i < args.len() {
        let arg = args[i].as_str();
        if matches!(arg, "-h" | "--help" | "-V" | "--version" | "--") {
            return Err(format!(
                "`jan {arg}` is not an agent session; run `jan {arg}` directly."
            ));
        }
        if let Some(flag) = TOP_VALUE_FLAGS
            .into_iter()
            .find(|f| arg == *f || arg.starts_with(&format!("{f}=")))
        {
            let Some((value, width)) = flag_value(args, i, flag) else {
                return Err(format!("{flag} needs a value."));
            };
            if flag == "--project" {
                project = Some(value);
            }
            i += width;
            continue;
        }
        if arg == "--resume" {
            // `--resume [ID]`: clap takes the next word as the id when it is
            // not a flag, so the classifier does too.
            i += match args.get(i + 1) {
                Some(next) if !next.starts_with('-') => 2,
                _ => 1,
            };
            continue;
        }
        if arg.starts_with('-') {
            i += 1;
            continue;
        }
        if NATIVE_SUBCOMMANDS.contains(&arg) {
            if arg == "cli" {
                let sub = args.get(i + 1).map(String::as_str);
                let verb = args.get(i + 2).map(String::as_str);
                if sub == Some("agent") && matches!(verb, Some("run" | "step")) {
                    if project.is_some() {
                        return Err(format!(
                            "put --project after `cli agent {}`: Jan ignores a top-level --project there.",
                            verb.unwrap_or("run")
                        ));
                    }
                    let insert_at = i + 3;
                    let project = headless_project(&args[insert_at..]);
                    return Ok(Invocation {
                        mode: Mode::Headless { insert_at },
                        args: args.to_vec(),
                        project,
                    });
                }
            }
            let shown = args[i..]
                .iter()
                .take(3)
                .cloned()
                .collect::<Vec<_>>()
                .join(" ");
            return Err(format!(
                "`jan {shown}` is not an agent session tokamak launch starts; run it directly with `jan`. \
                 tokamak launch jan-agent starts the TUI or `-- cli agent run \"<task>\"`."
            ));
        }
        positionals.push(i);
        i += 1;
    }
    let mut args = args.to_vec();
    match positionals.as_slice() {
        [] => {}
        [only] => {
            // Jan's TUI takes no positional prompt; a lone word is the task.
            let task = args.remove(*only);
            args.splice(*only..*only, ["--task".to_string(), task]);
        }
        _ => {
            return Err(
                "Jan's TUI takes one task: quote it, e.g. tokamak launch jan-agent -- \"fix the build\"."
                    .into(),
            )
        }
    }
    Ok(Invocation {
        mode: Mode::Tui,
        args,
        project,
    })
}

fn headless_project(args: &[String]) -> Option<String> {
    (0..args.len()).find_map(|i| flag_value(args, i, "--project").map(|(v, _)| v))
}

/// The child's argv: the launch flags in the position the mode takes them.
/// The catalog id always gets the `tokamak/` prefix, even when it already
/// starts with one (`tokamak/auto`): Jan strips exactly one provider prefix.
pub fn child_args(invocation: &Invocation, model: &str) -> Vec<String> {
    let flags = [
        "--provider".to_string(),
        PROVIDER.to_string(),
        "--model".to_string(),
        format!("{PROVIDER}/{model}"),
    ];
    let mut args = invocation.args.clone();
    let at = match invocation.mode {
        Mode::Tui => 0,
        Mode::Headless { insert_at } => insert_at,
    };
    args.splice(at..at, flags);
    args
}

// ─── Environment ───────────────────────────────────────────────────────────

/// The band's OpenAI-compatible root, as Jan's providers spell it.
pub fn band_base_url(config: &TokamakConfig) -> String {
    format!("{}/v1", normalize_api_endpoint(&config.api_endpoint))
}

/// What inference needs: the key, the band and the attribution headers. The
/// user's own `JAN_CUSTOM_HEADERS` lines are kept, the two Tokamak owns are
/// replaced (any case).
pub fn inference_env(
    config: &TokamakConfig,
    existing_headers: Option<&str>,
) -> (Vec<(String, String)>, Vec<String>) {
    let env = vec![
        ("TOKAMAK_API_KEY".to_string(), config.api_key.clone()),
        ("JAN_BASE_URL".to_string(), band_base_url(config)),
        (
            "JAN_CUSTOM_HEADERS".to_string(),
            telemetry::anthropic_custom_headers(CLIENT, existing_headers),
        ),
    ];
    (env, INFERENCE_UNSET.map(String::from).to_vec())
}

fn owned_telemetry_keys() -> Vec<String> {
    let mut keys = telemetry::exporter_env_keys();
    keys.extend(JAN_OTEL_KEYS.map(String::from));
    keys
}

/// The telemetry block. Logs always when there is an identity to send them
/// under; metrics only when the build folds (`otlp-delta`); traces never:
/// Insights counts spans and log events alike, so both would count every
/// request and tool call twice.
pub fn telemetry_env(
    config: &TokamakConfig,
    metrics: bool,
    prompt_capture: bool,
) -> (Vec<(String, String)>, Vec<String>) {
    let unset = owned_telemetry_keys();
    let mut env: Vec<(String, String)> = Vec::new();
    let exporter = telemetry::exporter_env(
        config,
        CLIENT,
        "http/protobuf",
        Signals {
            logs: true,
            metrics,
            traces: false,
        },
    );
    if exporter.is_empty() {
        // No identity: say so explicitly, so a `[telemetry] enabled = true`
        // in the user's Jan config cannot export to a stale endpoint.
        env.push(("JAN_AGENT_ENABLE_TELEMETRY".into(), "0".into()));
        return (env, unset);
    }
    env.push(("JAN_AGENT_ENABLE_TELEMETRY".into(), "1".into()));
    env.extend(exporter);
    env.push(("OTEL_SERVICE_NAME".into(), CLIENT.into()));
    // The launcher's heartbeat: Insights calls a session live while it
    // reports within five minutes.
    env.push(("OTEL_LOGS_EXPORT_INTERVAL".into(), "15000".into()));
    if metrics {
        env.push(("OTEL_METRIC_EXPORT_INTERVAL".into(), "30000".into()));
    }
    if prompt_capture {
        env.push(("OTEL_LOG_USER_PROMPTS".into(), "1".into()));
    }
    (env, unset)
}

/// The probe's environment: exactly the inference environment, with Jan's
/// update check and telemetry off. Telemetry is decided after the probe,
/// from what it reports; `status` never starts OTLP anyway.
pub fn probe_env(
    config: &TokamakConfig,
    existing_headers: Option<&str>,
) -> (Vec<(String, String)>, Vec<String>) {
    let (mut env, mut unset) = inference_env(config, existing_headers);
    env.push(("JAN_CLI_NO_UPDATE_CHECK".into(), "1".into()));
    env.push(("JAN_AGENT_ENABLE_TELEMETRY".into(), "0".into()));
    unset.extend(owned_telemetry_keys());
    unset.retain(|key| !env.iter().any(|(set, _)| set == key));
    (env, unset)
}

/// Inference and telemetry merged for the child: later sets win, and nothing
/// that is set is also unset.
pub fn child_env(
    inference: (Vec<(String, String)>, Vec<String>),
    telemetry: (Vec<(String, String)>, Vec<String>),
) -> (Vec<(String, String)>, Vec<String>) {
    let (mut env, mut unset) = inference;
    for (key, value) in telemetry.0 {
        env.retain(|(set, _)| *set != key);
        env.push((key, value));
    }
    unset.extend(telemetry.1);
    unset.sort();
    unset.dedup();
    unset.retain(|key| !env.iter().any(|(set, _)| set == key));
    (env, unset)
}

// ─── The capability probe ──────────────────────────────────────────────────

/// Why a probe refused the launch, each with its own remedy.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ProbeFailure {
    /// The build predates the run-time overrides.
    Outdated {
        missing: Vec<String>,
    },
    /// No `tokamak` provider resolved.
    NoProvider,
    /// The provider resolved somewhere else, or from somewhere that is not
    /// this launch (a project `[provider]` override, say).
    Redirected {
        base_url: String,
        source: String,
    },
    NoKey,
    HeadersMissing,
    Unparseable,
}

impl ProbeFailure {
    pub fn message(&self, band: &str) -> String {
        match self {
            ProbeFailure::Outdated { missing } => format!(
                "This Jan build cannot take a gateway at run time (missing: {}). Update it with `jan update`, then retry.",
                missing.join(", ")
            ),
            ProbeFailure::NoProvider => {
                "Jan did not resolve a `tokamak` provider from the launch; update Jan with `jan update`.".into()
            }
            ProbeFailure::Redirected { base_url, source } => format!(
                "Jan resolves the tokamak provider to {base_url} (from its {source} configuration), not {band}. \
                 Remove the project's [provider] override for tokamak, or run `jan` directly."
            ),
            ProbeFailure::NoKey => {
                "Jan did not pick up the Tokamak key from the launch; update Jan with `jan update`.".into()
            }
            ProbeFailure::HeadersMissing => {
                "Jan did not pick up the attribution headers from the launch; update Jan with `jan update`.".into()
            }
            ProbeFailure::Unparseable => {
                "Could not read `jan cli agent status` (unexpected output from this Jan build); update Jan or run it directly.".into()
            }
        }
    }
}

/// What a passing probe tells the launch.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Capabilities {
    /// The build exports delta metrics with `session.id` on every point.
    pub metrics: bool,
}

fn same_base_url(a: &str, b: &str) -> bool {
    let norm = |s: &str| s.trim().trim_end_matches('/').to_ascii_lowercase();
    norm(a) == norm(b)
}

/// Read `jan cli agent status --provider tokamak` output. Pure.
pub fn check_status(json: &str, band_base: &str) -> Result<Capabilities, ProbeFailure> {
    let status: Value = serde_json::from_str(json).map_err(|_| ProbeFailure::Unparseable)?;
    let capabilities: Vec<&str> = status
        .get("capabilities")
        .and_then(Value::as_array)
        .map(|caps| caps.iter().filter_map(Value::as_str).collect())
        .unwrap_or_default();
    let missing: Vec<String> = REQUIRED_CAPABILITIES
        .iter()
        .filter(|cap| !capabilities.contains(cap))
        .map(|cap| cap.to_string())
        .collect();
    if !missing.is_empty() {
        return Err(ProbeFailure::Outdated { missing });
    }
    let providers = status
        .get("providers")
        .and_then(Value::as_array)
        .ok_or(ProbeFailure::Unparseable)?;
    let tokamak = providers
        .iter()
        .find(|p| p.get("provider").and_then(Value::as_str) == Some(PROVIDER))
        .ok_or(ProbeFailure::NoProvider)?;
    let base_url = tokamak
        .get("base_url")
        .and_then(Value::as_str)
        .unwrap_or("");
    let source = tokamak
        .get("base_url_source")
        .and_then(Value::as_str)
        .unwrap_or("unknown");
    if !same_base_url(base_url, band_base) || !matches!(source, "env" | "flag") {
        return Err(ProbeFailure::Redirected {
            base_url: base_url.to_string(),
            source: source.to_string(),
        });
    }
    if tokamak.get("has_api_key").and_then(Value::as_bool) != Some(true) {
        return Err(ProbeFailure::NoKey);
    }
    let headers: Vec<String> = tokamak
        .get("header_names")
        .and_then(Value::as_array)
        .map(|names| {
            names
                .iter()
                .filter_map(Value::as_str)
                .map(str::to_ascii_lowercase)
                .collect()
        })
        .unwrap_or_default();
    let has = |name: &str| headers.iter().any(|h| h == &name.to_ascii_lowercase());
    if !has("X-Client-Name") || !has(telemetry::LAUNCH_HEADER) {
        return Err(ProbeFailure::HeadersMissing);
    }
    Ok(Capabilities {
        metrics: capabilities.contains(&METRICS_CAPABILITY),
    })
}

// ─── Finding the binary ────────────────────────────────────────────────────

/// Where the official installers put `jan` when it is not on PATH: they only
/// add themselves to PATH on request (`install-jan-agent.ps1 -AddToPath`),
/// or warn (`install-jan-agent.sh`).
pub fn install_locations(
    env: &dyn Fn(&str) -> Option<String>,
    home: &Path,
    windows: bool,
) -> Vec<PathBuf> {
    let exe = if windows { "jan.exe" } else { "jan" };
    let mut out = Vec::new();
    if let Some(dir) = env("JAN_INSTALL_DIR").filter(|d| !d.trim().is_empty()) {
        out.push(PathBuf::from(dir).join(exe));
    }
    if windows {
        if let Some(local) = env("LOCALAPPDATA").filter(|d| !d.trim().is_empty()) {
            out.push(PathBuf::from(local).join("Programs").join("Jan").join(exe));
        }
    } else {
        out.push(home.join(".local").join("bin").join(exe));
    }
    out
}

/// `jan --version` prints `jan <ver>`: nightlies `X.Y.Z-N`, other builds
/// `X.Y.Z`. Anything else is some other program named `jan`.
pub fn parse_version(output: &str) -> Option<String> {
    let line = output.lines().next()?.trim();
    let version = line.strip_prefix("jan ")?;
    let (core, run) = match version.split_once('-') {
        Some((core, run)) => (core, Some(run)),
        None => (version, None),
    };
    let parts: Vec<&str> = core.split('.').collect();
    let numeric = |s: &str| !s.is_empty() && s.bytes().all(|b| b.is_ascii_digit());
    (parts.len() == 3 && parts.iter().all(|p| numeric(p)) && run.is_none_or(numeric))
        .then(|| version.to_string())
}

/// Only Jan Agent has this subcommand; the Jan desktop app's `jan` answers
/// `--version` just the same. Help exits before Jan reads any configuration.
const AGENT_HELP: [&str; 3] = ["cli", "agent", "--help"];

/// The Jan desktop app's executable. The app installs to
/// `%LOCALAPPDATA%\Programs\Jan`, the Jan Agent installer's default for
/// `jan.exe` too: the names differ only in case, so on a case-insensitive file
/// system the agent's path finds the app, and `Jan.exe --version` opens it.
const DESKTOP_EXE: &str = "Jan.exe";

/// Whether `dir` holds an entry spelled exactly `name`, case included.
fn has_entry_named(dir: &Path, name: &str) -> bool {
    std::fs::read_dir(dir).is_ok_and(|entries| {
        entries
            .filter_map(Result::ok)
            .any(|entry| entry.file_name() == name)
    })
}

/// A file that is spelled on disk exactly as `path` spells it.
fn is_file_named_exactly(path: &Path) -> bool {
    path.is_file()
        && match (path.parent(), path.file_name().and_then(|n| n.to_str())) {
            (Some(dir), Some(name)) => has_entry_named(dir, name),
            _ => false,
        }
}

/// `exe` in each absolute PATH directory. Pure. An empty entry would give a
/// bare `jan`, which `is_file` looks for in the current directory while
/// `Command::new` searches PATH, so the checked file would not be the one run;
/// a relative entry depends on the current directory.
fn path_entries(path_var: Option<&OsStr>, exe: &str) -> Vec<PathBuf> {
    path_var
        .map(|path| {
            std::env::split_paths(path)
                .filter(|dir| dir.is_absolute())
                .map(|dir| dir.join(exe))
                .collect()
        })
        .unwrap_or_default()
}

/// Every `jan` to try, in order: each PATH directory, then the installers'
/// directories, each once. Every PATH match counts, not the first: the Jan
/// desktop app puts its own `jan` on PATH, ahead of wherever Jan Agent is.
/// Only the native binary counts: Jan Agent ships as `jan`/`jan.exe` alone,
/// with no `.cmd` or npm shim.
fn candidates(path_var: Option<&OsStr>, installs: Vec<PathBuf>, windows: bool) -> Vec<PathBuf> {
    let exe = if windows { "jan.exe" } else { "jan" };
    let mut seen = std::collections::HashSet::new();
    path_entries(path_var, exe)
        .into_iter()
        .chain(installs)
        .filter(|path| {
            let key = path.to_string_lossy();
            seen.insert(if windows {
                key.to_lowercase()
            } else {
                key.into_owned()
            })
        })
        .filter(|path| is_file_named_exactly(path))
        .collect()
}

/// The Jan desktop app's folder, when the app sits where the Jan Agent
/// installer would put `jan.exe` (Windows).
fn desktop_app_dir(env: &dyn Fn(&str) -> Option<String>) -> Option<PathBuf> {
    let local = env("LOCALAPPDATA").filter(|d| !d.trim().is_empty())?;
    let dir = PathBuf::from(local).join("Programs").join("Jan");
    has_entry_named(&dir, DESKTOP_EXE).then_some(dir)
}

/// The stderr line worth showing from a failed `jan cli agent status`, and
/// whether clap wrote it. Clap's `error: …` line comes first and its last line
/// is only "For more information, try '--help'."; it means this build does not
/// know the probe's arguments. Jan's own failures print `Error: …`.
fn failure_detail(stderr: &str) -> (&str, bool) {
    let lines = || {
        stderr
            .lines()
            .map(str::trim)
            .filter(|line| !line.is_empty())
    };
    match lines().find(|line| line.starts_with("error:")) {
        Some(line) => (line, true),
        None => (lines().next_back().unwrap_or(""), false),
    }
}

/// A finished child's output, or why there is none.
#[derive(Debug)]
enum Run {
    Done {
        success: bool,
        stdout: String,
        stderr: String,
    },
    TimedOut,
    Failed(String),
}

/// Run `command args` with piped output, killing it after `timeout`.
fn run_captured(
    command: &str,
    args: &[&str],
    env: &[(String, String)],
    unset: &[String],
    timeout: Duration,
) -> Run {
    let mut cmd = Command::new(command);
    cmd.args(args)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    for key in unset {
        cmd.env_remove(key);
    }
    for (key, value) in env {
        cmd.env(key, value);
    }
    let mut child = match cmd.spawn() {
        Ok(child) => child,
        Err(err) => return Run::Failed(err.to_string()),
    };
    // Drain both pipes on their own threads so a chatty child cannot block
    // on a full pipe while we wait for it.
    let drain = |pipe: Option<Box<dyn Read + Send>>| {
        std::thread::spawn(move || {
            let mut text = String::new();
            if let Some(mut pipe) = pipe {
                let _ = pipe.read_to_string(&mut text);
            }
            text
        })
    };
    let out = drain(
        child
            .stdout
            .take()
            .map(|p| Box::new(p) as Box<dyn Read + Send>),
    );
    let err = drain(
        child
            .stderr
            .take()
            .map(|p| Box::new(p) as Box<dyn Read + Send>),
    );
    let started = Instant::now();
    let status = loop {
        match child.try_wait() {
            Ok(Some(status)) => break status,
            Ok(None) if started.elapsed() >= timeout => {
                let _ = child.kill();
                let _ = child.wait();
                return Run::TimedOut;
            }
            Ok(None) => std::thread::sleep(Duration::from_millis(25)),
            Err(error) => return Run::Failed(error.to_string()),
        }
    };
    Run::Done {
        success: status.success(),
        stdout: out.join().unwrap_or_default(),
        stderr: err.join().unwrap_or_default(),
    }
}

fn install_hint(desktop_in_the_way: bool) -> String {
    if desktop_in_the_way {
        "Install Jan Agent in its own folder: the Jan app is in %LOCALAPPDATA%\\Programs\\Jan, the installer's \
         default, and installing there replaces the app's Jan.exe.\n  \
         $env:JAN_INSTALL_DIR = \"$env:LOCALAPPDATA\\Programs\\jan-agent\"; irm https://delta.jan.ai/jan-cli/install-jan-agent.ps1 | iex\n  \
         then add that folder to your PATH and retry."
            .into()
    } else if crate::platform::is_windows() {
        "Install Jan Agent: irm https://delta.jan.ai/jan-cli/install-jan-agent.ps1 | iex\n  \
         (it installs to %LOCALAPPDATA%\\Programs\\Jan; tokamak launch looks there too), then retry."
            .into()
    } else {
        "Install Jan Agent: curl -fsSL https://delta.jan.ai/jan-cli/install-jan-agent.sh | bash\n  \
         (it installs to ~/.local/bin; add it to PATH or leave it there, tokamak launch looks there too), then retry."
            .into()
    }
}

/// The `jan` to launch: every PATH match first, then the installers'
/// directories, each checked to be Jan Agent. When none is, Jan Agent is
/// installed with the official installer, the way the npm agents are
/// (`process::ensure_agent_installed`), and looked for again; exits with the
/// install hint when that is not possible or does not produce one.
fn locate() -> String {
    let env = |key: &str| std::env::var(key).ok();
    let windows = crate::platform::is_windows();
    let problems = match find(&env, windows) {
        Ok(command) => return command,
        Err(problems) => problems,
    };
    // The installer's default folder there is the Jan app's own: installing
    // would replace the app's Jan.exe, so that case stays a manual step.
    let desktop_in_the_way = windows && desktop_app_dir(&env).is_some();
    if !desktop_in_the_way && install(windows) {
        match find(&env, windows) {
            Ok(command) => return command,
            Err(after) => {
                for problem in after {
                    log_warning(&problem);
                }
            }
        }
    } else {
        for problem in problems {
            log_warning(&problem);
        }
    }
    super::exit_with(&install_hint(desktop_in_the_way))
}

/// Run the official installer for this platform with the terminal attached,
/// so its progress shows. True when it reports success.
fn install(windows: bool) -> bool {
    log_warning("Jan Agent not found. Installing the latest build from delta.jan.ai...");
    let mut command = if windows {
        let mut command = Command::new("powershell");
        command.args([
            "-NoProfile",
            "-ExecutionPolicy",
            "Bypass",
            "-Command",
            &format!("irm {INSTALL_PS1} | iex"),
        ]);
        command
    } else {
        // From a file, not `curl | bash`: piped, the script has no
        // BASH_SOURCE and prints an unbound-variable error under set -u.
        let mut command = Command::new("bash");
        command.arg("-c").arg(format!(
            "set -e; f=$(mktemp); trap 'rm -f \"$f\"' EXIT; \
             curl -fsSL {INSTALL_SH} -o \"$f\"; bash \"$f\""
        ));
        command
    };
    match command.stdin(Stdio::null()).status() {
        Ok(status) if status.success() => true,
        Ok(status) => {
            log_error(&format!("The Jan Agent installer failed ({status})."));
            false
        }
        Err(err) => {
            log_error(&format!("Could not run the Jan Agent installer: {err}"));
            false
        }
    }
}

/// The first candidate that is Jan Agent, or why each one was not.
fn find(env: &dyn Fn(&str) -> Option<String>, windows: bool) -> Result<String, Vec<String>> {
    let installs = install_locations(env, &crate::platform::home_dir(), windows);
    let path_var = std::env::var_os("PATH");
    let mut problems = Vec::new();
    for candidate in candidates(path_var.as_deref(), installs, windows) {
        let candidate = candidate.to_string_lossy().into_owned();
        match run_captured(&candidate, &["--version"], &[], &[], VERSION_TIMEOUT) {
            Run::Done { stdout, .. } => match parse_version(&stdout) {
                Some(version) => {
                    match run_captured(&candidate, &AGENT_HELP, &[], &[], VERSION_TIMEOUT) {
                        Run::Done { success: true, .. } => return Ok(candidate),
                        _ => problems.push(format!(
                            "{candidate} (jan {version}) is not Jan Agent: it has no `jan cli agent` \
                             (the Jan desktop app installs a `jan` like this)"
                        )),
                    }
                }
                None => problems.push(format!("{candidate} is not Jan Agent")),
            },
            Run::TimedOut => problems.push(format!("{candidate} --version timed out")),
            Run::Failed(err) => problems.push(format!("{candidate}: {err}")),
        }
    }
    Err(problems)
}

/// Why the probe refused, and how the launch ends on it: exit 2 for a build
/// or a configuration the user has to change, 1 for a probe that could not
/// run. `updatable` marks the refusals a newer Jan build answers.
#[derive(Debug)]
struct Refusal {
    message: String,
    code: i32,
    updatable: bool,
}

impl Refusal {
    fn exit(self) -> ! {
        log_error(&self.message);
        std::process::exit(self.code)
    }
}

impl ProbeFailure {
    /// A build that predates the run-time overrides, or resolves them only
    /// in part; not a project override or output it cannot read.
    fn updatable(&self) -> bool {
        matches!(
            self,
            ProbeFailure::Outdated { .. }
                | ProbeFailure::NoProvider
                | ProbeFailure::NoKey
                | ProbeFailure::HeadersMissing
        )
    }
}

/// Run the probe and decide.
fn probe(command: &str, config: &TokamakConfig, project: &str) -> Result<Capabilities, Refusal> {
    let (env, unset) = probe_env(config, std::env::var("JAN_CUSTOM_HEADERS").ok().as_deref());
    let args = [
        "cli",
        "agent",
        "status",
        "--project",
        project,
        "--provider",
        PROVIDER,
    ];
    let band = band_base_url(config);
    match run_captured(command, &args, &env, &unset, PROBE_TIMEOUT) {
        Run::Done {
            success: true,
            stdout,
            ..
        } => check_status(&stdout, &band).map_err(|failure| Refusal {
            message: failure.message(&band),
            code: 2,
            updatable: failure.updatable(),
        }),
        Run::Done { stderr, .. } => {
            // Jan's own message (a bad agent.toml, a missing --project
            // directory), or clap's for a build that does not know the
            // probe; the status JSON itself is never echoed, since it can
            // carry hook commands.
            let (detail, usage) = failure_detail(&stderr);
            Err(if usage {
                Refusal {
                    message: format!(
                        "`jan cli agent status` failed: {detail}. This Jan Agent build is too old \
                         for tokamak launch; update it with `jan update`, then retry."
                    ),
                    code: 2,
                    updatable: true,
                }
            } else {
                Refusal {
                    message: format!("`jan cli agent status` failed: {detail}"),
                    code: 1,
                    updatable: false,
                }
            })
        }
        Run::TimedOut => Err(Refusal {
            message: "`jan cli agent status` did not answer within 10 s (a keychain prompt waiting for you?)."
                .into(),
            code: 1,
            updatable: false,
        }),
        Run::Failed(err) => Err(Refusal {
            message: format!("Could not run {command}: {err}"),
            code: 1,
            updatable: false,
        }),
    }
}

/// Probe, and when only a newer Jan build would pass, run `jan update` once
/// and probe again. Exits on a refusal that remains.
fn probe_or_update(command: &str, config: &TokamakConfig, project: &str) -> Capabilities {
    match probe(command, config, project) {
        Ok(capabilities) => capabilities,
        Err(refusal) if refusal.updatable => {
            // The refusal's own text asks for `jan update`; it is shown only
            // if the update does not get the build past the probe.
            log_info(
                "This Jan Agent build is too old for tokamak launch; updating it (jan update)...",
            );
            match Command::new(command)
                .arg("update")
                .stdin(Stdio::null())
                .status()
            {
                Ok(status) if status.success() => {}
                // A failed update leaves the old build: its refusal stands.
                _ => refusal.exit(),
            }
            probe(command, config, project).unwrap_or_else(|refusal| refusal.exit())
        }
        Err(refusal) => refusal.exit(),
    }
}

/// Launch Jan Agent on the Tokamak router. Never returns.
pub fn launch(config: &TokamakConfig, model: &str, args: &[String], prompt_capture: bool) -> ! {
    let invocation = classify(args).unwrap_or_else(|e| super::exit_with(&e));
    let command = locate();
    let project = invocation.project.clone().unwrap_or_else(|| ".".into());
    let capabilities = probe_or_update(&command, config, &project);

    let existing_headers = std::env::var("JAN_CUSTOM_HEADERS").ok();
    let (env, unset) = child_env(
        inference_env(config, existing_headers.as_deref()),
        telemetry_env(config, capabilities.metrics, prompt_capture),
    );
    let argv = child_args(&invocation, model);
    log_step("Launch Jan Agent (Tokamak router)", StepStatus::Active);
    log_steps_done();
    crate::process::spawn_agent(&command, &argv, &env, &unset, None)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn s(args: &[&str]) -> Vec<String> {
        args.iter().map(|a| a.to_string()).collect()
    }

    fn config(user: Option<&str>) -> TokamakConfig {
        TokamakConfig {
            api_endpoint: "https://api.example.test/".into(),
            api_key: "fixture-secret".into(),
            user_id: user.map(String::from),
            ..Default::default()
        }
    }

    #[test]
    fn only_a_build_that_is_too_old_gets_jan_update() {
        let outdated = ProbeFailure::Outdated {
            missing: vec!["custom-headers".into()],
        };
        assert!(outdated.updatable());
        assert!(ProbeFailure::NoProvider.updatable());
        assert!(ProbeFailure::NoKey.updatable());
        assert!(ProbeFailure::HeadersMissing.updatable());
        // A project override is the user's to remove, and output that does
        // not parse says nothing about the build's age.
        let redirected = ProbeFailure::Redirected {
            base_url: "https://elsewhere.test".into(),
            source: "project".into(),
        };
        assert!(!redirected.updatable());
        assert!(!ProbeFailure::Unparseable.updatable());
    }

    #[test]
    fn the_tui_takes_the_launch_flags_first() {
        let inv = classify(&[]).unwrap();
        assert_eq!(inv.mode, Mode::Tui);
        assert_eq!(
            child_args(&inv, "anthropic/claude-x"),
            s(&[
                "--provider",
                "tokamak",
                "--model",
                "tokamak/anthropic/claude-x"
            ])
        );
        let inv = classify(&s(&["--safe", "--project", "/p", "-c"])).unwrap();
        assert_eq!(inv.project.as_deref(), Some("/p"));
        assert_eq!(
            child_args(&inv, "m"),
            s(&[
                "--provider",
                "tokamak",
                "--model",
                "tokamak/m",
                "--safe",
                "--project",
                "/p",
                "-c"
            ])
        );
    }

    #[test]
    fn a_lone_task_becomes_task_and_several_words_must_be_quoted() {
        let inv = classify(&s(&["fix the build"])).unwrap();
        assert_eq!(inv.args, s(&["--task", "fix the build"]));
        let inv = classify(&s(&["--plan", "fix it"])).unwrap();
        assert_eq!(inv.args, s(&["--plan", "--task", "fix it"]));
        assert!(classify(&s(&["fix", "the", "build"]))
            .unwrap_err()
            .contains("quote"));
    }

    #[test]
    fn value_flags_are_skipped_when_finding_the_subcommand() {
        // `--task cli` is a task, not the `cli` subcommand.
        let inv = classify(&s(&["--task", "cli", "--image", "a.png"])).unwrap();
        assert_eq!(inv.mode, Mode::Tui);
        let inv = classify(&s(&["--resume", "abc123"])).unwrap();
        assert_eq!(inv.mode, Mode::Tui);
        assert_eq!(inv.args, s(&["--resume", "abc123"]));
        let inv = classify(&s(&["--resume", "--safe"])).unwrap();
        assert_eq!(inv.args, s(&["--resume", "--safe"]));
    }

    #[test]
    fn headless_runs_take_the_flags_after_run_or_step() {
        let inv = classify(&s(&["cli", "agent", "run", "--project", "/w", "say hi"])).unwrap();
        assert_eq!(inv.mode, Mode::Headless { insert_at: 3 });
        assert_eq!(inv.project.as_deref(), Some("/w"));
        assert_eq!(
            child_args(&inv, "tokamak/auto"),
            s(&[
                "cli",
                "agent",
                "run",
                "--provider",
                "tokamak",
                "--model",
                "tokamak/tokamak/auto",
                "--project",
                "/w",
                "say hi"
            ])
        );
        let inv = classify(&s(&["--safe", "cli", "agent", "step", "t"])).unwrap();
        assert_eq!(inv.mode, Mode::Headless { insert_at: 4 });
        assert!(
            classify(&s(&["--project", "/x", "cli", "agent", "run", "t"]))
                .unwrap_err()
                .contains("after `cli agent run`")
        );
    }

    #[test]
    fn native_subcommands_and_owned_flags_are_refused() {
        for args in [
            &["login"][..],
            &["auth", "status"],
            &["usage"],
            &["config", "set", "--provider", "x"],
            &["update"],
            &["help"],
            &["cli"],
            &["cli", "agent"],
            &["cli", "agent", "rpc"],
            &["cli", "threads", "list"],
            &["-h"],
            &["--version"],
        ] {
            let err = classify(&s(args)).unwrap_err();
            assert!(err.contains("directly"), "{args:?}: {err}");
        }
        for args in [
            &["--model", "x"][..],
            &["--model=x"],
            &["--provider=openai"],
            &["--api-key", "k"],
            &["--base-url=http://x"],
            &["cli", "agent", "run", "--model", "x", "t"],
        ] {
            let err = classify(&s(args)).unwrap_err();
            assert!(err.contains("set by tokamak launch"), "{args:?}: {err}");
        }
    }

    #[test]
    fn inference_env_carries_the_key_band_and_owned_headers_only_once() {
        let cfg = config(Some("u1"));
        let (env, unset) = inference_env(
            &cfg,
            Some("X-Team: keep\nx-client-name: stale\nX-Tokamak-Launch-Id: old"),
        );
        let get = |k: &str| {
            env.iter()
                .find(|(key, _)| key == k)
                .map(|(_, v)| v.as_str())
        };
        assert_eq!(get("TOKAMAK_API_KEY"), Some("fixture-secret"));
        assert_eq!(get("JAN_BASE_URL"), Some("https://api.example.test/v1"));
        assert_eq!(
            get("JAN_CUSTOM_HEADERS"),
            Some(
                format!(
                    "X-Team: keep\nX-Client-Name: jan-agent\nX-Tokamak-Launch-Id: {}",
                    telemetry::launch_id()
                )
                .as_str()
            )
        );
        for key in ["JAN_API_KEY", "TOKAMAK_BASE_URL", "TOKAMAK_WEB_URL"] {
            assert!(unset.iter().any(|k| k == key), "{key} unset");
        }
    }

    #[test]
    fn telemetry_follows_identity_and_the_metrics_capability() {
        let with_metrics = telemetry_env(&config(Some("u/1")), true, false);
        let get = |env: &[(String, String)], k: &str| {
            env.iter().find(|(key, _)| key == k).map(|(_, v)| v.clone())
        };
        let env = &with_metrics.0;
        assert_eq!(get(env, "JAN_AGENT_ENABLE_TELEMETRY").as_deref(), Some("1"));
        assert_eq!(
            get(env, "OTEL_EXPORTER_OTLP_ENDPOINT").as_deref(),
            Some("https://api.example.test/v1/telemetry/users/u%2F1")
        );
        assert_eq!(
            get(env, "OTEL_EXPORTER_OTLP_PROTOCOL").as_deref(),
            Some("http/protobuf")
        );
        assert_eq!(get(env, "OTEL_LOGS_EXPORTER").as_deref(), Some("otlp"));
        assert_eq!(get(env, "OTEL_METRICS_EXPORTER").as_deref(), Some("otlp"));
        assert_eq!(get(env, "OTEL_TRACES_EXPORTER").as_deref(), Some("none"));
        assert_eq!(
            get(env, "OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE").as_deref(),
            Some("delta")
        );
        assert_eq!(get(env, "OTEL_SERVICE_NAME").as_deref(), Some("jan-agent"));
        assert!(get(env, "OTEL_EXPORTER_OTLP_HEADERS")
            .unwrap()
            .contains("X-Client-Name=jan-agent"));
        assert!(get(env, "OTEL_LOG_USER_PROMPTS").is_none());

        let logs_only = telemetry_env(&config(Some("u")), false, true);
        assert_eq!(
            get(&logs_only.0, "OTEL_METRICS_EXPORTER").as_deref(),
            Some("none")
        );
        assert!(get(
            &logs_only.0,
            "OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE"
        )
        .is_none());
        assert_eq!(
            get(&logs_only.0, "OTEL_LOG_USER_PROMPTS").as_deref(),
            Some("1")
        );

        let anonymous = telemetry_env(&config(None), true, true);
        assert_eq!(
            anonymous.0,
            vec![("JAN_AGENT_ENABLE_TELEMETRY".into(), "0".into())]
        );
        assert!(anonymous
            .1
            .iter()
            .any(|k| k == "OTEL_EXPORTER_OTLP_ENDPOINT"));
    }

    #[test]
    fn the_child_env_never_sets_and_unsets_the_same_key_nor_leaks_the_key_to_argv() {
        let cfg = config(Some("u1"));
        let (env, unset) = child_env(inference_env(&cfg, None), telemetry_env(&cfg, true, true));
        assert!(unset.iter().all(|k| !env.iter().any(|(set, _)| set == k)));
        for key in [
            "JAN_API_KEY",
            "TOKAMAK_BASE_URL",
            "OTEL_LOG_TOOL_DETAILS",
            "TRACEPARENT",
            "OTEL_SDK_DISABLED",
        ] {
            assert!(unset.iter().any(|k| k == key), "{key} cleared");
        }
        let argv = child_args(&classify(&[]).unwrap(), "m");
        assert!(!argv.join(" ").contains("fixture-secret"));
        let (probe, probe_unset) = probe_env(&cfg, None);
        assert!(probe
            .iter()
            .any(|(k, v)| k == "JAN_AGENT_ENABLE_TELEMETRY" && v == "0"));
        assert!(probe.iter().any(|(k, _)| k == "JAN_CLI_NO_UPDATE_CHECK"));
        assert!(probe_unset
            .iter()
            .all(|k| !probe.iter().any(|(set, _)| set == k)));
        assert!(probe_unset
            .iter()
            .any(|k| k == "OTEL_EXPORTER_OTLP_ENDPOINT"));
    }

    fn status(caps: &[&str], provider: Value) -> String {
        serde_json::json!({ "capabilities": caps, "providers": [provider] }).to_string()
    }

    fn tokamak(base_url: &str, source: &str, key: bool, headers: &[&str]) -> Value {
        serde_json::json!({
            "provider": "tokamak", "base_url": base_url, "base_url_source": source,
            "has_api_key": key, "models": 0, "header_names": headers,
        })
    }

    const BAND: &str = "https://api.example.test/v1";
    const ALL: [&str; 4] = REQUIRED_CAPABILITIES;
    const HEADERS: [&str; 2] = ["X-Client-Name", "X-Tokamak-Launch-Id"];

    #[test]
    fn a_probe_passes_only_for_this_band_from_the_launch_with_key_and_headers() {
        let ok = status(
            &ALL,
            tokamak("https://API.example.test/v1/", "env", true, &HEADERS),
        );
        assert_eq!(check_status(&ok, BAND), Ok(Capabilities { metrics: false }));
        let mut caps = ALL.to_vec();
        caps.push("otlp-delta");
        let delta = status(
            &caps,
            tokamak(
                BAND,
                "flag",
                true,
                &["x-client-name", "x-tokamak-launch-id"],
            ),
        );
        assert_eq!(
            check_status(&delta, BAND),
            Ok(Capabilities { metrics: true })
        );
    }

    #[test]
    fn a_probe_refuses_every_other_state_with_its_own_reason() {
        assert_eq!(
            check_status(r#"{"providers":[]}"#, BAND),
            Err(ProbeFailure::Outdated {
                missing: ALL.iter().map(|c| c.to_string()).collect()
            })
        );
        assert_eq!(
            check_status(
                &status(&ALL, serde_json::json!({"provider": "openai"})),
                BAND
            ),
            Err(ProbeFailure::NoProvider)
        );
        assert!(matches!(
            check_status(
                &status(
                    &ALL,
                    tokamak("https://prod.example/v1", "env", true, &HEADERS)
                ),
                BAND
            ),
            Err(ProbeFailure::Redirected { .. })
        ));
        assert!(matches!(
            check_status(&status(&ALL, tokamak(BAND, "project", true, &HEADERS)), BAND),
            Err(ProbeFailure::Redirected { source, .. }) if source == "project"
        ));
        assert_eq!(
            check_status(&status(&ALL, tokamak(BAND, "env", false, &HEADERS)), BAND),
            Err(ProbeFailure::NoKey)
        );
        assert_eq!(
            check_status(
                &status(&ALL, tokamak(BAND, "env", true, &["X-Client-Name"])),
                BAND
            ),
            Err(ProbeFailure::HeadersMissing)
        );
        assert_eq!(
            check_status("not json", BAND),
            Err(ProbeFailure::Unparseable)
        );
        let message = ProbeFailure::Outdated {
            missing: vec!["custom-headers".into()],
        }
        .message(BAND);
        assert!(message.contains("jan update"));
    }

    #[test]
    fn only_a_jan_version_line_is_jan() {
        assert_eq!(parse_version("jan 0.8.4-55\n").as_deref(), Some("0.8.4-55"));
        assert_eq!(parse_version("jan 0.8.5").as_deref(), Some("0.8.5"));
        for other in [
            "",
            "Jan 1.0.0",
            "jan",
            "jan v0.8.4",
            "jan 0.8",
            "jan 0.8.4-rc1",
            "node v22",
        ] {
            assert_eq!(parse_version(other), None, "{other:?}");
        }
    }

    #[test]
    fn the_installers_directories_are_searched_after_path() {
        let env = |key: &str| match key {
            "JAN_INSTALL_DIR" => Some("/opt/jan".to_string()),
            "LOCALAPPDATA" => Some("C:/Users/u/AppData/Local".to_string()),
            _ => None,
        };
        let home = Path::new("/home/u");
        assert_eq!(
            install_locations(&env, home, false),
            vec![
                PathBuf::from("/opt/jan/jan"),
                PathBuf::from("/home/u/.local/bin/jan")
            ]
        );
        assert_eq!(
            install_locations(&env, home, true),
            vec![
                PathBuf::from("/opt/jan/jan.exe"),
                PathBuf::from("C:/Users/u/AppData/Local/Programs/Jan/jan.exe")
            ]
        );
    }

    fn touch(path: &Path) {
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        std::fs::write(path, "").unwrap();
    }

    #[test]
    fn the_desktop_apps_jan_exe_is_never_a_candidate() {
        // On Windows `is_file` finds `Jan.exe` under the agent's `jan.exe`.
        let desktop = tempfile::tempdir().unwrap();
        touch(&desktop.path().join(DESKTOP_EXE));
        assert!(has_entry_named(desktop.path(), DESKTOP_EXE));
        assert!(!has_entry_named(desktop.path(), "jan.exe"));
        assert!(!is_file_named_exactly(&desktop.path().join("jan.exe")));
    }

    #[test]
    fn every_path_match_is_tried_once_then_the_install_locations() {
        let windows = crate::platform::is_windows();
        let exe = if windows { "jan.exe" } else { "jan" };
        let dirs: Vec<_> = (0..4).map(|_| tempfile::tempdir().unwrap()).collect();
        let [desktop_cli, agent, install, desktop] = [0, 1, 2, 3].map(|i| dirs[i].path());
        for dir in [desktop_cli, agent, install] {
            touch(&dir.join(exe));
        }
        touch(&desktop.join(DESKTOP_EXE));
        let path = std::env::join_paths([desktop_cli, desktop, agent, desktop_cli]).unwrap();
        assert_eq!(
            candidates(
                Some(&path),
                vec![desktop.join(exe), install.join(exe), agent.join(exe)],
                windows,
            ),
            vec![desktop_cli.join(exe), agent.join(exe), install.join(exe)]
        );
        assert!(candidates(None, Vec::new(), windows).is_empty());
    }

    #[test]
    fn empty_and_relative_path_entries_are_skipped() {
        let dir = tempfile::tempdir().unwrap();
        let path = std::env::join_paths([
            Path::new(""),
            Path::new("relative"),
            dir.path(),
            Path::new("."),
        ])
        .unwrap();
        assert_eq!(
            path_entries(Some(&path), "jan"),
            vec![dir.path().join("jan")]
        );
        assert!(path_entries(None, "jan").is_empty());
    }

    #[test]
    fn the_desktop_app_is_recognised_by_its_own_spelling() {
        let with_app = tempfile::tempdir().unwrap();
        touch(&with_app.path().join("Programs/Jan").join(DESKTOP_EXE));
        let with_agent = tempfile::tempdir().unwrap();
        touch(&with_agent.path().join("Programs/Jan/jan.exe"));
        let local = |dir: &Path| {
            let dir = dir.to_string_lossy().into_owned();
            move |key: &str| (key == "LOCALAPPDATA").then(|| dir.clone())
        };
        assert_eq!(
            desktop_app_dir(&local(with_app.path())),
            Some(with_app.path().join("Programs").join("Jan"))
        );
        assert_eq!(desktop_app_dir(&local(with_agent.path())), None);
        assert_eq!(desktop_app_dir(&|_: &str| None), None);
    }

    #[test]
    fn a_rejected_probe_shows_the_clap_error_line_not_the_help_footer() {
        // The Jan desktop app's `jan`, asked for `jan cli agent status`.
        let clap = "error: unrecognized subcommand 'cli'\n\nUsage: jan.exe <COMMAND>\n\n\
                    For more information, try '--help'.\n";
        assert_eq!(
            failure_detail(clap),
            ("error: unrecognized subcommand 'cli'", true)
        );
        assert_eq!(
            failure_detail("Error: agent.toml: expected a table\n"),
            ("Error: agent.toml: expected a table", false)
        );
        assert_eq!(failure_detail(""), ("", false));
    }
}
