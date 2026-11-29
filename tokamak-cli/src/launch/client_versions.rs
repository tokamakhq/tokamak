//! The client versions each launcher was last reviewed against, and the
//! launch-time probe that compares them with what is installed.
//!
//! Claude Code is pinned and reconciled (`crate::version`). Codex CLI is
//! installed at its `reviewed` version when missing ([`CODEX_CLI_PINNED_VERSION`])
//! but an existing install is left alone, and the desktop apps update
//! themselves, so for those the launcher can only report drift: a version
//! below the floor gets a warning, one newer than the review gets a note.
//! Nothing here blocks a launch.
//!
//! Bump a `reviewed` value only after re-running the upgrade checklist in
//! `.agents/skills/tokamak-tool-integration/SKILL.md`. The scheduled
//! `client-upstream-watch` workflow reads these literals, so keep each one a
//! quoted string on its own `reviewed:` / `floor:` line.

use std::cmp::Ordering;

pub struct ReviewedClient {
    pub label: &'static str,
    /// The version whose source/bundle the integration was last checked against.
    pub reviewed: &'static str,
    /// The oldest version the launcher's settings are known to work with.
    pub floor: &'static str,
}

/// `@openai/codex`. The floor is the first release with
/// `features.unbounded_connection_retries` (absent at rust-v0.140.0, present at
/// rust-v0.150.0), which `codex::overrides` turns off. Source last reviewed at
/// 0.160.0; 0.162.1 (2026-10-15), 0.163.0 (npm `latest` on 2026-10-21) and
/// 0.167.0 (npm `latest` on 2026-11-10) were pinned without re-running the
/// checklist.
pub const CODEX_CLI: ReviewedClient = ReviewedClient {
    label: "Codex CLI",
    reviewed: "0.167.0",
    floor: "0.150.0",
};

/// The `@openai/codex` version a launch installs when Codex is missing: the
/// reviewed release, so a fresh machine does not pick up whatever npm
/// `latest` is that day.
pub const CODEX_CLI_PINNED_VERSION: &str = CODEX_CLI.reviewed;

/// The `OpenAI.Codex` desktop package (shown as ChatGPT). Its bundled CLI is
/// what reads `config.toml`: 26.915 bundles 0.155.0-alpha.9.2, the macOS
/// 26.928 build bundles 0.159.2. The floor is the oldest build validated on
/// Windows (`docs/windows-client-validation.md`). Bundle last reviewed at
/// 26.930.2377.0; 26.1007.9446.0 (2026-10-15) and 26.1103.7773.0 (2026-11-10)
/// were pinned without a re-review.
pub const CODEX_APP: ReviewedClient = ReviewedClient {
    label: "Codex app",
    reviewed: "26.1103.7773.0",
    floor: "26.901.6511.0",
};

/// Claude Desktop, whose third-party profile Cowork runs on. The 2.x loader
/// was reviewed on 2.9939.4 and 2.19675.0; the floor is the first 2.x build
/// seen running the Tokamak profile (2.7032.0). 2.37337.1 (2026-10-15) and
/// 4.23118.1 (2026-11-10, a new major) were pinned without re-reading the
/// bundle. 5.11492.5 (2026-11-15) had its bundle re-read and was verified live
/// on Windows: the Tokamak profile loaded, `/v1/models` filled the picker, and
/// Chat and Cowork requests completed through the gateway. That review found
/// sealed profile secrets and the `chatTabEnabled` → `desktopHome` rename.
pub const CLAUDE_DESKTOP: ReviewedClient = ReviewedClient {
    label: "Claude Desktop",
    reviewed: "5.11492.5",
    floor: "2.7032.0",
};

#[derive(Debug, PartialEq, Eq)]
pub enum Drift {
    /// Same release line as the review, or between the floor and the review.
    Supported,
    /// Newer than the reviewed release; expected between reviews.
    Newer,
    /// Older than the floor; some managed settings may be ignored.
    BelowFloor,
    /// The installed version could not be read or parsed.
    Unknown,
}

/// Dotted numeric comparison; a `-alpha` style suffix is ignored.
fn compare(a: &str, b: &str) -> Option<Ordering> {
    crate::commands::update::compare_versions(a, b)
}

