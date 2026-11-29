// Port of lib/claude-pin.ts — Claude Code version pinning.
//
// `tokamak launch claude` runs the standalone Claude Code CLI
// (`@anthropic-ai/claude-code`). To keep launches on a single Tokamak-vetted
// build — instead of whatever `latest` happens to be — we pin to an exact
// version and, by default, hard-reconcile the global install to it on launch.
//
// The pinned version is resolved at runtime in priority order:
//   1. explicit override (`--claude-version` flag / `TOKAMAK_CLAUDE_VERSION`)
//   2. server manifest field `claude_code_version` (lets the team roll the pin
//      without shipping a new CLI build)
//   3. baked-in `CLAUDE_CODE_PINNED_VERSION` constant (offline-safe fallback)
//
// The manifest is read from a copy on disk (see `cached_manifest`), so a warm
// launch resolves the pin without a request; the copy is refreshed in the
// background. The pin itself is enforced exactly as before on every launch:
// an installed version that differs from the resolved one is reinstalled
// before Claude Code starts.

use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::Duration;

use serde_json::{json, Value};

use crate::http::{http_get, Memo};
use crate::process::{
    get_installed_command_version, install_claude_via_native_installer, install_npm_tool,
    resolve_command_path,
};
use crate::urls::get_web_url;
use crate::version::CLAUDE_CODE_PINNED_VERSION;

pub const CLAUDE_CODE_PACKAGE: &str = "@anthropic-ai/claude-code";
pub const CLAUDE_COMMAND: &str = "claude";

// Best-effort manifest fetch must never block a launch for long; the constant
// fallback covers a slow/absent network.
const MANIFEST_FETCH_TIMEOUT_MS: u64 = 2_000;
/// The background refresh is off the launch path and may take longer.
const MANIFEST_REFRESH_TIMEOUT_MS: u64 = 10_000;
/// A cached manifest younger than this is used with no request at all.
const MANIFEST_FRESH_SECS: i64 = 10 * 60;
/// Older than fresh but younger than this, the cached manifest is used at
/// once and refreshed in the background, so a pin change reaches the next
/// launch. Past this age the launch fetches it first, as with no cache.
const MANIFEST_MAX_AGE_SECS: i64 = 7 * 24 * 60 * 60;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PinSource {
    Override,
    Manifest,
    Default,
}

impl PinSource {
    pub fn as_str(&self) -> &'static str {
        match self {
            PinSource::Override => "override",
            PinSource::Manifest => "manifest",
            PinSource::Default => "default",
        }
    }
}

#[derive(Debug, Clone, PartialEq)]
pub struct ResolvedClaudePin {
    pub version: String,
    pub source: PinSource,
}

/// Extract a clean `x.y.z` from raw `claude --version` output, e.g.
/// "2.1.153 (Claude Code)" → "2.1.153". None when no semver is present.
pub fn parse_claude_version(output: Option<&str>) -> Option<String> {
    let output = output?;
    let bytes = output.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i].is_ascii_digit() {
            let rest = &output[i..];
            if let Some(version) = match_semver_at(rest) {
                return Some(version);
            }
            // Skip past this digit run to avoid rematching inside it.
            while i < bytes.len() && bytes[i].is_ascii_digit() {
                i += 1;
            }
        } else {
            i += 1;
        }
    }
    None
}

// \d+\.\d+\.\d+(?:[-+][0-9A-Za-z.-]+)? anchored at the start of `s`.
fn match_semver_at(s: &str) -> Option<String> {
    let mut chars = s.char_indices().peekable();
    let mut segments = 0;
    let mut end = 0;
    loop {
        let mut digits = 0;
        while let Some((i, c)) = chars.peek().copied() {
            if c.is_ascii_digit() {
                digits += 1;
                end = i + 1;
                chars.next();
            } else {
                break;
            }
        }
        if digits == 0 {
            return None;
        }
        segments += 1;
        if segments == 3 {
            break;
        }
        match chars.peek().copied() {
            Some((_, '.')) => {
                chars.next();
            }
            _ => return None,
        }
    }
    // Optional suffix: [-+][0-9A-Za-z.-]+
    if let Some((i, c)) = chars.peek().copied() {
        if c == '-' || c == '+' {
            let mut suffix_end = i + 1;
            let mut has_suffix = false;
            chars.next();
            while let Some((j, c)) = chars.peek().copied() {
                if c.is_ascii_alphanumeric() || c == '.' || c == '-' {
                    has_suffix = true;
                    suffix_end = j + c.len_utf8();
                    chars.next();
                } else {
                    break;
                }
            }
            if has_suffix {
                end = suffix_end;
            }
        }
    }
    Some(s[..end].to_string())
}

