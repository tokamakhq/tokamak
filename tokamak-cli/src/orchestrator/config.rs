// config.yaml parsing, session management, global-dir init.
// Port of src/orchestrator/config.ts.

use std::collections::BTreeMap;
use std::path::{Path, PathBuf};

use serde_yaml::Value as Yaml;

use crate::orchestrator::templates::{install_default_templates, sync_skills};
use crate::orchestrator::types::{
    CycleStepConfig, HookDefinition, HookEntry, LimitsConfig, ModelProfile, OrchestratorConfig,
    SessionInfo, SessionMeta, StepConfig,
};
use crate::ui::logger::log_warning;

pub const PLAN_FILENAME: &str = "PLAN.md";
pub const CHECKLIST_FILENAME: &str = "CHECKLIST.json";
pub const METRICS_FILENAME: &str = "metrics.jsonl";
pub const RUNS_SUBDIR: &str = "runs";
pub const CONFIG_FILENAME: &str = "config.yaml";
pub const SESSION_META_FILE: &str = "session.json";
pub const CHECKPOINT_FILENAME: &str = "checkpoint.json";
pub const HISTORY_DIR: &str = "history";
pub const TEMPLATES_SUBDIR: &str = "templates";
pub const SKILLS_SUBDIR: &str = "skills";

pub const DEFAULT_MAX_RETRIES: u32 = 2;
pub const DEFAULT_MAX_CONTEXT_CHARS: usize = 100_000;
pub const DEFAULT_PER_AGENT_TIMEOUT_SECONDS: u64 = 1800;
pub const DEFAULT_MAX_PARALLEL: usize = 5;
pub const MAX_TASK_RETRIES: u32 = 2;
pub const MAX_PHASE_PLANNER_ATTEMPTS: u32 = 2;
pub const DEFAULT_PROFILE_NAME: &str = "default";
pub const TEMPLATE_WORKER: &str = "worker";
pub const PLANNING_TEMPLATES: [&str; 2] = ["planner", "phase_planner"];

/// ~/.tokamak/orchestrator — config, templates, skills, sessions. Lives under the
/// band's config dir (`~/.tokamak-stag/orchestrator` for `tokamak-stag`), so
/// sessions and templates are isolated per band like everything else there.
pub fn global_orchestrator_dir() -> PathBuf {
    crate::config::config_dir().join("orchestrator")
}

pub fn sessions_dir() -> PathBuf {
    global_orchestrator_dir().join("sessions")
}

pub fn default_config_yaml() -> String {
    r#"# tokamak orchestrator v2 configuration
#
# The planner does its own research and creates CHECKLIST.json with phases.
# Validators and shell checks are decided by the planner via cycle_config.
setup:
  - template: planner

cycle:
  worker:
    template: worker
    turns: 1
  validators: []

profiles:
  default: {}

max_retries: 2
max_context_chars: 100000
limits:
  max_duration_hours: 24.0
  per_agent_timeout_seconds: 1800       # worker/validator/setup agent timeout (30 min)

# hooks — run shell commands at orchestrator events (observational only)
# hook_definitions:
#   notify_slack:
#     command: "~/.tokamak/orchestrator/hooks/notify-slack.sh"
#     timeout: 15
# hooks:
#   on_run_complete:
#     - command: "echo done"
#   on_error:
#     - hook: notify_slack
"#
    .to_string()
}

// ── YAML parsing ─────────────────────────────────────────────────────

