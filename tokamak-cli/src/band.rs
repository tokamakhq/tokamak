// Deployment band — which Tokamak environment this CLI process is bound to.
//
// One binary serves three bands, and the band is the ONLY thing that differs
// between `tokamak`, `tokamak-dev` and `tokamak-stag`:
//
//   band  binary name    config dir        API                          web
//   prod  tokamak        ~/.tokamak        http://localhost:8080         http://localhost:3001
//   dev   tokamak-dev    ~/.tokamak-dev    https://api-dev.example.com   https://dev.example.com
//   stag  tokamak-stag   ~/.tokamak-stag   https://api-stag.example.com  https://stag.example.com
//
// The URLs are placeholders. The prod band defaults to the self-hosted local
// stack; dev and stag are examples to replace in this file when you operate
// such environments. Every default is overridable at run time with
// TOKAMAK_BASE_URL / `tokamak auth --api-url`.
//
// Separate config dirs are what make the bands isolated: each holds its own
// config.json (API key, endpoint, model), orchestrator state and (on Windows)
// its own bin/ for self-update, so `tokamak-stag launch claude` can never pick
// up a prod key, and `tokamak auth` never overwrites a stag login.
//
// Resolution order, first match wins:
//   1. TOKAMAK_BAND env var (`prod` | `dev` | `stag`) — scripts and tests.
//   2. The binary's own name, when it carries an explicit band suffix
//      (`tokamak-dev`, `tokamak-stag`, with or without `.exe`). A renamed copy
//      of any build behaves as its name says. A bare `tokamak` is NOT an
//      explicit choice — it defers to the compiled default.
//   3. The compiled default (`TOKAMAK_CLI_BAND` at build time, see build.rs) —
//      what CI stamps into a band-specific release binary.
//   4. prod.
//
// The prod band is the plain `tokamak` command: `~/.tokamak` and the
// `tokamak-<os>-<arch>` release binary names.

use std::sync::OnceLock;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Band {
    Prod,
    Dev,
    Stag,
}

pub const BAND_ENV_VAR: &str = "TOKAMAK_BAND";

/// Compiled-in default band; empty when the build did not set TOKAMAK_CLI_BAND.
const COMPILED_DEFAULT: &str = env!("TOKAMAK_CLI_BAND_DEFAULT");

impl Band {
    #[cfg(test)]
    pub const ALL: [Band; 3] = [Band::Prod, Band::Dev, Band::Stag];

    /// `prod` | `dev` | `stag` — the token used in TOKAMAK_BAND, build args,
    /// image tags and the the deployment repository overlay directories.
    pub fn token(self) -> &'static str {
        match self {
            Band::Prod => "prod",
            Band::Dev => "dev",
            Band::Stag => "stag",
        }
    }

    /// Parse a band token. Accepts the common spellings; empty and unknown are None.
    pub fn from_token(token: &str) -> Option<Band> {
        match token.trim().to_ascii_lowercase().as_str() {
            "prod" | "production" => Some(Band::Prod),
            "dev" | "development" => Some(Band::Dev),
            "stag" | "staging" | "stg" => Some(Band::Stag),
            _ => None,
        }
    }

    /// The command name this band answers to (`tokamak`, `tokamak-dev`, `tokamak-stag`).
    pub fn cli_name(self) -> &'static str {
        match self {
            Band::Prod => "tokamak",
            Band::Dev => "tokamak-dev",
            Band::Stag => "tokamak-stag",
        }
    }

    /// Name of the per-user config directory under $HOME.
    pub fn config_dir_name(self) -> &'static str {
        match self {
            Band::Prod => ".tokamak",
            Band::Dev => ".tokamak-dev",
            Band::Stag => ".tokamak-stag",
        }
    }

    pub fn api_url(self) -> &'static str {
        match self {
            Band::Prod => "http://localhost:8080",
            Band::Dev => "https://api-dev.example.com",
            Band::Stag => "https://api-stag.example.com",
        }
    }

    /// The web app origin: hosts the SPA and the `/cli/authorize` approval page.
    pub fn web_url(self) -> &'static str {
        match self {
            Band::Prod => "http://localhost:3001",
            Band::Dev => "https://dev.example.com",
            Band::Stag => "https://stag.example.com",
        }
    }

    /// Which band a URL belongs to, by its host. Only the dev and stag
    /// placeholder hosts name a band; the prod band is the fallback.
    pub fn for_url(url: &str) -> Option<Band> {
        let lower = url.to_ascii_lowercase();
        for band in [Band::Dev, Band::Stag] {
            let api = band.api_url().trim_start_matches("https://");
            let web = band.web_url().trim_start_matches("https://");
            if host_matches(&lower, api) || host_matches(&lower, web) {
                return Some(band);
            }
        }
        None
    }

    /// Band implied by an executable name: only an EXPLICIT suffix counts.
    ///
    /// The last path segment is taken by hand rather than via `Path::file_name`:
    /// `std::path` only treats the host OS's separator as one, so a Windows
    /// `C:\\...\\tokamak-stag.exe` argv[0] would be a single "file name" on
    /// Linux. Splitting on both separators keeps the answer the same everywhere.
    pub fn from_binary_name(name: &str) -> Option<Band> {
        let stem = name
            .rsplit(['/', '\\'])
            .next()
            .unwrap_or(name)
            .to_ascii_lowercase();
        let stem = stem.strip_suffix(".exe").unwrap_or(&stem);
        match stem {
            "tokamak-dev" => Some(Band::Dev),
            "tokamak-stag" => Some(Band::Stag),
            _ => None,
        }
    }
}

