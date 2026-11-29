// The tokamak orchestrator: phase-based parallel execution of AI agents.
//
// Port of src/orchestrator/orchestrator.ts. The engine is 1:1 — planner →
// phase planner → batched workers in git worktrees → merges with a conflict
// resolver → shell-check/validator gates with fix tasks and fingerprint
// bail-outs → checkpointed resume. What did NOT come across, and why:
//
// - The Ink/React TUI and readline REPL. The engine now talks through the
//   line display (display.rs) whether interactive or piped. `--legacy-repl`
//   is gone with them.
// - Interactive plan chat. Without a plan the CLI says how to provide one
//   (--plan, or PLAN.md in the session) instead of opening a chat TUI.
// - Cloud dispatch. The server endpoints it called no longer exist; there is nothing
//   left to call.

pub mod checklist;
pub mod config;
pub mod context;
pub mod display;
pub mod embedded;
pub mod git;
pub mod hooks;
pub mod run_file;
pub mod runner;
pub mod templates;
pub mod types;

use std::collections::{BTreeMap, BTreeSet};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::Mutex;
use std::time::Instant;

use serde_json::Value;

use checklist::Checklist;
use config::{
    get_runs_dir, touch_session, validate_config, CHECKLIST_FILENAME, CHECKPOINT_FILENAME,
    DEFAULT_MAX_PARALLEL, HISTORY_DIR, MAX_PHASE_PLANNER_ATTEMPTS, MAX_TASK_RETRIES, PLAN_FILENAME,
};
use context::{build_runs_context, needs_previous_runs_context};
use display::Display;
use git::{
    begin_conflicted_merge, changed_files_summary, cleanup_orphaned_worktrees,
    commit_history_update, create_worktree, ensure_worktree_gitignore, finish_or_abort_merge,
    get_changed_files_between, get_current_branch, get_head_hash, git_commit_fallback,
    has_new_commits, is_git_repo, merge_worktree, recent_changed_files, remove_worktree,
};
use hooks::fire_hooks;
use run_file::{extract_summary, extract_verdict, write_run_folder};
use runner::{is_auth_error, run_claude, RunnerOptions};
use templates::{
    build_tools_section, render_template, resolve_step_settings, template_has_prompt,
    VERDICT_FORMAT,
};
use types::{
    Checkpoint, CycleConfig, FileChange, GateResult, ModelProfile, OrchestratorConfig, RunResult,
    RunStatus, ShellCheckResult, StepConfig, TaskItem, TaskStatus, ValidatorRunOutcome,
    WorktreeInfo,
};

use crate::platform::shell_command;

pub const NO_PLAN_ERROR: &str = "No plan found. Pass --plan <file>, or put a PLAN.md in the session directory (interactive plan chat did not survive the Rust port).";

const VALIDATOR_FEEDBACK_HEADER: &str = "## VALIDATOR FEEDBACK (FIX THESE FIRST)\n\n";
const SHELL_CHECK_TIMEOUT_SECONDS: u64 = 120;

// ── Graceful stop (SIGINT) ───────────────────────────────────────────

static STOP_REQUESTED: AtomicBool = AtomicBool::new(false);

#[cfg(unix)]
extern "C" fn on_sigint(_sig: libc::c_int) {
    if STOP_REQUESTED.swap(true, Ordering::SeqCst) {
        // Second Ctrl-C: stop waiting, exit like an uncaught SIGINT would.
        std::process::exit(130);
    }
}

fn install_stop_handler(display: &Display) {
    #[cfg(unix)]
    unsafe {
        libc::signal(libc::SIGINT, on_sigint as *const () as usize);
        display.info("Ctrl-C once for a graceful stop (checkpointed); twice to abort.");
    }
    #[cfg(not(unix))]
    let _ = display;
}

fn stop_requested() -> bool {
    STOP_REQUESTED.load(Ordering::SeqCst)
}

// ── Failure fingerprints ─────────────────────────────────────────────

/// Normalized fingerprint of a failed gate, so a retry that reproduces the
/// exact same failures bails out instead of burning more worker runs.
/// Timestamps and commit hashes are scrubbed like the TS version.
fn build_failure_fingerprint(
    shell_results: &[ShellCheckResult],
    validator_results: &[ValidatorRunOutcome],
) -> String {
    let mut parts = Vec::new();
    for r in shell_results {
        if !r.passed {
            parts.push(format!("shell:{}:{}", r.name, r.output));
        }
    }
    for vr in validator_results {
        if let Some(verdict) = &vr.verdict {
            if !verdict.passed {
                parts.push(format!("validator:{}:{}", vr.template, verdict.reason));
            }
        }
    }
    scrub_volatile(&parts.join("\n"))
}

fn scrub_volatile(input: &str) -> String {
    let mut out = String::with_capacity(input.len());
    let mut chars = input.char_indices().peekable();
    while let Some((at, ch)) = chars.next() {
        // Timestamps: 2026-01-02T03:04:05(.123Z)
        if ch.is_ascii_digit() && input[at..].len() >= 19 && looks_like_timestamp(&input[at..]) {
            let mut skip = 19;
            for c in input[at + 19..].chars() {
                if c.is_ascii_digit() || c == '.' || c == 'Z' {
                    skip += c.len_utf8();
                } else {
                    break;
                }
            }
            for _ in 0..input[at..at + skip].chars().count() - 1 {
                chars.next();
            }
            continue;
        }
        // Hex hashes 7-40 chars on word boundaries.
        if ch.is_ascii_hexdigit() && ch.is_ascii_lowercase() || ch.is_ascii_digit() {
            let start_ok = at == 0
                || !input[..at]
                    .chars()
                    .next_back()
                    .map(|c| c.is_ascii_alphanumeric())
                    .unwrap_or(false);
            if start_ok {
                let run: String = input[at..]
                    .chars()
                    .take_while(|c| c.is_ascii_hexdigit() && !c.is_ascii_uppercase())
                    .collect();
                let after = input[at + run.len()..].chars().next();
                let end_ok = !after.map(|c| c.is_ascii_alphanumeric()).unwrap_or(false);
                if (7..=40).contains(&run.len()) && end_ok {
                    for _ in 0..run.chars().count() - 1 {
                        chars.next();
                    }
                    continue;
                }
            }
        }
        out.push(ch);
    }
    out.split_whitespace().collect::<Vec<_>>().join(" ")
}

fn looks_like_timestamp(s: &str) -> bool {
    let b = s.as_bytes();
    b.len() >= 19
        && b[..4].iter().all(u8::is_ascii_digit)
        && b[4] == b'-'
        && b[5..7].iter().all(u8::is_ascii_digit)
        && b[7] == b'-'
        && b[8..10].iter().all(u8::is_ascii_digit)
        && (b[10] == b'T' || b[10] == b' ')
        && b[11..13].iter().all(u8::is_ascii_digit)
        && b[13] == b':'
        && b[14..16].iter().all(u8::is_ascii_digit)
        && b[16] == b':'
        && b[17..19].iter().all(u8::is_ascii_digit)
}

// ── Plan IO ──────────────────────────────────────────────────────────

pub fn plan_exists(config: &OrchestratorConfig) -> bool {
    if let Some(plan_path) = &config.plan_path {
        if Path::new(&config.work_dir).join(plan_path).exists() {
            return true;
        }
    }
    if let Some(session_dir) = &config.session_dir {
        if Path::new(session_dir).join(PLAN_FILENAME).exists() {
            return true;
        }
    }
    false
}

pub fn read_plan(config: &OrchestratorConfig) -> String {
    if let Some(session_dir) = &config.session_dir {
        if let Ok(content) = std::fs::read_to_string(Path::new(session_dir).join(PLAN_FILENAME)) {
            return content;
        }
    }
    if let Some(plan_path) = &config.plan_path {
        if let Ok(content) = std::fs::read_to_string(Path::new(&config.work_dir).join(plan_path)) {
            return content;
        }
    }
    String::new()
}

// ── Cycle-config validation (tools exist, templates exist) ──────────

pub fn extract_binary_from_command(command: &str) -> String {
    let mut cmd = command.trim();
    // Strip leading `cd X && `
    while let Some(rest) = cmd.strip_prefix("cd ") {
        match rest.find("&&") {
            Some(at) => cmd = rest[at + 2..].trim_start(),
            None => break,
        }
    }
    // Strip leading VAR=value assignments.
    while let Some(token_end) = cmd.find(char::is_whitespace) {
        let token = &cmd[..token_end];
        let is_assignment = token.split_once('=').map(|(name, _)| {
            !name.is_empty() && name.chars().all(|c| c.is_ascii_alphanumeric() || c == '_')
        });
        if is_assignment == Some(true) {
            cmd = cmd[token_end..].trim_start();
        } else {
            break;
        }
    }
    cmd.split_whitespace().next().unwrap_or("").to_string()
}

fn validate_cycle_config(cycle: &CycleConfig, work_dir: &Path) -> (Vec<String>, Vec<String>) {
    let mut errors = Vec::new();
    let warnings = Vec::new();
    for sc in &cycle.shell_checks {
        let label = sc.name.clone().unwrap_or_else(|| sc.command.clone());
        if sc.command.trim().is_empty() {
            errors.push(format!("Shell check '{label}': empty command"));
            continue;
        }
        let binary = extract_binary_from_command(&sc.command);
        if binary.is_empty() {
            errors.push(format!(
                "Shell check '{label}': could not extract binary from command"
            ));
            continue;
        }
        let is_runner = ["npm", "npx", "pnpm", "yarn", "bun"].contains(&binary.as_str());
        // resolve_command_path is `command -v` — existence, not `--version`,
        // which plenty of legitimate check binaries (sh, test, go vet) fail.
        if !is_runner && crate::process::resolve_command_path(&binary).is_none() {
            errors.push(format!(
                "Shell check '{label}': binary '{binary}' not found in PATH"
            ));
        }
    }
    for v in &cycle.validators {
        if v.template.trim().is_empty() {
            errors.push("Validator entry has empty template name".to_string());
            continue;
        }
        if !template_has_prompt(&v.template, work_dir) {
            errors.push(format!(
                "Validator '{}': template not found (no prompt.md)",
                v.template
            ));
        }
    }
    (errors, warnings)
}

// ── Template-run specification ───────────────────────────────────────

#[derive(Default)]
struct RunExtras {
    override_work_dir: Option<String>,
    assigned_task: String,
    commit_format: String,
    validator_feedback: String,
    phase_tasks: String,
    changed_files: String,
    conflict_files: String,
    task_id: String,
    phase_overview: String,
    previous_phases_summary: String,
    cycle_config_json: String,
    phase_id: Option<String>,
    defer_run_complete_hook: bool,
}

enum GateContext {
    Batch,
    PhaseEnd,
    Final,
}

// ── The engine ───────────────────────────────────────────────────────

pub struct Orchestrator {
    config: OrchestratorConfig,
    display: Display,
    runs_dir: PathBuf,
    run_counter: AtomicU64,
    start_time: Instant,
    prior_elapsed_seconds: f64,
    plan_content: String,
    checklist: Option<Checklist>,
    history_dir: String,
    phase_run_ids: Mutex<BTreeMap<String, BTreeSet<u64>>>,
    phase_planner_attempts: BTreeMap<String, u32>,
}

