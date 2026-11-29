//! Launch identity shared by every agent launcher.
//!
//! One `tokamak launch` process mints ONE launch id and puts it on both sides
//! of the wire: as a header on every OTLP export (`X-Tokamak-Launch-Id`) and
//! as a header on every inference request the agent makes through Tokamak
//! (same name), plus the `tokamak.launch.id` resource attribute for agents
//! whose SDK copies `OTEL_RESOURCE_ATTRIBUTES` onto every record (Claude Code,
//! Codex CLI, Copilot, OMP, OpenCode). The server stamps it on `token_usage` and on
//! telemetry events, so Insights can join a client session to the metered
//! requests it produced without guessing from time windows. The id is random,
//! never derived from the user, the key or the machine, and identifies nothing
//! but this process.
//!
//! File-configured agents need the id in a configuration file. Where the
//! agent resolves header values from its environment (OMP), the file holds a
//! stable reference, [`LAUNCH_ENV`], and the launcher passes the id to the
//! child, so relaunching leaves the file byte-identical and a native start
//! between launches sends no launch id rather than the previous launch's.
//! Agents with no such indirection (Codex App, Cowork, Droid, Pi) carry the
//! literal id, which changes on every `tokamak launch`, so their files are
//! still rewritten each time and a native start in between reuses the last
//! id. DeepSeek Harness writes into a fresh temporary directory per launch.
//!
//! The same builders carry the caller's labels: `--tag` / `TOKAMAK_TAG` /
//! `default_tags` become `X-Tokamak-Tag: a,b` on every inference and OTLP
//! header set and `tokamak.tags=a;b` on the resource attributes, and
//! `--no-capture` / `--capture=metadata` / `TOKAMAK_CAPTURE` become
//! `X-Tokamak-Capture`. Both are resolved once per process, like the launch
//! id, and both header names are Tokamak-owned: a stale value in a file the
//! launcher wrote before is replaced, never duplicated.
use std::sync::OnceLock;

use indexmap::IndexMap;

use crate::config::TokamakConfig;

/// The header both the OTLP exporter and the inference client carry.
pub const LAUNCH_HEADER: &str = "X-Tokamak-Launch-Id";
/// The child environment variable a stable header reference names.
///
/// The leading underscore is deliberate. OMP sends a header value that names
/// no set variable as a literal, so a native start (no launcher, no variable)
/// sends this name itself. The server admits a launch id only when it starts
/// with a letter or digit, so it drops this one instead of filing every native
/// start under one shared bogus launch.
pub const LAUNCH_ENV: &str = "_TOKAMAK_LAUNCH_ID";
/// The OTel resource attribute for SDKs that honour OTEL_RESOURCE_ATTRIBUTES.
pub const LAUNCH_RESOURCE_ATTRIBUTE: &str = "tokamak.launch.id";
/// The preflight line every launcher prints when the organization opted into
/// prompt summaries and this launch will export prompt text.
pub const PROMPT_CAPTURE_NOTICE: &str = "  Insights:  prompt summaries on for your organization — prompt text is sent to Tokamak, summarised, then discarded";

/// The caller's labels, comma separated (docs/reference/tags.md server side).
pub const TAG_HEADER: &str = "X-Tokamak-Tag";
/// The member's capture opt-out for this launch: `off` or `metadata`.
pub const CAPTURE_HEADER: &str = "X-Tokamak-Capture";
/// The resource attribute the tags ride on for OTLP-only clients, `;` joined.
pub const TAGS_RESOURCE_ATTRIBUTE: &str = "tokamak.tags";
/// The server keeps at most this many tags per request; the CLI never sends more.
pub const MAX_TAGS: usize = 16;
const MAX_TAG_LEN: usize = 64;

static LAUNCH_ID: OnceLock<String> = OnceLock::new();
static ATTRIBUTION: OnceLock<Attribution> = OnceLock::new();

/// The process-wide launch id: 32 lowercase hex characters (a version-4 UUID
/// without dashes), minted once from the OS random source.
pub fn launch_id() -> &'static str {
    LAUNCH_ID.get_or_init(|| {
        let mut bytes: [u8; 16] = rand::random();
        bytes[6] = (bytes[6] & 0x0f) | 0x40;
        bytes[8] = (bytes[8] & 0x3f) | 0x80;
        bytes.iter().map(|b| format!("{b:02x}")).collect()
    })
}

