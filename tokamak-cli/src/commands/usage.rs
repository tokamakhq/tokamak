// Port of commands/usage.ts — `tokamak usage` and `tokamak usage limits`.

use serde_json::Value;

use crate::config::{load_tokamak_config, TokamakConfig};
use crate::fmt::format_number;
use crate::http::api_get;
use crate::ui::logger::{log_error, log_info};
use crate::ui::panel;
use crate::ui::style;

fn parse_numeric(value: Option<&Value>) -> f64 {
    match value {
        Some(Value::Number(n)) => n.as_f64().unwrap_or(0.0),
        Some(Value::String(s)) => s.parse::<f64>().unwrap_or(0.0),
        _ => 0.0,
    }
}

fn int_of(value: Option<&Value>) -> Option<i64> {
    value.and_then(Value::as_i64)
}

fn format_reset_date(value: Option<&str>) -> String {
    match value {
        None => "no active window".to_string(),
        Some(value) => match crate::fmt::parse_iso_date(value) {
            Some(date) => date
                .with_timezone(&chrono::Local)
                .format("%Y-%m-%d %H:%M:%S")
                .to_string(),
            None => value.to_string(),
        },
    }
}

fn format_window_duration(seconds: Option<i64>) -> String {
    let Some(seconds) = seconds.filter(|s| *s > 0) else {
        return "-".to_string();
    };
    let hours = seconds / 3600;
    let minutes = (seconds % 3600) / 60;
    let remainder = seconds % 60;
    let mut parts = Vec::new();
    if hours > 0 {
        parts.push(format!("{hours}h"));
    }
    if minutes > 0 {
        parts.push(format!("{minutes}m"));
    }
    if remainder > 0 || parts.is_empty() {
        parts.push(format!("{remainder}s"));
    }
    parts.join(" ")
}

fn limit_scope(policy: &Value) -> String {
    let scope_kind = policy
        .get("scope_kind")
        .and_then(Value::as_str)
        .unwrap_or("?");
    if scope_kind == "platform" {
        return "platform".to_string();
    }
    let scope_id = policy
        .get("scope_id")
        .map(|value| match value {
            Value::Number(n) => n.to_string(),
            Value::String(s) => s.clone(),
            _ => "?".to_string(),
        })
        .unwrap_or_else(|| "?".to_string());
    format!("{scope_kind}:{scope_id}")
}

fn traffic_label(policy: &Value) -> String {
    let parts: Vec<String> = [
        ("provider", policy.get("provider")),
        ("model", policy.get("model")),
        ("source", policy.get("source")),
    ]
    .into_iter()
    .filter_map(|(label, value)| {
        value
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .map(|s| format!("{label}={s}"))
    })
    .collect();
    if parts.is_empty() {
        "all traffic".to_string()
    } else {
        parts.join(", ")
    }
}

fn amount_line(
    label: &str,
    used: f64,
    reserved: f64,
    remaining: f64,
    limit: Option<f64>,
    currency: bool,
) -> Option<String> {
    let limit = limit.filter(|l| *l > 0.0)?;
    let fmt = |value: f64| -> String {
        if currency {
            panel::money(value)
        } else {
            format_number(value.round() as i64)
        }
    };
    // The meter carries the at-a-glance answer (how close to the limit,
    // reservations included); the numbers carry the detail.
    let bar = panel::meter(used + reserved, limit, 15);
    Some(format!(
        "   {:<9} {bar}  {} used · {} reserved · {} left / {}",
        format!("{label}:"),
        fmt(used),
        fmt(reserved),
        fmt(remaining),
        fmt(limit)
    ))
}