impl Orchestrator {
    pub fn new(config: OrchestratorConfig) -> Orchestrator {
        let runs_dir = get_runs_dir(&config);
        // `verbose` currently only widens logger output via TOKAMAK_DEBUG in
        // the wider CLI; the orchestrator display always prints every event.
        let display = Display::new();
        Orchestrator {
            config,
            display,
            runs_dir,
            run_counter: AtomicU64::new(0),
            start_time: Instant::now(),
            prior_elapsed_seconds: 0.0,
            plan_content: String::new(),
            checklist: None,
            history_dir: String::new(),
            phase_run_ids: Mutex::new(BTreeMap::new()),
            phase_planner_attempts: BTreeMap::new(),
        }
    }

    pub fn run(&mut self) -> Result<(), String> {
        install_stop_handler(&self.display);
        self.preflight()?;
        self.start_time = Instant::now();

        // Resume from checkpoint.
        if let Some(checkpoint) = self.load_checkpoint()? {
            self.run_counter
                .store(checkpoint.run_counter, Ordering::SeqCst);
            self.prior_elapsed_seconds = checkpoint.elapsed_seconds;
            {
                let mut map = self.phase_run_ids.lock().unwrap();
                for (phase_id, ids) in checkpoint.phase_run_ids {
                    map.insert(phase_id, ids.into_iter().collect());
                }
            }
            if checkpoint.completed || checkpoint.exit_approved {
                self.display
                    .success("Session already completed. No new work needed.");
                return Ok(());
            }
            self.display.info(&format!(
                "Resuming from checkpoint ({} runs)",
                checkpoint.run_counter
            ));
        }

        self.plan_content = read_plan(&self.config);

        let outcome = self.run_pipeline();

        // Final summary + hook, success or not.
        let total_elapsed = self.prior_elapsed_seconds + self.start_time.elapsed().as_secs_f64();
        let (verified, total) = self
            .checklist
            .as_ref()
            .map(|c| {
                let p = c.progress();
                (p.verified, p.total)
            })
            .unwrap_or((0, 0));
        self.display.info(&format!(
            "Done: {verified}/{total} tasks verified, {} runs, {:.1} minutes",
            self.run_counter.load(Ordering::SeqCst),
            total_elapsed / 60.0
        ));
        fire_hooks(
            &self.config,
            "on_pipeline_complete",
            serde_json::json!({
                "total_runs": self.run_counter.load(Ordering::SeqCst),
                "total_cycles": self.checklist.as_ref().map(|c| c.data.phases.len()).unwrap_or(0),
                "elapsed_minutes": total_elapsed / 60.0,
                "session_dir": self.config.session_dir,
            }),
        );
        outcome
    }

    fn run_pipeline(&mut self) -> Result<(), String> {
        // Phase 1: planner creates CHECKLIST.json (phase outlines + cycle_config).
        let checklist = self.run_planner_setup().map_err(|err| {
            fire_hooks(
                &self.config,
                "on_error",
                serde_json::json!({
                    "error": err,
                    "error_type": if is_auth_error(&err) { "auth" } else { "runtime" },
                    "stage": "planner_setup",
                    "session_dir": self.config.session_dir,
                }),
            );
            err
        })?;
        self.history_dir = self.create_history_dir(&checklist);
        self.checklist = Some(checklist);

        // Phase 2: per-phase planning + batched execution.
        self.run_phase_loop();

        // Phase 3: final validation with QA fix rounds.
        self.run_final_validation();
        self.save_checkpoint(true);

        // Phase 4: optional cleanup steps.
        if !self.config.cleanup.is_empty() && !stop_requested() {
            fire_hooks(
                &self.config,
                "on_cleanup_start",
                serde_json::json!({"session_dir": self.config.session_dir}),
            );
            let steps = self.config.cleanup.clone();
            for step in steps {
                if stop_requested() {
                    break;
                }
                let extras = RunExtras {
                    changed_files: changed_files_summary(Path::new(&self.config.work_dir)),
                    ..Default::default()
                };
                self.run_template(&step, None, extras);
            }
            fire_hooks(
                &self.config,
                "on_cleanup_complete",
                serde_json::json!({"session_dir": self.config.session_dir}),
            );
        }
        Ok(())
    }

    // ── Preflight ─────────────────────────────────────────────────────

    fn preflight(&mut self) -> Result<(), String> {
        config::init_orchestrator()?;

        let errors = validate_config(&self.config);
        if !errors.is_empty() {
            return Err(format!(
                "Configuration errors:\n{}",
                errors
                    .iter()
                    .map(|e| format!("  - {e}"))
                    .collect::<Vec<_>>()
                    .join("\n")
            ));
        }

        if self.config.session_dir.is_none() {
            let session = config::create_session()?;
            self.config.session_dir = Some(session.display().to_string());
            self.runs_dir = get_runs_dir(&self.config);
        }
        if let Some(session_dir) = &self.config.session_dir {
            touch_session(Path::new(session_dir));
        }

        if !plan_exists(&self.config) {
            return Err(NO_PLAN_ERROR.to_string());
        }
        // Copy the plan into the session so resume is self-contained.
        if let Some(session_dir) = &self.config.session_dir {
            let session_plan = Path::new(session_dir).join(PLAN_FILENAME);
            if !session_plan.exists() {
                let _ = std::fs::write(&session_plan, read_plan(&self.config));
            }
        }

        std::fs::create_dir_all(&self.runs_dir).map_err(|err| err.to_string())?;
        self.display.info(&format!(
            "Session: {}",
            self.config.session_dir.as_deref().unwrap_or("-")
        ));
        self.display
            .info(&format!("Runs: {}", self.runs_dir.display()));

        let work_dir = Path::new(&self.config.work_dir);
        if is_git_repo(work_dir) {
            ensure_worktree_gitignore(work_dir);
            cleanup_orphaned_worktrees(work_dir);
        }

        fire_hooks(
            &self.config,
            "on_pipeline_start",
            serde_json::json!({
                "session_dir": self.config.session_dir,
                "work_dir": self.config.work_dir,
                "plan_path": self.config.plan_path,
            }),
        );
        Ok(())
    }

    // ── Planner setup ─────────────────────────────────────────────────

    fn checklist_path(&self) -> PathBuf {
        self.runs_dir.join(CHECKLIST_FILENAME)
    }

    fn load_repaired_checklist(&self, path: &Path) -> Result<Checklist, String> {
        let text = std::fs::read_to_string(path).map_err(|err| err.to_string())?;
        let mut raw: Value = serde_json::from_str(&text).map_err(|err| err.to_string())?;
        let fixes = Checklist::repair(&mut raw);
        for fix in &fixes {
            self.display.info(&format!("Auto-repair: {fix}"));
        }
        if !fixes.is_empty() {
            let _ = std::fs::write(path, serde_json::to_string_pretty(&raw).unwrap_or_default());
        }
        let (errors, warnings) = Checklist::validate(&raw);
        for warning in warnings {
            self.display.warn(&format!("Checklist: {warning}"));
        }
        if !errors.is_empty() {
            self.display
                .warn(&format!("Checklist issues: {}", errors.join(", ")));
        }
        Checklist::from_value(&raw)
    }

    fn run_planner_setup(&mut self) -> Result<Checklist, String> {
        let checklist_path = self.checklist_path();
        if checklist_path.exists() {
            self.display.info("Loading existing CHECKLIST.json");
            return self.load_repaired_checklist(&checklist_path);
        }

        self.display.phase_header("Planning");
        fire_hooks(
            &self.config,
            "on_setup_start",
            serde_json::json!({"session_dir": self.config.session_dir}),
        );

        let planner_step = StepConfig {
            template: "planner".to_string(),
            ..Default::default()
        };
        let mut validation_feedback = String::new();

        for attempt in 1..=2 {
            self.display
                .info(&format!("Planner invocation {attempt}/2"));
            let extras = RunExtras {
                validator_feedback: validation_feedback.clone(),
                ..Default::default()
            };
            let result = self.run_template(&planner_step, None, extras);

            if result.status != RunStatus::Success {
                let message = best_error(&result);
                let auth = is_auth_error(&message);
                self.display.error(&format!(
                    "Planner attempt {attempt}/2 failed: exit={} error={}",
                    result.return_code,
                    truncate(&message, 500)
                ));
                fire_hooks(
                    &self.config,
                    "on_error",
                    serde_json::json!({
                        "error": truncate(&message, 2000),
                        "error_type": if auth { "auth" } else { "runtime" },
                        "stage": "planner_setup",
                        "attempt": attempt,
                        "return_code": result.return_code,
                        "session_dir": self.config.session_dir,
                    }),
                );
                if auth {
                    return Err(format!(
                        "Planner authentication failed: {}",
                        truncate(&message, 1000)
                    ));
                }
            }

            if !checklist_path.exists() {
                validation_feedback = format!(
                    "You did NOT create a CHECKLIST.json file.\nYou MUST write CHECKLIST.json to: {}\nCreate the file before finishing your response.",
                    checklist_path.display()
                );
                self.display
                    .warn("CHECKLIST.json not created yet, retrying...");
                continue;
            }

            let checklist = match self.load_repaired_checklist(&checklist_path) {
                Ok(checklist) => checklist,
                Err(err) => {
                    self.display
                        .warn(&format!("CHECKLIST.json is not valid JSON: {err}"));
                    validation_feedback =
                        "Your CHECKLIST.json is not valid JSON. Write valid JSON.".to_string();
                    let _ = std::fs::remove_file(&checklist_path);
                    continue;
                }
            };

            // Do the cycle-config tools actually exist here?
            let (cycle_errors, cycle_warnings) = validate_cycle_config(
                &checklist.data.cycle_config,
                Path::new(&self.config.work_dir),
            );
            for warning in cycle_warnings {
                self.display.warn(&format!("Cycle config: {warning}"));
            }
            if !cycle_errors.is_empty() && attempt < 2 {
                validation_feedback = format!(
                    "Your CHECKLIST.json has cycle_config issues that need fixing:\n{}\n\nFix these issues: install missing tools, correct commands, or use alternative checks.",
                    cycle_errors
                        .iter()
                        .map(|e| format!("- {e}"))
                        .collect::<Vec<_>>()
                        .join("\n")
                );
                self.display.warn(&format!(
                    "Cycle config validation failed, retrying: {}",
                    cycle_errors.join("; ")
                ));
                continue;
            }
            for error in &cycle_errors {
                self.display.warn(&format!("Cycle config: {error}"));
            }

            // Planner writes phase outlines only — the phase planner owns tasks.
            let mut checklist = checklist;
            let mut stripped = 0;
            for phase in &mut checklist.data.phases {
                if !phase.tasks.is_empty() {
                    self.display.info(&format!(
                        "Stripping {} planner tasks from {} (phase planner will create tasks)",
                        phase.tasks.len(),
                        phase.name
                    ));
                    stripped += phase.tasks.len();
                    phase.tasks.clear();
                }
            }
            if stripped > 0 {
                let _ = checklist.save(&checklist_path);
            }

            self.display.success(&format!(
                "CHECKLIST.json created: {} phases",
                checklist.data.phases.len()
            ));
            fire_hooks(
                &self.config,
                "on_setup_complete",
                serde_json::json!({
                    "session_dir": self.config.session_dir,
                    "phases": checklist.data.phases.len(),
                }),
            );
            return Ok(checklist);
        }

        Err("Planner failed to create any usable CHECKLIST.json after 2 attempts".to_string())
    }

