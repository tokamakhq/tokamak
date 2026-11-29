// FROZEN CONTRACT: the self-update wire format. Old TS binaries in the field
// download whatever these URLs serve and rename it over themselves, so binary
// names (tokamak-linux-x64, …), `.part-NN` chunk naming, the flat
// manifest.json shape, and the install dirs (~/.local/bin, ~/.tokamak/bin on
// Windows) are frozen. On Windows `bin` is now a junction to the current
// release under ~/.tokamak/versions (see update/windows_layout.rs), so the
// path old binaries and PATH use still resolves. Port of commands/update.ts.

use std::path::{Path, PathBuf};
use std::process::Command;

use serde_json::Value;

use crate::band::Band;
use crate::config::{config_dir, config_exists, load_tokamak_config};
use crate::http::http_get;
use crate::platform::{home_dir, is_windows};
use crate::ui::logger::{log_error, log_info, log_success, log_warning};
use crate::urls::get_web_url;
use crate::version::CLI_VERSION;

mod windows_layout;
pub use windows_layout::Layout as WindowsLayout;

pub const LAUNCH_AUTO_UPDATE_COOLDOWN_MS: i64 = 6 * 60 * 60 * 1000;
/// The manifest is a few hundred bytes; the pre-launch check reads it before
/// every launch past the cooldown, so it must not hold the launch for long.
const MANIFEST_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(10);
/// One binary part. The shared agent's connect and per-read limits
/// (`http::CONNECT_TIMEOUT`, `http::IO_TIMEOUT`) catch a dead or stalled
/// server; this caps a part that trickles in below them.
const PART_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(300);

#[derive(Debug, Clone, PartialEq)]
pub struct CliDownloadPlan {
    pub manifest_url: String,
    pub binary_name: String,
    pub chunk_count: u32,
    pub part_urls: Vec<String>,
    pub version: Option<String>,
    /// Expected SHA-256 of the reassembled binary, when the manifest
    /// publishes one (`sha256_<binary>` key — a prefixed top-level key so
    /// legacy manifest consumers never see it).
    pub sha256: Option<String>,
}

#[derive(Debug, Clone, Default, PartialEq)]
pub struct LaunchAutoUpdateState {
    pub last_checked_at: Option<String>,
    pub last_seen_version: Option<String>,
    pub last_installed_version: Option<String>,
}

/// Release asset name for a platform. The prod band keeps the frozen
/// `tokamak-<os>-<arch>` names; the other bands prefix with their own command
/// name (`tokamak-stag-linux-x64`), so one manifest can carry all three.
pub fn resolve_update_binary_name(platform: &str, arch: &str) -> String {
    resolve_update_binary_name_for_band(platform, arch, crate::band::current())
}

pub fn resolve_update_binary_name_for_band(platform: &str, arch: &str, band: Band) -> String {
    let name = band.cli_name();
    if platform == "win32" || platform == "windows" {
        return format!("{name}-windows-x64.exe");
    }
    if platform == "darwin" || platform == "macos" {
        return if arch == "arm64" || arch == "aarch64" {
            format!("{name}-darwin-arm64")
        } else {
            format!("{name}-darwin-x64")
        };
    }
    if arch == "arm64" || arch == "aarch64" {
        format!("{name}-linux-arm64")
    } else {
        format!("{name}-linux-x64")
    }
}

pub fn host_update_binary_name() -> String {
    resolve_update_binary_name(std::env::consts::OS, std::env::consts::ARCH)
}

pub fn resolve_update_install_dir(windows: bool, home: &Path) -> PathBuf {
    resolve_update_install_dir_for_band(windows, home, crate::band::current())
}

/// Windows installs live under the band's config dir (`~/.tokamak-stag/bin`);
/// POSIX installs share `~/.local/bin` and differ by file name only.
pub fn resolve_update_install_dir_for_band(windows: bool, home: &Path, band: Band) -> PathBuf {
    if windows {
        home.join(band.config_dir_name()).join("bin")
    } else {
        home.join(".local").join("bin")
    }
}

pub fn host_update_install_dir() -> PathBuf {
    resolve_update_install_dir(is_windows(), &home_dir())
}

pub fn resolve_installed_binary_path(
    windows: bool,
    install_dir: &Path,
    exec_path: &Path,
) -> PathBuf {
    resolve_installed_binary_path_for_band(windows, install_dir, exec_path, crate::band::current())
}

pub fn resolve_installed_binary_path_for_band(
    windows: bool,
    install_dir: &Path,
    exec_path: &Path,
    band: Band,
) -> PathBuf {
    let expected_name = installed_binary_file_name(windows, band);
    let matches = exec_path
        .file_name()
        .map(|name| name.to_string_lossy().to_lowercase() == expected_name.to_lowercase())
        .unwrap_or(false);
    // A Windows binary running from its release directory is reached through
    // the `bin` junction; updates and relaunches go through the junction too.
    if windows && matches {
        if let Some(root) = install_dir.parent() {
            let layout = WindowsLayout {
                root: root.to_path_buf(),
                exe_name: expected_name.clone(),
            };
            if layout.owns(exec_path) {
                return layout.bin_exe();
            }
        }
    }
    if matches {
        return exec_path.to_path_buf();
    }
    install_dir.join(expected_name)
}

/// `tokamak` / `tokamak.exe` for prod, `tokamak-stag` / `tokamak-stag.exe` for stag, …
pub fn installed_binary_file_name(windows: bool, band: Band) -> String {
    if windows {
        format!("{}.exe", band.cli_name())
    } else {
        band.cli_name().to_string()
    }
}

pub fn host_installed_binary_path() -> PathBuf {
    let exec_path = std::env::current_exe()
        .unwrap_or_else(|_| PathBuf::from(crate::band::current().cli_name()));
    resolve_installed_binary_path(is_windows(), &host_update_install_dir(), &exec_path)
}

pub fn resolve_launch_auto_update_state_path(base_dir: &Path) -> PathBuf {
    base_dir.join("launch-auto-update.json")
}