// ─── Tags and capture opt-out ─────────────────────────────────────────────

/// The member's capture choice for one launch. Absent means the
/// organization's own setting applies unchanged.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CaptureMode {
    /// Record nothing for this launch (honoured when the org allows opt-out).
    Off,
    /// Keep the metadata row, drop request and response content.
    Metadata,
}

impl CaptureMode {
    pub fn parse(value: &str) -> Option<CaptureMode> {
        match value.trim().to_ascii_lowercase().as_str() {
            "off" => Some(CaptureMode::Off),
            "metadata" => Some(CaptureMode::Metadata),
            _ => None,
        }
    }

    pub fn as_str(self) -> &'static str {
        match self {
            CaptureMode::Off => "off",
            CaptureMode::Metadata => "metadata",
        }
    }
}

/// What one launch labels its traffic with. Resolved once per process.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct Attribution {
    /// Normalised: lower-case, shape-checked, de-duplicated, sorted, ≤ 16.
    pub tags: Vec<String>,
    pub capture: Option<CaptureMode>,
}

impl Attribution {
    /// `a, b` for humans (preflight, the capture notice).
    pub fn tags_label(&self) -> String {
        self.tags.join(", ")
    }
}

/// One tag the way the server's `NormalizeTag` sees it: trimmed, lower-cased,
/// `^[a-z0-9][a-z0-9._:/@-]{0,63}$`.
fn normalize_tag(raw: &str) -> Option<String> {
    let tag = raw.trim().to_lowercase();
    let mut chars = tag.chars();
    let first_ok = chars
        .next()
        .is_some_and(|c| c.is_ascii_lowercase() || c.is_ascii_digit());
    let rest_ok = chars.all(|c| {
        c.is_ascii_lowercase()
            || c.is_ascii_digit()
            || matches!(c, '.' | '_' | ':' | '/' | '@' | '-')
    });
    (first_ok && rest_ok && tag.len() <= MAX_TAG_LEN).then_some(tag)
}

/// The server's `NormalizeTags`, client side: every value is split on commas,
/// each part normalised, duplicates removed, the result sorted and cut at
/// [`MAX_TAGS`]. Returns the kept tags and the raw parts that were dropped, so
/// the caller can say which labels will never land. Empty parts are nothing,
/// not a drop.
pub fn normalize_tags<S: AsRef<str>>(values: &[S]) -> (Vec<String>, Vec<String>) {
    let mut kept = std::collections::BTreeSet::new();
    let mut dropped = Vec::new();
    for value in values {
        for part in value.as_ref().split(',') {
            if part.trim().is_empty() {
                continue;
            }
            match normalize_tag(part) {
                Some(tag) => {
                    kept.insert(tag);
                }
                None => dropped.push(part.trim().to_string()),
            }
        }
    }
    let mut tags: Vec<String> = kept.into_iter().collect();
    if tags.len() > MAX_TAGS {
        dropped.extend(tags.split_off(MAX_TAGS));
    }
    (tags, dropped)
}

/// Precedence, first present wins: `--tag` flags → `TOKAMAK_TAG` →
/// `default_tags` from the config file; `--no-capture`/`--capture` →
/// `TOKAMAK_CAPTURE`. Pure so it can be tested without the process
/// environment; returns the warnings the caller prints.
pub fn resolve_attribution(
    flag_tags: &[String],
    flag_capture: Option<CaptureMode>,
    env_tags: Option<&str>,
    env_capture: Option<&str>,
    config_tags: &[String],
) -> (Attribution, Vec<String>) {
    let mut warnings = Vec::new();
    let (source, raw): (&str, Vec<String>) = if !flag_tags.is_empty() {
        ("--tag", flag_tags.to_vec())
    } else if let Some(env) = env_tags.filter(|v| !v.trim().is_empty()) {
        ("TOKAMAK_TAG", vec![env.to_string()])
    } else {
        ("default_tags", config_tags.to_vec())
    };
    let (tags, dropped) = normalize_tags(&raw);
    if !dropped.is_empty() {
        warnings.push(format!(
            "Dropped {} {source} value(s) the server would ignore: {} (tags are lower-case [a-z0-9._:/@-], at most 64 characters, at most {MAX_TAGS})",
            dropped.len(),
            dropped.join(", ")
        ));
    }
    let capture = flag_capture.or_else(|| {
        let env = env_capture.map(str::trim).filter(|v| !v.is_empty())?;
        let mode = CaptureMode::parse(env);
        if mode.is_none() {
            warnings.push(format!(
                "Ignoring TOKAMAK_CAPTURE={env}: expected off or metadata"
            ));
        }
        mode
    });
    (Attribution { tags, capture }, warnings)
}

