// Port of lib/claude-advanced-mode.ts: the per-run interactive review of the
// Claude env plan (timeout, compaction, traffic, betas, attribution header).

use crate::claude::runtime::{
    apply_claude_env_overrides, ClaudeAdvancedEnvOverrides, ClaudeEnvPlan, ClaudeMode,
};
use crate::ui::select::{ask, opt, prompt_select, PromptInput, SelectConfig};
use crate::ui::style;

fn prompt_integer(
    question: &str,
    validate: impl Fn(i64) -> bool,
    invalid_message: &str,
) -> std::io::Result<i64> {
    loop {
        let input = ask(question, PromptInput::Stdin)?;
        if let Ok(value) = input.trim().parse::<i64>() {
            if validate(value) {
                return Ok(value);
            }
        }
        println!("{}", style::yellow(invalid_message));
    }
}

/// None = agree (leave untouched), Some(None) = disable, Some(v) = custom.
fn prompt_numeric_override(
    env_key: &str,
    current_value: &str,
    custom_label: &str,
    custom_question: &str,
    validate: impl Fn(i64) -> bool,
    invalid_message: &str,
) -> std::io::Result<Option<Option<i64>>> {
    let choice = prompt_select(SelectConfig {
        current_value: Some(current_value.to_string()),
        fallback_aliases: vec![
            ("a".to_string(), "agree"),
            ("c".to_string(), "custom"),
            ("d".to_string(), "disable"),
        ],
        ..SelectConfig::new(
            env_key,
            vec![
                opt("agree", "agree"),
                opt(custom_label, "custom"),
                opt("disable for this run", "disable"),
            ],
        )
    })?;

    match choice {
        "agree" => Ok(None),
        "disable" => Ok(Some(None)),
        _ => Ok(Some(Some(prompt_integer(
            custom_question,
            validate,
            invalid_message,
        )?))),
    }
}

fn prompt_disable_toggle(
    env_key: &str,
    currently_disabled: bool,
    disable_label: &str,
    enable_label: &str,
) -> std::io::Result<Option<bool>> {
    let choice = prompt_select(SelectConfig {
        current_value: Some(
            if currently_disabled {
                "disabled"
            } else {
                "enabled"
            }
            .to_string(),
        ),
        fallback_aliases: vec![
            ("a".to_string(), "agree"),
            ("d".to_string(), "disable"),
            ("e".to_string(), "enable"),
        ],
        ..SelectConfig::new(
            env_key,
            vec![
                opt("agree", "agree"),
                opt(disable_label, "disable"),
                opt(enable_label, "enable"),
            ],
        )
    })?;

    match choice {
        "agree" => Ok(None),
        "disable" => Ok(Some(true)),
        _ => Ok(Some(false)),
    }
}

fn prompt_attribution_header(current_value: &str) -> std::io::Result<Option<&'static str>> {
    let choice = prompt_select(SelectConfig {
        current_value: Some(
            if current_value == "0" {
                "0 (disabled)"
            } else {
                "1 (enabled)"
            }
            .to_string(),
        ),
        ..SelectConfig::new(
            "CLAUDE_CODE_ATTRIBUTION_HEADER",
            vec![
                opt("agree", "agree"),
                opt("set to 0 (disable attribution header)", "0"),
                opt("set to 1 (enable attribution header)", "1"),
            ],
        )
    })?;
    Ok(match choice {
        "0" => Some("0"),
        "1" => Some("1"),
        _ => None,
    })
}

fn describe_env_value(value: Option<&String>) -> String {
    match value {
        Some(v) if !v.trim().is_empty() => v.clone(),
        _ => "unset".to_string(),
    }
}

fn describe_disable_flag(value: Option<&String>) -> &'static str {
    if value.map(String::as_str) == Some("1") {
        "disabled"
    } else {
        "enabled"
    }
}