pub fn load_launch_auto_update_state(state_path: &Path) -> LaunchAutoUpdateState {
    let Ok(raw) = std::fs::read_to_string(state_path) else {
        return LaunchAutoUpdateState::default();
    };
    let Ok(Value::Object(parsed)) = serde_json::from_str::<Value>(&raw) else {
        return LaunchAutoUpdateState::default();
    };
    let get = |key: &str| parsed.get(key).and_then(Value::as_str).map(str::to_string);
    LaunchAutoUpdateState {
        last_checked_at: get("last_checked_at"),
        last_seen_version: get("last_seen_version"),
        last_installed_version: get("last_installed_version"),
    }
}

pub fn save_launch_auto_update_state(state: &LaunchAutoUpdateState, state_path: &Path) {
    if let Some(dir) = state_path.parent() {
        let _ = std::fs::create_dir_all(dir);
    }
    let mut map = serde_json::Map::new();
    if let Some(checked) = &state.last_checked_at {
        map.insert(
            "last_checked_at".to_string(),
            Value::String(checked.clone()),
        );
    }
    // Mirror the TS: null values are written explicitly (JSON.stringify keeps
    // null, drops undefined) — but the TS only ever assigns strings or null
    // from normalizeVersion; keep it simple and write what we have.
    map.insert(
        "last_seen_version".to_string(),
        state
            .last_seen_version
            .clone()
            .map(Value::String)
            .unwrap_or(Value::Null),
    );
    if let Some(installed) = &state.last_installed_version {
        map.insert(
            "last_installed_version".to_string(),
            Value::String(installed.clone()),
        );
    }
    let json = serde_json::to_string_pretty(&Value::Object(map)).expect("state serializes");
    if let Ok(mut file) = std::fs::File::create(state_path) {
        use std::io::Write;
        // Best-effort but durable: a torn cooldown file only re-triggers the
        // update check, so failures stay silent.
        let _ = file
            .write_all(format!("{json}\n").as_bytes())
            .and_then(|()| file.sync_all());
    }
}

pub fn normalize_version(value: Option<&str>) -> Option<String> {
    let normalized = value?.trim().trim_start_matches(['v', 'V']).to_string();
    if normalized.is_empty() {
        None
    } else {
        Some(normalized)
    }
}

/// The version inside a release tag: prod stamps the binary and its manifest
/// with the tag itself (`tokamak-v0.1.55`, see tokamak-prod-release.yml), the
/// band workflows with the bare number. Anything else is returned unchanged.
fn release_number(value: &str) -> &str {
    let value = value.trim();
    let Some(rest) = value.strip_prefix("tokamak-") else {
        return value;
    };
    ["prod-", "stag-", "dev-"]
        .iter()
        .find_map(|band| rest.strip_prefix(band))
        .unwrap_or(rest)
}

/// Compare dotted numeric versions; None when either side doesn't parse.
/// Mirrors /^(\d+(?:\.\d+)+)(?:[-+].*)?$/ — at least two numeric parts —
/// after a release tag's `tokamak-[band-]` prefix.
pub fn compare_versions(a: &str, b: &str) -> Option<std::cmp::Ordering> {
    fn parse(value: &str) -> Option<Vec<u64>> {
        let normalized = normalize_version(Some(release_number(value)))?;
        let numeric_end = normalized.find(['-', '+']).unwrap_or(normalized.len());
        let numeric = &normalized[..numeric_end];
        // Anything after the numeric part must have been a -/+ suffix.
        let parts: Vec<&str> = numeric.split('.').collect();
        if parts.len() < 2 {
            return None;
        }
        parts
            .iter()
            .map(|part| {
                if part.is_empty() || !part.chars().all(|c| c.is_ascii_digit()) {
                    None
                } else {
                    part.parse::<u64>().ok()
                }
            })
            .collect()
    }

    let left = parse(a)?;
    let right = parse(b)?;
    let max_len = left.len().max(right.len());
    for index in 0..max_len {
        let l = left.get(index).copied().unwrap_or(0);
        let r = right.get(index).copied().unwrap_or(0);
        if l != r {
            return Some(l.cmp(&r));
        }
    }
    Some(std::cmp::Ordering::Equal)
}

pub fn should_check_launch_auto_update(
    last_checked_at: Option<&str>,
    now: chrono::DateTime<chrono::Utc>,
    cooldown_ms: i64,
) -> bool {
    let Some(last_checked_at) = last_checked_at else {
        return true;
    };
    let Some(parsed) = crate::fmt::parse_iso_date(last_checked_at) else {
        return true;
    };
    (now - parsed).num_milliseconds() >= cooldown_ms
}

/// Re-exec the updated binary with the same args and mirror its exit code.
/// The parent ignores terminal signals so only the child reacts (see
/// process::ignore_terminal_signals). Never returns.
pub fn relaunch_updated_binary(binary_path: &Path, args: &[String]) -> ! {
    crate::process::ignore_terminal_signals();
    let mut command = Command::new(binary_path);
    command.args(args).env(
        // The child is the updated binary re-running the same command; this
        // guard stops it from auto-updating again (update→relaunch→update loop).
        "TOKAMAK_SKIP_AUTO_UPDATE",
        "1",
    );
    match command.status() {
        Ok(status) => std::process::exit(crate::process::exit_code_from_status(status)),
        Err(err) => {
            log_error(&format!("Failed to restart updated Tokamak CLI: {err}"));
            std::process::exit(1);
        }
    }
}

/// Ad-hoc codesign a downloaded macOS binary. No-op elsewhere.
///
/// macOS refuses to run a downloaded binary carrying the quarantine attribute,
/// and arm64 requires *a* signature, so the fresh download is stripped and
/// ad-hoc signed. No entitlements: the Bun build needed a JIT/W^X set
/// (allow-jit, allow-unsigned-executable-memory, …) for its JavaScript engine;
/// the Rust binary needs none of them and granting them would weaken the
/// process for nothing. install.sh does exactly the same thing.
pub fn prepare_platform_binary(binary_path: &Path, platform: &str) -> Result<(), String> {
    if platform != "darwin" && platform != "macos" {
        return Ok(());
    }
    let quiet = |cmd: &mut Command| {
        cmd.stdin(std::process::Stdio::null())
            .stdout(std::process::Stdio::null())
            .stderr(std::process::Stdio::null())
            .status()
    };
    let _ = quiet(Command::new("xattr").arg("-c").arg(binary_path));
    let _ = quiet(
        Command::new("codesign")
            .arg("--remove-signature")
            .arg(binary_path),
    );
    let status = quiet(
        Command::new("codesign")
            .arg("--force")
            .arg("--sign")
            .arg("-")
            .arg(binary_path),
    );
    match status {
        Ok(status) if status.success() => Ok(()),
        Ok(_) => Err("Failed to codesign macOS binary".to_string()),
        Err(err) => Err(format!("Failed to codesign macOS binary: {err}")),
    }
}