// Renders totals, cost, and the per-model breakdown from a /v1/usage/me
// response. Public for tests.
pub fn format_usage_summary(data: &Value, days: i64) -> String {
    let empty = Value::Object(Default::default());
    let totals = data.get("total_usage").unwrap_or(&empty);
    let field = |primary: Option<&Value>, fallback: Option<&Value>| -> i64 {
        primary
            .and_then(Value::as_i64)
            .or_else(|| fallback.and_then(Value::as_i64))
            .unwrap_or(0)
    };
    let total_tokens = field(totals.get("total_tokens"), data.get("total_tokens"));
    let prompt_tokens = field(totals.get("total_prompt_tokens"), data.get("prompt_tokens"));
    let completion_tokens = field(
        totals.get("total_completion_tokens"),
        data.get("completion_tokens"),
    );
    let request_count = field(totals.get("request_count"), data.get("request_count"));
    let cache_read_tokens = totals
        .get("cache_read_tokens")
        .and_then(Value::as_i64)
        .unwrap_or(0);
    let cost = parse_numeric(totals.get("estimated_cost_usd"));

    const W: usize = 14;
    let mut lines = vec![
        String::new(),
        panel::title(&format!("Token Usage Summary (Last {days} days)")),
        String::new(),
        panel::row(
            "Total Tokens",
            &style::cyan(&format_number(total_tokens)),
            W,
        ),
        panel::row("Input Tokens", &format_number(prompt_tokens), W),
        panel::row("Output Tokens", &format_number(completion_tokens), W),
    ];
    if cache_read_tokens > 0 {
        lines.push(panel::row(
            "Cache Reads",
            &format_number(cache_read_tokens),
            W,
        ));
    }
    lines.push(panel::row("Requests", &format_number(request_count), W));
    lines.push(panel::row(
        "Est. Cost",
        &style::cyan(&panel::money(cost)),
        W,
    ));

    let mut by_model: Vec<&Value> = data
        .get("by_model")
        .and_then(Value::as_array)
        .map(|entries| {
            entries
                .iter()
                .filter(|entry| {
                    entry
                        .get("model")
                        .and_then(Value::as_str)
                        .is_some_and(|model| !model.is_empty())
                })
                .collect()
        })
        .unwrap_or_default();
    if !by_model.is_empty() {
        lines.push(String::new());
        lines.push(panel::section("By model"));
        by_model.sort_by(|a, b| {
            parse_numeric(b.get("estimated_cost_usd"))
                .partial_cmp(&parse_numeric(a.get("estimated_cost_usd")))
                .unwrap_or(std::cmp::Ordering::Equal)
        });
        // Ragged "model: N tokens, M requests, $X" lines become a table:
        // the name column sized to the longest model, numbers right-aligned,
        // and a meter showing each model's share of total estimated cost.
        let name_width = by_model
            .iter()
            .filter_map(|e| e.get("model").and_then(Value::as_str))
            .map(str::len)
            .max()
            .unwrap_or(5)
            .max(5);
        lines.push(style::dim(&format!(
            "  {:<name_width$}  {:>12}  {:>8}  {:>9}",
            "Model", "Tokens", "Requests", "Cost"
        )));
        for entry in by_model {
            let model = entry.get("model").and_then(Value::as_str).unwrap_or("");
            let model_cost = parse_numeric(entry.get("estimated_cost_usd"));
            let share = if cost > 0.0 {
                format!("  {}", panel::meter(model_cost, cost, 12))
            } else {
                String::new()
            };
            lines.push(format!(
                "  {model:<name_width$}  {:>12}  {:>8}  {:>9}{share}",
                format_number(
                    entry
                        .get("total_tokens")
                        .and_then(Value::as_i64)
                        .unwrap_or(0)
                ),
                format_number(
                    entry
                        .get("request_count")
                        .and_then(Value::as_i64)
                        .unwrap_or(0)
                ),
                panel::money(model_cost)
            ));
        }
    }

    lines.push(String::new());
    lines.join("\n")
}

#[derive(Default, Clone)]
pub struct UsageLimitsOptions {
    pub provider: Option<String>,
    pub model: Option<String>,
    pub source: Option<String>,
    pub organization_id: Option<String>,
    pub json: bool,
}

pub fn build_usage_limits_query(options: &UsageLimitsOptions) -> String {
    let mut params: Vec<(String, String)> = Vec::new();
    if let Some(provider) = &options.provider {
        params.push(("provider".to_string(), provider.clone()));
    }
    if let Some(model) = &options.model {
        params.push(("model".to_string(), model.clone()));
    }
    if let Some(source) = &options.source {
        params.push(("source".to_string(), source.clone()));
    }
    if let Some(organization_id) = &options.organization_id {
        params.push(("organization_id".to_string(), organization_id.clone()));
    }
    if params.is_empty() {
        return String::new();
    }
    let encoded: Vec<String> = params
        .iter()
        .map(|(key, value)| {
            format!(
                "{key}={}",
                crate::claude::runtime::encode_uri_component(value)
            )
        })
        .collect();
    format!("?{}", encoded.join("&"))
}

