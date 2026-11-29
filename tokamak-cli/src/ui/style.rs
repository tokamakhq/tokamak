// Minimal chalk replacement: ANSI styling gated on stdout being a terminal,
// NO_COLOR, and FORCE_COLOR — the same signals chalk keys off.

use std::io::IsTerminal;
use std::sync::OnceLock;

fn detect_enabled() -> bool {
    if std::env::var_os("NO_COLOR").is_some_and(|v| !v.is_empty()) {
        return false;
    }
    if std::env::var_os("FORCE_COLOR").is_some_and(|v| v != "0") {
        return true;
    }
    std::io::stdout().is_terminal()
}

pub fn colors_enabled() -> bool {
    static ENABLED: OnceLock<bool> = OnceLock::new();
    *ENABLED.get_or_init(detect_enabled)
}

fn wrap(open: &str, close: &str, s: &str) -> String {
    if colors_enabled() {
        format!("\x1b[{open}m{s}\x1b[{close}m")
    } else {
        s.to_string()
    }
}

pub fn bold(s: &str) -> String {
    wrap("1", "22", s)
}

pub fn dim(s: &str) -> String {
    wrap("2", "22", s)
}

pub fn inverse(s: &str) -> String {
    wrap("7", "27", s)
}

pub fn red(s: &str) -> String {
    wrap("31", "39", s)
}

pub fn green(s: &str) -> String {
    wrap("32", "39", s)
}

pub fn yellow(s: &str) -> String {
    wrap("33", "39", s)
}

pub fn blue(s: &str) -> String {
    wrap("34", "39", s)
}

#[allow(dead_code)] // used by log_debug
pub fn magenta(s: &str) -> String {
    wrap("35", "39", s)
}

pub fn cyan(s: &str) -> String {
    wrap("36", "39", s)
}

pub fn bold_cyan(s: &str) -> String {
    bold(&cyan(s))
}
