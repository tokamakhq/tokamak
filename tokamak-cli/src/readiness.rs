// "Are you ready to send a request?" — checked right after login, before the
// first launch, so a missing model, an empty wallet or a missing Claude Code
// shows up here with its fix instead of as an error inside the agent.
//
// Nothing here sends a prompt; every check is a read. A check that cannot be
// answered (billing not deployed, a network hiccup) prints nothing rather than
// a scary line: the login already succeeded.

use serde_json::Value;

use std::time::Duration;

use crate::http::api_get_raw_with_timeout;
use crate::ui::logger::{log_success, log_warning};
use crate::ui::style;

#[derive(Debug, Clone, PartialEq)]
pub enum Credits {
    /// Spendable balance, already formatted (`$25.00`, `25.00 EUR`).
    Available(String),
    /// Nothing to spend and the wallet is enforced, so requests will be refused.
    Empty,
    /// The wallet is frozen; requests are refused until it is unfrozen.
    Frozen(Option<String>),
    /// Nothing worth saying: billing is off, not enforced, or unreadable.
    Unknown,
}

#[derive(Debug, Clone, PartialEq)]
pub struct Readiness {
    /// Models this key can use; None when the listing could not be read.
    pub models: Option<usize>,
    pub credits: Credits,
    /// The installed Claude Code version, if any.
    pub claude_code: Option<String>,
    /// The server routes Claude natively (`x-tokamak-native-claude-routing:
    /// configured`), so `launch claude` works even with an empty catalog and
    /// "no models" is not worth a warning.
    pub native_claude_routing: bool,
}

/// Each read gets this long, like the model-metadata fetch: the login already
/// succeeded, so a slow or hanging endpoint must not hold it open.
const READ_TIMEOUT: Duration = Duration::from_millis(2_500);

pub fn check(api_url: &str, api_key: &str) -> Readiness {
    let api = api_url.trim_end_matches('/');
    // The listing is read raw: its routing header matters as much as its rows.
    let listing = crate::http::http_get(
        &format!("{api}/v1/models"),
        vec![("Authorization".to_string(), format!("Bearer {api_key}"))],
        Some(READ_TIMEOUT),
    )
    .ok()
    .filter(|response| response.ok());
    let models = listing.as_ref().map(|response| {
        response
            .json_or_empty()
            .get("data")
            .and_then(Value::as_array)
            .map_or(0, Vec::len)
    });
    let native_claude_routing = listing.as_ref().is_some_and(|response| {
        response
            .headers
            .get("x-tokamak-native-claude-routing")
            .is_some_and(|value| value.trim().eq_ignore_ascii_case("configured"))
    });
    let credits = api_get_raw_with_timeout(
        &format!("{api}/v1/billing/credits"),
        api_key,
        Some(READ_TIMEOUT),
    )
    .map(|body| parse_credits(&body))
    .unwrap_or(Credits::Unknown);
    Readiness {
        models,
        credits,
        claude_code: crate::claude::pin::read_installed_claude_version(),
        native_claude_routing,
    }
}

/// `GET /v1/billing/credits`. Amounts are decimal strings (the backend keeps
/// numeric(24,12) and never sends a JSON number); `available` is what can be
/// spent now. A zero balance only matters when the wallet is ENFORCED.
pub fn parse_credits(body: &Value) -> Credits {
    if body.get("frozen").and_then(Value::as_bool) == Some(true) {
        let reason = body
            .get("frozen_reason")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|reason| !reason.is_empty())
            .map(str::to_string);
        return Credits::Frozen(reason);
    }
    let Some(available) = body
        .get("available")
        .and_then(Value::as_str)
        .and_then(|amount| amount.trim().parse::<f64>().ok())
    else {
        return Credits::Unknown;
    };
    let enforced = body
        .get("activation_state")
        .and_then(Value::as_str)
        .is_some_and(|state| state.eq_ignore_ascii_case("ENFORCED"));
    if available <= 0.0 {
        return if enforced {
            Credits::Empty
        } else {
            Credits::Unknown
        };
    }
    let currency = body
        .get("currency")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|currency| !currency.is_empty())
        .unwrap_or("USD");
    Credits::Available(format_money(available, currency))
}

fn format_money(amount: f64, currency: &str) -> String {
    if currency.eq_ignore_ascii_case("USD") {
        format!("${amount:.2}")
    } else {
        format!("{amount:.2} {}", currency.to_ascii_uppercase())
    }
}