/// Install the already-downloaded `<binaryPath>.tmp` over the binary and
/// return the path new runs use. Unix: chmod + codesign + atomic rename.
/// Windows: a new release directory behind the `bin` junction
/// ([`windows_layout`]), or for a binary outside the managed layout a rename
/// of the running exe aside; either way the new binary has answered
/// `--version` with `version` before this reports success.
pub fn install_downloaded_binary(
    windows: bool,
    install_dir: &Path,
    binary_path: &Path,
    downloaded: &Path,
    version: Option<&str>,
) -> Result<PathBuf, String> {
    if windows {
        // Never create `bin` here: on Windows it is a junction the layout
        // creates or migrates itself.
        return install_windows_binary(install_dir, binary_path, downloaded, version);
    }
    let tmp_path = downloaded;
    std::fs::create_dir_all(install_dir).map_err(|err| err.to_string())?;

    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(tmp_path, std::fs::Permissions::from_mode(0o755))
            .map_err(|err| err.to_string())?;
    }
    prepare_platform_binary(tmp_path, std::env::consts::OS)?;
    std::fs::rename(tmp_path, binary_path).map_err(|err| err.to_string())?;
    Ok(binary_path.to_path_buf())
}

#[cfg(windows)]
fn install_windows_binary(
    install_dir: &Path,
    binary_path: &Path,
    tmp_path: &Path,
    version: Option<&str>,
) -> Result<PathBuf, String> {
    let probe = |exe: &Path| windows_layout::probe_version(exe, version);
    match windows_layout_for(install_dir) {
        Some(layout) if layout.owns(binary_path) => {
            let keep: Vec<PathBuf> = std::env::current_exe()
                .ok()
                .and_then(|exe| windows_layout::running_release_dir(&exe))
                .into_iter()
                .collect();
            windows_layout::install_release(
                &layout,
                tmp_path,
                version,
                &windows_layout::Junction,
                &probe,
                &keep,
            )
        }
        // Installed somewhere of the user's choosing: replace it in place.
        _ => {
            windows_layout::reap_aside_files(binary_path);
            windows_layout::swap_in_place(binary_path, tmp_path, false)?;
            if let Err(err) = probe(binary_path) {
                windows_layout::undo_swap(binary_path);
                return Err(err);
            }
            Ok(binary_path.to_path_buf())
        }
    }
}

#[cfg(not(windows))]
fn install_windows_binary(
    _install_dir: &Path,
    _binary_path: &Path,
    tmp_path: &Path,
    _version: Option<&str>,
) -> Result<PathBuf, String> {
    let _ = std::fs::remove_file(tmp_path);
    Err("Windows installs can only be updated by a Windows binary".to_string())
}

/// The managed Windows layout whose `bin` is `install_dir`.
fn windows_layout_for(install_dir: &Path) -> Option<WindowsLayout> {
    install_dir.parent().map(|root| WindowsLayout {
        root: root.to_path_buf(),
        exe_name: installed_binary_file_name(true, crate::band::current()),
    })
}

/// Where to write the download that [`install_downloaded_binary`] installs:
/// next to the binary, except in the managed Windows layout, where `bin` is
/// a junction another update may retarget before this one takes the lock.
pub fn download_path_for(windows: bool, install_dir: &Path, binary_path: &Path) -> PathBuf {
    if windows {
        if let Some(layout) = windows_layout_for(install_dir).filter(|l| l.owns(binary_path)) {
            return layout.new_download_path();
        }
    }
    tmp_download_path(binary_path)
}

pub fn tmp_download_path(binary_path: &Path) -> PathBuf {
    let mut os_string = binary_path.as_os_str().to_os_string();
    os_string.push(".tmp");
    PathBuf::from(os_string)
}

pub fn parse_cli_manifest(manifest_text: &str, binary_name: &str) -> Result<u32, String> {
    let lowered = manifest_text.to_lowercase();
    if lowered.contains("<!doctype") || lowered.contains("<html") {
        return Err("CLI manifest returned HTML instead of JSON".to_string());
    }
    let manifest: Value = serde_json::from_str(manifest_text)
        .map_err(|err| format!("CLI manifest is not valid JSON: {err}"))?;
    let chunk_count = manifest
        .get(binary_name)
        .and_then(Value::as_u64)
        .filter(|count| *count > 0)
        .and_then(|count| u32::try_from(count).ok());
    match chunk_count {
        Some(count) => Ok(count),
        None => Err(format!("No CLI chunks published for {binary_name}")),
    }
}

pub fn build_part_urls(web_url: &str, binary_name: &str, chunk_count: u32) -> Vec<String> {
    let base = web_url.trim_end_matches('/');
    (0..chunk_count)
        .map(|index| format!("{base}/cli/{binary_name}.part-{index:02}"))
        .collect()
}

pub fn fetch_cli_download_plan(
    web_url: &str,
    binary_name: &str,
) -> Result<CliDownloadPlan, String> {
    let manifest_url = format!("{}/cli/manifest.json", web_url.trim_end_matches('/'));
    let response = http_get(&manifest_url, vec![], Some(MANIFEST_TIMEOUT))?;
    if !response.ok() {
        return Err(format!(
            "Failed to fetch CLI manifest: HTTP {}",
            response.status
        ));
    }
    let manifest_text = response.text();
    let chunk_count = parse_cli_manifest(&manifest_text, binary_name)?;
    let parsed: Value = serde_json::from_str(&manifest_text).unwrap_or(Value::Null);
    Ok(CliDownloadPlan {
        manifest_url,
        binary_name: binary_name.to_string(),
        chunk_count,
        part_urls: build_part_urls(web_url, binary_name, chunk_count),
        version: parsed
            .get("version")
            .and_then(Value::as_str)
            .map(str::to_string),
        sha256: parsed
            .get(format!("sha256_{binary_name}").as_str())
            .and_then(Value::as_str)
            .map(|hash| hash.trim().to_lowercase()),
    })
}

