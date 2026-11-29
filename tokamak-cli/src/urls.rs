// Port of lib/url-resolver.ts, band-aware: the placeholder dev/stag hosts map
// to their band, any other http(s) host is a self-hosted deployment and is used
// as given, and the fallback for an absent or unparseable base is the band this
// binary runs as (see band.rs) — the local stack for the plain `tokamak`.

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

    // A placeholder dev/stag host names its band outright.
    if let Some(band) = Band::for_url(trimmed) {
        return ResolvedUrls {
            api_url: band.api_url().to_string(),
            web_url: band.web_url().to_string(),
        };
    }
    // Any other http(s) host is the operator's own deployment.
    if let Some(urls) = custom_urls(trimmed) {
        return urls;
    }
    // Neither (a typo): the band this binary runs as.
    ResolvedUrls {
        api_url: default_band.api_url().to_string(),
        web_url: default_band.web_url().to_string(),
    }
}

/// A self-hosted deployment named by an http(s) URL: the API is that origin,
/// and the web app is the same origin, or the origin without a leading `api.`
/// label when the gateway lives on an `api.` subdomain of the web host.
fn custom_urls(base: &str) -> Option<ResolvedUrls> {
    let parsed = url::Url::parse(base).ok()?;
    if !matches!(parsed.scheme(), "http" | "https") {
        return None;
    }
    let host = parsed.host_str()?;
    let port = parsed.port().map(|p| format!(":{p}")).unwrap_or_default();
    let scheme = parsed.scheme();
    let web_host = host
        .strip_prefix("api.")
        .filter(|h| !h.is_empty())
        .unwrap_or(host);
    Some(ResolvedUrls {
        api_url: format!("{scheme}://{host}{port}"),
        web_url: format!("{scheme}://{web_host}{port}"),
    })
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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn stag_hosts_resolve_to_the_stag_band() {
        let urls = resolve_urls_for_band(Some("https://stag.example.com"), Band::Prod);
        assert_eq!(urls.api_url, "https://api-stag.example.com");
        assert_eq!(urls.web_url, "https://stag.example.com");
        assert_eq!(
            resolve_urls_for_band(Some("https://api-stag.example.com"), Band::Prod).web_url,
            "https://stag.example.com"
        );
    }

    #[test]
    fn an_absent_or_unknown_base_falls_back_to_the_running_band() {
        let urls = resolve_urls_for_band(None, Band::Stag);
        assert_eq!(urls.api_url, "https://api-stag.example.com");
        assert_eq!(urls.web_url, "https://stag.example.com");

        let urls = resolve_urls_for_band(Some("not a url"), Band::Dev);
        assert_eq!(urls.api_url, "https://api-dev.example.com");
        assert_eq!(
            resolve_urls_for_band(Some("not a url"), Band::Dev).web_url,
            "https://dev.example.com"
        );
        // and the plain binary falls back to the local stack
        assert_eq!(
            resolve_urls_for_band(Some("not a url"), Band::Prod).web_url,
            "http://localhost:3001"
        );
    }

    #[test]
    fn a_self_hosted_host_is_used_as_given() {
        let urls = resolve_urls_for_band(Some("https://gateway.example.com/"), Band::Prod);
        assert_eq!(urls.api_url, "https://gateway.example.com");
        assert_eq!(urls.web_url, "https://gateway.example.com");

        let urls = resolve_urls_for_band(Some("https://api.corp.example.com:8443/v1"), Band::Prod);
        assert_eq!(urls.api_url, "https://api.corp.example.com:8443");
        assert_eq!(urls.web_url, "https://corp.example.com:8443");
        assert_eq!(
            resolve_urls_for_band(Some("https://api.corp.example.com"), Band::Prod).web_url,
            "https://corp.example.com"
        );

        // A lookalike of a placeholder host is not that band.
        let urls = resolve_urls_for_band(Some("https://dev.example.com.evil.example"), Band::Prod);
        assert_eq!(urls.api_url, "https://dev.example.com.evil.example");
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
    fn resolves_dev_hosts_and_the_local_default() {
        let urls = resolve_urls(Some("https://dev.example.com"));
        assert_eq!(urls.api_url, "https://api-dev.example.com");
        assert_eq!(urls.web_url, "https://dev.example.com");

        let urls = resolve_urls_for_band(None, Band::Prod);
        assert_eq!(urls.api_url, "http://localhost:8080");
        assert_eq!(urls.web_url, "http://localhost:3001");
    }

    #[test]
    fn maps_api_urls_back_to_web_urls() {
        assert_eq!(
            resolve_urls_for_band(Some("http://localhost:8080"), Band::Prod).web_url,
            "http://localhost:3001"
        );
        assert_eq!(
            resolve_urls_for_band(Some("https://api-dev.example.com"), Band::Prod).web_url,
            "https://dev.example.com"
        );
        assert_eq!(
            resolve_urls_for_band(Some("https://api.example.com"), Band::Prod).web_url,
            "https://example.com"
        );
    }
}
