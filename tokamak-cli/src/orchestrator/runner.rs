// Spawn the claude subprocess with profile env, timeout, retries.
// Port of src/orchestrator/runner.ts.

use std::io::{Read, Write};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::time::{Duration, Instant};

use serde_json::Value;

use crate::orchestrator::types::{ModelProfile, RunResult, RunStatus};

pub const CLAUDE_BINARY: &str = "claude";
/// Non-interactive JSON mode. The prompt goes to the child's stdin, never on
/// the command line: a rendered prompt carries up to `max_context_chars` of
/// previous-run context (100,000 by default), past Windows' 32,767-character
/// command-line limit and far past cmd.exe's 8,191 for an npm `.cmd` shim,
/// and past Linux's 128 KiB limit for a single argument. `claude -p` with no
/// prompt argument reads the prompt from stdin.
pub const CLAUDE_FLAGS: [&str; 4] = [
    "--dangerously-skip-permissions",
    "--print",
    "--output-format",
    "json",
];
#[cfg(unix)]
const SIGKILL_DELAY: Duration = Duration::from_secs(5);
const MAX_OUTPUT_BYTES: usize = 50 * 1024 * 1024;
const BASE_BACKOFF: Duration = Duration::from_secs(2);
const MAX_BACKOFF: Duration = Duration::from_secs(30);

pub const CLAUDE_BINARY_NOT_FOUND: &str =
    "'claude' binary not found. Is Claude Code installed and on PATH?";

pub struct RunnerOptions {
    pub work_dir: String,
    pub max_retries: u32,
    pub timeout_seconds: u64,
}

struct RawExec {
    stdout: String,
    stderr: String,
    exit_code: i32,
    timed_out: bool,
    /// Set when the prompt could not be fully written to the agent's stdin.
    /// Kept apart from stderr, which stays exactly what the agent wrote: the
    /// error fallback and the auth and transient-error checks all read stderr.
    prompt_write_error: Option<String>,
}

pub(crate) fn read_capped(mut reader: impl Read, label: &str) -> String {
    let mut buf = Vec::new();
    let mut chunk = [0u8; 64 * 1024];
    loop {
        match reader.read(&mut chunk) {
            Ok(0) => break,
            Ok(n) => {
                if buf.len() < MAX_OUTPUT_BYTES {
                    let take = n.min(MAX_OUTPUT_BYTES - buf.len());
                    buf.extend_from_slice(&chunk[..take]);
                    if take < n {
                        buf.extend_from_slice(
                            format!("\n\n... ({label} truncated at 50MB)").as_bytes(),
                        );
                    }
                }
                // Keep draining past the cap so the child never blocks on a
                // full pipe.
            }
            Err(_) => break,
        }
    }
    String::from_utf8_lossy(&buf).to_string()
}

/// Ask the child to stop: SIGTERM first (unix), SIGKILL after a grace period.
fn terminate(child: &mut std::process::Child) {
    #[cfg(unix)]
    {
        unsafe {
            libc::kill(child.id() as i32, libc::SIGTERM);
        }
        let deadline = Instant::now() + SIGKILL_DELAY;
        while Instant::now() < deadline {
            if matches!(child.try_wait(), Ok(Some(_))) {
                return;
            }
            std::thread::sleep(Duration::from_millis(100));
        }
    }
    let _ = child.kill();
    let _ = child.wait();
}

/// The program a Windows command line would run for `name`: the first entry
/// on `dirs` (the PATH, in order) carrying one of `pathext`'s extensions, or
/// `name` itself when it already has one. Neither `CreateProcess` nor
/// `Command::new` applies PATHEXT, and npm installs Claude Code as
/// `claude.cmd` beside an extensionless Unix shim that Windows cannot
/// execute, so a bare `claude` is never found on its own.
pub(crate) fn find_windows_program(
    name: &str,
    dirs: impl IntoIterator<Item = PathBuf>,
    pathext: &str,
) -> Option<PathBuf> {
    let exts: Vec<&str> = pathext
        .split(';')
        .map(str::trim)
        .filter(|ext| ext.starts_with('.') && ext.len() > 1)
        .collect();
    let has_ext = Path::new(name).extension().is_some_and(|ext| {
        let ext = format!(".{}", ext.to_string_lossy());
        exts.iter().any(|known| known.eq_ignore_ascii_case(&ext))
    });
    for dir in dirs {
        if has_ext {
            let candidate = dir.join(name);
            if candidate.is_file() {
                return Some(candidate);
            }
            continue;
        }
        for ext in &exts {
            let candidate = dir.join(format!("{name}{}", ext.to_ascii_lowercase()));
            if candidate.is_file() {
                return Some(candidate);
            }
            let candidate = dir.join(format!("{name}{ext}"));
            if candidate.is_file() {
                return Some(candidate);
            }
        }
    }
    None
}

