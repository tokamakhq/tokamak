//! Opt-in launch phase timing.
//!
//! `TOKAMAK_LAUNCH_TIMING=1` prints, to stderr, how long each preparation
//! phase of `tokamak launch` took, right after the client process starts.
//! Any other value that is not `0`/`false` is a file path the report is
//! appended to instead, so a full-screen client cannot overwrite it.
//!
//! Rows carry fixed phase names and durations only: never a URL, header,
//! credential, argument or model id. With the variable unset every call here
//! is a cheap no-op and nothing is printed.

use std::sync::{Mutex, OnceLock};
use std::time::{Duration, Instant};

enum Sink {
    Stderr,
    File(std::path::PathBuf),
}

struct State {
    start: Instant,
    sink: Sink,
    rows: Mutex<Vec<Row>>,
}

struct Row {
    name: &'static str,
    /// Offset of the phase's start from the launch start.
    at: Duration,
    took: Duration,
}

fn state() -> Option<&'static State> {
    static STATE: OnceLock<Option<State>> = OnceLock::new();
    STATE
        .get_or_init(|| {
            let value = std::env::var("TOKAMAK_LAUNCH_TIMING").ok()?;
            let value = value.trim();
            let sink = match value {
                "" | "0" | "false" | "no" => return None,
                "1" | "true" | "yes" => Sink::Stderr,
                path => Sink::File(path.into()),
            };
            Some(State {
                start: Instant::now(),
                sink,
                rows: Mutex::new(Vec::new()),
            })
        })
        .as_ref()
}

/// Start the launch clock. Call once, first thing in `tokamak launch`.
pub fn start() {
    let _ = state();
}

/// Record a phase that began at `began`.
pub fn record(name: &'static str, began: Instant) {
    let Some(state) = state() else { return };
    let row = Row {
        name,
        at: began.saturating_duration_since(state.start),
        took: began.elapsed(),
    };
    state
        .rows
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner())
        .push(row);
}

/// Run `f` as the phase `name`.
pub fn phase<T>(name: &'static str, f: impl FnOnce() -> T) -> T {
    if state().is_none() {
        return f();
    }
    let began = Instant::now();
    let value = f();
    record(name, began);
    value
}

/// Write the report. Called once the client process has started (or, for a
/// desktop launcher, once its handoff is done); later calls write nothing.
pub fn report() {
    let Some(state) = state() else { return };
    static REPORTED: OnceLock<()> = OnceLock::new();
    if REPORTED.set(()).is_err() {
        return;
    }
    let total = state.start.elapsed();
    let rows = state
        .rows
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner());
    let mut text = String::from("tokamak launch timing (ms)\n");
    text.push_str(&format!("  {:<28} {:>9} {:>9}\n", "phase", "start", "took"));
    for row in rows.iter() {
        text.push_str(&format!(
            "  {:<28} {:>9.1} {:>9.1}\n",
            row.name,
            row.at.as_secs_f64() * 1000.0,
            row.took.as_secs_f64() * 1000.0
        ));
    }
    text.push_str(&format!(
        "  {:<28} {:>9} {:>9.1}\n",
        "total to client start",
        "",
        total.as_secs_f64() * 1000.0
    ));
    match &state.sink {
        Sink::Stderr => eprint!("{text}"),
        Sink::File(path) => {
            use std::io::Write;
            if let Ok(mut file) = std::fs::OpenOptions::new()
                .create(true)
                .append(true)
                .open(path)
            {
                let _ = file.write_all(text.as_bytes());
            }
        }
    }
}