    // ── Phase planner ─────────────────────────────────────────────────

    fn run_phase_planner(&mut self, phase_id: &str) {
        let (phase_overview, previous_summary, cycle_config_json, phase_name) = {
            let checklist = self.checklist.as_ref().unwrap();
            let phase = checklist.phase(phase_id).unwrap();
            (
                format!(
                    "## Phase: {} ({})\n\n{}",
                    phase.name,
                    phase.id,
                    phase
                        .description
                        .as_deref()
                        .unwrap_or("No description provided.")
                ),
                checklist.phase_summary(),
                serde_json::to_string_pretty(&checklist.data.cycle_config).unwrap_or_default(),
                phase.name.clone(),
            )
        };
        self.display
            .info(&format!("Running phase planner for: {phase_name}"));

        let step = StepConfig {
            template: "phase_planner".to_string(),
            ..Default::default()
        };
        let extras = RunExtras {
            phase_overview,
            previous_phases_summary: previous_summary,
            cycle_config_json,
            phase_id: Some(phase_id.to_string()),
            ..Default::default()
        };
        let result = self.run_template(&step, None, extras);

        if result.status != RunStatus::Success {
            let message = best_error(&result);
            self.display.error(&format!(
                "Phase planner failed for {phase_name}: exit={} error={}",
                result.return_code,
                truncate(&message, 500)
            ));
            fire_hooks(
                &self.config,
                "on_error",
                serde_json::json!({
                    "error": truncate(&message, 2000),
                    "error_type": if is_auth_error(&message) { "auth" } else { "runtime" },
                    "stage": "phase_planner",
                    "phase_id": phase_id,
                    "session_dir": self.config.session_dir,
                }),
            );
        }

        // The phase planner writes tasks into CHECKLIST.json on disk — reload
        // and adopt them for this phase.
        let checklist_path = self.checklist_path();
        if let Ok(reloaded) = self.load_repaired_checklist(&checklist_path) {
            if let Some(updated) = reloaded.phase(phase_id) {
                if !updated.tasks.is_empty() {
                    let tasks = updated.tasks.clone();
                    let count = tasks.len();
                    if let Some(checklist) = self.checklist.as_mut() {
                        if let Some(phase) =
                            checklist.data.phases.iter_mut().find(|p| p.id == phase_id)
                        {
                            phase.tasks = tasks;
                        }
                    }
                    self.display.success(&format!(
                        "Phase planner created {count} tasks for {phase_name}"
                    ));
                    return;
                }
            }
        }
        self.display.warn(&format!(
            "Phase planner did not create tasks for {phase_name}"
        ));
    }

    // ── Phase loop ────────────────────────────────────────────────────

    fn run_phase_loop(&mut self) {
        let phase_ids: Vec<String> = self
            .checklist
            .as_ref()
            .unwrap()
            .data
            .phases
            .iter()
            .map(|p| p.id.clone())
            .collect();

        for phase_id in phase_ids {
            let (phase_status, phase_name) = {
                let checklist = self.checklist.as_ref().unwrap();
                let phase = checklist.phase(&phase_id).unwrap();
                (phase.status, phase.name.clone())
            };
            if phase_status == types::PhaseStatus::Completed {
                continue;
            }
            if stop_requested() {
                self.display.warn("Graceful stop requested.");
                break;
            }
            if let Some(reason) = self.check_limits() {
                self.display.warn(&format!("Stopping: {reason}"));
                break;
            }

            // Fill tasks via the phase planner (bounded attempts).
            if !self
                .checklist
                .as_ref()
                .unwrap()
                .has_tasks_for_phase(&phase_id)
            {
                let attempts = *self.phase_planner_attempts.get(&phase_id).unwrap_or(&0);
                if attempts >= MAX_PHASE_PLANNER_ATTEMPTS {
                    self.display.warn(&format!(
                        "Skipping phase {phase_name} — phase planner failed after {attempts} attempts"
                    ));
                    continue;
                }
                self.phase_planner_attempts
                    .insert(phase_id.clone(), attempts + 1);
                self.run_phase_planner(&phase_id);
            }
            if !self
                .checklist
                .as_ref()
                .unwrap()
                .has_tasks_for_phase(&phase_id)
            {
                self.display
                    .warn(&format!("Skipping phase {phase_name} — no tasks created"));
                continue;
            }

            self.phase_run_ids
                .lock()
                .unwrap()
                .entry(phase_id.clone())
                .or_default();

            self.checklist
                .as_mut()
                .unwrap()
                .mark_phase_in_progress(&phase_id);
            self.display
                .phase_header(&format!("Phase: {phase_name} ({phase_id})"));
            self.ensure_phase_history_file(&phase_id, &phase_name);

            // Batches, in order.
            let batches = self.checklist.as_ref().unwrap().batches(&phase_id);
            let task_total: usize = batches.iter().map(Vec::len).sum();
            self.display.info(&format!(
                "{} batches, {task_total} tasks total",
                batches.len()
            ));

            for (level, batch) in batches.iter().enumerate() {
                if stop_requested() {
                    break;
                }
                let tasks: Vec<TaskItem> = batch
                    .iter()
                    .filter(|t| matches!(t.status, TaskStatus::Pending | TaskStatus::Failed))
                    .cloned()
                    .collect();
                if tasks.is_empty() {
                    continue;
                }
                let batch_id = format!("{phase_id}-B{}", level + 1);
                let task_ids: Vec<String> = tasks.iter().map(|t| t.id.clone()).collect();
                let parallel = tasks.len() > 1;
                self.display.batch_header(&batch_id, &task_ids, parallel);
                fire_hooks(
                    &self.config,
                    "on_batch_start",
                    serde_json::json!({
                        "session_dir": self.config.session_dir,
                        "batch_id": batch_id,
                        "task_ids": task_ids,
                        "parallel": parallel,
                        "level": level,
                        "cycle": phase_cycle(&phase_id),
                    }),
                );
                self.execute_batch(&tasks, &phase_id, &batch_id);
                self.save_checkpoint(false);
            }

            // Phase-end validation, then force-complete stragglers.
            self.run_phase_end_validation(&phase_id);

            {
                let stuck: Vec<String> = self
                    .checklist
                    .as_ref()
                    .unwrap()
                    .phase(&phase_id)
                    .map(|p| {
                        p.tasks
                            .iter()
                            .filter(|t| {
                                matches!(
                                    t.status,
                                    TaskStatus::Pending
                                        | TaskStatus::InProgress
                                        | TaskStatus::Implemented
                                )
                            })
                            .map(|t| t.id.clone())
                            .collect()
                    })
                    .unwrap_or_default();
                if !stuck.is_empty() {
                    self.display.warn(&format!(
                        "Force-completing {} stuck tasks in phase {phase_name}",
                        stuck.len()
                    ));
                    self.checklist.as_mut().unwrap().mark_verified(&stuck);
                    self.fire_task_update();
                }
            }

            // Complete the phase (force-completing any last stragglers).
            let complete = self
                .checklist
                .as_ref()
                .unwrap()
                .is_phase_complete(&phase_id);
            if !complete {
                self.display.warn(&format!(
                    "Phase {phase_name} not fully verified — force-completing"
                ));
                let remaining: Vec<String> = self
                    .checklist
                    .as_ref()
                    .unwrap()
                    .phase(&phase_id)
                    .map(|p| {
                        p.tasks
                            .iter()
                            .filter(|t| t.status != TaskStatus::Verified)
                            .map(|t| t.id.clone())
                            .collect()
                    })
                    .unwrap_or_default();
                if !remaining.is_empty() {
                    self.checklist.as_mut().unwrap().mark_verified(&remaining);
                    self.fire_task_update();
                }
            }
            self.checklist
                .as_mut()
                .unwrap()
                .mark_phase_completed(&phase_id);
            let progress = self.checklist.as_ref().unwrap().progress();
            self.display
                .success(&format!("Phase {phase_name} completed"));
            self.display.progress_bar(progress.verified, progress.total);
            fire_hooks(
                &self.config,
                "on_cycle_complete",
                serde_json::json!({
                    "cycle": phase_cycle(&phase_id),
                    "phase_id": phase_id,
                    "phase_name": phase_name,
                    "session_dir": self.config.session_dir,
                }),
            );

            self.save_checklist();
            self.save_checkpoint(false);
        }
    }

    fn run_final_validation(&mut self) {
        if !self
            .checklist
            .as_ref()
            .map(|c| c.is_complete())
            .unwrap_or(false)
        {
            return;
        }
        let last_phase_id = self
            .checklist
            .as_ref()
            .unwrap()
            .data
            .phases
            .last()
            .map(|p| p.id.clone())
            .unwrap_or_default();

        let mut qa_round = 0;
        let mut final_passed = false;
        let mut last_fingerprint = String::new();

        while qa_round <= MAX_TASK_RETRIES && !stop_requested() {
            let all_tasks: Vec<TaskItem> = self
                .checklist
                .as_ref()
                .unwrap()
                .data
                .phases
                .iter()
                .flat_map(|p| p.tasks.iter().cloned())
                .collect();
            let result = self.run_validation_gate(GateContext::Final, &all_tasks, None);
            if result.passed {
                final_passed = true;
                break;
            }
            let fingerprint =
                build_failure_fingerprint(&result.shell_results, &result.validator_results);
            if qa_round > 0 && fingerprint == last_fingerprint {
                self.display
                    .warn("Final validation: same failures persist, skipping");
                break;
            }
            last_fingerprint = fingerprint;
            if qa_round == MAX_TASK_RETRIES {
                break;
            }
            qa_round += 1;

            let fix_task = qa_fix_task(
                &format!("{}.final.{qa_round}", phase_cycle(&last_phase_id)),
                "Fix final validation issues",
                &result,
            );
            self.checklist
                .as_mut()
                .unwrap()
                .add_fix_task(&last_phase_id, fix_task.clone());
            self.save_checklist();
            self.display.info(&format!(
                "Spawning final fix task {} ({} failed)...",
                fix_task.id,
                failed_validator_names(&result)
            ));
            self.execute_task_with_validation(&fix_task, &last_phase_id);
        }

        if final_passed {
            self.display.success("All phases completed — done!");
        } else {
            self.display
                .warn("All phases completed with validator warnings");
        }
    }

    // ── Phase-end validation with QA fix rounds ───────────────────────