/// Replace $ENV_VAR / ${ENV_VAR} with environment values, warning on unset.
fn interpolate_env(value: &str) -> String {
    let bytes = value.as_bytes();
    let mut out = String::with_capacity(value.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] != b'$' {
            out.push(bytes[i] as char);
            i += 1;
            continue;
        }
        // ${NAME}
        if i + 1 < bytes.len() && bytes[i + 1] == b'{' {
            if let Some(end) = value[i + 2..].find('}') {
                let name = &value[i + 2..i + 2 + end];
                push_env(&mut out, name, &value[i..i + 3 + end]);
                i += 3 + end;
                continue;
            }
        }
        // $NAME
        let start = i + 1;
        let mut end = start;
        while end < bytes.len()
            && (bytes[end].is_ascii_alphanumeric() || bytes[end] == b'_')
            && !(end == start && bytes[end].is_ascii_digit())
        {
            end += 1;
        }
        if end > start {
            let name = &value[start..end];
            push_env(&mut out, name, &value[i..end]);
            i = end;
        } else {
            out.push('$');
            i += 1;
        }
    }
    out
}

fn push_env(out: &mut String, name: &str, reference: &str) {
    match std::env::var(name) {
        Ok(env_value) => out.push_str(&env_value),
        Err(_) => log_warning(&format!(
            "environment variable '{name}' is not set (referenced as {reference})"
        )),
    }
}

fn yaml_str(value: &Yaml, key: &str) -> Option<String> {
    value.get(key).and_then(Yaml::as_str).map(str::to_string)
}

fn parse_step(value: &Yaml) -> StepConfig {
    StepConfig {
        template: yaml_str(value, "template").unwrap_or_default(),
        turns: value.get("turns").and_then(Yaml::as_u64).map(|n| n as u32),
        profile: yaml_str(value, "profile"),
        can_run_commands: value.get("can_run_commands").and_then(Yaml::as_bool),
        can_install_tools: value.get("can_install_tools").and_then(Yaml::as_bool),
        tools_to_run: value
            .get("tools_to_run")
            .and_then(Yaml::as_sequence)
            .map(|seq| {
                seq.iter()
                    .filter_map(Yaml::as_str)
                    .map(str::to_string)
                    .collect()
            }),
    }
}

fn parse_steps(value: Option<&Yaml>) -> Vec<StepConfig> {
    value
        .and_then(Yaml::as_sequence)
        .map(|seq| seq.iter().map(parse_step).collect())
        .unwrap_or_default()
}

fn parse_hook_entry(value: &Yaml) -> HookEntry {
    HookEntry {
        command: yaml_str(value, "command"),
        hook: yaml_str(value, "hook"),
        timeout: value.get("timeout").and_then(Yaml::as_u64),
    }
}