/// `claude`, resolved through PATH and PATHEXT on Windows (as the launchers
/// resolve agents) so an npm `claude.cmd` shim is found. Elsewhere the bare
/// name is looked up by the OS. The prompt is on stdin, so a `.cmd` run
/// through cmd.exe keeps a short command line.
fn claude_program() -> PathBuf {
    if cfg!(windows) {
        let dirs = std::env::var_os("PATH")
            .map(|path| std::env::split_paths(&path).collect::<Vec<_>>())
            .unwrap_or_default();
        let pathext =
            std::env::var("PATHEXT").unwrap_or_else(|_| ".COM;.EXE;.BAT;.CMD".to_string());
        if let Some(found) = find_windows_program(CLAUDE_BINARY, dirs, &pathext) {
            return found;
        }
    }
    PathBuf::from(CLAUDE_BINARY)
}

/// Which Claude Code conversation an attempt runs in.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum Session<'a> {
    /// A new conversation under this id (`--session-id`).
    Start(&'a str),
    /// Continue the conversation a failed attempt left (`--resume`).
    Resume(&'a str),
}

/// What a retry sends into the resumed conversation. The original prompt is
/// already in it, so it is not sent again.
pub const RESUME_PROMPT: &str = "Your previous attempt at this was interrupted before it finished, and the orchestrator restarted you in the same conversation. Check what is already done, finish the remaining work, and end with the output format the original instructions require.";

/// Claude Code's answer to `--resume` for an id it never saved.
const NO_CONVERSATION: &str = "No conversation found with session ID";

/// A version-4 UUID, the form `--session-id` requires. One per orchestrator
/// run: every attempt of the run shares it, and Claude Code sends it as its
/// session id (`X-Claude-Code-Session-Id`, `metadata.user_id`), so Tokamak
/// sees the attempts of one run as one client session.
pub fn new_session_id() -> String {
    let mut bytes: [u8; 16] = rand::random();
    bytes[6] = (bytes[6] & 0x0f) | 0x40;
    bytes[8] = (bytes[8] & 0x3f) | 0x80;
    let hex: String = bytes.iter().map(|b| format!("{b:02x}")).collect();
    format!(
        "{}-{}-{}-{}-{}",
        &hex[0..8],
        &hex[8..12],
        &hex[12..16],
        &hex[16..20],
        &hex[20..32]
    )
}

/// The command a run's attempt spawns, as the env-bridge tests inspect it.
#[cfg(test)]
pub(crate) fn build_command(
    profile: &ModelProfile,
    work_dir: &Path,
    session: Option<Session>,
) -> Command {
    build_command_for(claude_program(), profile, work_dir, session)
}

fn build_command_for(
    program: PathBuf,
    profile: &ModelProfile,
    work_dir: &Path,
    session: Option<Session>,
) -> Command {
    let mut command = Command::new(program);
    command.args(CLAUDE_FLAGS);
    if profile.reset_model_selection {
        command.args(["--model", "default"]);
    }
    match session {
        Some(Session::Start(id)) => {
            command.args(["--session-id", id]);
        }
        Some(Session::Resume(id)) => {
            command.args(["--resume", id]);
        }
        None => {}
    }
    command
        .current_dir(work_dir)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    for key in &profile.unset_env {
        command.env_remove(key);
    }
    for (key, value) in &profile.env {
        command.env(key, value);
    }
    command
}

/// One attempt in `session`: the prompt for a new conversation, the short
/// continuation for a resumed one. A resume of a conversation the failed
/// attempt never saved (it died before Claude Code wrote it) starts the run
/// afresh under the same id instead.
fn execute_attempt(
    program: &Path,
    prompt: &str,
    profile: &ModelProfile,
    work_dir: &Path,
    timeout_seconds: u64,
    session: Session,
) -> RawExec {
    let input = match session {
        Session::Start(_) => prompt,
        Session::Resume(_) => RESUME_PROMPT,
    };
    let command = build_command_for(program.to_path_buf(), profile, work_dir, Some(session));
    let raw = execute(command, input, timeout_seconds);
    if let Session::Resume(id) = session {
        if !raw.timed_out
            && raw.exit_code != 0
            && (raw.stderr.contains(NO_CONVERSATION) || raw.stdout.contains(NO_CONVERSATION))
        {
            let command = build_command_for(
                program.to_path_buf(),
                profile,
                work_dir,
                Some(Session::Start(id)),
            );
            return execute(command, prompt, timeout_seconds);
        }
    }
    raw
}

fn execute(mut command: Command, prompt: &str, timeout_seconds: u64) -> RawExec {
    let mut child = match command.spawn() {
        Ok(child) => child,
        Err(err) => {
            let stderr = if err.kind() == std::io::ErrorKind::NotFound {
                CLAUDE_BINARY_NOT_FOUND.to_string()
            } else {
                err.to_string()
            };
            return RawExec {
                stdout: String::new(),
                stderr,
                exit_code: -1,
                timed_out: false,
                prompt_write_error: None,
            };
        }
    };

    // Feed the prompt on its own thread: a prompt larger than the pipe
    // buffer blocks the write until the child reads, and the child may write
    // output before it has read everything. Closing stdin ends the prompt. A
    // child that exits without reading only makes this write fail, and that
    // failure is reported back (see below) rather than dropped: an agent that
    // exits 0 on a truncated prompt would otherwise look like a clean run.
    let stdin_pipe = child.stdin.take();
    let prompt_bytes = prompt.as_bytes().to_vec();
    let (stdin_result_tx, stdin_result_rx) = std::sync::mpsc::channel::<std::io::Error>();
    let stdin_thread = std::thread::spawn(move || {
        if let Some(mut stdin) = stdin_pipe {
            if let Err(err) = stdin.write_all(&prompt_bytes) {
                let _ = stdin_result_tx.send(err);
            }
        }
    });

    // Drain both pipes on threads so neither can fill and deadlock the child.
    let stdout_pipe = child.stdout.take();
    let stderr_pipe = child.stderr.take();
    let stdout_thread = std::thread::spawn(move || {
        stdout_pipe
            .map(|p| read_capped(p, "output"))
            .unwrap_or_default()
    });
    let stderr_thread = std::thread::spawn(move || {
        stderr_pipe
            .map(|p| read_capped(p, "stderr"))
            .unwrap_or_default()
    });

    // 0 = no timeout.
    let deadline =
        (timeout_seconds > 0).then(|| Instant::now() + Duration::from_secs(timeout_seconds));
    let mut timed_out = false;
    let exit_code = loop {
        match child.try_wait() {
            Ok(Some(status)) => break status.code().unwrap_or(1),
            Ok(None) => {
                if let Some(deadline) = deadline {
                    if Instant::now() >= deadline {
                        timed_out = true;
                        terminate(&mut child);
                        break -1;
                    }
                }
                std::thread::sleep(Duration::from_millis(200));
            }
            Err(_) => break 1,
        }
    };

    // Not joined: a descendant that inherited the pipe and never reads could
    // hold the writer forever. The thread ends with the pipe. Its result is
    // still read, briefly: once the child has exited a pending write fails at
    // once (EPIPE), and a writer still blocked after that is left to the pipe.
    drop(stdin_thread);
    let stdin_error = stdin_result_rx
        .recv_timeout(Duration::from_millis(200))
        .ok();
    let stdout = stdout_thread.join().unwrap_or_default();
    let stderr = stderr_thread.join().unwrap_or_default();
    if timed_out {
        return RawExec {
            stdout: String::new(),
            stderr: format!("Process timed out after {timeout_seconds} seconds"),
            exit_code: -1,
            timed_out: true,
            prompt_write_error: None,
        };
    }
    RawExec {
        stdout,
        stderr,
        exit_code,
        timed_out: false,
        prompt_write_error: stdin_error.map(|err| err.to_string()),
    }
}

/// The run's error text: the agent's stderr, or when that is empty on a failed
/// run its JSON error, error result or stdout tail, with any auth diagnosis.
/// The prompt-write note goes on last, so it never stands in for those.
fn compose_error(
    profile: &ModelProfile,
    status: &RunStatus,
    raw: &RawExec,
    parsed: &ParsedOutput,
) -> String {
    let mut error = raw.stderr.clone();
    if *status == RunStatus::Error {
        if error.trim().is_empty() {
            if !parsed.json_error.is_empty() {
                error = parsed.json_error.clone();
            } else if parsed.is_error && !parsed.result_text.is_empty() {
                error = parsed.result_text.chars().take(3000).collect();
            } else if !raw.stdout.trim().is_empty() {
                let tail: String = raw
                    .stdout
                    .chars()
                    .rev()
                    .take(1500)
                    .collect::<String>()
                    .chars()
                    .rev()
                    .collect();
                error = format!("(stderr empty) stdout_tail: {tail}");
            }
        }
        if let Some(diag) = diagnose_auth_error(profile, &error, raw.exit_code) {
            error = format!("Failed to authenticate. {diag}\n\nOriginal error:\n{error}");
        }
    }
    match &raw.prompt_write_error {
        Some(write_error) => with_prompt_write_note(error, write_error),
        None => error,
    }
}

/// A run's error text with a note that its prompt was not fully delivered, so
/// a run on a truncated prompt is visible whatever the agent's exit status.
/// Appended last, after the agent's own diagnostics have been chosen.
fn with_prompt_write_note(error: String, write_error: &str) -> String {
    let note =
        format!("[tokamak] the prompt was not fully written to the agent's stdin: {write_error}");
    if error.trim().is_empty() {
        note
    } else {
        format!("{}\n{note}", error.trim_end())
    }
}

// ── Claude JSON output ───────────────────────────────────────────────

struct ParsedOutput {
    result_text: String,
    json_error: String,
    is_error: bool,
    input_tokens: u64,
    output_tokens: u64,
    cache_read_tokens: u64,
}

fn numeric_field(source: &Value, keys: &[&str]) -> u64 {
    for key in keys {
        if let Some(n) = source.get(key).and_then(Value::as_u64) {
            return n;
        }
    }
    0
}

fn parse_json_output(raw: &str) -> ParsedOutput {
    let Ok(data) = serde_json::from_str::<Value>(raw) else {
        return ParsedOutput {
            result_text: raw.to_string(),
            json_error: String::new(),
            is_error: false,
            input_tokens: 0,
            output_tokens: 0,
            cache_read_tokens: 0,
        };
    };
    let result_text = data
        .get("result")
        .and_then(Value::as_str)
        .map(str::to_string)
        .unwrap_or_else(|| raw.to_string());
    let usage = data.get("usage").cloned().unwrap_or(Value::Null);
    ParsedOutput {
        result_text,
        json_error: data
            .get("error")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string(),
        is_error: data.get("is_error").and_then(Value::as_bool) == Some(true),
        input_tokens: numeric_field(&usage, &["inputTokens", "input_tokens"]),
        output_tokens: numeric_field(&usage, &["outputTokens", "output_tokens"]),
        cache_read_tokens: numeric_field(
            &usage,
            &["cacheReadInputTokens", "cache_read_input_tokens"],
        ),
    }
}

// ── Error classification ─────────────────────────────────────────────

fn is_transient_error(stderr: &str) -> bool {
    let text = stderr.to_lowercase();
    const PATTERNS: [&str; 13] = [
        "econnreset",
        "etimedout",
        "econnrefused",
        "timed out",
        "timedout",
        "overloaded",
        "rate limit",
        "rate-limit",
        "ratelimit",
        "too many requests",
        "service unavailable",
        "internal server error",
        "bad gateway",
    ];
    if PATTERNS.iter().any(|p| text.contains(p)) || text.contains("gateway timeout") {
        return true;
    }
    // 5xx status codes anywhere in the message.
    text.as_bytes()
        .windows(3)
        .any(|w| w[0] == b'5' && w[1].is_ascii_digit() && w[2].is_ascii_digit())
}

pub fn is_auth_error(text: &str) -> bool {
    let lower = text.to_lowercase();
    lower.contains("401")
        || (lower.contains("403") && lower.contains("forbidden"))
        || lower.contains("unauthorized")
        || lower.contains("invalid api key")
        || lower.contains("invalid.api.key")
        || lower.contains("invalid_api_key")
        || lower.contains("authentication fail")
        || lower.contains("invalid token")
        || lower.contains("expired token")
}

fn diagnose_auth_error(profile: &ModelProfile, stderr: &str, exit_code: i32) -> Option<String> {
    if !is_auth_error(stderr) {
        return None;
    }
    let env = |key: &str| {
        profile
            .env
            .get(key)
            .cloned()
            .or_else(|| std::env::var(key).ok())
    };
    let base_url = env("ANTHROPIC_BASE_URL").unwrap_or_else(|| "<not set>".to_string());
    let key_hint = env("ANTHROPIC_AUTH_TOKEN")
        .or_else(|| env("ANTHROPIC_API_KEY"))
        .map(|key| {
            if key.chars().count() >= 12 {
                let start: String = key.chars().take(8).collect();
                let end: String = key
                    .chars()
                    .rev()
                    .take(4)
                    .collect::<String>()
                    .chars()
                    .rev()
                    .collect();
                format!("{start}****{end}")
            } else {
                "***".to_string()
            }
        })
        .unwrap_or_else(|| "<none>".to_string());
    let tail: String = stderr
        .chars()
        .rev()
        .take(500)
        .collect::<String>()
        .chars()
        .rev()
        .collect::<String>()
        .replace('\n', " ");
    Some(format!(
        "[auth] key_hint={key_hint} base_url={base_url} exit_code={exit_code} stderr_tail={tail}"
    ))
}

fn now_iso() -> String {
    chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Millis, true)
}

