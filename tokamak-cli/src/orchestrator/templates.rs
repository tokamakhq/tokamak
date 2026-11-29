// Template install, 3-tier lookup, {var} rendering, step-setting resolution.
// Port of src/orchestrator/templates.ts (+ skills.ts sync).

use std::collections::BTreeMap;
use std::path::{Path, PathBuf};

use serde_yaml::Value as Yaml;

use crate::orchestrator::config::{
    global_orchestrator_dir, CONFIG_FILENAME, DEFAULT_PROFILE_NAME, SKILLS_SUBDIR, TEMPLATES_SUBDIR,
};
use crate::orchestrator::embedded::{EMBEDDED_SKILLS, EMBEDDED_TEMPLATES};
use crate::orchestrator::types::StepConfig;
use crate::ui::logger::log_warning;

pub const PROMPT_FILENAME: &str = "prompt.md";

pub const VERDICT_FORMAT: &str = r#"## Required Output Format

You MUST end your response with a verdict in this exact format:

## Verdict
**VERDICT: [PASS/FAIL]**
**CONFIDENCE: [HIGH/MEDIUM/LOW]**
**REASON:** One sentence explaining the verdict

## Issues Found
- Issue 1: description
- Issue 2: description
(or "None" if no issues)"#;

/// Sync built-in templates into <global>/templates/. Built-ins are always
/// overwritten so they track the CLI version; unknown (user-created) template
/// directories are never touched.
pub fn install_default_templates(global_dir: &Path) -> Result<(), String> {
    let user_dir = global_dir.join(TEMPLATES_SUBDIR);
    for (name, file, content) in EMBEDDED_TEMPLATES {
        let dir = user_dir.join(name);
        std::fs::create_dir_all(&dir).map_err(|err| err.to_string())?;
        std::fs::write(dir.join(file), content).map_err(|err| err.to_string())?;
    }
    Ok(())
}

/// Sync built-in skills into <global>/skills/ (referenced by {skills_dir}).
/// Some skills carry more than a SKILL.md — plan_verification ships the
/// validate_checklist.py the planner templates tell agents to run.
pub fn sync_skills(global_dir: &Path) -> Result<(), String> {
    let skills_dir = global_dir.join(SKILLS_SUBDIR);
    for (name, file, content) in EMBEDDED_SKILLS {
        let dir = skills_dir.join(name);
        std::fs::create_dir_all(&dir).map_err(|err| err.to_string())?;
        std::fs::write(dir.join(file), content).map_err(|err| err.to_string())?;
    }
    Ok(())
}

/// 3-tier lookup: project-local .tokamak/templates/, then the user's global
/// dir. The embedded copy is the final fallback (the "package" tier — a
/// compiled binary has no package directory on disk).
fn template_dirs(template_name: &str, work_dir: &Path) -> Vec<PathBuf> {
    let mut dirs = Vec::new();
    let project = work_dir.join(".tokamak").join(TEMPLATES_SUBDIR);
    if project.exists() {
        dirs.push(project.join(template_name));
    }
    dirs.push(
        global_orchestrator_dir()
            .join(TEMPLATES_SUBDIR)
            .join(template_name),
    );
    dirs
}

fn embedded_template_file(template_name: &str, file: &str) -> Option<&'static str> {
    EMBEDDED_TEMPLATES
        .iter()
        .find(|(name, fname, _)| *name == template_name && *fname == file)
        .map(|(_, _, content)| *content)
}

pub fn template_has_prompt(template_name: &str, work_dir: &Path) -> bool {
    for dir in template_dirs(template_name, work_dir) {
        if dir.join(PROMPT_FILENAME).exists() {
            return true;
        }
    }
    embedded_template_file(template_name, PROMPT_FILENAME).is_some()
}

// ── Template config.yaml ─────────────────────────────────────────────