/// Read + parse the installed Claude Code version, or None when absent.
#[allow(dead_code)] // kept for parity with lib/claude-pin.ts
pub fn read_installed_claude_version() -> Option<String> {
    parse_claude_version(get_installed_command_version(CLAUDE_COMMAND).as_deref())
}

fn first_non_empty(value: Option<&str>) -> Option<String> {
    value
        .map(str::trim)
        .filter(|v| !v.is_empty())
        .map(str::to_string)
}

fn manifest_url(web_url: &str) -> String {
    format!("{}/cli/manifest.json", web_url.trim_end_matches('/'))
}

fn web_url_for(api_endpoint: Option<&str>) -> String {
    api_endpoint
        .map(get_web_url)
        .unwrap_or_else(|| crate::band::current().web_url().to_string())
}

fn fetch_manifest_pin(
    web_url: &str,
    fetch_manifest: &dyn Fn(&str) -> Option<Value>,
) -> Option<String> {
    let manifest = fetch_manifest(&manifest_url(web_url))?;
    first_non_empty(manifest.get("claude_code_version").and_then(Value::as_str))
}

// ── The manifest copy on disk ────────────────────────────────────────

/// What one conditional manifest request returned.
#[derive(Debug, Clone, PartialEq)]
pub(crate) enum ManifestFetch {
    Fetched {
        manifest: Value,
        etag: Option<String>,
    },
    /// 304: the copy on disk is still current.
    NotModified,
    Failed,
}

/// `(url, etag of the copy on disk, deadline)` → outcome.
pub(crate) type ManifestFetcher =
    Arc<dyn Fn(&str, Option<&str>, Duration) -> ManifestFetch + Send + Sync>;
/// Runs a refresh off the launch path (a thread in production).
pub(crate) type Background<'a> = &'a dyn Fn(Box<dyn FnOnce() + Send>);

fn manifest_cache_path(config_dir: &Path, url: &str) -> PathBuf {
    use sha2::{Digest, Sha256};
    let digest: String = Sha256::digest(url.as_bytes())
        .iter()
        .take(8)
        .map(|b| format!("{b:02x}"))
        .collect();
    config_dir
        .join("cache")
        .join(format!("cli-manifest-{digest}.json"))
}

struct CachedManifest {
    fetched_at: i64,
    etag: Option<String>,
    manifest: Value,
}

fn read_cached_manifest(path: &Path, url: &str) -> Option<CachedManifest> {
    let data: Value = serde_json::from_slice(&std::fs::read(path).ok()?).ok()?;
    if data.get("url").and_then(Value::as_str) != Some(url) {
        return None;
    }
    let manifest = data.get("manifest").filter(|m| m.is_object())?.clone();
    Some(CachedManifest {
        fetched_at: data.get("fetched_at").and_then(Value::as_i64)?,
        etag: data.get("etag").and_then(Value::as_str).map(str::to_string),
        manifest,
    })
}

/// Best effort: a copy that cannot be written only costs a request next time.
fn write_cached_manifest(path: &Path, url: &str, cached: &CachedManifest) {
    let data = json!({
        "url": url,
        "fetched_at": cached.fetched_at,
        "etag": cached.etag,
        "manifest": cached.manifest,
    });
    if let Ok(bytes) = serde_json::to_vec_pretty(&data) {
        let _ = crate::launch::config_files::write_private(path, &bytes);
    }
}

/// Refresh the copy on disk from the server; returns the manifest now current.
fn refresh_cached_manifest(
    path: &Path,
    url: &str,
    cached: Option<&CachedManifest>,
    now: i64,
    fetch: &ManifestFetcher,
    timeout: Duration,
) -> Option<Value> {
    match fetch(url, cached.and_then(|c| c.etag.as_deref()), timeout) {
        ManifestFetch::Fetched { manifest, etag } => {
            let fresh = CachedManifest {
                fetched_at: now,
                etag,
                manifest,
            };
            write_cached_manifest(path, url, &fresh);
            Some(fresh.manifest)
        }
        ManifestFetch::NotModified => {
            let cached = cached?;
            write_cached_manifest(
                path,
                url,
                &CachedManifest {
                    fetched_at: now,
                    etag: cached.etag.clone(),
                    manifest: cached.manifest.clone(),
                },
            );
            Some(cached.manifest.clone())
        }
        ManifestFetch::Failed => cached.map(|c| c.manifest.clone()),
    }
}

