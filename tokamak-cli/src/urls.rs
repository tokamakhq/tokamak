// Port of lib/url-resolver.ts, band-aware: the known tokamak.sh hosts map to
// their band, and the fallback for an absent or unknown base is the band this
// binary runs as (see band.rs).

use crate::band::Band;

pub struct ResolvedUrls {
    pub api_url: String,
    pub web_url: String,
}

pub fn resolve_urls(base_url: Option<&str>) -> ResolvedUrls {
    resolve_urls_for_band(base_url, crate::band::current())
}

/// `default_band` is what an absent/empty base and an unrecognised host resolve
/// to — the running binary's band in production code, injected in tests.
pub fn resolve_urls_for_band(base_url: Option<&str>, default_band: Band) -> ResolvedUrls {
    let base = match base_url {
        Some(value) if !value.is_empty() => value,
        _ => default_band.web_url(),
    };
    let trimmed = base.trim();

    // Any loopback base is a local stack. An explicit 8xxx port is honoured as
    // the API port; anything else maps to the gateway's default 8080.
    if is_loopback(trimmed) {
        let port = extract_port(trimmed);
        let api_url = match port {
            Some(p) if p.len() == 4 && p.starts_with('8') => format!("http://localhost:{p}"),
            _ => "http://localhost:8080".to_string(),
        };
        return ResolvedUrls {
            api_url,
            web_url: "http://localhost:3001".to_string(),
        };
    }

    // A known tokamak.sh host names its band outright; anything else (a custom
    // gateway, a typo) falls back to the band this binary runs as.
    let band = Band::for_url(trimmed).unwrap_or(default_band);
    ResolvedUrls {
        api_url: band.api_url().to_string(),
        web_url: band.web_url().to_string(),
    }
}

// Mirrors /^(https?:\/\/)?(localhost|127\.0\.0\.1)(:\d+)?(\/|$)/i
fn is_loopback(base: &str) -> bool {
    let lower = base.to_lowercase();
    let rest = lower
        .strip_prefix("https://")
        .or_else(|| lower.strip_prefix("http://"))
        .unwrap_or(&lower);
    for host in ["localhost", "127.0.0.1"] {
        if let Some(after) = rest.strip_prefix(host) {
            if after.is_empty() || after.starts_with('/') {
                return true;
            }
            if let Some(port_part) = after.strip_prefix(':') {
                let digits: String = port_part
                    .chars()
                    .take_while(|c| c.is_ascii_digit())
                    .collect();
                if !digits.is_empty() {
                    let after_port = &port_part[digits.len()..];
                    if after_port.is_empty() || after_port.starts_with('/') {
                        return true;
                    }
                }
            }
        }
    }
    false
}

// Mirrors base.match(/:(\d+)/)?.[1] — the first `:digits` anywhere in the
// string (which skips the scheme's `://` because no digit follows it).
fn extract_port(base: &str) -> Option<String> {
    let bytes = base.as_bytes();
    for (i, b) in bytes.iter().enumerate() {
        if *b == b':' {
            let digits: String = base[i + 1..]
                .chars()
                .take_while(|c| c.is_ascii_digit())
                .collect();
            if !digits.is_empty() {
                return Some(digits);
            }
        }
    }
    None
}

pub fn get_web_url(api_url: &str) -> String {
    get_web_url_for_band(api_url, crate::band::current())
}

pub fn get_web_url_for_band(api_url: &str, default_band: Band) -> String {
    if api_url.contains("localhost") {
        return "http://localhost:3001".to_string();
    }
    Band::for_url(api_url)
        .unwrap_or(default_band)
        .web_url()
        .to_string()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn stag_hosts_resolve_to_the_stag_band() {
        let urls = resolve_urls_for_band(Some("https://stag.example.com"), Band::Prod);
        assert_eq!(urls.api_url, "https://api-stag.example.com");
        assert_eq!(urls.web_url, "https://stag.example.com");
        assert_eq!(
            get_web_url_for_band("https://api-stag.example.com", Band::Prod),
            "https://stag.example.com"
        );
    }

    #[test]
    fn an_absent_or_unknown_base_falls_back_to_the_running_band() {
        let urls = resolve_urls_for_band(None, Band::Stag);
        assert_eq!(urls.api_url, "https://api-stag.example.com");
        assert_eq!(urls.web_url, "https://stag.example.com");

        let urls = resolve_urls_for_band(Some("https://gateway.example.com"), Band::Dev);
        assert_eq!(urls.api_url, "https://api-dev.example.com");
        assert_eq!(
            get_web_url_for_band("https://gateway.example.com", Band::Dev),
            "https://dev.example.com"
        );
        // and the prod binary keeps its historical fallback
        assert_eq!(
            get_web_url_for_band("https://gateway.example.com", Band::Prod),
            "https://tokamak.sh"
        );
    }

    #[test]
    fn resolves_loopback_bases_to_the_local_stack() {
        let urls = resolve_urls(Some("http://localhost:8080"));
        assert_eq!(urls.api_url, "http://localhost:8080");
        assert_eq!(urls.web_url, "http://localhost:3001");

        let urls = resolve_urls(Some("http://localhost:3001"));
        assert_eq!(urls.api_url, "http://localhost:8080");
        assert_eq!(urls.web_url, "http://localhost:3001");

        let urls = resolve_urls(Some("localhost"));
        assert_eq!(urls.api_url, "http://localhost:8080");

        let urls = resolve_urls(Some("http://127.0.0.1:8088/"));
        assert_eq!(urls.api_url, "http://localhost:8088");
    }

    #[test]
    fn resolves_dev_and_prod_hosts() {
        let urls = resolve_urls(Some("https://dev.example.com"));
        assert_eq!(urls.api_url, "https://api-dev.example.com");
        assert_eq!(urls.web_url, "https://dev.example.com");

        let urls = resolve_urls(None);
        assert_eq!(urls.api_url, "https://api.tokamak.sh");
        assert_eq!(urls.web_url, "https://tokamak.sh");
    }

    #[test]
    fn maps_api_urls_back_to_web_urls() {
        assert_eq!(
            get_web_url("http://localhost:8080"),
            "http://localhost:3001"
        );
        assert_eq!(
            get_web_url("https://api-dev.example.com"),
            "https://dev.example.com"
        );
        assert_eq!(get_web_url("https://api.tokamak.sh"), "https://tokamak.sh");
    }
}