pub fn parse_config(config_path: &Path) -> Result<OrchestratorConfig, String> {
    let raw = std::fs::read_to_string(config_path).map_err(|err| err.to_string())?;
    let data: Yaml = serde_yaml::from_str(&raw).map_err(|err| err.to_string())?;

    let mut profiles: BTreeMap<String, ModelProfile> = BTreeMap::new();
    if let Some(map) = data.get("profiles").and_then(Yaml::as_mapping) {
        for (name, pdata) in map {
            let Some(name) = name.as_str() else { continue };
            let mut env = BTreeMap::new();
            if let Some(env_map) = pdata.get("env").and_then(Yaml::as_mapping) {
                for (key, value) in env_map {
                    if let (Some(key), Some(value)) = (key.as_str(), value.as_str()) {
                        env.insert(key.to_string(), interpolate_env(value));
                    }
                }
            }
            let unset_env = pdata
                .get("unset_env")
                .and_then(Yaml::as_sequence)
                .map(|seq| {
                    seq.iter()
                        .filter_map(Yaml::as_str)
                        .map(str::to_string)
                        .collect()
                })
                .unwrap_or_default();
            profiles.insert(
                name.to_string(),
                ModelProfile {
                    name: name.to_string(),
                    env,
                    unset_env,
                    ..Default::default()
                },
            );
        }
    }
    if profiles.is_empty() {
        profiles.insert(
            DEFAULT_PROFILE_NAME.to_string(),
            ModelProfile {
                name: DEFAULT_PROFILE_NAME.to_string(),
                ..Default::default()
            },
        );
    }

    let cycle_data = data.get("cycle");
    let worker = cycle_data
        .and_then(|c| c.get("worker"))
        .map(parse_step)
        .unwrap_or(StepConfig {
            template: TEMPLATE_WORKER.to_string(),
            turns: Some(1),
            ..Default::default()
        });
    let validators = parse_steps(cycle_data.and_then(|c| c.get("validators")));

    let mut hook_definitions = BTreeMap::new();
    if let Some(map) = data.get("hook_definitions").and_then(Yaml::as_mapping) {
        for (name, def) in map {
            let (Some(name), Some(command)) = (name.as_str(), yaml_str(def, "command")) else {
                continue;
            };
            hook_definitions.insert(
                name.to_string(),
                HookDefinition {
                    command,
                    timeout: def.get("timeout").and_then(Yaml::as_u64),
                },
            );
        }
    }

    let mut hooks = BTreeMap::new();
    if let Some(map) = data.get("hooks").and_then(Yaml::as_mapping) {
        for (event, entries) in map {
            let (Some(event), Some(entries)) = (event.as_str(), entries.as_sequence()) else {
                continue;
            };
            hooks.insert(
                event.to_string(),
                entries.iter().map(parse_hook_entry).collect(),
            );
        }
    }

    let limits = data.get("limits");
    Ok(OrchestratorConfig {
        setup: {
            let steps = parse_steps(data.get("setup"));
            if steps.is_empty() {
                vec![StepConfig {
                    template: "planner".to_string(),
                    ..Default::default()
                }]
            } else {
                steps
            }
        },
        cycle: CycleStepConfig { worker, validators },
        cleanup: parse_steps(data.get("cleanup")),
        profiles,
        max_retries: data
            .get("max_retries")
            .and_then(Yaml::as_u64)
            .map(|n| n as u32)
            .unwrap_or(DEFAULT_MAX_RETRIES),
        max_context_chars: data
            .get("max_context_chars")
            .and_then(Yaml::as_u64)
            .map(|n| n as usize)
            .unwrap_or(DEFAULT_MAX_CONTEXT_CHARS),
        limits: LimitsConfig {
            max_duration_hours: limits
                .and_then(|l| l.get("max_duration_hours"))
                .and_then(Yaml::as_f64),
            per_agent_timeout_seconds: limits
                .and_then(|l| l.get("per_agent_timeout_seconds"))
                .and_then(Yaml::as_u64)
                .unwrap_or(DEFAULT_PER_AGENT_TIMEOUT_SECONDS),
        },
        verbose: false,
        work_dir: yaml_str(&data, "work_dir").unwrap_or_else(|| ".".to_string()),
        session_dir: None,
        plan_path: yaml_str(&data, "plan_path"),
        hooks,
        hook_definitions,
    })
}

pub fn default_config() -> OrchestratorConfig {
    let mut profiles = BTreeMap::new();
    profiles.insert(
        DEFAULT_PROFILE_NAME.to_string(),
        ModelProfile {
            name: DEFAULT_PROFILE_NAME.to_string(),
            ..Default::default()
        },
    );
    OrchestratorConfig {
        setup: vec![StepConfig {
            template: "planner".to_string(),
            ..Default::default()
        }],
        cycle: CycleStepConfig {
            worker: StepConfig {
                template: TEMPLATE_WORKER.to_string(),
                turns: Some(1),
                ..Default::default()
            },
            validators: Vec::new(),
        },
        cleanup: Vec::new(),
        profiles,
        max_retries: DEFAULT_MAX_RETRIES,
        max_context_chars: DEFAULT_MAX_CONTEXT_CHARS,
        limits: LimitsConfig {
            max_duration_hours: None,
            per_agent_timeout_seconds: DEFAULT_PER_AGENT_TIMEOUT_SECONDS,
        },
        verbose: false,
        work_dir: ".".to_string(),
        session_dir: None,
        plan_path: None,
        hooks: BTreeMap::new(),
        hook_definitions: BTreeMap::new(),
    }
}