/// Run claude with retries and exponential backoff for transient errors.
///
/// The first attempt starts a conversation under `session_id`; a retry
/// resumes it (`--resume`) with a short continuation instead of starting
/// over. The retry's request then begins with the failed attempt's whole
/// conversation, the prefix the upstream already cached, and keeps the work
/// the attempt had done, where a fresh start paid for both again.
pub fn run_claude(
    opts: &RunnerOptions,
    run_id: u64,
    template: &str,
    prompt: &str,
    profile: &ModelProfile,
    session_id: &str,
) -> RunResult {
    run_claude_with(
        &claude_program(),
        opts,
        run_id,
        template,
        prompt,
        profile,
        session_id,
    )
}

fn run_claude_with(
    program: &Path,
    opts: &RunnerOptions,
    run_id: u64,
    template: &str,
    prompt: &str,
    profile: &ModelProfile,
    session_id: &str,
) -> RunResult {
    let mut last: Option<RunResult> = None;
    let attempts = opts.max_retries.max(1);

    for attempt in 1..=attempts {
        let started_at = now_iso();
        let start = Instant::now();
        let session = if attempt == 1 {
            Session::Start(session_id)
        } else {
            Session::Resume(session_id)
        };
        let raw = execute_attempt(
            program,
            prompt,
            profile,
            Path::new(&opts.work_dir),
            opts.timeout_seconds,
            session,
        );
        let elapsed = start.elapsed().as_secs_f64();

        let status = if raw.timed_out {
            RunStatus::Timeout
        } else if raw.exit_code == 0 {
            RunStatus::Success
        } else {
            RunStatus::Error
        };

        let parsed = parse_json_output(&raw.stdout);

        let error = compose_error(profile, &status, &raw, &parsed);

        let result = RunResult {
            run_id,
            template: template.to_string(),
            profile_name: profile.name.clone(),
            status,
            started_at,
            finished_at: now_iso(),
            duration_seconds: (elapsed * 100.0).round() / 100.0,
            output: parsed.result_text,
            error,
            return_code: raw.exit_code,
            commit_hash: String::new(),
            run_dir: None,
            files_changed: Vec::new(),
            input_tokens: parsed.input_tokens,
            output_tokens: parsed.output_tokens,
            cache_read_tokens: parsed.cache_read_tokens,
            validator_name: None,
            session_id: session_id.to_string(),
            attempts: attempt,
        };

        if result.status == RunStatus::Success {
            return result;
        }
        let transient = is_transient_error(&raw.stderr);
        last = Some(result);
        if attempt < attempts && transient {
            let backoff = BASE_BACKOFF * 2u32.pow(attempt - 1);
            std::thread::sleep(backoff.min(MAX_BACKOFF));
        } else if !transient {
            break;
        }
    }

    last.expect("at least one attempt ran")
}