/// Resolve this process's attribution from the launch flags, the environment
/// and the config file, print any warning to stderr, and freeze it. Called
/// once by `tokamak launch` before any header is built; later calls return
/// the first answer. `config` is the launch's env-aware config
/// (`load_tokamak_config`), read once by the caller; None when it is missing
/// or unreadable, which contributes no tags.
pub fn init_attribution(
    flag_tags: &[String],
    flag_capture: Option<CaptureMode>,
    config: Option<&crate::config::TokamakConfig>,
) -> Attribution {
    ATTRIBUTION
        .get_or_init(|| {
            let config_tags = config.map(|c| c.default_tags.as_slice()).unwrap_or(&[]);
            resolve_from_process(flag_tags, flag_capture, config_tags)
        })
        .clone()
}

fn resolve_from_process(
    flag_tags: &[String],
    flag_capture: Option<CaptureMode>,
    config_tags: &[String],
) -> Attribution {
    // The env-aware loader skips the file under the TOKAMAK_API_KEY +
    // TOKAMAK_BASE_URL bypass; TOKAMAK_TAG is read directly so it applies
    // either way.
    let (attribution, warnings) = resolve_attribution(
        flag_tags,
        flag_capture,
        std::env::var("TOKAMAK_TAG").ok().as_deref(),
        std::env::var("TOKAMAK_CAPTURE").ok().as_deref(),
        config_tags,
    );
    for warning in warnings {
        eprintln!("{} {warning}", crate::ui::style::yellow("\u{26A0}"));
    }
    attribution
}

#[cfg(test)]
thread_local! {
    static TEST_ATTRIBUTION: std::cell::RefCell<Attribution> =
        std::cell::RefCell::new(Attribution::default());
}

/// Set this test thread's attribution; every builder on the thread reads it.
/// Tests run one per thread, so a tagged test cannot leak into another.
#[cfg(test)]
pub fn set_test_attribution(attribution: Attribution) {
    TEST_ATTRIBUTION.with(|cell| *cell.borrow_mut() = attribution);
}

/// This process's attribution. Commands other than `launch` (shell exports,
/// orchestration) never call [`init_attribution`], so the first read resolves
/// from the environment and config file with no flags. Tests read a
/// per-thread value instead, empty unless the test set one.
pub fn attribution() -> Attribution {
    #[cfg(test)]
    {
        TEST_ATTRIBUTION.with(|cell| cell.borrow().clone())
    }
    #[cfg(not(test))]
    {
        ATTRIBUTION
            .get_or_init(|| {
                let config_tags = crate::config::load_tokamak_config()
                    .map(|config| config.default_tags)
                    .unwrap_or_default();
                resolve_from_process(&[], None, &config_tags)
            })
            .clone()
    }
}

/// The Tokamak-owned label headers this launch sends, in order: the tag list
/// (only with at least one tag) and the capture choice (only when made).
pub fn attribution_headers() -> Vec<(&'static str, String)> {
    let current = attribution();
    let mut headers = Vec::new();
    if !current.tags.is_empty() {
        headers.push((TAG_HEADER, current.tags.join(",")));
    }
    if let Some(mode) = current.capture {
        headers.push((CAPTURE_HEADER, mode.as_str().to_string()));
    }
    headers
}

/// The one-line stderr notice a launch prints when the organization records
/// requests and responses (`data_capture`), so capture is never silent. None
/// when the organization does not capture.
pub fn capture_notice(data_capture: bool, attribution: &Attribution) -> Option<String> {
    if !data_capture {
        return None;
    }
    const RECORDS: &str = "● This organization records requests and responses sent through Tokamak";
    let tags = if attribution.tags.is_empty() {
        String::new()
    } else {
        format!(". Tags: {}", attribution.tags_label())
    };
    Some(match attribution.capture {
        Some(CaptureMode::Off) => "● Capture: off for this launch (--no-capture)".to_string(),
        Some(CaptureMode::Metadata) => {
            format!("{RECORDS}{tags} · Capture: metadata only for this launch (--capture=metadata)")
        }
        None => format!("{RECORDS}{tags} · opt out with --no-capture"),
    })
}