pub fn fetch_usage_limit_status(
    config: &TokamakConfig,
    options: &UsageLimitsOptions,
) -> Result<Value, String> {
    let response = api_get(
        &format!(
            "/v1/usage/limits/current{}",
            build_usage_limits_query(options)
        ),
        config,
    )?;
    if !response.ok {
        return Err(format!(
            "Failed to fetch usage limits: HTTP {}",
            response.status
        ));
    }
    let mut data = response.data;
    // Normalize the shape like the TS did.
    if let Value::Object(map) = &mut data {
        let allowed = map
            .get("allowed")
            .map(|value| value != &Value::Bool(false))
            .unwrap_or(true);
        map.insert("allowed".to_string(), Value::Bool(allowed));
        for key in ["decisions", "violations"] {
            if !map.get(key).map(Value::is_array).unwrap_or(false) {
                map.insert(key.to_string(), Value::Array(Vec::new()));
            }
        }
    }
    Ok(data)
}

pub fn format_usage_limit_status(status: &Value) -> String {
    const W: usize = 12;
    let mut lines = vec![
        String::new(),
        panel::title("Usage Limit Status"),
        String::new(),
    ];
    let allowed = status
        .get("allowed")
        .map(|value| value != &Value::Bool(false))
        .unwrap_or(true);
    lines.push(panel::row(
        "Allowed",
        &if allowed {
            panel::state_good("yes")
        } else {
            panel::state_bad("no — requests are being blocked")
        },
        W,
    ));
    if let Some(reset_at) = status.get("reset_at").and_then(Value::as_str) {
        lines.push(panel::row(
            "Reset At",
            &format_reset_date(Some(reset_at)),
            W,
        ));
    }
    if let Some(retry) = status.get("retry_after_seconds").and_then(Value::as_i64) {
        if retry > 0 {
            lines.push(panel::row(
                "Retry After",
                &format_window_duration(Some(retry)),
                W,
            ));
        }
    }

    let empty: Vec<Value> = Vec::new();
    let decisions = status
        .get("decisions")
        .and_then(Value::as_array)
        .unwrap_or(&empty);
    if decisions.is_empty() {
        lines.push(String::new());
        lines.push(style::dim("No matching active usage-limit policies."));
        lines.push(style::dim(
            "Tip: pass --provider, --model, --source, or --organization-id to inspect filtered policies.",
        ));
        lines.push(String::new());
        return lines.join("\n");
    }

    lines.push(String::new());
    let null = Value::Null;
    for (index, decision) in decisions.iter().enumerate() {
        let policy = decision.get("policy").unwrap_or(&null);
        let would_exceed = decision
            .get("would_exceed")
            .and_then(Value::as_bool)
            .unwrap_or(false);
        let enforcement_mode = policy
            .get("enforcement_mode")
            .and_then(Value::as_str)
            .unwrap_or("observe");
        let status_label = if would_exceed {
            if enforcement_mode == "block" {
                style::red("would block")
            } else {
                style::yellow("would exceed (observe)")
            }
        } else {
            style::green("ok")
        };
        let limit = decision.get("limit").unwrap_or(&null);
        let limit_usd = {
            let from_decision = parse_numeric(limit.get("cost_usd"));
            if limit.get("cost_usd").is_some() && from_decision != 0.0 {
                from_decision
            } else {
                parse_numeric(policy.get("limit_usd"))
            }
        };
        let limit_requests =
            int_of(limit.get("requests")).or_else(|| int_of(policy.get("limit_requests")));
        let limit_tokens =
            int_of(limit.get("total_tokens")).or_else(|| int_of(policy.get("limit_total_tokens")));

        let policy_id = policy
            .get("id")
            .map(|value| match value {
                Value::Number(n) => n.to_string(),
                Value::String(s) => s.clone(),
                _ => "?".to_string(),
            })
            .unwrap_or_else(|| "?".to_string());
        // The verdict belongs in the headline, not four rows down.
        lines.push(format!(
            "{}. {} ({}) — {status_label}",
            index + 1,
            style::bold(&format!("Policy {policy_id}")),
            limit_scope(policy)
        ));
        lines.push(format!(
            "   {:<9} {enforcement_mode} / {} / {}",
            "Mode:",
            policy
                .get("allocation")
                .and_then(Value::as_str)
                .unwrap_or("?"),
            if policy
                .get("enabled")
                .and_then(Value::as_bool)
                .unwrap_or(false)
            {
                "enabled"
            } else {
                "disabled"
            }
        ));
        lines.push(format!("   {:<9} {}", "Traffic:", traffic_label(policy)));
        let window = decision.get("window").unwrap_or(&null);
        lines.push(format!(
            "   {:<9} {} → {}",
            "Window:",
            format_reset_date(window.get("window_start").and_then(Value::as_str)),
            format_reset_date(window.get("window_end").and_then(Value::as_str))
        ));

        let used = decision.get("used").unwrap_or(&null);
        let reserved = decision.get("reserved").unwrap_or(&null);
        let remaining = decision.get("remaining").unwrap_or(&null);
        if let Some(line) = amount_line(
            "Cost",
            parse_numeric(used.get("cost_usd")),
            parse_numeric(reserved.get("cost_usd")),
            parse_numeric(remaining.get("cost_usd")),
            if limit_usd > 0.0 {
                Some(limit_usd)
            } else {
                None
            },
            true,
        ) {
            lines.push(line);
        }
        if let Some(line) = amount_line(
            "Requests",
            int_of(used.get("requests")).unwrap_or(0) as f64,
            int_of(reserved.get("requests")).unwrap_or(0) as f64,
            int_of(remaining.get("requests")).unwrap_or(0) as f64,
            limit_requests.map(|l| l as f64),
            false,
        ) {
            lines.push(line);
        }
        if let Some(line) = amount_line(
            "Tokens",
            int_of(used.get("total_tokens")).unwrap_or(0) as f64,
            int_of(reserved.get("total_tokens")).unwrap_or(0) as f64,
            int_of(remaining.get("total_tokens")).unwrap_or(0) as f64,
            limit_tokens.map(|l| l as f64),
            false,
        ) {
            lines.push(line);
        }

        if let Some(description) = policy
            .get("description")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
        {
            lines.push(format!("   {:<9} {}", "Note:", style::dim(description)));
        }
        if index < decisions.len() - 1 {
            lines.push(String::new());
        }
    }

    let violations = status
        .get("violations")
        .and_then(Value::as_array)
        .map(|v| v.len())
        .unwrap_or(0);
    if violations > 0 {
        lines.push(String::new());
        lines.push(style::yellow(&format!(
            "{violations} policy violation{} in the current estimate.",
            if violations == 1 { "" } else { "s" }
        )));
    }

    lines.push(String::new());
    lines.join("\n")
}