/// Verify the reassembled download against the manifest's published SHA-256.
/// Manifests without a checksum (older releases) are accepted unchanged.
pub fn verify_downloaded_binary(path: &Path, expected_sha256: Option<&str>) -> Result<(), String> {
    let Some(expected) = expected_sha256.filter(|hash| !hash.is_empty()) else {
        // Manifests published before checksums existed carry no sha256_ entry,
        // so refusing here would strand every client that meets one. But a
        // silent skip is worse than the gap it papers over: an attacker who
        // can serve the manifest can also just omit the key and turn
        // verification off for everyone, with nothing on screen to notice. So
        // install, and say plainly that this download was not verified.
        log_warning(&format!(
            "The manifest publishes no checksum for this binary — installing {} unverified.",
            path.display()
        ));
        return Ok(());
    };
    use sha2::{Digest, Sha256};
    let bytes = std::fs::read(path).map_err(|err| err.to_string())?;
    let actual: String = Sha256::digest(&bytes)
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect();
    if actual != expected {
        let _ = std::fs::remove_file(path);
        return Err(format!(
            "Downloaded binary failed checksum verification (expected sha256 {expected}, got {actual})"
        ));
    }
    Ok(())
}

pub fn download_cli_parts_to_file(part_urls: &[String], output_path: &Path) -> Result<(), String> {
    use std::io::Write;
    if let Some(dir) = output_path.parent() {
        std::fs::create_dir_all(dir).map_err(|err| err.to_string())?;
    }
    let download = || -> Result<(), String> {
        let mut file = std::fs::File::create(output_path).map_err(|err| err.to_string())?;
        // Write one part at a time — avoids accumulating all parts in RAM.
        for part_url in part_urls {
            let response = http_get(part_url, vec![], Some(PART_TIMEOUT))?;
            if !response.ok() {
                return Err(format!(
                    "Failed to download {part_url}: HTTP {}",
                    response.status
                ));
            }
            file.write_all(&response.body)
                .map_err(|err| err.to_string())?;
        }
        // flush() on a File is a no-op: without sync_all the reassembled
        // binary is still only in page cache when it is renamed over the
        // running executable, so a crash in between can leave a truncated
        // tokamak that the updater itself can no longer repair.
        file.sync_all().map_err(|err| err.to_string())
    };
    if let Err(err) = download() {
        let _ = std::fs::remove_file(output_path);
        return Err(err);
    }
    Ok(())
}

/// Whether the pre-launch auto-update should be skipped based on the environment.
///
/// - `TOKAMAK_SKIP_AUTO_UPDATE=1` — set on the relaunched child so it never tries
///   to update again (prevents an update→relaunch→update loop).
/// - `TOKAMAK_DISABLE_AUTO_UPDATE=1` — user opt-out (managed installs, CI, etc.).
/// - `RUST_TEST` shims / `NODE_ENV=test` — never auto-update inside a test runner.
pub fn should_skip_auto_update_from_env(env: &dyn Fn(&str) -> Option<String>) -> bool {
    env("TOKAMAK_SKIP_AUTO_UPDATE").as_deref() == Some("1")
        || env("TOKAMAK_DISABLE_AUTO_UPDATE").as_deref() == Some("1")
        || env("BUN_TEST").is_some_and(|v| !v.is_empty())
        || env("NODE_ENV").as_deref() == Some("test")
}

fn real_env(name: &str) -> Option<String> {
    std::env::var(name).ok()
}

/// What the pre-launch auto-update did. There is deliberately no "Restarted"
/// outcome: a direct install ends in `relaunch_updated_binary`, which is typed
/// `-> !` and exits the process, so control never comes back here to report it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum AutoUpdateOutcome {
    Skipped,
    UpToDate,
    Failed,
}

/// Transparent pre-launch self-update behind a 6-hour cooldown. A newer
/// binary is installed and re-executed (never returns in that case); on
/// Windows the relaunch goes through the retargeted `bin` junction.
///
/// `config` is the launch's already-loaded config (`load_tokamak_config`), so
/// the check does not read the file again; only its endpoint is used. That
/// includes a `TOKAMAK_API_KEY` + `TOKAMAK_BASE_URL` login, which has no file:
/// a self-hosted gateway on localhost must not send the check to tokamak.sh.
pub fn maybe_auto_update_before_launch(
    command_args: &[String],
    config: Option<&crate::config::TokamakConfig>,
) -> AutoUpdateOutcome {
    auto_update_before_launch(command_args, true, || {
        config.map(|config| config.api_endpoint.clone())
    })
}

/// The same update, past the cooldown: for a launch this binary cannot serve
/// (an agent added in a later release), where waiting out the cooldown would
/// only refuse it. Still a no-op when no newer version is published, and the
/// relaunched child skips it like any other (`TOKAMAK_SKIP_AUTO_UPDATE`).
pub fn auto_update_for_unknown_launch(command_args: &[String]) -> AutoUpdateOutcome {
    auto_update_before_launch(command_args, false, || {
        if config_exists() {
            load_tokamak_config().ok().map(|config| config.api_endpoint)
        } else {
            None
        }
    })
}