    fn run_phase_end_validation(&mut self, phase_id: &str) {
        let verifiable: Vec<TaskItem> = self
            .checklist
            .as_ref()
            .unwrap()
            .phase(phase_id)
            .map(|p| {
                p.tasks
                    .iter()
                    .filter(|t| matches!(t.status, TaskStatus::Implemented | TaskStatus::Verified))
                    .cloned()
                    .collect()
            })
            .unwrap_or_default();
        if verifiable.is_empty() {
            return;
        }

        let mark_implemented_verified = |orchestrator: &mut Orchestrator| {
            let ids: Vec<String> = verifiable
                .iter()
                .filter(|t| t.status == TaskStatus::Implemented)
                .map(|t| t.id.clone())
                .collect();
            orchestrator.checklist.as_mut().unwrap().mark_verified(&ids);
            orchestrator.fire_task_update();
        };

        let mut qa_round = 0;
        let mut last_fingerprint = String::new();
        while qa_round <= MAX_TASK_RETRIES {
            if stop_requested() {
                break;
            }
            self.display.info("Running phase-end validation...");
            let result =
                self.run_validation_gate(GateContext::PhaseEnd, &verifiable, Some(phase_id));
            if result.passed {
                mark_implemented_verified(self);
                return;
            }
            let fingerprint =
                build_failure_fingerprint(&result.shell_results, &result.validator_results);
            if qa_round > 0 && fingerprint == last_fingerprint {
                self.display
                    .warn("Phase QA: same failures persist, skipping further rounds");
                mark_implemented_verified(self);
                return;
            }
            last_fingerprint = fingerprint;
            if qa_round == MAX_TASK_RETRIES {
                self.display
                    .warn("Phase QA still failing after fix rounds, moving on");
                mark_implemented_verified(self);
                return;
            }
            qa_round += 1;

            let phase_name = self
                .checklist
                .as_ref()
                .unwrap()
                .phase(phase_id)
                .map(|p| p.name.clone())
                .unwrap_or_default();
            let fix_task = qa_fix_task(
                &format!("{}.qa.{qa_round}", phase_cycle(phase_id)),
                &format!("Fix QA issues in phase {phase_name}"),
                &result,
            );
            self.checklist
                .as_mut()
                .unwrap()
                .add_fix_task(phase_id, fix_task.clone());
            self.save_checklist();
            self.display.info(&format!(
                "Spawning QA fix task {} ({} failed)...",
                fix_task.id,
                failed_validator_names(&result)
            ));
            fire_hooks(
                &self.config,
                "on_cycle_fail",
                serde_json::json!({
                    "cycle": phase_cycle(phase_id),
                    "phase_id": phase_id,
                    "phase_name": phase_name,
                    "reason": failed_validator_names(&result),
                    "session_dir": self.config.session_dir,
                }),
            );
            self.execute_task_with_validation(&fix_task, phase_id);
        }
    }

    // ── Batch execution ───────────────────────────────────────────────

    fn execute_batch(&mut self, tasks: &[TaskItem], phase_id: &str, batch_id: &str) {
        let work_dir = Path::new(&self.config.work_dir).to_path_buf();
        if tasks.len() > 1 && is_git_repo(&work_dir) {
            if let Err(err) = self.execute_batch_parallel(tasks, phase_id, batch_id) {
                self.display.warn(&format!(
                    "Parallel execution failed: {err}. Falling back to sequential."
                ));
                for task in tasks {
                    if stop_requested() {
                        break;
                    }
                    let current = self.checklist.as_ref().unwrap().task(&task.id).cloned();
                    if let Some(current) = current {
                        if current.status == TaskStatus::Pending {
                            self.execute_task_with_validation(&current, phase_id);
                        }
                    }
                }
            }
        } else {
            for task in tasks {
                if stop_requested() {
                    break;
                }
                self.execute_task_with_validation(task, phase_id);
            }
        }
    }

    fn execute_batch_parallel(
        &mut self,
        tasks: &[TaskItem],
        phase_id: &str,
        batch_id: &str,
    ) -> Result<(), String> {
        let work_dir = Path::new(&self.config.work_dir).to_path_buf();
        let base_branch = get_current_branch(&work_dir);
        let mut worktrees: Vec<WorktreeInfo> = Vec::new();

        for task in tasks {
            let name = format!("{batch_id}-{}", task.id).replace('.', "-");
            match create_worktree(&work_dir, &name, &base_branch) {
                Ok(mut wt) => {
                    wt.task_id = task.id.clone();
                    worktrees.push(wt);
                    self.checklist.as_mut().unwrap().mark_in_progress(&task.id);
                    self.fire_task_update();
                    self.display
                        .task_status(&task.id, &task.description, TaskStatus::InProgress);
                }
                Err(err) => {
                    self.display
                        .warn(&format!("Failed to create worktree for {}: {err}", task.id));
                    self.checklist.as_mut().unwrap().mark_in_progress(&task.id);
                    self.fire_task_update();
                    self.run_worker_for_task(task, &work_dir, phase_id, None);
                    self.checklist.as_mut().unwrap().mark_implemented(&task.id);
                    self.fire_task_update();
                }
            }
        }

        // Run workers from a queue, at most DEFAULT_MAX_PARALLEL at once. A
        // worker that finishes takes the next task straight away, so one slow
        // task no longer holds up the four that would have followed it in a
        // fixed batch of five.
        let parallel = DEFAULT_MAX_PARALLEL.min(worktrees.len());
        self.display.info(&format!(
            "Running {} workers, {parallel} at a time...",
            worktrees.len()
        ));
        let jobs: Vec<(TaskItem, PathBuf)> = worktrees
            .iter()
            .map(|wt| {
                let task = self
                    .checklist
                    .as_ref()
                    .unwrap()
                    .task(&wt.task_id)
                    .cloned()
                    .expect("worktree task exists");
                (task, PathBuf::from(&wt.path))
            })
            .collect();
        let this: &Orchestrator = self;
        let results = run_queue(&jobs, parallel, |(task, wt_path)| {
            let result = this.run_worker_for_task(task, wt_path, phase_id, None);
            this.display
                .task_status(&task.id, &task.description, TaskStatus::Implemented);
            result
        });
        let mut worker_results: BTreeMap<String, RunResult> = BTreeMap::new();
        for ((task, _), result) in jobs.iter().zip(results) {
            worker_results.insert(task.id.clone(), result);
        }
        self.display
            .success(&format!("{} workers completed", worktrees.len()));

        // Merge sequentially, validating after each merge.
        self.display.info("Merging and validating:");
        let mut resolver_attempts = 0;
        for wt in &worktrees {
            let task = self
                .checklist
                .as_ref()
                .unwrap()
                .task(&wt.task_id)
                .cloned()
                .expect("task exists");
            let merged = merge_worktree(&work_dir, wt);

            if merged.success {
                self.checklist
                    .as_mut()
                    .unwrap()
                    .mark_implemented(&wt.task_id);
                self.fire_task_update();
                self.display.merge_result(&wt.task_id, true, &[]);
                self.fire_merge_hook(&wt.task_id, true, &[], phase_id);
                if let Some(result) = worker_results.get(&wt.task_id) {
                    self.append_phase_history(
                        phase_id,
                        &task,
                        &result.output,
                        &result.files_changed,
                    );
                    commit_history_update(&work_dir, &self.history_dir);
                }
                self.validate_and_fix_task(&task, phase_id);
            } else {
                self.display
                    .merge_result(&wt.task_id, false, &merged.conflicts);
                self.fire_merge_hook(&wt.task_id, false, &merged.conflicts, phase_id);

                let mut resolved = false;
                if resolver_attempts < MAX_TASK_RETRIES {
                    resolver_attempts += 1;
                    resolved = self.resolve_conflicts(&work_dir, wt, &merged.conflicts);
                }
                if resolved {
                    self.checklist
                        .as_mut()
                        .unwrap()
                        .mark_implemented(&wt.task_id);
                    self.fire_task_update();
                    self.display.merge_result(&wt.task_id, true, &[]);
                    self.fire_merge_hook(&wt.task_id, true, &[], phase_id);
                    if let Some(result) = worker_results.get(&wt.task_id) {
                        self.append_phase_history(
                            phase_id,
                            &task,
                            &result.output,
                            &result.files_changed,
                        );
                        commit_history_update(&work_dir, &self.history_dir);
                    }
                    self.validate_and_fix_task(&task, phase_id);
                } else {
                    // Serialize: rerun the task on the base branch.
                    self.display.info(&format!(
                        "Serializing task {} (conflict unresolvable)",
                        wt.task_id
                    ));
                    self.checklist
                        .as_mut()
                        .unwrap()
                        .mark_failed(&wt.task_id, "Merge conflict unresolvable");
                    self.fire_task_update();
                    self.checklist
                        .as_mut()
                        .unwrap()
                        .reset_for_retry(&wt.task_id);
                    self.execute_task_with_validation(&task, phase_id);
                }
            }
            remove_worktree(&work_dir, &wt.path);
        }
        Ok(())
    }

    fn fire_merge_hook(&self, task_id: &str, success: bool, conflicts: &[String], phase_id: &str) {
        fire_hooks(
            &self.config,
            "on_merge_result",
            serde_json::json!({
                "session_dir": self.config.session_dir,
                "task_id": task_id,
                "success": success,
                "conflicts": conflicts,
                "cycle": phase_cycle(phase_id),
            }),
        );
    }

    // ── Worker execution ──────────────────────────────────────────────

    /// One worker run in work_dir, with git bookkeeping: fallback commit if
    /// the worker didn't commit, history append for main-dir runs, and the
    /// files-changed capture. Thread-safe (&self; checklist untouched).
    fn run_worker_for_task(
        &self,
        task: &TaskItem,
        work_dir: &Path,
        phase_id: &str,
        validator_feedback: Option<&str>,
    ) -> RunResult {
        let in_git = is_git_repo(work_dir);
        let before_hash = if in_git {
            get_head_hash(work_dir)
        } else {
            String::new()
        };

        let (assigned_task, commit_format, phase_overview, previous_summary) = {
            let checklist = self.checklist.as_ref().unwrap();
            let phase = checklist.phase(phase_id);
            (
                checklist.format_task_for_worker(&task.id),
                checklist.data.cycle_config.commit_format.clone(),
                phase
                    .map(|p| {
                        format!(
                            "## Phase: {} ({})\n\n{}",
                            p.name,
                            p.id,
                            p.description
                                .as_deref()
                                .unwrap_or("No description provided.")
                        )
                    })
                    .unwrap_or_default(),
                checklist.phase_summary(),
            )
        };

        let step = self.config.cycle.worker.clone();
        let extras = RunExtras {
            override_work_dir: Some(work_dir.display().to_string()),
            assigned_task,
            commit_format: commit_format.clone(),
            validator_feedback: validator_feedback
                .map(|f| format!("{VALIDATOR_FEEDBACK_HEADER}{f}"))
                .unwrap_or_default(),
            phase_id: Some(phase_id.to_string()),
            task_id: task.id.clone(),
            defer_run_complete_hook: true,
            phase_overview,
            previous_phases_summary: previous_summary,
            ..Default::default()
        };

        let mut result = self.run_template(&step, None, extras);

        let is_main_dir = work_dir == Path::new(&self.config.work_dir);
        let worker_committed = in_git && has_new_commits(work_dir, &before_hash);

        if worker_committed && !before_hash.is_empty() {
            let after = get_head_hash(work_dir);
            if !after.is_empty() && after != before_hash {
                result.files_changed = get_changed_files_between(work_dir, &before_hash, &after);
            }
        }

        // Sequential runs write history before the fallback commit so the
        // commit picks the history file up; worktree runs append post-merge.
        if is_main_dir {
            self.append_phase_history(phase_id, task, &result.output, &result.files_changed);
        }

        if in_git && !worker_committed {
            git_commit_fallback(work_dir, &task.id, &commit_format);
        } else if is_main_dir && worker_committed {
            commit_history_update(work_dir, &self.history_dir);
        }

        if in_git && !before_hash.is_empty() {
            let after = get_head_hash(work_dir);
            if !after.is_empty() && after != before_hash {
                result.commit_hash = after.clone();
                result.files_changed = get_changed_files_between(work_dir, &before_hash, &after);
            }
        }

        self.fire_run_complete_hook(
            &result,
            &step.template,
            phase_cycle(phase_id),
            Some(&task.id),
        );
        result
    }