pub fn run_claude_advanced_mode(plan: ClaudeEnvPlan) -> std::io::Result<ClaudeEnvPlan> {
    if plan.mode == ClaudeMode::Native {
        return Ok(plan);
    }

    println!();
    println!("{}", style::bold("Claude Advanced Mode"));
    println!("Review the per-run Claude env settings below.");
    println!(
        "{}",
        style::dim("Use arrow keys to choose. Type a number only when setting a custom value.")
    );

    let overrides = ClaudeAdvancedEnvOverrides {
        timeout_ms: prompt_numeric_override(
            "API_TIMEOUT_MS",
            &describe_env_value(plan.env.get("API_TIMEOUT_MS")),
            "set a custom timeout (ms)",
            "Enter timeout in milliseconds: ",
            |value| value > 0,
            "Timeout must be a positive integer.",
        )?,
        compact_pct: if plan.mode == ClaudeMode::TokamakModels {
            prompt_numeric_override(
                "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE",
                &describe_env_value(plan.env.get("CLAUDE_AUTOCOMPACT_PCT_OVERRIDE")),
                "set a custom auto-compact percentage",
                "Enter auto-compact percentage (1-100): ",
                |value| (1..=100).contains(&value),
                "Auto-compact percentage must be an integer between 1 and 100.",
            )?
        } else {
            None
        },
        auto_compact_window: if plan.mode == ClaudeMode::TokamakModels {
            prompt_numeric_override(
                "CLAUDE_CODE_AUTO_COMPACT_WINDOW",
                &plan
                    .context_window
                    .map(|w| w.to_string())
                    .unwrap_or_else(|| "unset".to_string()),
                "set a custom auto-compact window",
                "Enter auto-compact window in tokens: ",
                |value| value > 0,
                "Auto-compact window must be a positive integer.",
            )?
        } else {
            None
        },
        disable_nonessential_traffic: prompt_disable_toggle(
            "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC",
            plan.env
                .get("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC")
                .map(String::as_str)
                == Some("1"),
            "disable nonessential traffic",
            "allow nonessential traffic",
        )?,
        disable_experimental_betas: prompt_disable_toggle(
            "CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS",
            plan.env
                .get("CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS")
                .map(String::as_str)
                == Some("1"),
            "disable experimental betas",
            "allow experimental betas",
        )?,
        attribution_header: prompt_attribution_header(
            plan.claude_settings_env
                .get("CLAUDE_CODE_ATTRIBUTION_HEADER")
                .map(String::as_str)
                .unwrap_or("0"),
        )?,
    };

    let updated = apply_claude_env_overrides(plan, &overrides);

    println!();
    println!("{}", style::bold("Advanced mode summary"));
    println!(
        "  API_TIMEOUT_MS: {}",
        style::cyan(&describe_env_value(updated.env.get("API_TIMEOUT_MS")))
    );
    if updated.mode == ClaudeMode::TokamakModels {
        println!(
            "  CLAUDE_AUTOCOMPACT_PCT_OVERRIDE: {}",
            style::cyan(&describe_env_value(
                updated.env.get("CLAUDE_AUTOCOMPACT_PCT_OVERRIDE")
            ))
        );
        println!(
            "  CLAUDE_CODE_AUTO_COMPACT_WINDOW: {}",
            style::cyan(&describe_env_value(
                updated.env.get("CLAUDE_CODE_AUTO_COMPACT_WINDOW")
            ))
        );
    }
    println!(
        "  CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: {}",
        style::cyan(describe_disable_flag(
            updated.env.get("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC")
        ))
    );
    println!(
        "  CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS: {}",
        style::cyan(describe_disable_flag(
            updated.env.get("CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS")
        ))
    );
    println!(
        "  CLAUDE_CODE_ATTRIBUTION_HEADER: {}",
        style::cyan(
            updated
                .claude_settings_env
                .get("CLAUDE_CODE_ATTRIBUTION_HEADER")
                .map(String::as_str)
                .unwrap_or("0")
        )
    );

    Ok(updated)
}