fn days_ago(days: i64) -> String {
    (chrono::Utc::now() - chrono::Duration::days(days))
        .format("%Y-%m-%d")
        .to_string()
}

pub fn run_usage(period: &str, json: bool) {
    let config = match load_tokamak_config() {
        Ok(config) => config,
        Err(err) => {
            log_error(&err);
            std::process::exit(1);
        }
    };

    let days = match period {
        "day" => 1,
        "week" => 7,
        "month" => 30,
        other => {
            log_error(&format!(
                "Invalid period: {other} (use day, week, or month)"
            ));
            std::process::exit(1);
        }
    };

    let end_date = chrono::Utc::now().format("%Y-%m-%d").to_string();
    let start_date = days_ago(days);

    if !json {
        log_info("Fetching usage data...");
    }

    let response = match api_get(
        &format!("/v1/usage/me?start_date={start_date}&end_date={end_date}"),
        &config,
    ) {
        Ok(response) if response.ok => response,
        _ => {
            log_error("Failed to fetch usage data");
            std::process::exit(1);
        }
    };

    if json {
        println!(
            "{}",
            serde_json::to_string_pretty(&response.data).unwrap_or_else(|_| "{}".to_string())
        );
        return;
    }

    println!("{}", format_usage_summary(&response.data, days));
}