/// The manifest for `url`, read from the copy at `path` when there is one.
///
/// - A copy younger than [`MANIFEST_FRESH_SECS`]: used, no request.
/// - Younger than [`MANIFEST_MAX_AGE_SECS`] (or dated in the future): used,
///   and a conditional refresh (`If-None-Match`) is handed to `background`,
///   so a changed pin reaches the next launch without delaying this one.
/// - No copy, or an older one: fetched now with the usual 2 s deadline; if
///   that fails, the old copy still beats nothing.
pub(crate) fn cached_manifest(
    path: &Path,
    url: &str,
    now: i64,
    fetch: ManifestFetcher,
    background: Background,
) -> Option<Value> {
    let cached = read_cached_manifest(path, url);
    if let Some(copy) = &cached {
        let age = now - copy.fetched_at;
        if (0..MANIFEST_FRESH_SECS).contains(&age) {
            return Some(copy.manifest.clone());
        }
        if age < MANIFEST_MAX_AGE_SECS {
            let manifest = copy.manifest.clone();
            let (path, url) = (path.to_path_buf(), url.to_string());
            background(Box::new(move || {
                refresh_cached_manifest(
                    &path,
                    &url,
                    cached.as_ref(),
                    now,
                    &fetch,
                    Duration::from_millis(MANIFEST_REFRESH_TIMEOUT_MS),
                );
            }));
            return Some(manifest);
        }
    }
    refresh_cached_manifest(
        path,
        url,
        cached.as_ref(),
        now,
        &fetch,
        Duration::from_millis(MANIFEST_FETCH_TIMEOUT_MS),
    )
}

fn conditional_manifest_fetch(url: &str, etag: Option<&str>, timeout: Duration) -> ManifestFetch {
    let headers = etag
        .map(|etag| vec![("If-None-Match".to_string(), etag.to_string())])
        .unwrap_or_default();
    let Ok(response) = http_get(url, headers, Some(timeout)) else {
        return ManifestFetch::Failed;
    };
    if response.status == 304 {
        return ManifestFetch::NotModified;
    }
    if !response.ok() {
        return ManifestFetch::Failed;
    }
    match serde_json::from_slice::<Value>(&response.body) {
        Ok(manifest) if manifest.is_object() => ManifestFetch::Fetched {
            manifest,
            etag: response.headers.get("etag").cloned(),
        },
        _ => ManifestFetch::Failed,
    }
}

fn manifest_reads() -> &'static Memo<Option<Value>> {
    static READS: std::sync::OnceLock<Memo<Option<Value>>> = std::sync::OnceLock::new();
    READS.get_or_init(Memo::default)
}

/// The manifest as this process sees it: resolved once (a prefetch and the
/// pin share it), from the copy on disk when it is usable.
fn default_manifest_fetch(url: &str) -> Option<Value> {
    let resolve = || {
        cached_manifest(
            &manifest_cache_path(&crate::config::config_dir(), url),
            url,
            chrono::Utc::now().timestamp(),
            Arc::new(conditional_manifest_fetch),
            &|refresh| {
                // The launch waits on Claude Code, so a refresh started here
                // normally finishes during the session; one cut short by an
                // early exit is simply retried by the next launch.
                std::thread::spawn(refresh);
            },
        )
    };
    if cfg!(test) {
        return resolve();
    }
    manifest_reads().get_or_init(url, resolve).as_ref().clone()
}

/// Start resolving the manifest the pin reads, so a request it needs runs
/// alongside the launch's `/v1/models` request instead of after it.
pub fn prefetch_manifest(api_endpoint: Option<&str>) {
    if cfg!(test) {
        return;
    }
    let url = manifest_url(&web_url_for(api_endpoint));
    std::thread::spawn(move || {
        default_manifest_fetch(&url);
    });
}

/// Resolve the Claude Code version to pin to. Best-effort: any failure to
/// reach the manifest degrades to the baked-in constant so launches stay
/// offline-safe.
pub fn resolve_claude_pinned_version(
    api_endpoint: Option<&str>,
    override_version: Option<&str>,
) -> ResolvedClaudePin {
    resolve_claude_pinned_version_with(
        api_endpoint,
        override_version,
        std::env::var("TOKAMAK_CLAUDE_VERSION").ok().as_deref(),
        &default_manifest_fetch,
    )
}