/// `saved_endpoint` names the configured API endpoint the web URL derives
/// from; it is asked only once the cooldown has passed.
fn auto_update_before_launch(
    command_args: &[String],
    respect_cooldown: bool,
    saved_endpoint: impl FnOnce() -> Option<String>,
) -> AutoUpdateOutcome {
    if should_skip_auto_update_from_env(&real_env) {
        return AutoUpdateOutcome::Skipped;
    }

    let now = chrono::Utc::now();
    let state_path = resolve_launch_auto_update_state_path(&config_dir());
    let state = load_launch_auto_update_state(&state_path);
    if respect_cooldown
        && !should_check_launch_auto_update(
            state.last_checked_at.as_deref(),
            now,
            LAUNCH_AUTO_UPDATE_COOLDOWN_MS,
        )
    {
        return AutoUpdateOutcome::Skipped;
    }

    let web_url = saved_endpoint()
        .map(|endpoint| get_web_url(&endpoint))
        .unwrap_or_else(|| crate::band::current().web_url().to_string());

    let windows = is_windows();
    let now_iso = now.format("%Y-%m-%dT%H:%M:%S%.3fZ").to_string();

    enum AttemptOutcome {
        UpToDate,
        Relaunch(PathBuf),
    }

    let attempt = || -> Result<AttemptOutcome, String> {
        let plan = fetch_cli_download_plan(&web_url, &host_update_binary_name())?;
        let current_version =
            normalize_version(Some(CLI_VERSION)).unwrap_or_else(|| CLI_VERSION.to_string());
        let latest_version = normalize_version(plan.version.as_deref());

        save_launch_auto_update_state(
            &LaunchAutoUpdateState {
                last_checked_at: Some(now_iso.clone()),
                last_seen_version: latest_version.clone(),
                last_installed_version: state.last_installed_version.clone(),
            },
            &state_path,
        );

        let Some(latest_version) = latest_version else {
            return Ok(AttemptOutcome::UpToDate);
        };
        match compare_versions(&current_version, &latest_version) {
            Some(std::cmp::Ordering::Less) => {}
            _ => return Ok(AttemptOutcome::UpToDate),
        }

        log_info(&format!(
            "Updating Tokamak CLI from {current_version} to {latest_version} before launch..."
        ));
        let install_dir = host_update_install_dir();
        let binary_path = host_installed_binary_path();
        let tmp_path = download_path_for(windows, &install_dir, &binary_path);
        download_cli_parts_to_file(&plan.part_urls, &tmp_path)?;
        verify_downloaded_binary(&tmp_path, plan.sha256.as_deref())?;
        let relaunch_path = install_downloaded_binary(
            windows,
            &install_dir,
            &binary_path,
            &tmp_path,
            plan.version.as_deref(),
        )?;

        save_launch_auto_update_state(
            &LaunchAutoUpdateState {
                last_checked_at: Some(now_iso.clone()),
                last_seen_version: Some(latest_version.clone()),
                last_installed_version: Some(latest_version.clone()),
            },
            &state_path,
        );

        log_info(&format!(
            "CLI updated to {latest_version}. Restarting launch with the new binary..."
        ));
        Ok(AttemptOutcome::Relaunch(relaunch_path))
    };

    match attempt() {
        Ok(AttemptOutcome::Relaunch(binary_path)) => {
            relaunch_updated_binary(&binary_path, command_args);
        }
        Ok(AttemptOutcome::UpToDate) => AutoUpdateOutcome::UpToDate,
        Err(_) => {
            save_launch_auto_update_state(
                &LaunchAutoUpdateState {
                    last_checked_at: Some(now_iso),
                    last_seen_version: state.last_seen_version,
                    last_installed_version: state.last_installed_version,
                },
                &state_path,
            );
            AutoUpdateOutcome::Failed
        }
    }
}