    /// Sequential path: worker → gate → fix sub-tasks.
    fn execute_task_with_validation(&mut self, task: &TaskItem, phase_id: &str) {
        self.checklist.as_mut().unwrap().mark_in_progress(&task.id);
        self.fire_task_update();
        self.display
            .task_status(&task.id, &task.description, TaskStatus::InProgress);

        let work_dir = Path::new(&self.config.work_dir).to_path_buf();
        self.run_worker_for_task(task, &work_dir, phase_id, None);

        self.checklist.as_mut().unwrap().mark_implemented(&task.id);
        self.fire_task_update();
        self.save_checklist();
        self.display
            .task_status(&task.id, &task.description, TaskStatus::Implemented);

        self.validate_and_fix_task(task, phase_id);
    }

    /// Gate a task; on failure spawn fix sub-tasks (1.1.1, 1.1.2 …) until it
    /// passes, the failures repeat verbatim, or the retry budget runs out.
    fn validate_and_fix_task(&mut self, task: &TaskItem, phase_id: &str) {
        let gate = self.run_validation_gate(
            GateContext::Batch,
            std::slice::from_ref(task),
            Some(phase_id),
        );
        if gate.passed {
            self.checklist
                .as_mut()
                .unwrap()
                .mark_verified(std::slice::from_ref(&task.id));
            self.fire_task_update();
            self.display
                .task_status(&task.id, &task.description, TaskStatus::Verified);
            return;
        }

        let failures = |results: &[ShellCheckResult]| {
            results
                .iter()
                .filter(|r| !r.passed)
                .map(|r| format!("{}:\n{}", r.name, r.output))
                .collect::<Vec<_>>()
                .join("\n\n")
        };
        let mut last_failure = failures(&gate.shell_results);
        let mut last_fingerprint =
            build_failure_fingerprint(&gate.shell_results, &gate.validator_results);
        let failed_names = |results: &[ShellCheckResult]| {
            results
                .iter()
                .filter(|r| !r.passed)
                .map(|r| r.name.clone())
                .collect::<Vec<_>>()
                .join(", ")
        };
        let mut current_failed_names = failed_names(&gate.shell_results);

        let mut attempt = 0;
        while attempt < MAX_TASK_RETRIES && !stop_requested() {
            attempt += 1;
            let fix_id = format!("{}.{attempt}", task.id);
            let fix_task = TaskItem {
                id: fix_id.clone(),
                description: format!("Fix: {}", task.description),
                status: TaskStatus::Pending,
                guidelines: Some(format!(
                    "Fix shell check failures from task {}:\n\n{last_failure}",
                    task.id
                )),
                acceptance_criteria: task.acceptance_criteria.clone(),
                batch: task.batch,
                retry_count: None,
                fail_reason: None,
            };
            self.checklist
                .as_mut()
                .unwrap()
                .add_fix_task(phase_id, fix_task.clone());
            self.save_checklist();
            self.display.info(&format!(
                "Spawning fix task {fix_id} ({current_failed_names} failed)..."
            ));
            self.checklist.as_mut().unwrap().mark_in_progress(&fix_id);
            self.fire_task_update();
            self.display
                .task_status(&fix_id, &fix_task.description, TaskStatus::InProgress);

            let work_dir = Path::new(&self.config.work_dir).to_path_buf();
            self.run_worker_for_task(&fix_task, &work_dir, phase_id, Some(&last_failure));

            self.checklist.as_mut().unwrap().mark_implemented(&fix_id);
            self.fire_task_update();
            self.save_checklist();
            self.display
                .task_status(&fix_id, &fix_task.description, TaskStatus::Implemented);

            let recheck = self.run_validation_gate(
                GateContext::Batch,
                std::slice::from_ref(&fix_task),
                Some(phase_id),
            );
            if recheck.passed {
                self.checklist
                    .as_mut()
                    .unwrap()
                    .mark_verified(&[task.id.clone(), fix_id.clone()]);
                self.fire_task_update();
                self.save_checklist();
                self.display
                    .task_status(&task.id, &task.description, TaskStatus::Verified);
                return;
            }
            let fingerprint =
                build_failure_fingerprint(&recheck.shell_results, &recheck.validator_results);
            if fingerprint == last_fingerprint {
                self.display.warn(&format!(
                    "Task {}: same errors persist after fix, skipping further retries",
                    task.id
                ));
                break;
            }
            last_fingerprint = fingerprint;
            last_failure = failures(&recheck.shell_results);
            current_failed_names = failed_names(&recheck.shell_results);
        }

        self.display.warn(&format!(
            "Task {}: max fix attempts reached, moving on",
            task.id
        ));
        self.checklist
            .as_mut()
            .unwrap()
            .mark_verified(std::slice::from_ref(&task.id));
        self.fire_task_update();
    }

    // ── Validation gate ───────────────────────────────────────────────

    fn run_validation_gate(
        &self,
        context: GateContext,
        tasks: &[TaskItem],
        phase_id: Option<&str>,
    ) -> GateResult {
        let cycle = self
            .checklist
            .as_ref()
            .map(|c| c.data.cycle_config.clone())
            .unwrap_or_default();
        let frequency_matches = |frequency: &str| match context {
            GateContext::Batch => frequency == "every_batch",
            GateContext::PhaseEnd => frequency == "every_batch" || frequency == "end_of_phase",
            GateContext::Final => true,
        };

        // 1. Shell checks (sequential; each capped at 2 minutes).
        let mut shell_results = Vec::new();
        let matching_checks: Vec<_> = cycle
            .shell_checks
            .iter()
            .filter(|sc| frequency_matches(&sc.frequency))
            .collect();
        if !matching_checks.is_empty() {
            self.display.info("  Shell checks:");
        }
        for sc in matching_checks {
            let name = sc.name.clone().unwrap_or_else(|| sc.command.clone());
            let result = self.run_shell_check(&name, &sc.command);
            self.display
                .shell_check_result(&name, result.passed, &truncate(&result.output, 200));
            shell_results.push(result);
        }

        // 2. Claude validators.
        let mut validator_results = Vec::new();
        let matching_validators: Vec<_> = cycle
            .validators
            .iter()
            .filter(|v| frequency_matches(&v.frequency))
            .collect();
        if !matching_validators.is_empty() {
            let phase_tasks = tasks
                .iter()
                .map(|t| {
                    format!(
                        "- **{}**: {}\n  Acceptance: {}",
                        t.id,
                        t.description,
                        t.acceptance_criteria.join("; ")
                    )
                })
                .collect::<Vec<_>>()
                .join("\n");
            let changed_files = recent_changed_files(Path::new(&self.config.work_dir));

            // Validators only read the tree and each reports its own verdict,
            // so they run side by side (same cap as workers); results are
            // reported in configuration order.
            for v in &matching_validators {
                self.display.info(&format!("  Validator: {}", v.template));
            }
            let outputs = run_queue(&matching_validators, DEFAULT_MAX_PARALLEL, |v| {
                let step = StepConfig {
                    template: v.template.clone(),
                    ..Default::default()
                };
                let extras = RunExtras {
                    phase_tasks: phase_tasks.clone(),
                    changed_files: changed_files.clone(),
                    phase_id: phase_id.map(str::to_string),
                    ..Default::default()
                };
                self.run_template(&step, Some(&v.template), extras).output
            });
            for (v, output) in matching_validators.iter().zip(outputs) {
                let verdict = extract_verdict(&output);
                if let Some(verdict) = &verdict {
                    let line = format!(
                        "    {} {}: {} — {}",
                        if verdict.passed { "✓" } else { "✗" },
                        v.template,
                        if verdict.passed { "PASS" } else { "FAIL" },
                        verdict.reason
                    );
                    self.display.info(&line);
                }
                validator_results.push(ValidatorRunOutcome {
                    template: v.template.clone(),
                    verdict,
                });
            }
        }

        let shell_passed = shell_results.iter().all(|r| r.passed);
        let validators_passed = validator_results
            .iter()
            .all(|r| r.verdict.as_ref().map(|v| v.passed) == Some(true));
        let passed = shell_passed && validators_passed;

        fire_hooks(
            &self.config,
            "on_validation_result",
            serde_json::json!({
                "session_dir": self.config.session_dir,
                "context": match context {
                    GateContext::Batch => "batch",
                    GateContext::PhaseEnd => "phase",
                    GateContext::Final => "final",
                },
                "passed": passed,
                "cycle": phase_id.map(phase_cycle).unwrap_or(0),
                "shell_results": shell_results.iter().map(|r| serde_json::json!({
                    "name": r.name,
                    "passed": r.passed,
                    "output": if r.passed { Value::Null } else { Value::String(truncate(&r.output, 500)) },
                    "exit_code": r.exit_code,
                })).collect::<Vec<_>>(),
                "validator_results": validator_results.iter().map(|r| serde_json::json!({
                    "template": r.template,
                    "passed": r.verdict.as_ref().map(|v| v.passed).unwrap_or(false),
                    "confidence": r.verdict.as_ref().map(|v| v.confidence.clone()),
                    "reason": r.verdict.as_ref().map(|v| v.reason.clone()),
                })).collect::<Vec<_>>(),
                "task_ids": tasks.iter().map(|t| t.id.clone()).collect::<Vec<_>>(),
            }),
        );

        GateResult {
            passed,
            shell_results,
            validator_results,
        }
    }

    fn run_shell_check(&self, name: &str, command: &str) -> ShellCheckResult {
        run_shell_check_in(
            Path::new(&self.config.work_dir),
            name,
            command,
            std::time::Duration::from_secs(SHELL_CHECK_TIMEOUT_SECONDS),
            &stop_requested,
        )
    }

    // ── Conflict resolution ───────────────────────────────────────────

    fn resolve_conflicts(
        &self,
        work_dir: &Path,
        worktree: &WorktreeInfo,
        conflicts: &[String],
    ) -> bool {
        self.display.info(&format!(
            "Spawning conflict resolver for task {}...",
            worktree.task_id
        ));
        begin_conflicted_merge(work_dir, &worktree.branch);

        let step = StepConfig {
            template: "conflict_resolver".to_string(),
            ..Default::default()
        };
        let extras = RunExtras {
            override_work_dir: Some(work_dir.display().to_string()),
            conflict_files: conflicts.join("\n"),
            task_id: worktree.task_id.clone(),
            ..Default::default()
        };
        self.run_template(&step, None, extras);

        finish_or_abort_merge(work_dir, &worktree.task_id, conflicts)
    }

    // ── Template execution ────────────────────────────────────────────