pub fn resolve_claude_pinned_version_with(
    api_endpoint: Option<&str>,
    override_version: Option<&str>,
    env_version: Option<&str>,
    fetch_manifest: &dyn Fn(&str) -> Option<Value>,
) -> ResolvedClaudePin {
    if let Some(explicit) =
        first_non_empty(override_version).or_else(|| first_non_empty(env_version))
    {
        return ResolvedClaudePin {
            version: explicit,
            source: PinSource::Override,
        };
    }

    let web_url = web_url_for(api_endpoint);

    if let Some(version) = fetch_manifest_pin(&web_url, fetch_manifest) {
        return ResolvedClaudePin {
            version,
            source: PinSource::Manifest,
        };
    }

    ResolvedClaudePin {
        version: CLAUDE_CODE_PINNED_VERSION.to_string(),
        source: PinSource::Default,
    }
}

/// Whether the `claude` on PATH is a native install. The standalone installer
/// writes ~/.local/bin/claude; older local installs live under ~/.claude/local.
/// A native install shadows `npm install -g`, so when one is active the pin
/// must be reconciled through the native installer to land on the binary that
/// actually runs.
pub fn is_native_claude_install_path(command_path: Option<&str>) -> bool {
    let Some(path) = command_path else {
        return false;
    };
    let normalized = path.replace('\\', "/").to_lowercase();
    normalized.contains("/.local/bin/claude") || normalized.contains("/.claude/local/")
}

/// Install/reconcile Claude Code to `version`, targeting whichever install is
/// actually on PATH: the native installer when `claude` resolves to a native
/// install, otherwise `npm install -g`. This is what makes the pin take
/// effect — pinning via npm alone is silently shadowed by a native install at
/// ~/.local/bin/claude, so the just-installed npm copy never runs.
pub fn install_claude_pinned(version: &str) -> String {
    let command = install_claude_pinned_with(
        version,
        &|cmd| resolve_command_path(cmd),
        &|v| install_claude_via_native_installer(v),
        &|v| install_npm_tool(CLAUDE_CODE_PACKAGE, &[CLAUDE_COMMAND], Some(v)),
    );
    if let Err(message) =
        verify_claude_install_with(version, &command, &get_installed_command_version)
    {
        crate::ui::logger::log_error(&message);
        std::process::exit(1);
    }
    command
}

fn verify_claude_install_with(
    version: &str,
    command: &str,
    get_version: &dyn Fn(&str) -> Option<String>,
) -> Result<(), String> {
    let installed = parse_claude_version(get_version(command).as_deref());
    if installed.as_deref() != Some(version) {
        return Err(format!(
            "Claude installer finished, but the active command reports {} instead of {version}. Check which Claude install is on PATH.",
            installed.as_deref().unwrap_or("no version")
        ));
    }
    Ok(())
}