/// `tokamak update` — explicit self-update.
///
/// `force` skips the never-downgrade guard, for the one case where installing
/// what the manifest currently serves is the point: repairing a corrupted
/// install, or deliberately stepping back to a rolled-back release.
pub fn run_update(force: bool) {
    let mut web_url = crate::band::current().web_url().to_string();
    if config_exists() {
        if let Ok(config) = load_tokamak_config() {
            web_url = get_web_url(&config.api_endpoint);
        }
    }

    let binary_name = host_update_binary_name();
    log_info("Checking for updates...");

    let plan = match fetch_cli_download_plan(&web_url, &binary_name) {
        Ok(plan) => plan,
        Err(err) => {
            log_error(&format!("Failed to check for updates: {err}"));
            std::process::exit(1);
        }
    };

    // Never downgrade unless asked to. maybe_auto_update_before_launch has
    // always gated on Ordering::Less, but this path — the command users
    // actually run — installed whatever the manifest served, in the TS
    // original too. A manifest can legitimately be behind the installed
    // binary: a stale CDN edge, a cached response, or a release that was
    // rolled back. Silently reinstalling an older binary there is the one
    // outcome nobody asked for, and it is what made the rollback story
    // ("re-release with a higher version and everything upgrades onto it")
    // only half true.
    match plan
        .version
        .as_deref()
        .map(|latest| (latest, compare_versions(CLI_VERSION, latest)))
    {
        Some((latest, Some(std::cmp::Ordering::Less))) => {
            log_info(&format!("Updating from {CLI_VERSION} to {latest}..."));
        }
        Some((latest, Some(_))) if !force => {
            log_success(&format!(
                "Already up to date ({CLI_VERSION}; the manifest offers {latest})."
            ));
            return;
        }
        Some((latest, Some(_))) => {
            log_warning(&format!(
                "Reinstalling {latest} over {CLI_VERSION} because --force was given."
            ));
        }
        // An unparseable or absent manifest version tells us nothing, so fall
        // through and install rather than refusing to update at all.
        _ => {}
    }

    log_info(&format!("Downloading update via {}...", plan.manifest_url));
    log_info(&format!("Downloading {} part(s)...", plan.chunk_count));

    let apply = || -> Result<PathBuf, String> {
        for (index, part_url) in plan.part_urls.iter().enumerate() {
            let part_name = part_url
                .rsplit('/')
                .next()
                .map(str::to_string)
                .unwrap_or_else(|| format!("part-{index}"));
            log_info(&format!(
                "  Part {}/{}: {part_name}",
                index + 1,
                plan.chunk_count
            ));
        }
        let windows = is_windows();
        let install_dir = host_update_install_dir();
        let binary_path = host_installed_binary_path();
        let tmp_path = download_path_for(windows, &install_dir, &binary_path);
        download_cli_parts_to_file(&plan.part_urls, &tmp_path)?;
        verify_downloaded_binary(&tmp_path, plan.sha256.as_deref())?;
        install_downloaded_binary(
            windows,
            &install_dir,
            &binary_path,
            &tmp_path,
            plan.version.as_deref(),
        )
    };

    match apply() {
        Ok(installed) => {
            log_success(&format!(
                "Updated successfully to {}.",
                plan.version.as_deref().unwrap_or("the latest version")
            ));
            log_info(&format!("Installed at {}", installed.display()));
            if is_windows() {
                // The running process keeps its own release directory.
                log_info(
                    "Tokamak sessions already running stay on the old version until they exit.",
                );
            }
        }
        Err(err) => {
            log_error(&format!("Update failed: {err}"));
            std::process::exit(1);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testutil::{json, serve};

    #[test]
    fn resolves_update_binary_names_per_platform() {
        assert_eq!(
            resolve_update_binary_name("win32", "x64"),
            "tokamak-windows-x64.exe"
        );
        assert_eq!(
            resolve_update_binary_name("windows", "x86_64"),
            "tokamak-windows-x64.exe"
        );
        assert_eq!(
            resolve_update_binary_name("darwin", "arm64"),
            "tokamak-darwin-arm64"
        );
        assert_eq!(
            resolve_update_binary_name("macos", "aarch64"),
            "tokamak-darwin-arm64"
        );
        assert_eq!(
            resolve_update_binary_name("linux", "x64"),
            "tokamak-linux-x64"
        );
        assert_eq!(
            resolve_update_binary_name("linux", "aarch64"),
            "tokamak-linux-arm64"
        );
    }

    #[test]
    fn stores_launch_auto_update_state_in_the_tokamak_config_dir() {
        assert_eq!(
            resolve_launch_auto_update_state_path(Path::new("/tmp/tokamak")),
            PathBuf::from("/tmp/tokamak/launch-auto-update.json")
        );
    }

    #[test]
    fn state_files_round_trip_and_tolerate_garbage() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("launch-auto-update.json");
        let state = LaunchAutoUpdateState {
            last_checked_at: Some("2026-04-10T00:00:00.000Z".to_string()),
            last_seen_version: Some("2.6.0".to_string()),
            last_installed_version: None,
        };
        save_launch_auto_update_state(&state, &path);
        assert_eq!(load_launch_auto_update_state(&path), state);

        std::fs::write(&path, "[]").unwrap();
        assert_eq!(
            load_launch_auto_update_state(&path),
            LaunchAutoUpdateState::default()
        );
        std::fs::write(&path, "not json").unwrap();
        assert_eq!(
            load_launch_auto_update_state(&path),
            LaunchAutoUpdateState::default()
        );
        assert_eq!(
            load_launch_auto_update_state(&dir.path().join("missing.json")),
            LaunchAutoUpdateState::default()
        );
    }

    #[test]
    fn resolves_installed_binary_paths() {
        // Prefers the running executable when it already is the binary.
        assert_eq!(
            resolve_installed_binary_path(
                false,
                Path::new("/home/me/.local/bin"),
                Path::new("/opt/somewhere/tokamak"),
            ),
            PathBuf::from("/opt/somewhere/tokamak")
        );
        // Falls back to the install dir when running under a different name.
        assert_eq!(
            resolve_installed_binary_path(
                false,
                Path::new("/home/me/.local/bin"),
                Path::new("/usr/bin/cargo"),
            ),
            PathBuf::from("/home/me/.local/bin/tokamak")
        );
        assert_eq!(
            resolve_installed_binary_path(
                true,
                Path::new("C:/Users/me/.tokamak/bin"),
                Path::new("C:/Program Files/Bun/bun.exe"),
            ),
            PathBuf::from("C:/Users/me/.tokamak/bin/tokamak.exe")
        );
        // A Windows binary inside its release directory updates through `bin`.
        assert_eq!(
            resolve_installed_binary_path(
                true,
                Path::new("C:/Users/me/.tokamak/bin"),
                Path::new("C:/Users/me/.tokamak/versions/tokamak-v0.1.81/tokamak.exe"),
            ),
            PathBuf::from("C:/Users/me/.tokamak/bin/tokamak.exe")
        );
        // One installed elsewhere is updated where it is.
        assert_eq!(
            resolve_installed_binary_path(
                true,
                Path::new("C:/Users/me/.tokamak/bin"),
                Path::new("D:/tools/tokamak.exe"),
            ),
            PathBuf::from("D:/tools/tokamak.exe")
        );
    }

    #[test]
    fn parses_the_manifest_chunk_count() {
        assert_eq!(
            parse_cli_manifest(
                r#"{"version":"0.1.43","tokamak-windows-x64.exe":6}"#,
                "tokamak-windows-x64.exe"
            )
            .unwrap(),
            6
        );
    }

    #[test]
    fn rejects_html_fallback_pages() {
        let err = parse_cli_manifest("<!DOCTYPE html><html></html>", "tokamak-windows-x64.exe")
            .unwrap_err();
        assert!(err.contains("HTML"));
    }

    #[test]
    fn rejects_manifests_without_the_binary() {
        let err = parse_cli_manifest(r#"{"version":"1"}"#, "tokamak-linux-x64").unwrap_err();
        assert!(err.contains("No CLI chunks published for tokamak-linux-x64"));
        assert!(parse_cli_manifest("{invalid", "x")
            .unwrap_err()
            .contains("not valid JSON"));
    }

    #[test]
    fn version_helpers_normalize_and_compare() {
        assert_eq!(normalize_version(Some("v2.3.0")).as_deref(), Some("2.3.0"));
        assert_eq!(normalize_version(Some("  ")), None);
        assert_eq!(normalize_version(None), None);
        assert_eq!(
            compare_versions("2.3.0", "2.4.0"),
            Some(std::cmp::Ordering::Less)
        );
        assert_eq!(
            compare_versions("2.4.0", "2.3.0"),
            Some(std::cmp::Ordering::Greater)
        );
        assert_eq!(
            compare_versions("2.3.0", "2.3.0"),
            Some(std::cmp::Ordering::Equal)
        );
        // Multi-part release versions (99.0.0.102) compare correctly.
        assert_eq!(
            compare_versions("2.5.0", "99.0.0.102"),
            Some(std::cmp::Ordering::Less)
        );
        assert_eq!(compare_versions("abc", "2.3.0"), None);
    }

    #[test]
    fn release_tags_compare_by_their_number() {
        use std::cmp::Ordering;
        // Prod stamps the binary and its manifest with the tag itself.
        assert_eq!(
            compare_versions("tokamak-v0.1.55", "tokamak-v0.1.55"),
            Some(Ordering::Equal)
        );
        assert_eq!(
            compare_versions("tokamak-v0.1.48", "tokamak-v0.1.55"),
            Some(Ordering::Less)
        );
        assert_eq!(
            compare_versions("tokamak-v0.1.43.002", "tokamak-v0.1.43"),
            Some(Ordering::Greater)
        );
        assert_eq!(
            compare_versions("tokamak-stag-v0.1.52", "0.1.55"),
            Some(Ordering::Less)
        );
        assert_eq!(compare_versions("tokamak-vnext", "0.1.55"), None);
    }

    #[test]
    fn cooldown_gates_the_auto_update_check() {
        let now = crate::fmt::parse_iso_date("2026-04-10T00:00:00Z").unwrap();
        assert!(should_check_launch_auto_update(None, now, 1000));
        assert!(should_check_launch_auto_update(Some("garbage"), now, 1000));
        assert!(!should_check_launch_auto_update(
            Some("2026-04-10T00:00:00Z"),
            crate::fmt::parse_iso_date("2026-04-10T00:00:05Z").unwrap(),
            60_000,
        ));
        assert!(should_check_launch_auto_update(
            Some("2026-04-09T00:00:00Z"),
            now,
            60_000,
        ));
    }

    #[test]
    fn builds_part_urls_from_the_published_manifest() {
        let server_body = r#"{"version":"0.1.43","tokamak-windows-x64.exe":3}"#.to_string();
        let server = serve(move |req| {
            assert_eq!(req.path, "/cli/manifest.json");
            json(200, &server_body)
        });
        let plan = fetch_cli_download_plan(&server.url, "tokamak-windows-x64.exe").unwrap();
        assert_eq!(
            plan.manifest_url,
            format!("{}/cli/manifest.json", server.url)
        );
        assert_eq!(plan.chunk_count, 3);
        assert_eq!(
            plan.part_urls,
            vec![
                format!("{}/cli/tokamak-windows-x64.exe.part-00", server.url),
                format!("{}/cli/tokamak-windows-x64.exe.part-01", server.url),
                format!("{}/cli/tokamak-windows-x64.exe.part-02", server.url),
            ]
        );
        assert_eq!(plan.version.as_deref(), Some("0.1.43"));
    }

    #[test]
    fn legacy_manifest_and_parts_follow_redirects_to_a_separate_asset_origin() {
        let checksum = "b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9";
        for prefix in ["tokamak", "tokamak-stag"] {
            let binaries: Vec<String> = [
                "linux-x64",
                "linux-x64-baseline",
                "linux-arm64",
                "darwin-arm64",
                "darwin-x64",
                "windows-x64.exe",
            ]
            .map(|platform| format!("{prefix}-{platform}"))
            .into();
            let mut manifest =
                serde_json::json!({"version": "1.2.3", "claude_code_version": "2.1.321"});
            for binary in &binaries {
                manifest[binary] = serde_json::json!(1);
                manifest[format!("sha256_{binary}")] = serde_json::json!(checksum);
            }
            let assets = serve(move |req| {
                if req.path == "/manifest.json" {
                    json(200, manifest.to_string())
                } else {
                    assert!(req.path.ends_with(".part-00"));
                    json(200, "hello world")
                }
            });
            let asset_origin = assets.url.clone();
            let website = serve(move |req| {
                let flat_name = req.path.strip_prefix("/cli/").unwrap();
                let mut response = json(302, "");
                response
                    .headers
                    .push(("Location".into(), format!("{asset_origin}/{flat_name}")));
                response
            });
            for binary in binaries {
                let plan = fetch_cli_download_plan(&website.url, &binary).unwrap();
                assert_eq!(plan.version.as_deref(), Some("1.2.3"));
                assert_eq!(
                    plan.part_urls,
                    vec![format!("{}/cli/{binary}.part-00", website.url)]
                );
                let directory = tempfile::tempdir().unwrap();
                let file = directory.path().join("download");
                download_cli_parts_to_file(&plan.part_urls, &file).unwrap();
                verify_downloaded_binary(&file, plan.sha256.as_deref()).unwrap();
                assert_eq!(std::fs::read(&file).unwrap(), b"hello world");
            }
        }
    }

    #[test]
    fn verifies_manifest_checksums_when_published() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("tokamak-download");
        std::fs::write(&path, b"hello world").unwrap();
        // sha256("hello world")
        let good = "b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9";

        assert!(verify_downloaded_binary(&path, None).is_ok());
        assert!(verify_downloaded_binary(&path, Some("")).is_ok());
        assert!(verify_downloaded_binary(&path, Some(good)).is_ok());
        assert!(path.exists());

        let err = verify_downloaded_binary(&path, Some("deadbeef")).unwrap_err();
        assert!(err.contains("checksum"));
        // A failed verification removes the poisoned download.
        assert!(!path.exists());
    }

    #[test]
    fn download_plan_carries_the_published_sha256() {
        let body =
            r#"{"version":"2.6.0","tokamak-linux-x64":1,"sha256_tokamak-linux-x64":"ABCDEF01"}"#
                .to_string();
        let server = serve(move |_| json(200, &body));
        let plan = fetch_cli_download_plan(&server.url, "tokamak-linux-x64").unwrap();
        assert_eq!(plan.sha256.as_deref(), Some("abcdef01"));

        let no_hash = r#"{"version":"2.6.0","tokamak-linux-x64":1}"#.to_string();
        let server = serve(move |_| json(200, &no_hash));
        let plan = fetch_cli_download_plan(&server.url, "tokamak-linux-x64").unwrap();
        assert_eq!(plan.sha256, None);
    }

    #[test]
    fn streams_downloaded_chunks_to_the_output_file_in_order() {
        let dir = tempfile::tempdir().unwrap();
        let output_path = dir.path().join("tokamak-test");
        let server = serve(|req| {
            let body = match req.path.as_str() {
                "/cli/tokamak-linux-x64.part-00" => "hello ",
                "/cli/tokamak-linux-x64.part-01" => "world",
                _ => "",
            };
            crate::testutil::TestResponse {
                headers: Vec::new(),
                status: 200,
                body: body.to_string(),
                content_type: "application/octet-stream",
            }
        });
        let part_urls = vec![
            format!("{}/cli/tokamak-linux-x64.part-00", server.url),
            format!("{}/cli/tokamak-linux-x64.part-01", server.url),
        ];
        download_cli_parts_to_file(&part_urls, &output_path).unwrap();
        assert_eq!(
            std::fs::read_to_string(&output_path).unwrap(),
            "hello world"
        );
    }

    #[test]
    fn failed_downloads_clean_up_the_partial_file() {
        let dir = tempfile::tempdir().unwrap();
        let output_path = dir.path().join("tokamak-test");
        let server = serve(|_| json(404, "{}"));
        let part_urls = vec![format!("{}/cli/tokamak-linux-x64.part-00", server.url)];
        let err = download_cli_parts_to_file(&part_urls, &output_path).unwrap_err();
        assert!(err.contains("HTTP 404"));
        assert!(!output_path.exists());
    }

    #[cfg(unix)]
    #[test]
    fn installs_the_downloaded_binary_directly_on_unix() {
        use std::os::unix::fs::PermissionsExt;
        let dir = tempfile::tempdir().unwrap();
        let binary_path = dir.path().join("tokamak");
        std::fs::write(&binary_path, "old-binary").unwrap();
        std::fs::write(tmp_download_path(&binary_path), "new-binary").unwrap();

        let installed = install_downloaded_binary(
            false,
            dir.path(),
            &binary_path,
            &tmp_download_path(&binary_path),
            None,
        )
        .unwrap();
        assert_eq!(installed, binary_path);
        assert_eq!(std::fs::read_to_string(&binary_path).unwrap(), "new-binary");
        assert!(!tmp_download_path(&binary_path).exists());
        let mode = std::fs::metadata(&binary_path)
            .unwrap()
            .permissions()
            .mode();
        assert_eq!(mode & 0o777, 0o755);
    }

    #[test]
    fn env_guards_skip_the_auto_update() {
        let env_with = |pairs: &'static [(&'static str, &'static str)]| {
            move |name: &str| -> Option<String> {
                pairs
                    .iter()
                    .find(|(key, _)| *key == name)
                    .map(|(_, value)| value.to_string())
            }
        };
        assert!(should_skip_auto_update_from_env(&env_with(&[(
            "TOKAMAK_SKIP_AUTO_UPDATE",
            "1"
        )])));
        assert!(should_skip_auto_update_from_env(&env_with(&[(
            "TOKAMAK_DISABLE_AUTO_UPDATE",
            "1"
        )])));
        assert!(should_skip_auto_update_from_env(&env_with(&[(
            "BUN_TEST", "1"
        )])));
        assert!(should_skip_auto_update_from_env(&env_with(&[(
            "NODE_ENV", "test"
        )])));
        assert!(!should_skip_auto_update_from_env(&env_with(&[])));
        assert!(!should_skip_auto_update_from_env(&env_with(&[
            ("TOKAMAK_SKIP_AUTO_UPDATE", "0"),
            ("NODE_ENV", "production"),
        ])));
    }

    /// The rollback story ("re-release with a higher version and everything
    /// upgrades onto it") only holds if nothing installs backwards. The
    /// auto-update path always gated on Less; `tokamak update` did not, in TS
    /// or in the first Rust port, so a stale or rolled-back manifest could
    /// silently reinstall an older binary over a newer one.
    #[test]
    fn the_update_guard_only_admits_a_strictly_newer_manifest() {
        use std::cmp::Ordering;

        // Newer: proceed.
        assert_eq!(compare_versions("2.6.0", "2.6.1"), Some(Ordering::Less));
        // Same or older: refuse (unless --force).
        assert_eq!(compare_versions("2.6.0", "2.6.0"), Some(Ordering::Equal));
        assert_eq!(compare_versions("2.6.0", "2.5.0"), Some(Ordering::Greater));
        // Unparseable tells us nothing, so the caller falls through to install
        // rather than refusing every update.
        assert_eq!(compare_versions("2.6.0", "not-a-version"), None);
        assert_eq!(compare_versions("2.6.0", ""), None);
    }

    #[test]
    fn band_binaries_carry_their_own_asset_names() {
        // prod is the frozen contract
        assert_eq!(
            resolve_update_binary_name_for_band("linux", "x64", Band::Prod),
            "tokamak-linux-x64"
        );
        assert_eq!(
            resolve_update_binary_name_for_band("windows", "x64", Band::Stag),
            "tokamak-stag-windows-x64.exe"
        );
        assert_eq!(
            resolve_update_binary_name_for_band("darwin", "arm64", Band::Dev),
            "tokamak-dev-darwin-arm64"
        );
        assert_eq!(
            resolve_update_binary_name_for_band("linux", "aarch64", Band::Stag),
            "tokamak-stag-linux-arm64"
        );
    }

    #[test]
    fn band_installs_are_isolated_on_disk() {
        let home = Path::new("C:/Users/me");
        assert_eq!(
            resolve_update_install_dir_for_band(true, home, Band::Prod),
            PathBuf::from("C:/Users/me/.tokamak/bin")
        );
        assert_eq!(
            resolve_update_install_dir_for_band(true, home, Band::Stag),
            PathBuf::from("C:/Users/me/.tokamak-stag/bin")
        );
        // POSIX shares ~/.local/bin and differs by file name only
        assert_eq!(
            resolve_update_install_dir_for_band(false, Path::new("/home/me"), Band::Stag),
            PathBuf::from("/home/me/.local/bin")
        );
        assert_eq!(
            installed_binary_file_name(true, Band::Stag),
            "tokamak-stag.exe"
        );
        assert_eq!(installed_binary_file_name(false, Band::Dev), "tokamak-dev");
        assert_eq!(installed_binary_file_name(false, Band::Prod), "tokamak");

        // a stag exec path is recognised as the installed binary; a prod one is not
        let dir = Path::new("/home/me/.local/bin");
        assert_eq!(
            resolve_installed_binary_path_for_band(
                false,
                dir,
                Path::new("/opt/x/tokamak-stag"),
                Band::Stag
            ),
            PathBuf::from("/opt/x/tokamak-stag")
        );
        assert_eq!(
            resolve_installed_binary_path_for_band(
                false,
                dir,
                Path::new("/opt/x/tokamak"),
                Band::Stag
            ),
            PathBuf::from("/home/me/.local/bin/tokamak-stag")
        );
    }
}