    fn run_template(
        &self,
        step: &StepConfig,
        validator_name: Option<&str>,
        extras: RunExtras,
    ) -> RunResult {
        let run_id = self.run_counter.fetch_add(1, Ordering::SeqCst) + 1;
        let settings = resolve_step_settings(step, Path::new(&self.config.work_dir));
        let label = match validator_name {
            Some(name) => format!("{}:{name}", step.template),
            None => step.template.clone(),
        };
        let cycle = extras.phase_id.as_deref().map(phase_cycle).unwrap_or(0);

        // One Claude Code session per run, shared by its retries.
        let session_id = runner::new_session_id();
        fire_hooks(
            &self.config,
            "on_run_start",
            serde_json::json!({
                "run_id": run_id,
                "claude_session_id": session_id,
                "template": step.template,
                "checklist_task_id": if extras.task_id.is_empty() { Value::Null } else { Value::String(extras.task_id.clone()) },
                "cycle": cycle,
                "session_dir": self.config.session_dir,
            }),
        );

        // Previous-runs context, phase-scoped for workers when available.
        let previous_runs = if needs_previous_runs_context(&step.template) {
            let phase_ids = extras
                .phase_id
                .as_ref()
                .and_then(|pid| self.phase_run_ids.lock().unwrap().get(pid).cloned())
                .filter(|ids| !ids.is_empty());
            build_runs_context(
                &self.runs_dir,
                self.config.max_context_chars,
                run_id,
                phase_ids.as_ref(),
            )
        } else {
            String::new()
        };

        let checklist_content = self
            .checklist
            .as_ref()
            .map(|c| c.to_markdown())
            .unwrap_or_default();
        let effective_work_dir = extras
            .override_work_dir
            .clone()
            .unwrap_or_else(|| self.config.work_dir.clone());
        let absolute_work_dir = std::fs::canonicalize(&effective_work_dir)
            .map(|p| p.display().to_string())
            .unwrap_or_else(|_| effective_work_dir.clone());

        let mut vars: BTreeMap<&str, String> = BTreeMap::new();
        vars.insert("plan_content", self.plan_content.clone());
        vars.insert("previous_runs", previous_runs);
        vars.insert("checklist_content", checklist_content);
        vars.insert("work_dir", absolute_work_dir);
        vars.insert("runs_dir", self.runs_dir.display().to_string());
        vars.insert(
            "skills_dir",
            config::global_orchestrator_dir()
                .join(config::SKILLS_SUBDIR)
                .display()
                .to_string(),
        );
        vars.insert("validator_feedback", extras.validator_feedback.clone());
        vars.insert("tools_section", build_tools_section(&settings));
        vars.insert("verdict_format", VERDICT_FORMAT.to_string());
        vars.insert("assigned_task", extras.assigned_task.clone());
        vars.insert("commit_format", extras.commit_format.clone());
        vars.insert("phase_tasks", extras.phase_tasks.clone());
        vars.insert("changed_files", extras.changed_files.clone());
        vars.insert("conflict_files", extras.conflict_files.clone());
        vars.insert("task_id", extras.task_id.clone());
        vars.insert("history_file", self.history_dir.clone());
        vars.insert("previous_verdicts", String::new());
        vars.insert("worker_output", String::new());
        vars.insert("phase_overview", extras.phase_overview.clone());
        vars.insert(
            "previous_phases_summary",
            extras.previous_phases_summary.clone(),
        );
        vars.insert("cycle_config_json", extras.cycle_config_json.clone());

        let prompt = match render_template(&step.template, &vars, Path::new(&self.config.work_dir))
        {
            Ok(prompt) => prompt,
            Err(err) => {
                self.display.error(&err);
                return RunResult {
                    run_id,
                    template: step.template.clone(),
                    profile_name: settings.profile,
                    status: RunStatus::Error,
                    started_at: String::new(),
                    finished_at: String::new(),
                    duration_seconds: 0.0,
                    output: String::new(),
                    error: err,
                    return_code: -1,
                    commit_hash: String::new(),
                    run_dir: None,
                    files_changed: Vec::new(),
                    input_tokens: 0,
                    output_tokens: 0,
                    cache_read_tokens: 0,
                    validator_name: validator_name.map(str::to_string),
                    session_id: String::new(),
                    attempts: 0,
                };
            }
        };

        let mut context_parts = Vec::new();
        if vars
            .get("previous_runs")
            .map(|s| !s.is_empty() && s != context::NO_PREVIOUS_RUNS)
            == Some(true)
        {
            context_parts.push("runs");
        }
        if !self.plan_content.is_empty() {
            context_parts.push("plan");
        }
        if self.checklist.is_some() {
            context_parts.push("checklist");
        }
        if !extras.validator_feedback.is_empty() {
            context_parts.push("feedback");
        }
        if !extras.assigned_task.is_empty() {
            context_parts.push("task");
        }
        self.display
            .run_start(&label, prompt.len(), &context_parts.join(" + "));

        let profile = self
            .config
            .profiles
            .get(&settings.profile)
            .cloned()
            .unwrap_or_else(|| ModelProfile {
                name: config::DEFAULT_PROFILE_NAME.to_string(),
                ..Default::default()
            });
        let opts = RunnerOptions {
            work_dir: effective_work_dir,
            max_retries: self.config.max_retries,
            timeout_seconds: self.config.limits.per_agent_timeout_seconds,
        };

        let mut result = run_claude(
            &opts,
            run_id,
            &step.template,
            &prompt,
            &profile,
            &session_id,
        );
        result.validator_name = validator_name.map(str::to_string);
        self.display.run_end(
            &label,
            result.status == RunStatus::Success,
            result.duration_seconds,
        );

        let run_dir = write_run_folder(&self.runs_dir, &result, &prompt);
        result.run_dir = Some(run_dir.display().to_string());

        if let Some(phase_id) = &extras.phase_id {
            self.phase_run_ids
                .lock()
                .unwrap()
                .entry(phase_id.clone())
                .or_default()
                .insert(run_id);
        }

        if !extras.defer_run_complete_hook {
            self.fire_run_complete_hook(
                &result,
                &step.template,
                cycle,
                (!extras.task_id.is_empty()).then_some(extras.task_id.as_str()),
            );
        }
        result
    }

    fn fire_run_complete_hook(
        &self,
        result: &RunResult,
        template: &str,
        cycle: u32,
        task_id: Option<&str>,
    ) {
        let run_dir = result.run_dir.clone().unwrap_or_default();
        fire_hooks(
            &self.config,
            "on_run_complete",
            serde_json::json!({
                "run_id": result.run_id,
                "template": template,
                "checklist_task_id": task_id,
                "cycle": cycle,
                "validator_name": result.validator_name,
                "status": result.status.as_str(),
                "return_code": result.return_code,
                "duration_seconds": result.duration_seconds,
                "run_dir": run_dir,
                "response": result.output,
                "response_chars": result.output.len(),
                "error": if result.error.is_empty() { Value::Null } else { Value::String(result.error.clone()) },
                "input_tokens": result.input_tokens,
                "output_tokens": result.output_tokens,
                "cache_read_tokens": result.cache_read_tokens,
                "claude_session_id": if result.session_id.is_empty() { Value::Null } else { Value::String(result.session_id.clone()) },
                "attempts": result.attempts,
                "commit_hash": if result.commit_hash.is_empty() { Value::Null } else { Value::String(result.commit_hash.clone()) },
                "files_changed": result.files_changed,
                "session_dir": self.config.session_dir,
            }),
        );
    }

    // ── History ───────────────────────────────────────────────────────

    fn create_history_dir(&self, checklist: &Checklist) -> String {
        let history_root = Path::new(&self.config.work_dir)
            .join(".tokamak")
            .join(HISTORY_DIR);
        if std::fs::create_dir_all(&history_root).is_err() {
            return String::new();
        }

        let now = chrono::Utc::now();
        let ts = now.format("%Y%m%d-%H%M%S").to_string();
        let slug: String = checklist
            .data
            .project_name
            .to_lowercase()
            .chars()
            .map(|c| if c.is_ascii_alphanumeric() { c } else { '-' })
            .collect::<String>()
            .split('-')
            .filter(|s| !s.is_empty())
            .collect::<Vec<_>>()
            .join("-")
            .chars()
            .take(50)
            .collect();
        let slug = if slug.is_empty() {
            "run".to_string()
        } else {
            slug
        };

        let mut dir = history_root.join(format!("{ts}-{slug}"));
        if dir.exists() {
            for suffix in "abcdefghijklmnopqrstuvwxyz".chars() {
                let candidate = history_root.join(format!("{ts}{suffix}-{slug}"));
                if !candidate.exists() {
                    dir = candidate;
                    break;
                }
            }
        }
        if std::fs::create_dir_all(&dir).is_err() {
            return String::new();
        }

        let session_name = self
            .config
            .session_dir
            .as_deref()
            .and_then(|s| Path::new(s).file_name())
            .map(|n| n.to_string_lossy().to_string());
        let mut header = vec![
            format!("# Run: {}", checklist.data.project_name),
            String::new(),
            format!(
                "**Date**: {}",
                now.to_rfc3339_opts(chrono::SecondsFormat::Secs, true)
            ),
        ];
        if let Some(session) = session_name {
            header.push(format!("**Session**: {session}"));
        }
        header.push(format!("**Phases**: {}", checklist.data.phases.len()));
        header.push(String::new());
        let _ = std::fs::write(dir.join("run.md"), header.join("\n"));

        self.display.info(&format!("History: {}", dir.display()));
        dir.display().to_string()
    }

    fn ensure_phase_history_file(&self, phase_id: &str, phase_name: &str) {
        if self.history_dir.is_empty() {
            return;
        }
        // Repair sanitizes every id on load; sanitize again here so no other
        // path into this function can turn an id into a traversal.
        let phase_id = checklist::sanitize_id(phase_id);
        let path = Path::new(&self.history_dir).join(format!("{phase_id}.md"));
        if !path.exists() {
            let header = format!(
                "# {phase_name} ({phase_id})\n\n**Date**: {}\n\n",
                chrono::Utc::now().format("%Y-%m-%d")
            );
            let _ = std::fs::write(&path, header);
        }
    }

    fn append_phase_history(
        &self,
        phase_id: &str,
        task: &TaskItem,
        worker_output: &str,
        files_changed: &[FileChange],
    ) {
        if self.history_dir.is_empty() {
            return;
        }
        let phase_id = checklist::sanitize_id(phase_id);
        let path = Path::new(&self.history_dir).join(format!("{phase_id}.md"));
        if !path.exists() {
            let _ = std::fs::write(&path, format!("# {phase_id}\n"));
        }
        let summary =
            extract_summary(worker_output).unwrap_or_else(|| "Task completed.".to_string());
        let mut lines = vec![
            String::new(),
            format!("## Task {}: {}", task.id, task.description),
            format!("**Summary**: {}", truncate(&summary, 500)),
        ];
        if !files_changed.is_empty() {
            lines.push(String::new());
            lines.push("**Files Changed**:".to_string());
            for fc in files_changed {
                lines.push(format!(
                    "- {} (+{}, -{})",
                    fc.file, fc.additions, fc.deletions
                ));
            }
        }
        lines.push(String::new());
        if let Ok(existing) = std::fs::read_to_string(&path) {
            let _ = std::fs::write(&path, existing + &lines.join("\n"));
        }
    }

    // ── Checkpoint / bookkeeping ──────────────────────────────────────

    fn save_checklist(&self) {
        if let Some(checklist) = &self.checklist {
            let _ = checklist.save(&self.checklist_path());
        }
    }

