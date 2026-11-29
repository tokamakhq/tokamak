// Port of lib/platform.ts: OS predicates, shell-profile resolution, command
// probing, and best-effort browser opening.

use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};

pub fn is_windows() -> bool {
    cfg!(windows)
}

pub fn is_mac() -> bool {
    cfg!(target_os = "macos")
}

pub fn home_dir() -> PathBuf {
    if cfg!(windows) {
        if let Some(profile) = std::env::var_os("USERPROFILE") {
            return PathBuf::from(profile);
        }
    }
    if let Some(home) = std::env::var_os("HOME") {
        return PathBuf::from(home);
    }
    #[allow(deprecated)]
    std::env::home_dir().unwrap_or_else(|| PathBuf::from("."))
}

pub fn get_shell_name() -> String {
    if is_windows() {
        return "powershell".to_string();
    }
    let shell = std::env::var("SHELL").unwrap_or_else(|_| "/bin/bash".to_string());
    Path::new(&shell)
        .file_name()
        .map(|name| name.to_string_lossy().to_string())
        .unwrap_or_else(|| "bash".to_string())
}

pub fn get_shell_profile() -> PathBuf {
    let home = home_dir();
    match get_shell_name().as_str() {
        "zsh" => home.join(".zshrc"),
        "fish" => home.join(".config").join("fish").join("config.fish"),
        _ => home.join(".bashrc"),
    }
}

/// Run a shell command line through the platform shell (/bin/sh or ComSpec),
/// mirroring execSync's shell handling.
pub fn shell_command(command_line: &str) -> Command {
    if is_windows() {
        let comspec = std::env::var("ComSpec").unwrap_or_else(|_| "cmd.exe".to_string());
        let mut cmd = Command::new(comspec);
        cmd.arg("/d").arg("/s").arg("/c").arg(command_line);
        cmd
    } else {
        let mut cmd = Command::new("/bin/sh");
        cmd.arg("-c").arg(command_line);
        cmd
    }
}

pub fn is_command_available(cmd: &str) -> bool {
    command_version_output(cmd).is_some()
}

/// Run `<cmd> --version` once: its trimmed stdout when it exits successfully
/// (possibly empty), None when the command is absent or fails. The same probe
/// answers both "is it installed" and "which version", so a caller that
/// needs both does not start the client twice.
pub fn command_version_output(cmd: &str) -> Option<String> {
    let output = shell_command(&format!("{cmd} --version"))
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .output()
        .ok()?;
    output
        .status
        .success()
        .then(|| String::from_utf8_lossy(&output.stdout).trim().to_string())
}

/// Whether a URL is safe to hand to a browser opener.
///
/// Only http(s) and only characters that are legal in a URL. Callers already
/// percent-encode the dynamic parts, but this function used to interpolate its
/// argument into a shell command line, where one double quote in a URL was
/// enough to run arbitrary commands — so the guard lives here, next to the
/// spawn, rather than depending on every present and future caller.
fn is_safe_browser_url(url: &str) -> bool {
    if !(url.starts_with("http://") || url.starts_with("https://")) {
        return false;
    }
    // RFC 3986 unreserved + reserved + '%'. Notably excludes quotes, spaces,
    // backslashes, backticks and control characters — the ways out of the
    // command line this function used to build.
    //
    // '%' has to stay: percent-encoding is how callers make a URL safe in the
    // first place. On Windows the opener still goes through cmd (`start` is a
    // builtin), where a `%NAME%` pair would be expanded — that garbles the URL
    // but executes nothing, since cmd does not run the contents of `%...%`.
    url.chars().all(|c| {
        c.is_ascii_alphanumeric()
            || matches!(
                c,
                '-' | '.'
                    | '_'
                    | '~'
                    | ':'
                    | '/'
                    | '?'
                    | '#'
                    | '['
                    | ']'
                    | '@'
                    | '!'
                    | '$'
                    | '&'
                    | '\''
                    | '('
                    | ')'
                    | '*'
                    | '+'
                    | ','
                    | ';'
                    | '='
                    | '%'
            )
    })
}

/// Best-effort browser open; failures are silent (the URL is always printed
/// for the user to open manually).
pub fn open_url(url: &str) {
    if !is_safe_browser_url(url) {
        // The caller prints the URL regardless, so refusing to open it costs
        // the user one copy-paste and costs an attacker the whole vector.
        return;
    }

    // Pass the URL as an argument rather than splicing it into a command line.
    // On unix that means no shell is involved at all.
    let mut command = if is_windows() {
        let comspec = std::env::var("ComSpec").unwrap_or_else(|_| "cmd.exe".to_string());
        let mut cmd = Command::new(comspec);
        // `start` is a cmd builtin, so this one still needs cmd. The empty
        // argument is start's title slot, which otherwise eats the URL.
        cmd.arg("/d").arg("/s").arg("/c").arg("start").arg("");
        cmd.arg(url);
        cmd
    } else if is_mac() {
        let mut cmd = Command::new("open");
        cmd.arg(url);
        cmd
    } else {
        let mut cmd = Command::new("xdg-open");
        cmd.arg(url);
        cmd
    };
    let _ = command
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .status();
}

pub fn ensure_dir(dir: &Path) {
    if !dir.exists() {
        let _ = std::fs::create_dir_all(dir);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// open_url used to splice its argument into a shell command line, so a
    /// URL carrying a quote could run commands. Callers percent-encode, but
    /// the guard belongs next to the spawn rather than in every caller.
    #[test]
    fn only_plain_http_urls_are_handed_to_the_browser() {
        assert!(is_safe_browser_url("https://app.example.com"));
        assert!(is_safe_browser_url(
            "https://app.example.com/auth/cli?code=AB-cd_12&state=x%20y"
        ));
        assert!(is_safe_browser_url("http://localhost:8080/callback"));

        // Characters that are not legal in a URL at all, and that were the
        // way out of the old command line: quotes, spaces, backslashes,
        // backticks, newlines.
        assert!(!is_safe_browser_url("https://x.example/\"; id; \""));
        assert!(!is_safe_browser_url("https://x.example/`id`"));
        assert!(!is_safe_browser_url("https://x.example/a b"));
        assert!(!is_safe_browser_url("https://x.example/a\\b"));
        assert!(!is_safe_browser_url("https://x.example/a\nid"));

        // $ ( ) are legal URL sub-delims and are accepted. They are also
        // inert: no shell parses the URL any more on unix, and cmd does not
        // treat $(...) as substitution.
        assert!(is_safe_browser_url("https://x.example/$(id)"));

        // Non-http schemes have no business in a browser opener.
        assert!(!is_safe_browser_url("file:///etc/passwd"));
        assert!(!is_safe_browser_url("javascript:alert(1)"));
        assert!(!is_safe_browser_url("data:text/html,<script>x</script>"));
        assert!(!is_safe_browser_url(""));
    }
}