#[derive(Debug, Clone, Default)]
pub struct TemplateSettings {
    pub profile: Option<String>,
    pub can_run_commands: bool,
    pub can_install_tools: bool,
    pub tools_to_run: Vec<String>,
    /// Declared by validator templates (config.yaml `expects_verdict`). The
    /// engine extracts a verdict from every validator run regardless, so this
    /// is contract documentation — the embedded-template test asserts it.
    #[allow(dead_code)]
    pub expects_verdict: bool,
}

fn parse_template_config(raw: &str) -> TemplateSettings {
    let data: Yaml = match serde_yaml::from_str(raw) {
        Ok(data) => data,
        Err(_) => return TemplateSettings::default(),
    };
    let permissions = data.get("permissions");
    let defaults = data.get("defaults");
    TemplateSettings {
        profile: defaults
            .and_then(|d| d.get("profile"))
            .and_then(Yaml::as_str)
            .map(str::to_string),
        can_run_commands: permissions
            .and_then(|p| p.get("can_run_commands"))
            .and_then(Yaml::as_bool)
            .unwrap_or(false),
        can_install_tools: permissions
            .and_then(|p| p.get("can_install_tools"))
            .and_then(Yaml::as_bool)
            .unwrap_or(false),
        tools_to_run: data
            .get("tools_to_run")
            .and_then(Yaml::as_sequence)
            .map(|seq| {
                seq.iter()
                    .filter_map(Yaml::as_str)
                    .map(str::to_string)
                    .collect()
            })
            .unwrap_or_default(),
        expects_verdict: data
            .get("expects_verdict")
            .and_then(Yaml::as_bool)
            .unwrap_or(false),
    }
}

pub fn load_template_settings(template_name: &str, work_dir: &Path) -> TemplateSettings {
    for dir in template_dirs(template_name, work_dir) {
        let path = dir.join(CONFIG_FILENAME);
        if let Ok(raw) = std::fs::read_to_string(&path) {
            return parse_template_config(&raw);
        }
    }
    match embedded_template_file(template_name, CONFIG_FILENAME) {
        Some(raw) => parse_template_config(raw),
        None => TemplateSettings::default(),
    }
}

/// Effective settings: explicit step values win over template defaults.
pub struct ResolvedStep {
    pub profile: String,
    pub can_run_commands: bool,
    pub can_install_tools: bool,
    pub tools_to_run: Vec<String>,
}

pub fn resolve_step_settings(step: &StepConfig, work_dir: &Path) -> ResolvedStep {
    let template = load_template_settings(&step.template, work_dir);
    ResolvedStep {
        profile: step
            .profile
            .clone()
            .or(template.profile)
            .unwrap_or_else(|| DEFAULT_PROFILE_NAME.to_string()),
        can_run_commands: step.can_run_commands.unwrap_or(template.can_run_commands),
        can_install_tools: step.can_install_tools.unwrap_or(template.can_install_tools),
        tools_to_run: step.tools_to_run.clone().unwrap_or(template.tools_to_run),
    }
}

pub fn build_tools_section(step: &ResolvedStep) -> String {
    let mut lines = Vec::new();
    lines.push(if step.can_run_commands {
        "- You CAN run CLI commands to check code quality"
    } else {
        "- You CANNOT run CLI commands"
    });
    lines.push(if step.can_install_tools {
        "- You CAN install tools if needed (pip install, npm install)"
    } else {
        "- You CANNOT install new tools"
    });
    let tools_line;
    if !step.tools_to_run.is_empty() {
        let tools: Vec<String> = step.tools_to_run.iter().map(|t| format!("`{t}`")).collect();
        tools_line = format!("- Suggested tools to run: {}", tools.join(", "));
        lines.push(&tools_line);
    }
    lines.push("- You CANNOT modify or fix code - only report issues");
    lines.join("\n")
}

// ── Rendering ────────────────────────────────────────────────────────