/// Header names Tokamak owns on every header set it writes. The two label
/// headers are owned even when this launch sends neither, so a value a
/// previous launch wrote into a client file cannot outlive it.
fn is_owned_header(name: &str) -> bool {
    ["X-Client-Name", LAUNCH_HEADER, TAG_HEADER, CAPTURE_HEADER]
        .iter()
        .any(|owned| name.trim().eq_ignore_ascii_case(owned))
}

/// `x-api-key=<key>,X-Client-Name=<client>,X-Tokamak-Launch-Id=<id>` — the
/// comma-separated OTLP header list every exporter env block carries, plus
/// `X-Tokamak-Tag` / `X-Tokamak-Capture` when set. The tag list's own commas
/// are percent-encoded: OTEL_EXPORTER_OTLP_HEADERS values are URL-decoded by
/// the SDKs, and a raw comma would split the list.
pub fn otlp_headers(api_key: &str, client: &str) -> String {
    let mut out = format!(
        "{},{LAUNCH_HEADER}={}",
        crate::claude::runtime::build_client_otlp_headers(api_key, client),
        launch_id()
    );
    for (name, value) in attribution_headers() {
        out.push_str(&format!(",{name}={}", value.replace(',', "%2C")));
    }
    out
}

/// `tokamak.launch.id=<id>` (and `tokamak.tags=a;b` when tagged), merged after
/// any OTEL_RESOURCE_ATTRIBUTES the operator already exported so their own
/// keys survive. Ours are appended last; a duplicate key is ours to win.
pub fn resource_attributes(existing: Option<&str>) -> String {
    let mut ours = format!("{LAUNCH_RESOURCE_ATTRIBUTE}={}", launch_id());
    let tags = attribution().tags;
    if !tags.is_empty() {
        ours.push_str(&format!(",{TAGS_RESOURCE_ATTRIBUTE}={}", tags.join(";")));
    }
    let owned = |pair: &str| {
        pair.starts_with(&format!("{LAUNCH_RESOURCE_ATTRIBUTE}="))
            || pair.starts_with(&format!("{TAGS_RESOURCE_ATTRIBUTE}="))
    };
    match existing.map(str::trim).filter(|s| !s.is_empty()) {
        Some(prior) => {
            let kept: Vec<&str> = prior
                .split(',')
                .map(str::trim)
                .filter(|pair| !pair.is_empty() && !owned(pair))
                .collect();
            if kept.is_empty() {
                ours
            } else {
                format!("{},{ours}", kept.join(","))
            }
        }
        None => ours,
    }
}

/// The operator's OTEL_RESOURCE_ATTRIBUTES from this process, with ours added.
pub fn resource_attributes_from_env() -> String {
    resource_attributes(std::env::var("OTEL_RESOURCE_ATTRIBUTES").ok().as_deref())
}

/// The `Name: Value` lines Claude Code reads from ANTHROPIC_CUSTOM_HEADERS,
/// newline separated. Any lines the caller passes as `existing` are kept unless
/// they name a header Tokamak owns (client, launch id, tag, capture).
pub fn anthropic_custom_headers(client: &str, existing: Option<&str>) -> String {
    let mut lines: Vec<String> = existing
        .unwrap_or("")
        .lines()
        .map(str::trim)
        .filter(|line| !line.is_empty() && !is_owned_header(line.split(':').next().unwrap_or("")))
        .map(String::from)
        .collect();
    lines.push(format!("X-Client-Name: {client}"));
    lines.push(format!("{LAUNCH_HEADER}: {}", launch_id()));
    for (name, value) in attribution_headers() {
        lines.push(format!("{name}: {value}"));
    }
    lines.join("\n")
}