pub fn assess(client: &ReviewedClient, installed: Option<&str>) -> Drift {
    let Some(installed) = installed.map(str::trim).filter(|v| !v.is_empty()) else {
        return Drift::Unknown;
    };
    match (
        compare(installed, client.floor),
        compare(installed, client.reviewed),
    ) {
        (Some(Ordering::Less), _) => Drift::BelowFloor,
        (Some(_), Some(Ordering::Greater)) => Drift::Newer,
        (Some(_), Some(_)) => Drift::Supported,
        _ => Drift::Unknown,
    }
}

/// The one line a launch prints about `installed`, if any. Warn-only by
/// design: the caller logs it and carries on.
pub fn message(client: &ReviewedClient, installed: Option<&str>) -> Option<(bool, String)> {
    let installed = installed.map(str::trim).unwrap_or_default();
    match assess(client, Some(installed)) {
        Drift::Supported | Drift::Unknown => None,
        Drift::Newer => Some((
            false,
            format!(
                "{} {installed} is newer than the {} Tokamak was last reviewed against; report anything that misbehaves.",
                client.label, client.reviewed
            ),
        )),
        Drift::BelowFloor => Some((
            true,
            format!(
                "{} {installed} is older than {}, the oldest version Tokamak's settings support; update it before relying on this launch.",
                client.label, client.floor
            ),
        )),
    }
}

/// The preflight line `--check` prints. It names the reviewed version only:
/// offline inspection never runs the client to read its version.
pub fn check_line(client: &ReviewedClient) -> String {
    format!(
        "{} reviewed at {} (supported from {}); the installed version is compared at launch.",
        client.label, client.reviewed, client.floor
    )
}

pub fn log(client: &ReviewedClient, installed: Option<&str>) {
    match message(client, installed) {
        Some((true, text)) => crate::ui::logger::log_warning(&text),
        Some((false, text)) => crate::ui::logger::log_dim(&text),
        None => {}
    }
}

/// `codex --version` prints `codex-cli 0.160.0`.
pub fn codex_cli_version(command: &str) -> Option<String> {
    let raw = crate::process::get_installed_command_version(&quote_command(command))?;
    parse_codex_cli_version(&raw)
}

/// The version in `codex --version` output already captured by the launch's
/// install check, so the client is not started a second time to read it.
pub fn parse_codex_cli_version(raw: &str) -> Option<String> {
    crate::claude::pin::parse_claude_version(Some(raw))
}

fn quote_command(command: &str) -> String {
    if command.contains(' ') && !command.starts_with('"') {
        format!("\"{command}\"")
    } else {
        command.to_string()
    }
}

/// The installed version of a desktop app: the MSIX package version on
/// Windows, `CFBundleShortVersionString` of the bundle with `bundle_id` on
/// macOS. Package and bundle names are fixed metadata, never user input.
pub fn desktop_version(package: &str, bundle_id: &str, mac_apps: &[&str]) -> Option<String> {
    match std::env::consts::OS {
        "windows" => {
            let output = std::process::Command::new("powershell.exe")
                .args([
                    "-NoProfile",
                    "-NonInteractive",
                    "-Command",
                    &format!(
                        "(Get-AppxPackage -Name '{package}' | Sort-Object Version -Descending | Select-Object -First 1).Version"
                    ),
                ])
                .stdin(std::process::Stdio::null())
                .stderr(std::process::Stdio::null())
                .output()
                .ok()?;
            parse_package_version(&String::from_utf8_lossy(&output.stdout))
        }
        "macos" => mac_apps.iter().find_map(|app| {
            let plist = format!("{app}/Contents/Info.plist");
            let output = std::process::Command::new("/usr/bin/plutil")
                .args(["-convert", "json", "-o", "-", &plist])
                .stdin(std::process::Stdio::null())
                .stderr(std::process::Stdio::null())
                .output()
                .ok()?;
            bundle_version(&String::from_utf8_lossy(&output.stdout), bundle_id)
        }),
        _ => None,
    }
}

fn parse_package_version(raw: &str) -> Option<String> {
    let version = raw.trim();
    (!version.is_empty() && version.chars().all(|c| c.is_ascii_digit() || c == '.'))
        .then(|| version.to_string())
}