pub fn run_usage_limits(options: &UsageLimitsOptions) {
    let config = match load_tokamak_config() {
        Ok(config) => config,
        Err(err) => {
            log_error(&err);
            std::process::exit(1);
        }
    };
    match fetch_usage_limit_status(&config, options) {
        Ok(status) => {
            if options.json {
                println!(
                    "{}",
                    serde_json::to_string_pretty(&status).unwrap_or_else(|_| "{}".to_string())
                );
                return;
            }
            println!("{}", format_usage_limit_status(&status));
        }
        Err(err) => {
            log_error(&err);
            std::process::exit(1);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testutil::{json as respond, serve};
    use serde_json::json;

    #[test]
    fn builds_the_current_limits_query_from_filters() {
        assert_eq!(
            build_usage_limits_query(&UsageLimitsOptions {
                provider: Some("codex".to_string()),
                model: Some("gpt-5-codex".to_string()),
                source: Some("otlp".to_string()),
                organization_id: Some("12".to_string()),
                json: false,
            }),
            "?provider=codex&model=gpt-5-codex&source=otlp&organization_id=12"
        );
        assert_eq!(build_usage_limits_query(&UsageLimitsOptions::default()), "");
    }

    #[test]
    fn fetches_current_limit_status_from_the_limits_endpoint() {
        let server = serve(|req| {
            assert_eq!(req.path, "/v1/usage/limits/current");
            assert_eq!(req.query, "provider=codex&source=otlp");
            respond(200, r#"{"allowed":true,"decisions":[]}"#)
        });
        let config = TokamakConfig {
            api_endpoint: server.url.clone(),
            api_key: "tok_test_key".to_string(),
            default_model: "m".to_string(),
            logging_enabled: true,
            created_at: crate::config::now_iso(),
            ..Default::default()
        };
        let status = fetch_usage_limit_status(
            &config,
            &UsageLimitsOptions {
                provider: Some("codex".to_string()),
                source: Some("otlp".to_string()),
                ..Default::default()
            },
        )
        .unwrap();
        assert_eq!(status["allowed"], Value::Bool(true));
        assert_eq!(status["decisions"], json!([]));
    }

    #[test]
    fn formats_usage_limit_decisions_with_details() {
        let status = json!({
            "allowed": true,
            "decisions": [{
                "subject_key": "user:123",
                "would_exceed": false,
                "policy": {
                    "id": 42,
                    "scope_kind": "user",
                    "scope_id": 123,
                    "allocation": "per_user",
                    "window_seconds": 18000,
                    "limit_usd": "25",
                    "limit_requests": 100,
                    "limit_total_tokens": 500000,
                    "provider": "codex",
                    "model": null,
                    "source": "otlp",
                    "enabled": true,
                    "enforcement_mode": "block",
                    "description": "QA smoke policy",
                },
                "window": {
                    "id": 1001,
                    "policy_id": 42,
                    "subject_key": "user:123",
                    "window_start": "2026-06-09T10:00:00Z",
                    "window_end": "2026-06-09T15:00:00Z",
                    "used_requests": 10,
                    "used_total_tokens": 100000,
                    "used_cost_usd": "5",
                    "reserved_requests": 2,
                    "reserved_total_tokens": 10000,
                    "reserved_cost_usd": "1.25",
                    "status": "active",
                },
                "used": { "requests": 10, "total_tokens": 100000, "cost_usd": "5" },
                "reserved": { "requests": 2, "total_tokens": 10000, "cost_usd": "1.25" },
                "remaining": { "requests": 88, "total_tokens": 390000, "cost_usd": "18.75" },
                "limit": { "requests": 100, "total_tokens": 500000, "cost_usd": "25" },
            }],
        });
        let output = format_usage_limit_status(&status);
        assert!(output.contains("Usage Limit Status"));
        assert!(output.contains("Policy 42"));
        assert!(output.contains("user:123"));
        assert!(output.contains("provider=codex"));
        assert!(output.contains("source=otlp"));
        assert!(output.contains("QA smoke policy"));
        assert!(output.contains("Requests:"));
        assert!(output.contains("Tokens:"));
        assert!(output.contains("$18.75"));
    }

    #[test]
    fn renders_totals_cost_and_a_cost_sorted_per_model_breakdown() {
        let out = format_usage_summary(
            &json!({
                "total_usage": {
                    "total_tokens": 1500,
                    "total_prompt_tokens": 1000,
                    "total_completion_tokens": 500,
                    "request_count": 12,
                    "estimated_cost_usd": "1.2345",
                    "cache_read_tokens": 200,
                },
                "by_model": [
                    { "model": "vendor/cheap", "total_tokens": 500, "request_count": 4, "estimated_cost_usd": "0.10" },
                    { "model": "vendor/pricey", "total_tokens": 1000, "request_count": 8, "estimated_cost_usd": "1.1345" },
                ],
            }),
            30,
        );
        assert!(out.contains("Est. Cost:"));
        assert!(out.contains("$1.23"));
        assert!(out.contains("Cache Reads:"));
        assert!(out.contains("1,500"));
        assert!(out.find("vendor/pricey").unwrap() < out.find("vendor/cheap").unwrap());
    }

    #[test]
    fn falls_back_to_legacy_flat_fields_and_zero_cost() {
        let out = format_usage_summary(&json!({ "total_tokens": 42, "request_count": 1 }), 7);
        assert!(out.contains("42"));
        assert!(out.contains("$0.00"), "zero cost renders as uniform $0.00");
    }

    /// One money formatter for the whole CLI (ui::panel::money): two decimals
    /// from a dollar up, extra precision only below a dollar — the old pair of
    /// formatters printed $13.90 and $0.4100 in the same breakdown.
    #[test]
    fn currency_formatting_is_uniform() {
        assert_eq!(panel::money(5.0), "$5.00");
        assert_eq!(panel::money(1.2345), "$1.23");
        assert_eq!(panel::money(18.75), "$18.75");
        assert_eq!(panel::money(0.125), "$0.125");
    }
}
