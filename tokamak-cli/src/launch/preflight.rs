// Port of lib/launch/preflight.ts — the launch preflight matrix: "which
// settings are active for this run?" in a few lines.

use crate::claude::pin::PinSource;
use crate::ui::logger::log_info;
use crate::ui::style;

pub struct ClaudePinPreflight {
    pub pinned_version: String,
    pub installed_version: Option<String>,
    pub source: PinSource,
    /// pin enforcement disabled for this launch
    pub skipped: bool,
}

pub struct PreflightInfo {
    /// true = tokamak router, false = native Claude auth
    pub tokamak_mode: bool,
    pub api_endpoint: Option<String>,
    pub model_label: Option<String>,
    pub subagent_model: Option<String>,
    pub claude_pin: Option<ClaudePinPreflight>,
    /// This launch's normalised `X-Tokamak-Tag` values; shown when non-empty
    /// on a Tokamak-routed launch (native Claude sends nothing to Tokamak).
    pub tags: Vec<String>,
}

pub fn build_preflight_lines(info: &PreflightInfo) -> Vec<String> {
    let mut lines = Vec::new();

    let mode_label = if info.tokamak_mode {
        format!(
            "tokamak router → {}",
            info.api_endpoint.as_deref().unwrap_or("")
        )
    } else {
        "native Claude auth".to_string()
    };
    lines.push(format!("Mode:      {}", mode_label.trim()));

    if let Some(model_label) = &info.model_label {
        let subagent = info
            .subagent_model
            .as_ref()
            .map(|model| style::dim(&format!(" (subagent: {model})")))
            .unwrap_or_default();
        lines.push(format!("Models:    {model_label}{subagent}"));
    }

    if info.tokamak_mode && !info.tags.is_empty() {
        lines.push(format!("Tags:      {}", info.tags.join(", ")));
    }

    lines.push(format!(
        "Usage:     {}",
        if info.tokamak_mode {
            "recorded by the Tokamak router"
        } else {
            "not recorded (native)"
        }
    ));

    if let Some(pin) = &info.claude_pin {
        let installed_label = pin
            .installed_version
            .clone()
            .unwrap_or_else(|| "not installed".to_string());
        let status = if pin.skipped {
            style::yellow(&format!("pin disabled — using {installed_label}"))
        } else if pin.installed_version.as_deref() == Some(pin.pinned_version.as_str()) {
            style::green(&format!("{} (matched)", pin.pinned_version))
        } else {
            style::yellow(&format!(
                "{installed_label} → will pin {}",
                pin.pinned_version
            ))
        };
        lines.push(format!(
            "Claude:    {status}{}",
            style::dim(&format!(" [{}]", pin.source.as_str()))
        ));
    }

    lines
}

pub fn print_preflight(info: &PreflightInfo) {
    for line in build_preflight_lines(info) {
        log_info(&format!("  {line}"));
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn renders_the_matrix_for_both_modes() {
        let tokamak = build_preflight_lines(&PreflightInfo {
            tokamak_mode: true,
            api_endpoint: Some("https://gateway.example.com".to_string()),
            model_label: Some("minimaxai/minimax-m2.7".to_string()),
            subagent_model: Some("minimaxai/minimax-m2.7".to_string()),
            claude_pin: Some(ClaudePinPreflight {
                pinned_version: "2.1.198".to_string(),
                installed_version: Some("2.1.198".to_string()),
                source: PinSource::Default,
                skipped: false,
            }),
            tags: Vec::new(),
        });
        assert!(tokamak[0].contains("tokamak router → https://gateway.example.com"));
        assert!(tokamak[1].contains("minimaxai/minimax-m2.7"));
        assert!(tokamak[2].contains("recorded by the Tokamak router"));
        assert!(tokamak[3].contains("matched"));
        assert!(tokamak[3].contains("[default]"));

        let native = build_preflight_lines(&PreflightInfo {
            tokamak_mode: false,
            api_endpoint: None,
            model_label: None,
            subagent_model: None,
            claude_pin: Some(ClaudePinPreflight {
                pinned_version: "2.1.198".to_string(),
                installed_version: None,
                source: PinSource::Manifest,
                skipped: false,
            }),
            tags: vec!["exp-42".to_string()],
        });
        assert!(native[0].contains("native Claude auth"));
        assert!(native[1].contains("not recorded (native)"));
        assert!(native[2].contains("not installed → will pin 2.1.198"));

        let skipped = build_preflight_lines(&PreflightInfo {
            tokamak_mode: false,
            api_endpoint: None,
            model_label: None,
            subagent_model: None,
            claude_pin: Some(ClaudePinPreflight {
                pinned_version: "2.1.198".to_string(),
                installed_version: Some("3.0.0".to_string()),
                source: PinSource::Override,
                skipped: true,
            }),
            tags: Vec::new(),
        });
        assert!(skipped[2].contains("pin disabled — using 3.0.0"));
        // Native Claude never reaches Tokamak, so its tags are not shown.
        assert!(!native.iter().any(|line| line.starts_with("Tags:")));

        let tagged = build_preflight_lines(&PreflightInfo {
            tokamak_mode: true,
            api_endpoint: Some("https://gateway.example.com".to_string()),
            model_label: None,
            subagent_model: None,
            claude_pin: None,
            tags: vec!["exp-42".to_string(), "team:robotics".to_string()],
        });
        assert_eq!(tagged[1], "Tags:      exp-42, team:robotics");
    }
}