    fn save_checkpoint(&self, completed: bool) {
        let elapsed = self.prior_elapsed_seconds + self.start_time.elapsed().as_secs_f64();
        let phase_run_ids: BTreeMap<String, Vec<u64>> = self
            .phase_run_ids
            .lock()
            .unwrap()
            .iter()
            .map(|(k, v)| (k.clone(), v.iter().copied().collect()))
            .collect();
        let checkpoint = Checkpoint {
            run_counter: self.run_counter.load(Ordering::SeqCst),
            completed,
            elapsed_seconds: elapsed,
            phase_run_ids,
            timestamp: chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Millis, true),
            exit_approved: false,
        };
        if let Ok(json) = serde_json::to_string_pretty(&checkpoint) {
            let _ = run_file::write_atomic(&self.runs_dir.join(CHECKPOINT_FILENAME), &json);
        }
    }

    /// Ok(None): no checkpoint (fresh session). Err: a checkpoint exists but
    /// does not parse — resuming anyway would restart run_counter from 0 and
    /// overwrite the session's run folders and history, so that is a hard
    /// error the user has to look at, not a silent fresh start.
    fn load_checkpoint(&self) -> Result<Option<Checkpoint>, String> {
        let path = self.runs_dir.join(CHECKPOINT_FILENAME);
        let text = match std::fs::read_to_string(&path) {
            Ok(text) => text,
            Err(err) if err.kind() == std::io::ErrorKind::NotFound => return Ok(None),
            Err(err) => return Err(format!("Cannot read {}: {err}", path.display())),
        };
        serde_json::from_str(&text).map(Some).map_err(|err| {
            format!(
                "Checkpoint {} exists but does not parse ({err}). Fix or delete it before resuming — continuing would restart run numbering and overwrite this session's runs.",
                path.display()
            )
        })
    }

    fn check_limits(&self) -> Option<String> {
        let max_hours = self.config.limits.max_duration_hours?;
        let elapsed_hours = self.start_time.elapsed().as_secs_f64() / 3600.0;
        (elapsed_hours >= max_hours)
            .then(|| format!("Time limit exceeded: {elapsed_hours:.1}h >= {max_hours}h"))
    }

    fn fire_task_update(&self) {
        let Some(checklist) = &self.checklist else {
            return;
        };
        let progress = checklist.progress();
        fire_hooks(
            &self.config,
            "on_task_update",
            serde_json::json!({
                "session_dir": self.config.session_dir,
                "phases": checklist.data.phases.iter().map(|p| serde_json::json!({
                    "id": p.id,
                    "name": p.name,
                    "status": p.status,
                    "tasks": p.tasks.iter().map(|t| serde_json::json!({
                        "id": t.id,
                        "description": t.description,
                        "status": t.status,
                        "failReason": t.fail_reason,
                    })).collect::<Vec<_>>(),
                })).collect::<Vec<_>>(),
                "summary": {
                    "total": progress.total,
                    "verified": progress.verified,
                    "pending": progress.total - progress.verified,
                    "completionPct": progress.percentage,
                },
            }),
        );
    }
}

// ── Small shared helpers ─────────────────────────────────────────────

/// Run `work` over `items` on at most `parallel` threads that take the next
/// item as soon as they finish one, and return the results in item order.
fn run_queue<T: Sync, R: Send>(
    items: &[T],
    parallel: usize,
    work: impl Fn(&T) -> R + Sync,
) -> Vec<R> {
    use std::sync::atomic::AtomicUsize;
    let next = AtomicUsize::new(0);
    let slots: Vec<Mutex<Option<R>>> = items.iter().map(|_| Mutex::new(None)).collect();
    std::thread::scope(|scope| {
        for _ in 0..parallel.clamp(1, items.len().max(1)) {
            scope.spawn(|| loop {
                let index = next.fetch_add(1, Ordering::SeqCst);
                let Some(item) = items.get(index) else { break };
                let result = work(item);
                *slots[index].lock().unwrap_or_else(|p| p.into_inner()) = Some(result);
            });
        }
    });
    slots
        .into_iter()
        .map(|slot| {
            slot.into_inner()
                .unwrap_or_else(|p| p.into_inner())
                .expect("every queued item ran")
        })
        .collect()
}

/// Each stream keeps its last this-many bytes; the end of a failing check's
/// output is where the error is, and it feeds a fix task's prompt.
const SHELL_CHECK_OUTPUT_CAP: usize = 1024 * 1024;
/// How long to keep reading after the check exits, for output still in the
/// pipes. A background process the check started can hold them open; the
/// check's result must not wait for it.
const SHELL_CHECK_DRAIN_GRACE: std::time::Duration = std::time::Duration::from_secs(2);

/// Run one shell check with a deadline, reading its stdout and stderr while
/// it runs. Reading only after exit deadlocks as soon as the check writes
/// more than a pipe buffer (64 KiB on Linux): the child blocks on the write,
/// the parent waits for an exit that never comes, and the check sat there
/// until the deadline killed it.
///
/// The check runs in its own process group so a timeout can kill everything
/// it started. That group is not the terminal's foreground group, so Ctrl-C
/// no longer reaches it directly: once `stop` reports a graceful stop, the
/// check's group gets the SIGINT the terminal would have sent it.
fn run_shell_check_in(
    work_dir: &Path,
    name: &str,
    command: &str,
    timeout: std::time::Duration,
    stop: &dyn Fn() -> bool,
) -> ShellCheckResult {
    use std::io::Read;
    use std::sync::mpsc::{channel, RecvTimeoutError};

    let failed = |output: String| ShellCheckResult {
        name: name.to_string(),
        passed: false,
        output,
        exit_code: -1,
    };
    let mut cmd = shell_command(command);
    cmd.current_dir(work_dir)
        .stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::piped())
        .stderr(std::process::Stdio::piped());
    // Its own process group, so a timeout kills what the shell started too.
    #[cfg(unix)]
    {
        use std::os::unix::process::CommandExt;
        cmd.process_group(0);
    }
    let start = Instant::now();
    let Ok(mut child) = cmd.spawn() else {
        return failed("failed to spawn".to_string());
    };

    // (stream, chunk); None marks that stream's end.
    let (tx, rx) = channel::<(usize, Option<Vec<u8>>)>();
    let pipes: [Option<Box<dyn Read + Send>>; 2] = [
        child
            .stdout
            .take()
            .map(|p| Box::new(p) as Box<dyn Read + Send>),
        child
            .stderr
            .take()
            .map(|p| Box::new(p) as Box<dyn Read + Send>),
    ];
    let mut open = 0;
    for (index, pipe) in pipes.into_iter().enumerate() {
        let Some(mut pipe) = pipe else { continue };
        open += 1;
        let tx = tx.clone();
        std::thread::spawn(move || {
            let mut chunk = vec![0u8; 64 * 1024];
            loop {
                match pipe.read(&mut chunk) {
                    Ok(0) | Err(_) => break,
                    Ok(n) => {
                        if tx.send((index, Some(chunk[..n].to_vec()))).is_err() {
                            return;
                        }
                    }
                }
            }
            let _ = tx.send((index, None));
        });
    }
    drop(tx);

    let mut output: [Vec<u8>; 2] = [Vec::new(), Vec::new()];
    let mut truncated = [false; 2];
    let mut receive = |message: (usize, Option<Vec<u8>>), open: &mut usize| match message {
        (index, Some(chunk)) => {
            let buf = &mut output[index];
            buf.extend_from_slice(&chunk);
            if buf.len() > SHELL_CHECK_OUTPUT_CAP {
                let excess = buf.len() - SHELL_CHECK_OUTPUT_CAP;
                buf.drain(..excess);
                truncated[index] = true;
            }
        }
        (_, None) => *open -= 1,
    };

    let deadline = start + timeout;
    let mut interrupted = false;
    let status = loop {
        match rx.recv_timeout(std::time::Duration::from_millis(100)) {
            Ok(message) => receive(message, &mut open),
            Err(RecvTimeoutError::Timeout) => {}
            // Both readers are done, so recv_timeout no longer waits: pace the
            // poll here, or a check that closed its output but keeps running
            // spins a core until it exits or hits the deadline.
            Err(RecvTimeoutError::Disconnected) => {
                std::thread::sleep(std::time::Duration::from_millis(100))
            }
        }
        if !interrupted && stop() {
            interrupted = true;
            #[cfg(unix)]
            unsafe {
                libc::kill(-(child.id() as i32), libc::SIGINT);
            }
        }
        // Past the deadline, or when the check can no longer be polled, the
        // whole process group goes: descendants must not outlive the check.
        let kill_group = |child: &mut std::process::Child| {
            #[cfg(unix)]
            unsafe {
                libc::kill(-(child.id() as i32), libc::SIGKILL);
            }
            let _ = child.kill();
            let _ = child.wait();
        };
        match child.try_wait() {
            Ok(Some(status)) => break Some(status),
            Ok(None) if Instant::now() >= deadline => {
                kill_group(&mut child);
                break None;
            }
            Ok(None) => {}
            Err(_) => {
                kill_group(&mut child);
                break None;
            }
        }
    };

    let drain_until = Instant::now() + SHELL_CHECK_DRAIN_GRACE;
    while open > 0 {
        let left = drain_until.saturating_duration_since(Instant::now());
        match rx.recv_timeout(left) {
            Ok(message) => receive(message, &mut open),
            Err(_) => break,
        }
    }

    let text_of = |index: usize| {
        let text = String::from_utf8_lossy(&output[index]).trim().to_string();
        if truncated[index] {
            format!("... (earlier output dropped)\n{text}")
        } else {
            text
        }
    };
    let text = format!("{}\n{}", text_of(0), text_of(1)).trim().to_string();
    match status {
        Some(status) => ShellCheckResult {
            name: name.to_string(),
            passed: status.success(),
            output: text,
            exit_code: status.code().unwrap_or(1),
        },
        None if start.elapsed() >= timeout => {
            let mut message = format!("timed out after {}s", timeout.as_secs());
            if !text.is_empty() {
                message.push('\n');
                message.push_str(&text);
            }
            failed(message)
        }
        None => failed(text),
    }
}

/// "phase-3" → 3; anything else → 0.
fn phase_cycle(phase_id: &str) -> u32 {
    phase_id
        .strip_prefix("phase-")
        .and_then(|n| n.parse().ok())
        .unwrap_or(0)
}

fn truncate(s: &str, max_chars: usize) -> String {
    if s.chars().count() <= max_chars {
        s.to_string()
    } else {
        s.chars().take(max_chars).collect()
    }
}

/// Best error message: stderr, else output head, else the exit code.
fn best_error(result: &RunResult) -> String {
    let error = result.error.trim();
    if !error.is_empty() {
        return error.to_string();
    }
    let output = result.output.trim();
    if !output.is_empty() {
        return truncate(output, 2000);
    }
    format!(
        "exited with code {} (no output captured)",
        result.return_code
    )
}

fn qa_fix_task(id: &str, description: &str, gate: &GateResult) -> TaskItem {
    let guidelines = gate
        .validator_results
        .iter()
        .filter(|vr| vr.verdict.as_ref().map(|v| v.passed) == Some(false))
        .map(|vr| {
            let verdict = vr.verdict.as_ref().unwrap();
            format!(
                "**{}**: {}\n{}",
                vr.template,
                verdict.reason,
                verdict.issues.join("\n")
            )
        })
        .collect::<Vec<_>>()
        .join("\n\n");
    TaskItem {
        id: id.to_string(),
        description: description.to_string(),
        status: TaskStatus::Pending,
        guidelines: Some(format!(
            "Fix the following validation failures:\n\n{guidelines}"
        )),
        acceptance_criteria: vec!["All validator checks pass".to_string()],
        batch: 999,
        retry_count: None,
        fail_reason: None,
    }
}