pub fn install_claude_pinned_with(
    version: &str,
    resolve_path: &dyn Fn(&str) -> Option<String>,
    install_native: &dyn Fn(&str),
    install_npm: &dyn Fn(&str) -> String,
) -> String {
    if is_native_claude_install_path(resolve_path(CLAUDE_COMMAND).as_deref()) {
        install_native(version);
        return CLAUDE_COMMAND.to_string();
    }
    install_npm(version)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PinAction {
    /// installed version already matches the pin
    Ok,
    /// claude was absent, installed at the pin
    Installed,
    /// installed version drifted, reinstalled at the pin
    Reconciled,
    /// pin enforcement disabled, used whatever is installed
    Skipped,
}

#[derive(Debug, Clone, PartialEq)]
pub struct ClaudePinStatus {
    pub command: String,
    pub pinned_version: String,
    pub installed_version: Option<String>,
    pub action: PinAction,
}

pub struct EnsurePinOpts {
    pub pinned_version: String,
    pub skip: bool,
}

/// Reconcile the global Claude Code install to the pinned version (hard
/// enforcement). `skip` disables enforcement but still installs when nothing
/// is present. Offline inspection is handled before the launch path.
pub fn ensure_claude_at_pinned_version(opts: &EnsurePinOpts) -> ClaudePinStatus {
    ensure_claude_at_pinned_version_with(
        opts,
        &|cmd| get_installed_command_version(cmd),
        &|version| install_claude_pinned(version),
    )
}

pub fn ensure_claude_at_pinned_version_with(
    opts: &EnsurePinOpts,
    get_version: &dyn Fn(&str) -> Option<String>,
    install: &dyn Fn(&str) -> String,
) -> ClaudePinStatus {
    let installed_version = parse_claude_version(get_version(CLAUDE_COMMAND).as_deref());
    let base = |installed: Option<String>, action: PinAction| ClaudePinStatus {
        command: CLAUDE_COMMAND.to_string(),
        pinned_version: opts.pinned_version.clone(),
        installed_version: installed,
        action,
    };

    // Enforcement disabled: use whatever is installed, but still bootstrap a
    // missing install (a launch can't proceed with no claude at all).
    if opts.skip {
        if installed_version.is_none() {
            install(&opts.pinned_version);
            return base(Some(opts.pinned_version.clone()), PinAction::Installed);
        }
        return base(installed_version, PinAction::Skipped);
    }

    match installed_version {
        None => {
            install(&opts.pinned_version);
            base(Some(opts.pinned_version.clone()), PinAction::Installed)
        }
        Some(installed) if installed != opts.pinned_version => {
            install(&opts.pinned_version);
            base(Some(opts.pinned_version.clone()), PinAction::Reconciled)
        }
        installed => base(installed, PinAction::Ok),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    use std::cell::RefCell;

    #[test]
    fn post_install_verification_checks_the_active_command() {
        let verify = |output: Option<&str>| {
            verify_claude_install_with("2.1.263", "installed-claude", &|command| {
                assert_eq!(command, "installed-claude");
                output.map(str::to_string)
            })
        };
        assert!(verify(Some("2.1.263 (Claude Code)")).is_ok());
        assert!(verify(Some("2.1.198 (Claude Code)"))
            .unwrap_err()
            .contains("2.1.198 instead of 2.1.263"));
        for output in [None, Some("invalid version output")] {
            assert!(verify(output).unwrap_err().contains("no version"));
        }
    }

    #[test]
    fn parses_claude_version_output() {
        assert_eq!(
            parse_claude_version(Some("2.1.153 (Claude Code)")),
            Some("2.1.153".to_string())
        );
        assert_eq!(
            parse_claude_version(Some("1.0.0")),
            Some("1.0.0".to_string())
        );
        assert_eq!(
            parse_claude_version(Some("2.1.153-beta.1 (Claude Code)")),
            Some("2.1.153-beta.1".to_string())
        );
        assert_eq!(parse_claude_version(Some("command not found")), None);
        assert_eq!(parse_claude_version(None), None);
    }

    #[test]
    fn resolve_prefers_an_explicit_override() {
        let no_fetch = |_: &str| -> Option<Value> { panic!("fetch should not be called") };
        let resolved = resolve_claude_pinned_version_with(None, Some("9.9.9"), None, &no_fetch);
        assert_eq!(resolved.version, "9.9.9");
        assert_eq!(resolved.source, PinSource::Override);

        let resolved = resolve_claude_pinned_version_with(None, None, Some("8.8.8"), &no_fetch);
        assert_eq!(resolved.version, "8.8.8");
        assert_eq!(resolved.source, PinSource::Override);
    }

    #[test]
    fn resolve_reads_the_manifest_then_falls_back_to_the_constant() {
        let manifest_fetch = |url: &str| -> Option<Value> {
            assert_eq!(url, "https://tokamak.sh/cli/manifest.json");
            Some(json!({ "version": "2.5.0", "claude_code_version": "2.1.140" }))
        };
        let resolved = resolve_claude_pinned_version_with(
            Some("https://api.tokamak.sh"),
            None,
            None,
            &manifest_fetch,
        );
        assert_eq!(resolved.version, "2.1.140");
        assert_eq!(resolved.source, PinSource::Manifest);

        let missing_field = |_: &str| Some(json!({ "version": "2.5.0" }));
        let resolved = resolve_claude_pinned_version_with(None, None, None, &missing_field);
        assert_eq!(resolved.version, CLAUDE_CODE_PINNED_VERSION);
        assert_eq!(resolved.source, PinSource::Default);

        let failing = |_: &str| None;
        let resolved = resolve_claude_pinned_version_with(None, None, None, &failing);
        assert_eq!(resolved.version, CLAUDE_CODE_PINNED_VERSION);
        assert_eq!(resolved.source, PinSource::Default);
    }

    // ── The manifest copy on disk ──

    const URL: &str = "https://tokamak.example.test/cli/manifest.json";

    /// A fetcher that records each call's etag and answers `outcome`.
    fn recording(
        outcome: ManifestFetch,
    ) -> (ManifestFetcher, Arc<std::sync::Mutex<Vec<Option<String>>>>) {
        let calls = Arc::new(std::sync::Mutex::new(Vec::new()));
        let seen = calls.clone();
        let fetcher: ManifestFetcher = Arc::new(move |url, etag, _| {
            assert_eq!(url, URL);
            seen.lock().unwrap().push(etag.map(str::to_string));
            outcome.clone()
        });
        (fetcher, calls)
    }

    fn fetched(version: &str) -> ManifestFetch {
        ManifestFetch::Fetched {
            manifest: json!({ "claude_code_version": version }),
            etag: Some(format!("\"{version}\"")),
        }
    }

    fn pin_of(manifest: Option<Value>) -> Option<String> {
        manifest?
            .get("claude_code_version")
            .and_then(Value::as_str)
            .map(str::to_string)
    }

    /// Runs the background refresh inline and counts it.
    fn inline(count: &std::cell::Cell<u32>) -> impl Fn(Box<dyn FnOnce() + Send>) + '_ {
        move |refresh| {
            count.set(count.get() + 1);
            refresh();
        }
    }

    fn no_background(_: Box<dyn FnOnce() + Send>) {
        panic!("no background refresh expected");
    }

    #[test]
    fn a_cold_launch_fetches_and_keeps_a_private_copy() {
        let dir = tempfile::tempdir().unwrap();
        let path = manifest_cache_path(dir.path(), URL);
        let (fetch, calls) = recording(fetched("2.1.283"));
        let manifest = cached_manifest(&path, URL, 1_000, fetch, &no_background);
        assert_eq!(pin_of(manifest).as_deref(), Some("2.1.283"));
        assert_eq!(*calls.lock().unwrap(), vec![None]);
        let copy = read_cached_manifest(&path, URL).unwrap();
        assert_eq!(copy.fetched_at, 1_000);
        assert_eq!(copy.etag.as_deref(), Some("\"2.1.283\""));
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(&path).unwrap().permissions().mode();
            assert_eq!(mode & 0o777, 0o600);
        }
        // Another URL (another band) never reads this copy.
        assert!(read_cached_manifest(&path, "https://other.test/cli/manifest.json").is_none());
    }

    #[test]
    fn a_warm_launch_reads_the_copy_without_a_request() {
        let dir = tempfile::tempdir().unwrap();
        let path = manifest_cache_path(dir.path(), URL);
        let (fetch, _) = recording(fetched("2.1.283"));
        cached_manifest(&path, URL, 1_000, fetch, &no_background);

        let (fetch, calls) = recording(fetched("9.9.9"));
        let manifest = cached_manifest(
            &path,
            URL,
            1_000 + MANIFEST_FRESH_SECS - 1,
            fetch,
            &no_background,
        );
        assert_eq!(pin_of(manifest).as_deref(), Some("2.1.283"));
        assert!(calls.lock().unwrap().is_empty());
    }

    #[test]
    fn a_stale_copy_is_used_now_and_refreshed_in_the_background() {
        let dir = tempfile::tempdir().unwrap();
        let path = manifest_cache_path(dir.path(), URL);
        let (fetch, _) = recording(fetched("2.1.283"));
        cached_manifest(&path, URL, 1_000, fetch, &no_background);

        // The server moved the pin: this launch still resolves the copy's
        // version, and the background refresh stores the new one.
        let later = 1_000 + MANIFEST_FRESH_SECS + 5;
        let refreshes = std::cell::Cell::new(0);
        let (fetch, calls) = recording(fetched("2.1.290"));
        let manifest = cached_manifest(&path, URL, later, fetch, &inline(&refreshes));
        assert_eq!(pin_of(manifest).as_deref(), Some("2.1.283"));
        assert_eq!(refreshes.get(), 1);
        assert_eq!(
            *calls.lock().unwrap(),
            vec![Some("\"2.1.283\"".to_string())]
        );
        let (fetch, calls) = recording(fetched("0.0.0"));
        let manifest = cached_manifest(&path, URL, later + 1, fetch, &no_background);
        assert_eq!(pin_of(manifest).as_deref(), Some("2.1.290"));
        assert!(calls.lock().unwrap().is_empty());
    }

    #[test]
    fn a_not_modified_refresh_renews_the_copy_and_a_failed_one_keeps_it() {
        let dir = tempfile::tempdir().unwrap();
        let path = manifest_cache_path(dir.path(), URL);
        let (fetch, _) = recording(fetched("2.1.283"));
        cached_manifest(&path, URL, 1_000, fetch, &no_background);

        let stale = 1_000 + MANIFEST_FRESH_SECS;
        let refreshes = std::cell::Cell::new(0);
        let (fetch, _) = recording(ManifestFetch::Failed);
        let manifest = cached_manifest(&path, URL, stale, fetch, &inline(&refreshes));
        assert_eq!(pin_of(manifest).as_deref(), Some("2.1.283"));
        assert_eq!(read_cached_manifest(&path, URL).unwrap().fetched_at, 1_000);

        let (fetch, _) = recording(ManifestFetch::NotModified);
        cached_manifest(&path, URL, stale + 1, fetch, &inline(&refreshes));
        let copy = read_cached_manifest(&path, URL).unwrap();
        assert_eq!(copy.fetched_at, stale + 1);
        assert_eq!(pin_of(Some(copy.manifest)).as_deref(), Some("2.1.283"));
        assert_eq!(refreshes.get(), 2);
    }

    #[test]
    fn a_copy_past_its_maximum_age_is_fetched_first_and_kept_as_a_fallback() {
        let dir = tempfile::tempdir().unwrap();
        let path = manifest_cache_path(dir.path(), URL);
        let (fetch, _) = recording(fetched("2.1.283"));
        cached_manifest(&path, URL, 1_000, fetch, &no_background);

        let old = 1_000 + MANIFEST_MAX_AGE_SECS;
        let (fetch, calls) = recording(fetched("2.1.290"));
        let manifest = cached_manifest(&path, URL, old, fetch, &no_background);
        assert_eq!(pin_of(manifest).as_deref(), Some("2.1.290"));
        assert_eq!(calls.lock().unwrap().len(), 1);

        let (fetch, _) = recording(ManifestFetch::Failed);
        let manifest = cached_manifest(
            &path,
            URL,
            old + MANIFEST_MAX_AGE_SECS,
            fetch,
            &no_background,
        );
        assert_eq!(pin_of(manifest).as_deref(), Some("2.1.290"));

        // Nothing on disk and no server: the caller falls back to the constant.
        let empty = manifest_cache_path(dir.path(), "https://absent.test/cli/manifest.json");
        let (fetch, _) = recording(ManifestFetch::Failed);
        let fetch: ManifestFetcher = Arc::new(move |_, etag, timeout| fetch(URL, etag, timeout));
        assert!(cached_manifest(
            &empty,
            "https://absent.test/cli/manifest.json",
            old,
            fetch,
            &no_background
        )
        .is_none());
    }

    #[test]
    fn the_cached_pin_is_still_enforced() {
        // A copy resolves the pin with no request, and a drifted install is
        // reinstalled before launch exactly as with a live manifest.
        let dir = tempfile::tempdir().unwrap();
        let path = manifest_cache_path(dir.path(), URL);
        let (fetch, _) = recording(fetched("2.1.283"));
        cached_manifest(&path, URL, 1_000, fetch, &no_background);
        let resolved = resolve_claude_pinned_version_with(
            Some("https://api.tokamak.example.test"),
            None,
            None,
            &|_| {
                let (fetch, calls) = recording(fetched("9.9.9"));
                let manifest = cached_manifest(&path, URL, 1_001, fetch, &no_background);
                assert!(calls.lock().unwrap().is_empty());
                manifest
            },
        );
        assert_eq!(resolved.version, "2.1.283");
        assert_eq!(resolved.source, PinSource::Manifest);
        let installs: RefCell<Vec<String>> = RefCell::new(Vec::new());
        let status = ensure_claude_at_pinned_version_with(
            &EnsurePinOpts {
                pinned_version: resolved.version.clone(),
                skip: false,
            },
            &|_| Some("2.1.280 (Claude Code)".to_string()),
            &|version| {
                installs.borrow_mut().push(version.to_string());
                "claude".to_string()
            },
        );
        assert_eq!(status.action, PinAction::Reconciled);
        assert_eq!(*installs.borrow(), vec!["2.1.283"]);
    }

    #[test]
    fn conditional_fetch_reads_a_body_a_not_modified_and_a_failure() {
        use crate::testutil::{json as reply, serve};
        let server = serve(|req| {
            assert_eq!(req.path, "/cli/manifest.json");
            reply(200, r#"{"claude_code_version":"2.1.283"}"#)
        });
        let url = format!("{}/cli/manifest.json", server.url);
        match conditional_manifest_fetch(&url, None, Duration::from_secs(2)) {
            ManifestFetch::Fetched { manifest, .. } => {
                assert_eq!(manifest["claude_code_version"], "2.1.283")
            }
            other => panic!("{other:?}"),
        }
        let not_modified = serve(|_| reply(304, ""));
        assert_eq!(
            conditional_manifest_fetch(
                &format!("{}/cli/manifest.json", not_modified.url),
                Some("\"abc\""),
                Duration::from_secs(2)
            ),
            ManifestFetch::NotModified
        );
        assert_eq!(
            conditional_manifest_fetch(
                "http://127.0.0.1:1/cli/manifest.json",
                None,
                Duration::from_secs(2)
            ),
            ManifestFetch::Failed
        );
    }

    #[test]
    fn recognizes_native_install_paths() {
        assert!(is_native_claude_install_path(Some(
            "/home/user/.local/bin/claude"
        )));
        assert!(is_native_claude_install_path(Some(
            "/home/user/.claude/local/claude"
        )));
        assert!(is_native_claude_install_path(Some(
            "C:\\Users\\me\\.local\\bin\\claude.exe"
        )));
        assert!(!is_native_claude_install_path(Some(
            "/usr/local/bin/claude"
        )));
        assert!(!is_native_claude_install_path(Some(
            "/home/user/.bun/bin/claude"
        )));
        assert!(!is_native_claude_install_path(Some(
            "/usr/lib/node_modules/.bin/claude"
        )));
        assert!(!is_native_claude_install_path(None));
    }

    #[test]
    fn install_targets_the_install_that_is_actually_on_path() {
        let native: RefCell<Vec<String>> = RefCell::new(Vec::new());
        let npm: RefCell<Vec<String>> = RefCell::new(Vec::new());

        let command = install_claude_pinned_with(
            "2.1.173",
            &|_| Some("/home/user/.local/bin/claude".to_string()),
            &|v| native.borrow_mut().push(v.to_string()),
            &|v| {
                npm.borrow_mut().push(v.to_string());
                "claude".to_string()
            },
        );
        assert_eq!(*native.borrow(), vec!["2.1.173"]);
        assert!(npm.borrow().is_empty());
        assert_eq!(command, "claude");

        native.borrow_mut().clear();
        install_claude_pinned_with(
            "2.1.173",
            &|_| Some("/usr/local/bin/claude".to_string()),
            &|v| native.borrow_mut().push(v.to_string()),
            &|v| {
                npm.borrow_mut().push(v.to_string());
                "claude".to_string()
            },
        );
        assert_eq!(*npm.borrow(), vec!["2.1.173"]);
        assert!(native.borrow().is_empty());

        npm.borrow_mut().clear();
        install_claude_pinned_with(
            "2.1.173",
            &|_| None,
            &|v| native.borrow_mut().push(v.to_string()),
            &|v| {
                npm.borrow_mut().push(v.to_string());
                "claude".to_string()
            },
        );
        assert_eq!(*npm.borrow(), vec!["2.1.173"]);
        assert!(native.borrow().is_empty());
    }

    fn spy_ensure(installed: Option<&str>, skip: bool) -> (ClaudePinStatus, Vec<String>) {
        let installs: RefCell<Vec<String>> = RefCell::new(Vec::new());
        let installed = installed.map(str::to_string);
        let status = ensure_claude_at_pinned_version_with(
            &EnsurePinOpts {
                pinned_version: "2.1.153".to_string(),
                skip,
            },
            &move |_| installed.clone(),
            &|version| {
                installs.borrow_mut().push(version.to_string());
                "claude".to_string()
            },
        );
        let installs = installs.into_inner();
        (status, installs)
    }

    #[test]
    fn ensure_reconciles_installs_and_reports() {
        let (status, installs) = spy_ensure(Some("2.1.153 (Claude Code)"), false);
        assert!(installs.is_empty());
        assert_eq!(status.action, PinAction::Ok);
        assert_eq!(status.installed_version.as_deref(), Some("2.1.153"));

        let (status, installs) = spy_ensure(None, false);
        assert_eq!(installs, vec!["2.1.153"]);
        assert_eq!(status.action, PinAction::Installed);

        let (status, installs) = spy_ensure(Some("2.1.177 (Claude Code)"), false);
        assert_eq!(installs, vec!["2.1.153"]);
        assert_eq!(status.action, PinAction::Reconciled);

        let (status, installs) = spy_ensure(Some("2.1.177 (Claude Code)"), true);
        assert!(installs.is_empty());
        assert_eq!(status.action, PinAction::Skipped);
        assert_eq!(status.installed_version.as_deref(), Some("2.1.177"));

        let (status, installs) = spy_ensure(None, true);
        assert_eq!(installs, vec!["2.1.153"]);
        assert_eq!(status.action, PinAction::Installed);
    }
}