/// Adds this launch's tag / capture lines to a `Name: Value` header block the
/// user authored (an orchestrator profile's ANTHROPIC_CUSTOM_HEADERS). A line
/// naming the same header is replaced only when this process has a value for
/// it, so a profile's own tag survives a run started without `--tag` /
/// `TOKAMAK_TAG` / `default_tags`.
pub fn merge_attribution_lines(existing: &str) -> String {
    let ours = attribution_headers();
    let mut lines: Vec<String> = existing
        .lines()
        .map(str::trim)
        .filter(|line| {
            let name = line.split(':').next().unwrap_or("").trim();
            !line.is_empty()
                && !ours
                    .iter()
                    .any(|(owned, _)| name.eq_ignore_ascii_case(owned))
        })
        .map(String::from)
        .collect();
    for (name, value) in ours {
        lines.push(format!("{name}: {value}"));
    }
    lines.join("\n")
}

/// Sets the Tokamak-owned headers on a JSON header map (provider
/// configuration files), replacing any case-variant of them and keeping the
/// operator's other headers.
pub fn set_json_headers(headers: &mut serde_json::Map<String, serde_json::Value>, client: &str) {
    headers.retain(|key, _| !is_owned_header(key));
    headers.insert("X-Client-Name".into(), serde_json::json!(client));
    headers.insert(LAUNCH_HEADER.into(), serde_json::json!(launch_id()));
    for (name, value) in attribution_headers() {
        headers.insert(name.into(), serde_json::json!(value));
    }
}

/// Like [`set_json_headers`], for an agent that resolves a header value naming
/// an environment variable: the launch header holds [`LAUNCH_ENV`], which
/// never changes, and the caller puts the id itself in the child's
/// environment (see [`launch_env`]). The file then stays the same across
/// launches.
pub fn set_json_header_refs(
    headers: &mut serde_json::Map<String, serde_json::Value>,
    client: &str,
) {
    set_json_headers(headers, client);
    headers.insert(LAUNCH_HEADER.into(), serde_json::json!(LAUNCH_ENV));
}

/// The child environment entry a [`set_json_header_refs`] file resolves.
pub fn launch_env() -> (String, String) {
    (LAUNCH_ENV.to_string(), launch_id().to_string())
}

/// Which OTLP signals an agent's SDK should export. Every launcher declares
/// the set its client actually emits, so the SDK never opens an exporter for
/// a signal Insights cannot fold.
#[derive(Clone, Copy)]
pub struct Signals {
    pub logs: bool,
    pub metrics: bool,
    pub traces: bool,
}

/// The generic OTEL_* exporter block for clients whose SDK reads the standard
/// environment (OMP, OpenCode). Empty without a telemetry identity: an
/// exporter with nowhere to deliver is worse than none.
///
/// OTEL_EXPORTER_OTLP_ENDPOINT is the *base* URL; the SDK appends
/// `/v1/logs`, `/v1/metrics` or `/v1/traces` itself, so the base ends at the
/// user segment exactly like the Claude Code block does.
pub fn exporter_env(
    config: &TokamakConfig,
    client: &str,
    protocol: &str,
    signals: Signals,
) -> IndexMap<String, String> {
    let Some(user_id) = config.user_id.as_deref().filter(|id| !id.trim().is_empty()) else {
        return IndexMap::new();
    };
    let exporter = |on: bool| if on { "otlp" } else { "none" }.to_string();
    let mut env = IndexMap::from([
        (
            "OTEL_EXPORTER_OTLP_ENDPOINT".to_string(),
            format!(
                "{}/v1/telemetry/users/{}",
                super::agents::normalize_api_endpoint(&config.api_endpoint),
                crate::claude::runtime::encode_uri_component(user_id)
            ),
        ),
        (
            "OTEL_EXPORTER_OTLP_HEADERS".to_string(),
            otlp_headers(&config.api_key, client),
        ),
        (
            "OTEL_EXPORTER_OTLP_PROTOCOL".to_string(),
            protocol.to_string(),
        ),
        ("OTEL_LOGS_EXPORTER".to_string(), exporter(signals.logs)),
        (
            "OTEL_METRICS_EXPORTER".to_string(),
            exporter(signals.metrics),
        ),
        ("OTEL_TRACES_EXPORTER".to_string(), exporter(signals.traces)),
        (
            "OTEL_RESOURCE_ATTRIBUTES".to_string(),
            resource_attributes_from_env(),
        ),
    ]);
    if signals.metrics {
        // Standard SDKs default to cumulative sums, which re-state a running
        // total on every flush; the server folds delta points only.
        env.insert(
            "OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE".to_string(),
            "delta".to_string(),
        );
    }
    env
}