/// Global config first, project-local .tokamak/orchestrator/config.yaml second.
pub fn discover_config(start_dir: &Path) -> Option<PathBuf> {
    let global = global_orchestrator_dir().join(CONFIG_FILENAME);
    if global.exists() {
        return Some(global);
    }
    let local = start_dir
        .join(".tokamak")
        .join("orchestrator")
        .join(CONFIG_FILENAME);
    if local.exists() {
        return Some(local);
    }
    None
}

pub fn load_config(config_path: Option<&Path>) -> OrchestratorConfig {
    let path = match config_path {
        Some(p) if p.exists() => Some(p.to_path_buf()),
        _ => discover_config(Path::new(".")),
    };
    if let Some(path) = path {
        match parse_config(&path) {
            Ok(config) => return config,
            Err(err) => log_warning(&format!(
                "Could not parse {} ({err}); using defaults",
                path.display()
            )),
        }
    }
    default_config()
}

pub fn validate_config(config: &OrchestratorConfig) -> Vec<String> {
    let mut errors = Vec::new();
    if config.cycle.worker.turns.unwrap_or(1) < 1 {
        errors.push("cycle.worker.turns must be >= 1".to_string());
    }
    let mut check = |kind: &str, step: &StepConfig| {
        if let Some(profile) = &step.profile {
            if !config.profiles.contains_key(profile) {
                errors.push(format!(
                    "{kind} '{}' references unknown profile '{profile}'",
                    step.template
                ));
            }
        }
    };
    for step in &config.setup {
        check("setup step", step);
    }
    check("cycle.worker", &config.cycle.worker);
    for validator in &config.cycle.validators {
        check("validator", validator);
    }
    for step in &config.cleanup {
        check("cleanup step", step);
    }
    errors
}

pub struct CliOverrides {
    pub worker_turns: Option<u32>,
    pub no_validators: bool,
    pub no_planning: bool,
    pub max_hours: Option<f64>,
    pub verbose: bool,
    pub plan_path: Option<String>,
}

pub fn merge_cli_overrides(config: &mut OrchestratorConfig, overrides: &CliOverrides) {
    if let Some(turns) = overrides.worker_turns {
        config.cycle.worker.turns = Some(turns);
    }
    if overrides.no_validators {
        config.cycle.validators.clear();
    }
    if overrides.no_planning {
        config
            .setup
            .retain(|s| !PLANNING_TEMPLATES.contains(&s.template.as_str()));
    }
    if let Some(hours) = overrides.max_hours {
        config.limits.max_duration_hours = Some(hours);
    }
    if overrides.verbose {
        config.verbose = true;
    }
    if let Some(plan) = &overrides.plan_path {
        config.plan_path = Some(plan.clone());
    }
}

// ── Sessions ─────────────────────────────────────────────────────────

const ADJECTIVES: [&str; 30] = [
    "bold", "calm", "cool", "dark", "fast", "keen", "loud", "pure", "rare", "warm", "blue", "gold",
    "iron", "jade", "ruby", "sage", "teal", "wild", "wise", "zany", "deep", "fair", "grim", "hazy",
    "icy", "lazy", "mild", "pale", "soft", "true",
];
const NOUNS: [&str; 30] = [
    "fox", "owl", "elk", "bee", "ant", "ray", "gem", "orb", "arc", "oak", "wolf", "hawk", "bear",
    "lynx", "crow", "frog", "moth", "swan", "wren", "dove", "pine", "reef", "star", "moon", "lake",
    "peak", "cave", "vale", "dune", "fern",
];

fn generate_session_name() -> String {
    use rand::Rng;
    let mut rng = rand::thread_rng();
    format!(
        "{}-{}-{}",
        ADJECTIVES[rng.gen_range(0..ADJECTIVES.len())],
        NOUNS[rng.gen_range(0..NOUNS.len())],
        rng.gen_range(10..100)
    )
}

fn now_iso() -> String {
    chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Millis, true)
}