#[cfg(test)]
mod tests {
    use super::*;

    fn raw_exec(stdout: &str, stderr: &str, exit_code: i32, write_error: Option<&str>) -> RawExec {
        RawExec {
            stdout: stdout.into(),
            stderr: stderr.into(),
            exit_code,
            timed_out: false,
            prompt_write_error: write_error.map(String::from),
        }
    }

    #[test]
    fn the_prompt_write_note_never_stands_in_for_the_agents_own_error() {
        let profile = ModelProfile::default();
        // A failed run with empty stderr falls back to the agent's JSON error;
        // the note is added after that choice, not in place of it.
        let stdout = r#"{"result":"","is_error":true,"error":"model not found: m"}"#;
        let parsed = parse_json_output(stdout);
        let without = compose_error(
            &profile,
            &RunStatus::Error,
            &raw_exec(stdout, "", 1, None),
            &parsed,
        );
        assert!(
            !without.trim().is_empty() && !without.contains("[tokamak]"),
            "{without}"
        );
        let with = compose_error(
            &profile,
            &RunStatus::Error,
            &raw_exec(stdout, "", 1, Some("Broken pipe (os error 32)")),
            &parsed,
        );
        assert_eq!(
            with,
            format!("{without}\n[tokamak] the prompt was not fully written to the agent's stdin: Broken pipe (os error 32)"),
            "the agent's own diagnostic is kept, the note follows it"
        );

        // The agent's own stderr stays first.
        let error = compose_error(
            &profile,
            &RunStatus::Error,
            &raw_exec("", "agent said no\n", 1, Some("Broken pipe")),
            &parse_json_output(""),
        );
        assert!(error.starts_with("agent said no\n[tokamak]"), "{error}");

        // A clean exit on a truncated prompt still says so.
        let error = compose_error(
            &profile,
            &RunStatus::Success,
            &raw_exec("done", "", 0, Some("Broken pipe")),
            &parse_json_output("done"),
        );
        assert!(
            error.starts_with("[tokamak] the prompt was not fully written"),
            "{error}"
        );
    }