/// The OTEL_* keys a launcher owns for generic-SDK clients: everything the
/// Claude block manages plus the traces exporter switch. Cleared when a launch
/// exports nothing, so a stale shell endpoint cannot receive the client's
/// telemetry.
pub fn exporter_env_keys() -> Vec<String> {
    let mut keys: Vec<String> = crate::claude::runtime::CLAUDE_OTEL_ENV_KEYS
        .iter()
        .map(|k| k.to_string())
        .collect();
    keys.push("OTEL_TRACES_EXPORTER".to_string());
    keys
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn launch_id_is_stable_for_the_process_and_uuid_v4_shaped() {
        let a = launch_id();
        let b = launch_id();
        assert_eq!(a, b);
        assert_eq!(a.len(), 32);
        assert!(a.chars().all(|c| c.is_ascii_hexdigit()));
        assert_eq!(&a[12..13], "4");
        assert!(matches!(&a[16..17], "8" | "9" | "a" | "b"));
    }

    #[test]
    fn otlp_headers_carry_key_client_and_launch() {
        let h = otlp_headers("k", "codex-cli");
        assert_eq!(
            h,
            format!(
                "x-api-key=k,X-Client-Name=codex-cli,{LAUNCH_HEADER}={}",
                launch_id()
            )
        );
    }

    #[test]
    fn resource_attributes_keep_operator_pairs_and_dedupe_ours() {
        assert_eq!(
            resource_attributes(None),
            format!("{LAUNCH_RESOURCE_ATTRIBUTE}={}", launch_id())
        );
        let merged = resource_attributes(Some(" team.id=platform , tokamak.launch.id=stale,"));
        assert_eq!(
            merged,
            format!(
                "team.id=platform,{LAUNCH_RESOURCE_ATTRIBUTE}={}",
                launch_id()
            )
        );
    }

    #[test]
    fn anthropic_custom_headers_replace_owned_lines_only() {
        let out = anthropic_custom_headers(
            "claude-code",
            Some("X-Team: keep\nx-client-name: stale\nX-Tokamak-Launch-Id: old"),
        );
        assert_eq!(
            out,
            format!(
                "X-Team: keep\nX-Client-Name: claude-code\n{LAUNCH_HEADER}: {}",
                launch_id()
            )
        );
        assert_eq!(
            anthropic_custom_headers("claude-code", None),
            format!(
                "X-Client-Name: claude-code\n{LAUNCH_HEADER}: {}",
                launch_id()
            )
        );
    }

    #[test]
    fn json_headers_replace_case_variants() {
        let mut map = serde_json::Map::new();
        map.insert("x-client-name".into(), serde_json::json!("stale"));
        map.insert("x-tokamak-launch-id".into(), serde_json::json!("stale"));
        map.insert("X-Team".into(), serde_json::json!("keep"));
        set_json_headers(&mut map, "oh-my-pi");
        assert_eq!(map.len(), 3);
        assert_eq!(map["X-Team"], "keep");
        assert_eq!(map["X-Client-Name"], "oh-my-pi");
        assert_eq!(map[LAUNCH_HEADER], launch_id());
    }

    #[test]
    fn header_refs_keep_the_file_stable_and_the_name_unadmittable() {
        let mut map = serde_json::Map::new();
        map.insert("x-tokamak-launch-id".into(), serde_json::json!("stale"));
        map.insert("X-Team".into(), serde_json::json!("keep"));
        set_json_header_refs(&mut map, "oh-my-pi");
        assert_eq!(map.len(), 3);
        assert_eq!(map["X-Team"], "keep");
        assert_eq!(map["X-Client-Name"], "oh-my-pi");
        assert_eq!(map[LAUNCH_HEADER], LAUNCH_ENV);
        assert_eq!(
            launch_env(),
            (LAUNCH_ENV.to_string(), launch_id().to_string())
        );
        // The server admits a launch id only when it starts with a letter or
        // digit (usagemeta.labelShape), so the bare name a native start sends
        // is dropped rather than recorded.
        assert!(!LAUNCH_ENV.starts_with(|c: char| c.is_ascii_alphanumeric()));
    }

    #[test]
    fn exporter_env_follows_identity_and_declared_signals() {
        let config = TokamakConfig {
            api_endpoint: "https://api.example.test/".into(),
            api_key: "fixture-key".into(),
            user_id: Some("user/42".into()),
            ..Default::default()
        };
        let env = exporter_env(
            &config,
            "oh-my-pi",
            "http/protobuf",
            Signals {
                logs: true,
                metrics: false,
                traces: false,
            },
        );
        assert_eq!(
            env["OTEL_EXPORTER_OTLP_ENDPOINT"],
            "https://api.example.test/v1/telemetry/users/user%2F42"
        );
        assert_eq!(env["OTEL_EXPORTER_OTLP_PROTOCOL"], "http/protobuf");
        assert_eq!(env["OTEL_LOGS_EXPORTER"], "otlp");
        assert_eq!(env["OTEL_METRICS_EXPORTER"], "none");
        assert_eq!(env["OTEL_TRACES_EXPORTER"], "none");
        assert!(!env.contains_key("OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE"));
        assert_eq!(
            env["OTEL_EXPORTER_OTLP_HEADERS"],
            otlp_headers("fixture-key", "oh-my-pi")
        );
        assert!(env["OTEL_RESOURCE_ATTRIBUTES"]
            .ends_with(&format!("{LAUNCH_RESOURCE_ATTRIBUTE}={}", launch_id())));
        for key in env.keys() {
            assert!(exporter_env_keys().contains(key), "{key} is not owned");
        }
        let with_metrics = exporter_env(
            &config,
            "generic",
            "http/protobuf",
            Signals {
                logs: false,
                metrics: true,
                traces: false,
            },
        );
        assert_eq!(
            with_metrics["OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE"],
            "delta"
        );
        assert!(exporter_env_keys()
            .contains(&"OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE".to_string()));
        assert!(exporter_env(
            &TokamakConfig {
                user_id: None,
                ..config
            },
            "oh-my-pi",
            "http/protobuf",
            Signals {
                logs: true,
                metrics: true,
                traces: true,
            },
        )
        .is_empty());
    }

    fn strings(list: &[&str]) -> Vec<String> {
        list.iter().map(|s| s.to_string()).collect()
    }

    #[test]
    fn tags_normalise_like_the_server() {
        let (tags, dropped) = normalize_tags(&[
            " Exp-42 , team:Robotics",
            "exp-42",
            ",,",
            "-leading,has space,ünïcode,ok/path@v1.2_x",
        ]);
        assert_eq!(
            tags,
            strings(&["exp-42", "ok/path@v1.2_x", "team:robotics"])
        );
        assert_eq!(dropped, strings(&["-leading", "has space", "ünïcode"]));
        let long = "a".repeat(65);
        let (tags, dropped) = normalize_tags(&[long.as_str(), &"b".repeat(64)]);
        assert_eq!(tags, vec!["b".repeat(64)]);
        assert_eq!(dropped, vec![long]);
    }

    #[test]
    fn at_most_sixteen_tags_survive_and_the_rest_are_reported() {
        let many: Vec<String> = (0..20).map(|i| format!("t{i:02}")).collect();
        let (tags, dropped) = normalize_tags(&many);
        assert_eq!(tags.len(), MAX_TAGS);
        assert_eq!(tags[0], "t00");
        assert_eq!(dropped, strings(&["t16", "t17", "t18", "t19"]));
    }

    #[test]
    fn flag_beats_env_beats_config_and_warnings_name_the_source() {
        let config = strings(&["from-config"]);
        let (a, w) = resolve_attribution(&strings(&["b,a"]), None, Some("env"), None, &config);
        assert_eq!(a.tags, strings(&["a", "b"]));
        assert!(w.is_empty());
        let (a, _) = resolve_attribution(&[], None, Some("env-1, env-2"), None, &config);
        assert_eq!(a.tags, strings(&["env-1", "env-2"]));
        let (a, _) = resolve_attribution(&[], None, Some("  "), None, &config);
        assert_eq!(a.tags, strings(&["from-config"]));
        let (a, _) = resolve_attribution(&[], None, None, None, &[]);
        assert!(a.tags.is_empty());
        let (a, w) = resolve_attribution(&[], None, Some("ok,Bad Tag"), None, &[]);
        assert_eq!(a.tags, strings(&["ok"]));
        assert_eq!(w.len(), 1);
        assert!(w[0].contains("TOKAMAK_TAG") && w[0].contains("Bad Tag"));
    }

    #[test]
    fn capture_flag_beats_env_and_a_bad_env_value_is_ignored_with_a_warning() {
        let (a, _) = resolve_attribution(&[], Some(CaptureMode::Off), None, Some("metadata"), &[]);
        assert_eq!(a.capture, Some(CaptureMode::Off));
        let (a, _) = resolve_attribution(&[], None, None, Some(" Metadata "), &[]);
        assert_eq!(a.capture, Some(CaptureMode::Metadata));
        let (a, w) = resolve_attribution(&[], None, None, Some("full"), &[]);
        assert_eq!(a.capture, None);
        assert!(w[0].contains("TOKAMAK_CAPTURE=full"));
    }

    #[test]
    fn tags_and_capture_ride_on_every_shared_builder() {
        set_test_attribution(Attribution {
            tags: strings(&["exp-42", "team:ml"]),
            capture: Some(CaptureMode::Off),
        });
        assert_eq!(
            otlp_headers("k", "codex-cli"),
            format!(
                "x-api-key=k,X-Client-Name=codex-cli,{LAUNCH_HEADER}={},X-Tokamak-Tag=exp-42%2Cteam:ml,X-Tokamak-Capture=off",
                launch_id()
            )
        );
        assert_eq!(
            resource_attributes(Some("team.id=x,tokamak.tags=stale")),
            format!(
                "team.id=x,{LAUNCH_RESOURCE_ATTRIBUTE}={},tokamak.tags=exp-42;team:ml",
                launch_id()
            )
        );
        assert!(
            anthropic_custom_headers("claude-code", Some("x-tokamak-tag: stale"))
                .ends_with("\nX-Tokamak-Tag: exp-42,team:ml\nX-Tokamak-Capture: off")
        );
        let mut map = serde_json::Map::new();
        map.insert("x-tokamak-tag".into(), serde_json::json!("stale"));
        set_json_headers(&mut map, "droid");
        assert_eq!(map.len(), 4);
        assert_eq!(map[TAG_HEADER], "exp-42,team:ml");
        assert_eq!(map[CAPTURE_HEADER], "off");
        assert_eq!(
            merge_attribution_lines("X-Tokamak-Run-Id: r\nX-Tokamak-Tag: profile"),
            "X-Tokamak-Run-Id: r\nX-Tokamak-Tag: exp-42,team:ml\nX-Tokamak-Capture: off"
        );
    }

    #[test]
    fn a_profile_keeps_its_own_tag_when_the_run_has_none() {
        set_test_attribution(Attribution::default());
        assert_eq!(
            merge_attribution_lines("X-Tokamak-Run-Id: r\nX-Tokamak-Tag: profile"),
            "X-Tokamak-Run-Id: r\nX-Tokamak-Tag: profile"
        );
        assert!(attribution_headers().is_empty());
    }

    #[test]
    fn the_capture_notice_is_printed_only_when_the_org_captures() {
        let tagged = Attribution {
            tags: strings(&["a", "b"]),
            capture: None,
        };
        assert_eq!(capture_notice(false, &tagged), None);
        assert_eq!(
            capture_notice(true, &tagged).unwrap(),
            "● This organization records requests and responses sent through Tokamak. Tags: a, b · opt out with --no-capture"
        );
        assert_eq!(
            capture_notice(true, &Attribution::default()).unwrap(),
            "● This organization records requests and responses sent through Tokamak · opt out with --no-capture"
        );
        assert_eq!(
            capture_notice(
                true,
                &Attribution {
                    capture: Some(CaptureMode::Off),
                    ..tagged.clone()
                }
            )
            .unwrap(),
            "● Capture: off for this launch (--no-capture)"
        );
        assert!(capture_notice(
            true,
            &Attribution {
                capture: Some(CaptureMode::Metadata),
                ..tagged
            }
        )
        .unwrap()
        .ends_with("Capture: metadata only for this launch (--capture=metadata)"));
    }
}