/// True when `host` appears in `url` as the whole host — at the start or right
/// after `//` (or userinfo `@`), and followed by end, `/`, `:`, `?` or `#`. A
/// host that merely contains or extends it (`api-dev.example.com` vs
/// `dev.example.com`, `dev.example.com.evil.example`) does not match.
fn host_matches(url: &str, host: &str) -> bool {
    let mut search = 0;
    while let Some(pos) = url[search..].find(host) {
        let start = search + pos;
        let end = start + host.len();
        let before_ok = start == 0 || url[..start].ends_with("//") || url[..start].ends_with('@');
        let after_ok = end == url.len() || matches!(url.as_bytes()[end], b'/' | b':' | b'?' | b'#');
        if before_ok && after_ok {
            return true;
        }
        search = end;
    }
    false
}

/// Pure resolution — see the module header for the precedence.
pub fn resolve(env_override: Option<&str>, argv0: Option<&str>, compiled: &str) -> Band {
    if let Some(band) = env_override.and_then(Band::from_token) {
        return band;
    }
    if let Some(band) = argv0.and_then(Band::from_binary_name) {
        return band;
    }
    Band::from_token(compiled).unwrap_or(Band::Prod)
}

/// The band this process runs as. Computed once; stable for the process lifetime.
pub fn current() -> Band {
    static CURRENT: OnceLock<Band> = OnceLock::new();
    *CURRENT.get_or_init(|| {
        let env_override = std::env::var(BAND_ENV_VAR).ok();
        let argv0 = std::env::args().next();
        resolve(env_override.as_deref(), argv0.as_deref(), COMPILED_DEFAULT)
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn tokens_round_trip() {
        for band in Band::ALL {
            assert_eq!(Band::from_token(band.token()), Some(band));
        }
        assert_eq!(Band::from_token("staging"), Some(Band::Stag));
        assert_eq!(Band::from_token("PROD"), Some(Band::Prod));
        assert_eq!(Band::from_token(""), None);
        assert_eq!(Band::from_token("qa"), None);
    }

    #[test]
    fn prod_is_the_plain_local_stack_command() {
        assert_eq!(Band::Prod.cli_name(), "tokamak");
        assert_eq!(Band::Prod.config_dir_name(), ".tokamak");
        assert_eq!(Band::Prod.api_url(), "http://localhost:8080");
        assert_eq!(Band::Prod.web_url(), "http://localhost:3001");
    }

    #[test]
    fn binary_name_only_counts_when_suffixed() {
        assert_eq!(Band::from_binary_name("tokamak"), None);
        assert_eq!(Band::from_binary_name("/usr/local/bin/tokamak"), None);
        assert_eq!(Band::from_binary_name("tokamak-dev"), Some(Band::Dev));
        assert_eq!(
            Band::from_binary_name("C:\\Users\\me\\.tokamak-stag\\bin\\tokamak-stag.exe"),
            Some(Band::Stag)
        );
        assert_eq!(
            Band::from_binary_name("~/.local/bin/Tokamak-Stag"),
            Some(Band::Stag)
        );
        assert_eq!(Band::from_binary_name("tokamak-stag-linux-x64"), None);
        assert_eq!(Band::from_binary_name("cargo"), None);
    }

    #[test]
    fn resolution_precedence() {
        // env beats everything
        assert_eq!(
            resolve(Some("stag"), Some("tokamak-dev"), "prod"),
            Band::Stag
        );
        // an unknown env value is ignored, not an error
        assert_eq!(resolve(Some("qa"), Some("tokamak-dev"), ""), Band::Dev);
        // explicit binary suffix beats the compiled default
        assert_eq!(resolve(None, Some("tokamak-dev"), "stag"), Band::Dev);
        // bare `tokamak` defers to the compiled default
        assert_eq!(resolve(None, Some("tokamak"), "stag"), Band::Stag);
        assert_eq!(resolve(None, Some("tokamak.exe"), ""), Band::Prod);
        // nothing set at all: prod
        assert_eq!(resolve(None, None, ""), Band::Prod);
    }

    #[test]
    fn urls_map_back_to_their_band() {
        // The prod band has no placeholder host: it is the fallback.
        assert_eq!(Band::for_url("https://gateway.example.com"), None);
        assert_eq!(
            Band::for_url("https://api-dev.example.com/v1"),
            Some(Band::Dev)
        );
        assert_eq!(Band::for_url("https://dev.example.com"), Some(Band::Dev));
        assert_eq!(
            Band::for_url("https://api-stag.example.com:443/"),
            Some(Band::Stag)
        );
        assert_eq!(Band::for_url("https://stag.example.com"), Some(Band::Stag));
        assert_eq!(Band::for_url("https://dev.example.com.evil.example"), None);
        assert_eq!(Band::for_url("https://notapi-dev.example.com"), None);
        assert_eq!(Band::for_url("http://localhost:8080"), None);
    }
}