    #[cfg(unix)]
    #[test]
    fn an_agent_that_exits_without_reading_its_prompt_is_reported() {
        // Far above the pipe buffer, so the write is still pending when the
        // child exits and fails with EPIPE instead of landing in the buffer.
        let prompt = "x".repeat(4 << 20);
        let mut command = Command::new("sh");
        command.args(["-c", "exit 0"]);
        command
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped());
        let raw = execute(command, &prompt, 30);
        assert_eq!(raw.exit_code, 0);
        assert!(
            raw.prompt_write_error.is_some(),
            "the failed write is reported"
        );
        assert!(
            !raw.stderr.contains("[tokamak]"),
            "stderr stays the agent's: {:?}",
            raw.stderr
        );
    }

    #[cfg(unix)]
    #[test]
    fn a_prompt_read_in_full_reports_no_write_error() {
        let mut command = Command::new("sh");
        command.args(["-c", "cat >/dev/null"]);
        command
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped());
        let raw = execute(command, &"x".repeat(1 << 20), 30);
        assert_eq!(raw.exit_code, 0);
        assert!(
            raw.prompt_write_error.is_none(),
            "{:?}",
            raw.prompt_write_error
        );
    }

    #[test]
    fn claude_json_output_is_unwrapped_and_counted() {
        let raw = r#"{"result": "did the thing", "is_error": false, "usage": {"input_tokens": 100, "output_tokens": 20}}"#;
        let parsed = parse_json_output(raw);
        assert_eq!(parsed.result_text, "did the thing");
        assert_eq!((parsed.input_tokens, parsed.output_tokens), (100, 20));
        assert!(!parsed.is_error);

        // Non-JSON stays verbatim.
        let plain = parse_json_output("plain text output");
        assert_eq!(plain.result_text, "plain text output");
    }

    #[test]
    fn transient_and_auth_errors_are_told_apart() {
        assert!(is_transient_error("HTTP 529 overloaded"));
        assert!(is_transient_error("ECONNRESET while reading"));
        assert!(is_transient_error("rate limit exceeded"));
        assert!(!is_transient_error("SyntaxError: unexpected token"));

        assert!(is_auth_error("401 Unauthorized"));
        assert!(is_auth_error("invalid api key provided"));
        assert!(!is_auth_error("file not found"));
        // A transient 503 is not an auth failure.
        assert!(!is_auth_error("503 service unavailable"));
    }

    /// A stand-in `claude` that saves its argv and stdin, then answers in
    /// Claude's JSON output shape with the prompt's byte count. It sets its
    /// own PATH so it never depends on the test process's.
    #[cfg(unix)]
    fn fake_claude(dir: &Path) -> PathBuf {
        use std::os::unix::fs::PermissionsExt;
        let script = dir.join("claude");
        std::fs::write(
            &script,
            "#!/bin/sh\nPATH=/usr/bin:/bin\nprintf '%s\\n' \"$@\" > \"$0.args\"\ncat > \"$0.stdin\"\nprintf '{\"result\":\"%s bytes\",\"is_error\":false}' \"$(wc -c < \"$0.stdin\" | tr -d ' ')\"\n",
        )
        .unwrap();
        std::fs::set_permissions(&script, std::fs::Permissions::from_mode(0o755)).unwrap();
        script
    }

    #[cfg(unix)]
    #[test]
    fn a_prompt_past_the_argument_limits_goes_through_stdin() {
        // 200 KB: past Linux's 128 KiB per-argument limit (E2BIG with the
        // old `.arg(prompt)`), and past Windows' 32,767 and cmd.exe's 8,191
        // character command lines. The 60 KB case is a subset.
        for size in [60 * 1024, 200 * 1024] {
            let dir = tempfile::tempdir().unwrap();
            let script = fake_claude(dir.path());
            let prompt = format!("{}END", "p".repeat(size));
            let profile = ModelProfile {
                reset_model_selection: true,
                ..Default::default()
            };
            let raw = execute(
                build_command_for(script.clone(), &profile, dir.path(), None),
                &prompt,
                30,
            );
            assert_eq!(raw.exit_code, 0, "{}", raw.stderr);
            let parsed = parse_json_output(&raw.stdout);
            assert_eq!(parsed.result_text, format!("{} bytes", prompt.len()));
            assert_eq!(
                std::fs::read_to_string(dir.path().join("claude.stdin")).unwrap(),
                prompt
            );
            let args = std::fs::read_to_string(dir.path().join("claude.args")).unwrap();
            assert_eq!(
                args.lines().collect::<Vec<_>>(),
                [
                    "--dangerously-skip-permissions",
                    "--print",
                    "--output-format",
                    "json",
                    "--model",
                    "default"
                ]
            );
        }
    }

    /// A stand-in `claude` that logs each attempt (argv on one line, then
    /// stdin) and fails its first attempt with a transient error. With
    /// `forget` set, `--resume` answers like Claude Code for an unknown id.
    #[cfg(unix)]
    fn flaky_claude(dir: &Path, forget: bool) -> PathBuf {
        use std::os::unix::fs::PermissionsExt;
        let script = dir.join("claude");
        let forget = if forget {
            "case \"$*\" in *--resume*) echo 'No conversation found with session ID: x' >&2; exit 1;; esac\n"
        } else {
            ""
        };
        std::fs::write(
            &script,
            format!(
                "#!/bin/sh\nPATH=/usr/bin:/bin\nn=$(cat \"$0.count\" 2>/dev/null || echo 0); n=$((n+1)); echo $n > \"$0.count\"\n\
                 echo \"argv: $*\" >> \"$0.log\"\n{forget}cat >> \"$0.log\"; echo >> \"$0.log\"\n\
                 if [ \"$n\" = 1 ]; then echo 'API Error: 529 overloaded' >&2; exit 1; fi\n\
                 echo '{{\"result\":\"done\",\"is_error\":false,\"usage\":{{\"input_tokens\":3,\"cache_read_input_tokens\":4096,\"output_tokens\":1}}}}'\n"
            ),
        )
        .unwrap();
        std::fs::set_permissions(&script, std::fs::Permissions::from_mode(0o755)).unwrap();
        script
    }

    #[cfg(unix)]
    fn run_flaky(forget: bool) -> (RunResult, String, String) {
        let dir = tempfile::tempdir().unwrap();
        let script = flaky_claude(dir.path(), forget);
        let opts = RunnerOptions {
            work_dir: dir.path().display().to_string(),
            max_retries: 3,
            timeout_seconds: 30,
        };
        let session = new_session_id();
        let result = run_claude_with(
            &script,
            &opts,
            7,
            "worker",
            "the full worker prompt",
            &ModelProfile::default(),
            &session,
        );
        let log = std::fs::read_to_string(dir.path().join("claude.log")).unwrap();
        (result, log, session)
    }

    #[cfg(unix)]
    #[test]
    fn a_retry_resumes_the_failed_attempts_conversation() {
        let (result, log, session) = run_flaky(false);
        assert_eq!(result.status, RunStatus::Success, "{}", result.error);
        assert_eq!(result.attempts, 2);
        assert_eq!(result.session_id, session);
        assert_eq!(result.cache_read_tokens, 4096);
        let attempts: Vec<&str> = log.split("argv: ").skip(1).collect();
        assert_eq!(attempts.len(), 2, "{log}");
        assert!(attempts[0].starts_with(&format!(
            "--dangerously-skip-permissions --print --output-format json --session-id {session}\n"
        )));
        assert!(attempts[0].contains("the full worker prompt"));
        // The retry continues the same conversation and does not resend the
        // prompt it already holds.
        assert!(attempts[1].starts_with(&format!(
            "--dangerously-skip-permissions --print --output-format json --resume {session}\n"
        )));
        assert!(attempts[1].contains(RESUME_PROMPT));
        assert!(!attempts[1].contains("the full worker prompt"));
    }

    #[cfg(unix)]
    #[test]
    fn a_retry_with_no_saved_conversation_starts_it_afresh_under_the_same_id() {
        let (result, log, session) = run_flaky(true);
        assert_eq!(result.status, RunStatus::Success, "{}", result.error);
        assert_eq!(result.attempts, 2);
        let attempts: Vec<&str> = log.split("argv: ").skip(1).collect();
        assert_eq!(attempts.len(), 3, "{log}");
        assert!(attempts[1].contains(&format!("--resume {session}")));
        assert!(attempts[2].contains(&format!("--session-id {session}")));
        assert!(attempts[2].contains("the full worker prompt"));
    }

    #[test]
    fn session_ids_are_distinct_version_4_uuids() {
        let a = new_session_id();
        let b = new_session_id();
        assert_ne!(a, b);
        let groups: Vec<&str> = a.split('-').collect();
        assert_eq!(
            groups.iter().map(|g| g.len()).collect::<Vec<_>>(),
            [8, 4, 4, 4, 12]
        );
        assert!(groups[2].starts_with('4'));
        assert!(matches!(&groups[3][..1], "8" | "9" | "a" | "b"));
        assert!(a.chars().all(|c| c == '-' || c.is_ascii_hexdigit()));
    }

    #[test]
    fn the_windows_npm_shim_is_found_through_pathext() {
        // Pure PATH/PATHEXT logic, run on every platform.
        let empty = tempfile::tempdir().unwrap();
        let npm = tempfile::tempdir().unwrap();
        let later = tempfile::tempdir().unwrap();
        // npm writes an extensionless Unix script next to the .cmd shim;
        // Windows cannot execute the former.
        std::fs::write(npm.path().join("claude"), "#!/bin/sh").unwrap();
        std::fs::write(npm.path().join("claude.cmd"), "@echo off").unwrap();
        std::fs::write(later.path().join("claude.exe"), "").unwrap();
        let dirs = || {
            vec![
                empty.path().to_path_buf(),
                npm.path().to_path_buf(),
                later.path().to_path_buf(),
            ]
        };
        let pathext = ".COM;.EXE;.BAT;.CMD";
        // PATH order wins over PATHEXT order, as on Windows.
        assert_eq!(
            find_windows_program("claude", dirs(), pathext),
            Some(npm.path().join("claude.cmd"))
        );
        assert_eq!(
            find_windows_program("claude.exe", dirs(), pathext),
            Some(later.path().join("claude.exe"))
        );
        // Without .CMD in PATHEXT the shim is not a program.
        assert_eq!(
            find_windows_program("claude", dirs(), ".COM;.EXE"),
            Some(later.path().join("claude.exe"))
        );
        assert_eq!(
            find_windows_program("claude", vec![empty.path().to_path_buf()], pathext),
            None
        );
    }

    #[test]
    fn a_missing_binary_reports_cleanly_not_via_panic() {
        let opts = RunnerOptions {
            work_dir: std::env::temp_dir().display().to_string(),
            max_retries: 1,
            timeout_seconds: 5,
        };
        let profile = ModelProfile {
            name: "default".to_string(),
            ..Default::default()
        };
        // A program that does not exist, rather than emptying PATH: changing
        // the process environment broke every other test spawning a shell
        // script at the same time.
        let result = run_claude_with(
            Path::new("/nonexistent-dir-for-test/claude"),
            &opts,
            1,
            "worker",
            "hi",
            &profile,
            &new_session_id(),
        );
        assert_eq!(result.status, RunStatus::Error);
        assert_eq!(result.error, CLAUDE_BINARY_NOT_FOUND);
    }
}