fn read_session_meta(session_dir: &Path) -> Option<SessionMeta> {
    let text = std::fs::read_to_string(session_dir.join(SESSION_META_FILE)).ok()?;
    serde_json::from_str(&text).ok()
}

/// Create ~/.tokamak/orchestrator/sessions/<random-name>/ stamped with the
/// workDir it belongs to.
pub fn create_session() -> Result<PathBuf, String> {
    let sessions = sessions_dir();
    std::fs::create_dir_all(&sessions).map_err(|err| err.to_string())?;

    let mut session_dir = sessions.join(generate_session_name());
    let mut attempts = 0;
    while session_dir.exists() && attempts < 10 {
        session_dir = sessions.join(generate_session_name());
        attempts += 1;
    }
    std::fs::create_dir_all(&session_dir).map_err(|err| err.to_string())?;

    let now = now_iso();
    let meta = SessionMeta {
        created_at: now.clone(),
        last_used_at: now,
        work_dir: std::env::current_dir()
            .map(|p| p.display().to_string())
            .unwrap_or_default(),
    };
    let json = serde_json::to_string_pretty(&meta).map_err(|err| err.to_string())?;
    std::fs::write(session_dir.join(SESSION_META_FILE), json).map_err(|err| err.to_string())?;
    Ok(session_dir)
}

pub fn touch_session(session_dir: &Path) {
    let Some(mut meta) = read_session_meta(session_dir) else {
        return;
    };
    meta.last_used_at = now_iso();
    if let Ok(json) = serde_json::to_string_pretty(&meta) {
        let _ = std::fs::write(session_dir.join(SESSION_META_FILE), json);
    }
}

fn count_runs(runs_path: &Path) -> (usize, String) {
    let mut count = 0;
    let mut latest = std::time::SystemTime::UNIX_EPOCH;
    if let Ok(entries) = std::fs::read_dir(runs_path) {
        for entry in entries.flatten() {
            let name = entry.file_name();
            let Some(name) = name.to_str() else { continue };
            if !name.starts_with("run-") {
                continue;
            }
            let is_run = name.ends_with(".md")
                || name.ends_with(".json")
                || entry.file_type().map(|t| t.is_dir()).unwrap_or(false);
            if is_run {
                count += 1;
                if let Ok(meta) = entry.metadata() {
                    if let Ok(modified) = meta.modified() {
                        latest = latest.max(modified);
                    }
                }
            }
        }
    }
    let last_run_at = if count > 0 {
        chrono::DateTime::<chrono::Utc>::from(latest)
            .format("%Y-%m-%d")
            .to_string()
    } else {
        String::new()
    };
    (count, last_run_at)
}

/// Sessions created from the current workDir, newest-first by last use.
pub fn list_sessions() -> Vec<SessionInfo> {
    let sessions = sessions_dir();
    let cwd = std::env::current_dir()
        .map(|p| p.display().to_string())
        .unwrap_or_default();

    let mut result = Vec::new();
    let Ok(entries) = std::fs::read_dir(&sessions) else {
        return result;
    };
    for entry in entries.flatten() {
        if !entry.file_type().map(|t| t.is_dir()).unwrap_or(false) {
            continue;
        }
        let path = entry.path();
        let Some(meta) = read_session_meta(&path) else {
            continue;
        };
        if meta.work_dir != cwd {
            continue;
        }

        let runs_path = path.join(RUNS_SUBDIR);
        let (run_count, last_run_at) = count_runs(&runs_path);

        let completed = std::fs::read_to_string(runs_path.join(CHECKPOINT_FILENAME))
            .ok()
            .and_then(|text| serde_json::from_str::<serde_json::Value>(&text).ok())
            .map(|cp| {
                cp.get("completed").and_then(serde_json::Value::as_bool) == Some(true)
                    || cp.get("exitApproved").and_then(serde_json::Value::as_bool) == Some(true)
            })
            .unwrap_or(false);

        result.push(SessionInfo {
            name: entry.file_name().to_string_lossy().to_string(),
            path: path.display().to_string(),
            run_count,
            last_run_at,
            last_used_at: meta.last_used_at.clone(),
            has_plan: path.join(PLAN_FILENAME).exists(),
            completed,
        });
    }
    result.sort_by(|a, b| b.last_used_at.cmp(&a.last_used_at));
    result
}