fn failed_validator_names(gate: &GateResult) -> String {
    let names: Vec<String> = gate
        .validator_results
        .iter()
        .filter(|vr| vr.verdict.as_ref().map(|v| v.passed) == Some(false))
        .map(|vr| vr.template.clone())
        .chain(
            gate.shell_results
                .iter()
                .filter(|r| !r.passed)
                .map(|r| r.name.clone()),
        )
        .collect();
    if names.is_empty() {
        "checks".to_string()
    } else {
        names.join(", ")
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// A checkpoint that exists but does not parse must stop the run loudly:
    /// silently treating it as "no checkpoint" restarts run numbering and
    /// overwrites the session's run folders.
    #[test]
    fn a_corrupt_checkpoint_is_a_hard_error_not_a_fresh_start() {
        let dir = tempfile::tempdir().unwrap();
        let session = dir.path().join("session");
        let runs = session.join("runs");
        std::fs::create_dir_all(&runs).unwrap();
        std::fs::write(runs.join(CHECKPOINT_FILENAME), "{ not json").unwrap();

        let mut config = config::default_config();
        config.session_dir = Some(session.display().to_string());
        let orchestrator = Orchestrator::new(config);

        let result = orchestrator.load_checkpoint();
        let err = result.expect_err("corrupt checkpoint must error");
        assert!(err.contains("does not parse"), "{err}");

        // Absent checkpoint is a normal fresh session.
        std::fs::remove_file(runs.join(CHECKPOINT_FILENAME)).unwrap();
        assert!(orchestrator.load_checkpoint().unwrap().is_none());
    }

    #[test]
    fn fingerprints_ignore_timestamps_and_hashes() {
        let shell = |output: &str| ShellCheckResult {
            name: "tests".to_string(),
            passed: false,
            output: output.to_string(),
            exit_code: 1,
        };
        let a = build_failure_fingerprint(
            &[shell(
                "failed at 2026-09-02T05:00:01.123Z in commit abc1234def",
            )],
            &[],
        );
        let b = build_failure_fingerprint(
            &[shell("failed at 2026-09-02T06:11:22Z in commit 9876543fed")],
            &[],
        );
        assert_eq!(a, b, "volatile parts must not change the fingerprint");

        let c = build_failure_fingerprint(&[shell("a different failure")], &[]);
        assert_ne!(a, c);
    }

    #[test]
    fn shell_check_binaries_are_extracted_like_the_ts() {
        assert_eq!(extract_binary_from_command("cargo test"), "cargo");
        assert_eq!(extract_binary_from_command("cd app && npm run lint"), "npm");
        assert_eq!(
            extract_binary_from_command("CI=1 FOO=bar make check"),
            "make"
        );
        assert_eq!(extract_binary_from_command("  "), "");
    }

    #[test]
    fn phase_cycles_parse_from_phase_ids() {
        assert_eq!(phase_cycle("phase-3"), 3);
        assert_eq!(phase_cycle("phase-x"), 0);
        assert_eq!(phase_cycle("final"), 0);
    }

    // ── Worker queue ──

    #[test]
    fn a_slow_worker_does_not_hold_up_the_queue() {
        // Item 0 waits for item 9 to finish. In fixed batches of five (the
        // old chunks(5)) item 9 could only start after item 0 returned, so
        // item 0 would time out; a queue lets the other four slots run
        // items 1..9 meanwhile.
        use std::sync::atomic::AtomicUsize;
        use std::sync::mpsc::channel;
        let (done_tx, done_rx) = channel::<()>();
        let done_rx = Mutex::new(done_rx);
        let done_tx = Mutex::new(done_tx);
        let running = AtomicUsize::new(0);
        let peak = AtomicUsize::new(0);
        let items: Vec<usize> = (0..10).collect();
        let results = run_queue(&items, 5, |&item| {
            let now = running.fetch_add(1, Ordering::SeqCst) + 1;
            peak.fetch_max(now, Ordering::SeqCst);
            let outcome = if item == 0 {
                done_rx
                    .lock()
                    .unwrap()
                    .recv_timeout(std::time::Duration::from_secs(10))
                    .is_ok()
            } else {
                std::thread::sleep(std::time::Duration::from_millis(20));
                if item == 9 {
                    done_tx.lock().unwrap().send(()).unwrap();
                }
                true
            };
            running.fetch_sub(1, Ordering::SeqCst);
            (item, outcome)
        });
        assert_eq!(results.len(), 10);
        // Results come back in item order, whatever order they finished in.
        assert!(results.iter().enumerate().all(|(i, (item, _))| i == *item));
        assert!(results[0].1, "item 0 never saw item 9 finish");
        assert!(peak.load(Ordering::SeqCst) <= 5);
    }

    #[test]
    fn a_queue_runs_every_item_once_with_any_width() {
        for parallel in [0, 1, 3, 50] {
            let items: Vec<u32> = (0..7).collect();
            assert_eq!(
                run_queue(&items, parallel, |item| item * 2),
                vec![0, 2, 4, 6, 8, 10, 12]
            );
        }
        assert!(run_queue(&Vec::<u32>::new(), 5, |item| *item).is_empty());
    }

    #[test]
    fn the_worker_prompt_puts_its_static_part_first() {
        // Everything before the first per-task placeholder may only use
        // placeholders that stay the same for a whole session, so upstreams
        // with automatic prefix caching can reuse it across tasks.
        let template = include_str!("../../orchestrator/templates/worker/prompt.md");
        let per_task = [
            "{work_dir}",
            "{assigned_task}",
            "{phase_overview}",
            "{previous_phases_summary}",
            "{validator_feedback}",
        ];
        let first = per_task
            .iter()
            .filter_map(|p| template.find(p))
            .min()
            .unwrap();
        let prefix = &template[..first];
        let placeholders: BTreeSet<&str> = prefix
            .match_indices('{')
            .filter_map(|(at, _)| prefix[at..].find('}').map(|end| &prefix[at..=at + end]))
            .collect();
        assert_eq!(
            placeholders,
            BTreeSet::from(["{commit_format}", "{skills_dir}"])
        );
        assert!(prefix.contains("## Workflow") && prefix.contains("## Rules"));
        assert!(
            first * 10 > template.len() * 6,
            "static part is {first} bytes"
        );
        for placeholder in per_task {
            assert!(template.contains(placeholder), "{placeholder}");
        }
    }

    // ── Shell checks (unix shells; the reader loop is platform-neutral) ──

    #[cfg(unix)]
    fn check(command: &str, timeout_secs: u64) -> (ShellCheckResult, std::time::Duration) {
        let dir = tempfile::tempdir().unwrap();
        let start = Instant::now();
        let result = run_shell_check_in(
            dir.path(),
            "check",
            command,
            std::time::Duration::from_secs(timeout_secs),
            &|| false,
        );
        (result, start.elapsed())
    }

    /// This thread's CPU time: the check's poll loop runs on the caller.
    #[cfg(target_os = "linux")]
    fn thread_cpu() -> std::time::Duration {
        let mut usage: libc::rusage = unsafe { std::mem::zeroed() };
        assert_eq!(
            unsafe { libc::getrusage(libc::RUSAGE_THREAD, &mut usage) },
            0
        );
        let micros = |t: libc::timeval| t.tv_sec as u64 * 1_000_000 + t.tv_usec as u64;
        std::time::Duration::from_micros(micros(usage.ru_utime) + micros(usage.ru_stime))
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn a_check_that_closes_its_output_but_keeps_running_does_not_spin() {
        // Both readers finish at once, so the output channel is disconnected
        // for the whole second the check still runs.
        let before = thread_cpu();
        let (result, elapsed) = check("exec >&- 2>&-; sleep 1", 10);
        let cpu = thread_cpu() - before;
        assert!(result.passed, "{:?}", result.output);
        assert!(
            elapsed >= std::time::Duration::from_millis(900),
            "{elapsed:?}"
        );
        assert!(
            cpu < std::time::Duration::from_millis(300),
            "the poll loop spun: {cpu:?} of CPU in {elapsed:?}"
        );
    }

    #[cfg(unix)]
    #[test]
    fn a_graceful_stop_interrupts_the_checks_process_group() {
        // The check is outside the terminal's foreground group, so the
        // orchestrator passes Ctrl-C on itself; the shell's foreground
        // `sleep` gets it too, as it would from the terminal.
        let dir = tempfile::tempdir().unwrap();
        let calls = std::sync::atomic::AtomicUsize::new(0);
        let stop = || calls.fetch_add(1, Ordering::SeqCst) >= 3;
        let start = Instant::now();
        let result = run_shell_check_in(
            dir.path(),
            "check",
            "trap 'echo interrupted; exit 5' INT; sleep 30",
            std::time::Duration::from_secs(60),
            &stop,
        );
        assert!(start.elapsed() < std::time::Duration::from_secs(10));
        assert!(!result.passed);
        assert_eq!(result.exit_code, 5, "{}", result.output);
        assert_eq!(result.output, "interrupted");
    }

    #[cfg(unix)]
    #[test]
    fn a_check_that_writes_a_megabyte_to_each_stream_completes() {
        // Far past a 64 KiB pipe buffer: the old read-after-exit hung here
        // until the deadline killed the check.
        let (result, elapsed) = check(
            "head -c 1048576 /dev/zero | tr '\\0' o; head -c 1048576 /dev/zero | tr '\\0' e >&2",
            60,
        );
        assert!(result.passed, "{}", truncate(&result.output, 200));
        assert_eq!(result.exit_code, 0);
        assert!(elapsed < std::time::Duration::from_secs(20), "{elapsed:?}");
        assert_eq!(result.output.matches('o').count(), 1024 * 1024);
        assert!(result.output.matches('e').count() >= 1024 * 1024);
    }

    #[cfg(unix)]
    #[test]
    fn a_check_keeps_the_tail_of_oversized_output_and_its_exit_code() {
        let (result, _) = check(
            "head -c 3000000 /dev/zero | tr '\\0' x; echo; echo the-real-error; exit 3",
            60,
        );
        assert!(!result.passed);
        assert_eq!(result.exit_code, 3);
        assert!(result.output.starts_with("... (earlier output dropped)"));
        assert!(result.output.ends_with("the-real-error"));
        assert!(result.output.len() <= SHELL_CHECK_OUTPUT_CAP + 64);
    }

    #[cfg(unix)]
    #[test]
    fn a_check_past_its_deadline_is_killed_with_what_it_printed() {
        let (result, elapsed) = check("echo started; sleep 30", 1);
        assert!(!result.passed);
        assert_eq!(result.exit_code, -1);
        assert!(result.output.starts_with("timed out after 1s"));
        assert!(result.output.contains("started"));
        assert!(elapsed < std::time::Duration::from_secs(10), "{elapsed:?}");
    }

    #[cfg(unix)]
    #[test]
    fn a_background_process_holding_the_pipes_does_not_hold_the_result() {
        let (result, elapsed) = check("sleep 30 & echo done", 60);
        assert!(result.passed);
        assert_eq!(result.output, "done");
        assert!(elapsed < std::time::Duration::from_secs(10), "{elapsed:?}");
    }
}
