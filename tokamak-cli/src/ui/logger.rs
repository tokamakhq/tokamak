// Port of lib/logger.ts: status-prefixed log lines, debug logging, and the
// multi-line in-place step tracker (○ ◐ ● ✗) that log-update used to render.

use std::io::{IsTerminal, Write};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Mutex;

use crate::ui::style;

pub fn log_info(msg: &str) {
    println!("{} {}", style::blue("i"), msg);
}

pub fn log_success(msg: &str) {
    println!("{} {}", style::green("\u{2713}"), msg);
}

pub fn log_warning(msg: &str) {
    println!("{} {}", style::yellow("\u{26A0}"), msg);
}

pub fn log_error(msg: &str) {
    eprintln!("{} {}", style::red("\u{2717}"), msg);
}

#[allow(dead_code)] // kept for parity with lib/logger.ts
pub fn log_dim(msg: &str) {
    println!("{}", style::dim(msg));
}

static DEBUG_FORCED: AtomicBool = AtomicBool::new(false);

// Forces debug logging on/off for this process (e.g. from a `--debug` flag).
// The TOKAMAK_DEBUG env var also enables it independently.
pub fn set_debug_enabled(enabled: bool) {
    DEBUG_FORCED.store(enabled, Ordering::Relaxed);
}

#[allow(dead_code)] // kept for parity with lib/logger.ts
pub fn is_debug_enabled() -> bool {
    DEBUG_FORCED.load(Ordering::Relaxed)
        || std::env::var_os("TOKAMAK_DEBUG").is_some_and(|v| !v.is_empty())
}

// Writes to stderr (so it survives the stdout step tracker) and only when
// debug mode is on. Never log secrets — log shapes/lengths/claims, not
// token values.
#[allow(dead_code)] // kept for parity with lib/logger.ts
pub fn log_debug(msg: &str) {
    if !is_debug_enabled() {
        return;
    }
    eprintln!(
        "{} {}",
        style::magenta("·"),
        style::dim(&format!("debug: {msg}"))
    );
}

#[derive(Clone, Copy, PartialEq, Eq)]
#[allow(dead_code)] // Waiting mirrors the TS step states
pub enum StepStatus {
    Waiting,
    Active,
    Done,
    Failed,
}

struct StepEntry {
    msg: String,
    status: StepStatus,
}

fn format_step(entry: &StepEntry) -> String {
    match entry.status {
        StepStatus::Waiting => format!("  {} {}", style::dim("○"), style::dim(&entry.msg)),
        StepStatus::Active => format!("  {} {}", style::yellow("◐"), entry.msg),
        StepStatus::Done => format!("  {} {}", style::green("●"), entry.msg),
        StepStatus::Failed => format!("  {} {}", style::red("✗"), entry.msg),
    }
}

struct StepState {
    steps: Vec<StepEntry>,
    rendered_lines: usize,
}

static STEPS: Mutex<StepState> = Mutex::new(StepState {
    steps: Vec::new(),
    rendered_lines: 0,
});

/// Update (or append) a step and re-render the block. An existing active step
/// or a step with the same message is replaced in place, matching the TS
/// tracker's semantics.
pub fn log_step(msg: &str, status: StepStatus) {
    let mut state = STEPS.lock().unwrap();
    let existing = state
        .steps
        .iter()
        .position(|s| s.status == StepStatus::Active || s.msg == msg);
    match existing {
        Some(index) => {
            state.steps[index] = StepEntry {
                msg: msg.to_string(),
                status,
            };
        }
        None => state.steps.push(StepEntry {
            msg: msg.to_string(),
            status,
        }),
    }

    let mut stdout = std::io::stdout();
    if stdout.is_terminal() {
        if state.rendered_lines > 0 {
            // Move up over the previous render and clear to the end of screen.
            let _ = write!(stdout, "\x1b[{}A\r\x1b[0J", state.rendered_lines);
        }
        let block: Vec<String> = state.steps.iter().map(format_step).collect();
        let _ = writeln!(stdout, "{}", block.join("\n"));
        state.rendered_lines = state.steps.len();
        let _ = stdout.flush();
    } else {
        // Non-TTY: print the updated line only (log-update appended renders;
        // one line per transition keeps piped output readable).
        let updated = existing.unwrap_or(state.steps.len() - 1);
        let _ = writeln!(stdout, "{}", format_step(&state.steps[updated]));
    }
}

/// A bookkeeping step (pinning, config loading, skill install, settings
/// preparation): shown only with --debug / TOKAMAK_DEBUG, except a failure,
/// which is always shown. What a user needs to see stays on `log_step`.
pub fn log_step_quiet(msg: &str, status: StepStatus) {
    if status == StepStatus::Failed || is_debug_enabled() {
        log_step(msg, status);
    }
}

/// Finish the current step block: leave it on screen and reset state.
pub fn log_steps_done() {
    let mut state = STEPS.lock().unwrap();
    state.steps.clear();
    state.rendered_lines = 0;
}