/// Replace {variable} placeholders; unresolved placeholders are stripped and
/// warned about, exactly like the TS renderer.
pub fn render_template(
    template_name: &str,
    vars: &BTreeMap<&str, String>,
    work_dir: &Path,
) -> Result<String, String> {
    let mut prompt = String::new();
    for dir in template_dirs(template_name, work_dir) {
        if let Ok(content) = std::fs::read_to_string(dir.join(PROMPT_FILENAME)) {
            prompt = content;
            break;
        }
    }
    if prompt.is_empty() {
        prompt = embedded_template_file(template_name, PROMPT_FILENAME)
            .map(str::to_string)
            .ok_or_else(|| {
                format!(
                    "Template '{template_name}' not found. Run 'tokamak orchestrate' to auto-install default templates."
                )
            })?;
    }

    let mut missing: Vec<String> = Vec::new();
    let rendered = replace_placeholders(&prompt, |key| match vars.get(key) {
        Some(value) => Some(value.clone()),
        None => {
            missing.push(key.to_string());
            Some(String::new())
        }
    });
    if !missing.is_empty() {
        missing.sort();
        missing.dedup();
        log_warning(&format!(
            "Template '{template_name}' has unresolved variables: {}",
            missing.join(", ")
        ));
    }
    Ok(rendered)
}

/// Replace `{word}` placeholders using the callback; anything else, including
/// braces around non-word content (JSON examples in prompts), stays verbatim.
fn replace_placeholders<F: FnMut(&str) -> Option<String>>(input: &str, mut lookup: F) -> String {
    let bytes = input.as_bytes();
    let mut out = String::with_capacity(input.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'{' {
            let start = i + 1;
            let mut end = start;
            while end < bytes.len() && (bytes[end].is_ascii_alphanumeric() || bytes[end] == b'_') {
                end += 1;
            }
            if end > start && end < bytes.len() && bytes[end] == b'}' {
                let key = &input[start..end];
                if let Some(value) = lookup(key) {
                    out.push_str(&value);
                    i = end + 1;
                    continue;
                }
            }
        }
        // Advance one whole UTF-8 character, not one byte.
        let ch_len = input[i..].chars().next().map(char::len_utf8).unwrap_or(1);
        out.push_str(&input[i..i + ch_len]);
        i += ch_len;
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn embedded_templates_cover_the_engine_vocabulary() {
        for required in [
            "planner",
            "phase_planner",
            "worker",
            "conflict_resolver",
            "reviewer",
            "build_check",
        ] {
            assert!(
                embedded_template_file(required, PROMPT_FILENAME).is_some(),
                "missing embedded prompt for {required}"
            );
        }
        // Validators must carry their verdict contract.
        let settings =
            parse_template_config(embedded_template_file("reviewer", CONFIG_FILENAME).unwrap());
        assert!(settings.expects_verdict);
    }

    #[test]
    fn placeholders_render_and_json_braces_survive() {
        let mut vars = BTreeMap::new();
        vars.insert("plan_content", "THE PLAN".to_string());
        let rendered = replace_placeholders(
            "Plan: {plan_content}\nJSON: {\"key\": 1}\nUnknown: {nope}",
            |key| match key {
                "plan_content" => Some("THE PLAN".to_string()),
                _ => Some(String::new()),
            },
        );
        assert!(rendered.contains("Plan: THE PLAN"));
        assert!(
            rendered.contains("JSON: {\"key\": 1}"),
            "JSON braces must survive: {rendered}"
        );
        assert!(rendered.ends_with("Unknown: "));
    }

    #[test]
    fn step_overrides_beat_template_defaults() {
        let step = StepConfig {
            template: "worker".to_string(),
            can_run_commands: Some(false),
            ..Default::default()
        };
        let resolved = resolve_step_settings(&step, Path::new("/nonexistent"));
        assert!(!resolved.can_run_commands, "explicit step value must win");
        assert_eq!(resolved.profile, DEFAULT_PROFILE_NAME);
    }
}