/// The version of an Info.plist (as JSON) only when it is the expected app:
/// the classic ChatGPT app (`com.openai.chat`) also installs as ChatGPT.app.
fn bundle_version(json: &str, bundle_id: &str) -> Option<String> {
    let doc: serde_json::Value = serde_json::from_str(json).ok()?;
    (doc["CFBundleIdentifier"].as_str() == Some(bundle_id))
        .then(|| {
            doc["CFBundleShortVersionString"]
                .as_str()
                .map(str::to_string)
        })
        .flatten()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reads_the_version_from_captured_codex_output() {
        assert_eq!(
            parse_codex_cli_version("codex-cli 0.162.1").as_deref(),
            Some("0.162.1")
        );
        assert_eq!(parse_codex_cli_version("not a version"), None);
    }

    #[test]
    fn drift_is_relative_to_floor_and_review() {
        assert_eq!(assess(&CODEX_CLI, Some("0.160.0")), Drift::Supported);
        assert_eq!(
            assess(&CODEX_CLI, Some("0.155.0-alpha.9.2")),
            Drift::Supported
        );
        assert_eq!(assess(&CODEX_CLI, Some("0.167.0")), Drift::Supported);
        assert_eq!(assess(&CODEX_CLI, Some("0.168.0")), Drift::Newer);
        assert_eq!(assess(&CODEX_CLI, Some("0.140.2")), Drift::BelowFloor);
        assert_eq!(assess(&CODEX_CLI, None), Drift::Unknown);
        assert_eq!(assess(&CODEX_CLI, Some("garbage")), Drift::Unknown);
        assert_eq!(
            assess(&CLAUDE_DESKTOP, Some("1.46388.4")),
            Drift::BelowFloor
        );
        assert_eq!(assess(&CLAUDE_DESKTOP, Some("2.9939.4")), Drift::Supported);
        assert_eq!(assess(&CODEX_APP, Some("26.915.4065.0")), Drift::Supported);
        assert_eq!(assess(&CODEX_APP, Some("26.1201.1.0")), Drift::Newer);
    }

    #[test]
    fn only_a_version_below_the_floor_is_a_warning() {
        assert!(message(&CODEX_CLI, Some("0.160.0")).is_none());
        assert!(message(&CODEX_CLI, None).is_none());
        let (warn, text) = message(&CODEX_CLI, Some("0.170.0")).unwrap();
        assert!(!warn && text.contains("0.170.0") && text.contains(CODEX_CLI.reviewed));
        let (warn, text) = message(&CLAUDE_DESKTOP, Some("1.46388.4")).unwrap();
        assert!(warn && text.contains("2.7032.0"));
    }

    #[test]
    fn check_line_never_claims_an_installed_version() {
        let line = check_line(&CODEX_APP);
        assert!(line.contains(CODEX_APP.reviewed) && line.contains("at launch"));
    }

    #[test]
    fn package_and_bundle_versions_parse_strictly() {
        assert_eq!(
            parse_package_version("26.915.4065.0\r\n").as_deref(),
            Some("26.915.4065.0")
        );
        assert_eq!(parse_package_version(""), None);
        assert_eq!(parse_package_version("Get-AppxPackage: error"), None);
        let codex = r#"{"CFBundleIdentifier":"com.openai.codex","CFBundleShortVersionString":"26.928.40906"}"#;
        let classic =
            r#"{"CFBundleIdentifier":"com.openai.chat","CFBundleShortVersionString":"1.2026.1"}"#;
        assert_eq!(
            bundle_version(codex, "com.openai.codex").as_deref(),
            Some("26.928.40906")
        );
        assert_eq!(bundle_version(classic, "com.openai.codex"), None);
    }

    #[test]
    fn reviewed_literals_stay_parseable_for_the_watch_workflow() {
        let source = include_str!("client_versions.rs");
        for client in [&CODEX_CLI, &CODEX_APP, &CLAUDE_DESKTOP] {
            for value in [client.reviewed, client.floor] {
                assert!(source.contains(&format!("\"{value}\",")), "{value}");
                assert!(compare(value, value).is_some(), "{value}");
            }
        }
    }
}