/// Print the readiness lines. `web_url` builds the billing link.
pub fn print(readiness: &Readiness, web_url: &str) {
    let web = web_url.trim_end_matches('/');
    match readiness.models {
        Some(0) if readiness.native_claude_routing => {
            log_success("Claude models are routed by this server")
        }
        Some(0) => log_warning(
            "No models are available to this account yet. Ask your organization's administrator to enable one.",
        ),
        Some(1) => log_success("1 model available"),
        Some(count) => log_success(&format!("{count} models available")),
        None => {}
    }
    match &readiness.credits {
        Credits::Available(amount) => log_success(&format!("Credits: {amount}")),
        Credits::Empty => log_warning(&format!(
            "No credits yet, so requests will be refused. Add credits: {}",
            style::cyan(&format!("{web}/settings/billing"))
        )),
        Credits::Frozen(reason) => log_warning(&format!(
            "Your organization's wallet is frozen{}; requests are refused until it is unfrozen. See {}",
            reason
                .as_deref()
                .map(|reason| format!(" ({reason})"))
                .unwrap_or_default(),
            style::cyan(&format!("{web}/settings/billing"))
        )),
        Credits::Unknown => {}
    }
    match &readiness.claude_code {
        Some(version) => log_success(&format!("Claude Code {version}")),
        None => println!(
            "  {}",
            style::dim("Claude Code isn't installed yet; launching it installs it.")
        ),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn a_hanging_billing_endpoint_does_not_hold_the_login_open() {
        let server = crate::testutil::serve(|req| {
            if req.path == "/v1/billing/credits" {
                std::thread::sleep(std::time::Duration::from_secs(8));
            }
            crate::testutil::json(200, r#"{"data":[{"id":"a/one"},{"id":"a/two"}]}"#)
        });
        let started = std::time::Instant::now();
        let readiness = check(&server.url, "sk_test");
        let elapsed = started.elapsed();
        assert!(
            elapsed < std::time::Duration::from_secs(6),
            "bounded by READ_TIMEOUT, took {elapsed:?}"
        );
        assert_eq!(readiness.models, Some(2));
        assert_eq!(readiness.credits, Credits::Unknown);
    }

    #[test]
    fn native_claude_routing_is_read_from_the_listing_header() {
        let server = crate::testutil::serve(|req| {
            if req.path == "/v1/models" {
                let mut response = crate::testutil::json(200, r#"{"data":[]}"#);
                response.headers.push((
                    "X-Tokamak-Native-Claude-Routing".into(),
                    "configured".into(),
                ));
                response
            } else {
                crate::testutil::json(403, r#"{"error":"permission denied"}"#)
            }
        });
        let readiness = check(&server.url, "sk_test");
        assert_eq!(readiness.models, Some(0));
        assert!(
            readiness.native_claude_routing,
            "an empty catalog with native routing still serves Claude"
        );
        assert_eq!(readiness.credits, Credits::Unknown);
    }

    #[test]
    fn credits_read_the_spendable_balance_in_its_currency() {
        let usd = json!({"available": "25.000000000000", "activation_state": "ENFORCED", "currency": "USD"});
        assert_eq!(parse_credits(&usd), Credits::Available("$25.00".into()));
        let eur = json!({"available": "3.5", "currency": "eur"});
        assert_eq!(parse_credits(&eur), Credits::Available("3.50 EUR".into()));
        let no_currency = json!({"available": "1"});
        assert_eq!(
            parse_credits(&no_currency),
            Credits::Available("$1.00".into())
        );
    }

    #[test]
    fn a_zero_balance_only_blocks_an_enforced_wallet() {
        let enforced = json!({"available": "0", "activation_state": "ENFORCED"});
        assert_eq!(parse_credits(&enforced), Credits::Empty);
        let not_enforced = json!({"available": "0", "activation_state": "DISABLED"});
        assert_eq!(parse_credits(&not_enforced), Credits::Unknown);
    }

    #[test]
    fn a_frozen_wallet_and_an_unreadable_body() {
        let frozen = json!({"available": "10", "frozen": true, "frozen_reason": "chargeback"});
        assert_eq!(
            parse_credits(&frozen),
            Credits::Frozen(Some("chargeback".into()))
        );
        assert_eq!(parse_credits(&json!({})), Credits::Unknown);
        assert_eq!(
            parse_credits(&json!({"available": 25})),
            Credits::Unknown,
            "money is never a JSON number"
        );
    }
}