pub fn get_latest_session() -> Option<PathBuf> {
    list_sessions().first().map(|s| PathBuf::from(&s.path))
}

pub fn get_runs_dir(config: &OrchestratorConfig) -> PathBuf {
    match &config.session_dir {
        Some(session_dir) => Path::new(session_dir).join(RUNS_SUBDIR),
        None => Path::new(&config.work_dir).join(RUNS_SUBDIR),
    }
}

/// Ensure ~/.tokamak/orchestrator exists with config.yaml, templates, skills.
pub fn init_orchestrator() -> Result<PathBuf, String> {
    let dir = global_orchestrator_dir();
    std::fs::create_dir_all(&dir).map_err(|err| err.to_string())?;

    let config_path = dir.join(CONFIG_FILENAME);
    if !config_path.exists() {
        std::fs::write(&config_path, default_config_yaml()).map_err(|err| err.to_string())?;
    }

    install_default_templates(&dir)?;
    sync_skills(&dir)?;
    Ok(dir)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_the_default_config_yaml() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.yaml");
        std::fs::write(&path, default_config_yaml()).unwrap();
        let config = parse_config(&path).unwrap();
        assert_eq!(config.setup.len(), 1);
        assert_eq!(config.setup[0].template, "planner");
        assert_eq!(config.cycle.worker.template, "worker");
        assert_eq!(config.cycle.worker.turns, Some(1));
        assert!(config.cycle.validators.is_empty());
        assert_eq!(config.max_retries, 2);
        assert_eq!(config.limits.per_agent_timeout_seconds, 1800);
        assert_eq!(config.limits.max_duration_hours, Some(24.0));
        assert!(config.profiles.contains_key("default"));
        assert!(validate_config(&config).is_empty());
    }

    #[test]
    fn profile_env_interpolates_and_unknown_profile_errors() {
        std::env::set_var("TOKAMAK_ORCH_TEST_VAR", "resolved");
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.yaml");
        std::fs::write(
            &path,
            r#"
cycle:
  worker:
    template: worker
    profile: missing
profiles:
  fast:
    env:
      ANTHROPIC_MODEL: "$TOKAMAK_ORCH_TEST_VAR/${TOKAMAK_ORCH_TEST_VAR}"
    unset_env: [OLD_KEY]
"#,
        )
        .unwrap();
        let config = parse_config(&path).unwrap();
        let profile = &config.profiles["fast"];
        assert_eq!(profile.env["ANTHROPIC_MODEL"], "resolved/resolved");
        assert_eq!(profile.unset_env, vec!["OLD_KEY".to_string()]);

        let errors = validate_config(&config);
        assert!(errors
            .iter()
            .any(|e| e.contains("unknown profile 'missing'")));
        std::env::remove_var("TOKAMAK_ORCH_TEST_VAR");
    }

    #[test]
    fn overrides_apply_like_the_ts_flags() {
        let mut config = default_config();
        merge_cli_overrides(
            &mut config,
            &CliOverrides {
                worker_turns: Some(3),
                no_validators: true,
                no_planning: true,
                max_hours: Some(2.5),
                verbose: true,
                plan_path: Some("PLAN.md".to_string()),
            },
        );
        assert_eq!(config.cycle.worker.turns, Some(3));
        assert!(config.cycle.validators.is_empty());
        assert!(
            config.setup.is_empty(),
            "planner steps removed by --no-setup"
        );
        assert_eq!(config.limits.max_duration_hours, Some(2.5));
        assert!(config.verbose);
        assert_eq!(config.plan_path.as_deref(), Some("PLAN.md"));
    }
}
