// CHECKLIST.json — phases, batches, the task state machine, auto-repair.
// Port of src/orchestrator/checklist.ts.

use std::collections::BTreeSet;
use std::path::Path;

use serde_json::Value;

use crate::orchestrator::types::{ChecklistData, Phase, PhaseStatus, TaskItem, TaskStatus};

#[derive(Debug, Clone)]
pub struct Checklist {
    pub data: ChecklistData,
}

pub struct Progress {
    pub verified: usize,
    pub total: usize,
    pub percentage: u32,
}

/// Make an id safe to appear in filesystem paths and git branch names:
/// anything outside [A-Za-z0-9._-] becomes '-'. CHECKLIST.json is written by
/// an LLM planner reacting to a user-supplied plan (and is sometimes hand
/// edited), so ids are attacker-influenceable — a phase id like
/// "../../../home/user/.ssh/x" must never traverse out of the history dir.
/// Replacing '/' and '\\' (and ':' for Windows drives) makes any remaining
/// dots inert: without a separator, ".." is just filename text.
pub fn sanitize_id(id: &str) -> String {
    let cleaned: String = id
        .chars()
        .map(|c| {
            if c.is_ascii_alphanumeric() || matches!(c, '.' | '_' | '-') {
                c
            } else {
                '-'
            }
        })
        .collect();
    let trimmed = cleaned.trim_matches(|c| c == '.' || c == '-').to_string();
    if trimmed.is_empty() {
        "id".to_string()
    } else {
        trimmed
    }
}

impl Checklist {
    pub fn from_value(raw: &Value) -> Result<Checklist, String> {
        let data: ChecklistData =
            serde_json::from_value(raw.clone()).map_err(|err| err.to_string())?;
        Ok(Checklist { data })
    }

    pub fn from_file(path: &Path) -> Result<Checklist, String> {
        let text = std::fs::read_to_string(path).map_err(|err| err.to_string())?;
        let raw: Value = serde_json::from_str(&text).map_err(|err| err.to_string())?;
        Checklist::from_value(&raw)
    }

    pub fn save(&self, path: &Path) -> Result<(), String> {
        let json = serde_json::to_string_pretty(&self.data).map_err(|err| err.to_string())?;
        crate::orchestrator::run_file::write_atomic(path, &json).map_err(|err| err.to_string())
    }

    // ── Phase management ──────────────────────────────────────────────

    pub fn phase(&self, phase_id: &str) -> Option<&Phase> {
        self.data.phases.iter().find(|p| p.id == phase_id)
    }

    fn phase_mut(&mut self, phase_id: &str) -> Option<&mut Phase> {
        self.data.phases.iter_mut().find(|p| p.id == phase_id)
    }

    pub fn is_phase_complete(&self, phase_id: &str) -> bool {
        self.phase(phase_id)
            .map(|p| p.tasks.iter().all(|t| t.status == TaskStatus::Verified))
            .unwrap_or(false)
    }

    pub fn mark_phase_completed(&mut self, phase_id: &str) {
        if let Some(phase) = self.phase_mut(phase_id) {
            phase.status = PhaseStatus::Completed;
        }
    }

    pub fn mark_phase_in_progress(&mut self, phase_id: &str) {
        if let Some(phase) = self.phase_mut(phase_id) {
            phase.status = PhaseStatus::InProgress;
        }
    }

    pub fn has_tasks_for_phase(&self, phase_id: &str) -> bool {
        self.phase(phase_id)
            .map(|p| !p.tasks.is_empty())
            .unwrap_or(false)
    }

    // ── Task queries ──────────────────────────────────────────────────

    pub fn task(&self, task_id: &str) -> Option<&TaskItem> {
        self.data
            .phases
            .iter()
            .flat_map(|p| p.tasks.iter())
            .find(|t| t.id == task_id)
    }

    fn task_mut(&mut self, task_id: &str) -> Option<&mut TaskItem> {
        self.data
            .phases
            .iter_mut()
            .flat_map(|p| p.tasks.iter_mut())
            .find(|t| t.id == task_id)
    }

    /// Group a phase's tasks by batch number, batches sorted ascending.
    pub fn batches(&self, phase_id: &str) -> Vec<Vec<TaskItem>> {
        let Some(phase) = self.phase(phase_id) else {
            return Vec::new();
        };
        let mut numbers: Vec<u32> = phase.tasks.iter().map(|t| t.batch.max(1)).collect();
        numbers.sort_unstable();
        numbers.dedup();
        numbers
            .into_iter()
            .map(|n| {
                phase
                    .tasks
                    .iter()
                    .filter(|t| t.batch.max(1) == n)
                    .cloned()
                    .collect()
            })
            .collect()
    }

    // ── State transitions ─────────────────────────────────────────────

    pub fn mark_in_progress(&mut self, task_id: &str) {
        if let Some(task) = self.task_mut(task_id) {
            task.status = TaskStatus::InProgress;
        }
    }

    pub fn mark_implemented(&mut self, task_id: &str) {
        if let Some(task) = self.task_mut(task_id) {
            task.status = TaskStatus::Implemented;
        }
    }

    pub fn mark_verified(&mut self, task_ids: &[String]) {
        for id in task_ids {
            if let Some(task) = self.task_mut(id) {
                task.status = TaskStatus::Verified;
            }
        }
    }

    pub fn mark_failed(&mut self, task_id: &str, reason: &str) {
        if let Some(task) = self.task_mut(task_id) {
            task.status = TaskStatus::Failed;
            task.fail_reason = Some(reason.to_string());
            task.retry_count = Some(task.retry_count.unwrap_or(0) + 1);
        }
    }

    pub fn reset_for_retry(&mut self, task_id: &str) {
        if let Some(task) = self.task_mut(task_id) {
            task.status = TaskStatus::Pending;
        }
    }

    pub fn add_fix_task(&mut self, phase_id: &str, task: TaskItem) {
        if let Some(phase) = self.phase_mut(phase_id) {
            phase.tasks.push(task);
        }
    }

    // ── Completion ────────────────────────────────────────────────────

    pub fn is_complete(&self) -> bool {
        self.data
            .phases
            .iter()
            .all(|p| p.status == PhaseStatus::Completed)
    }

    pub fn progress(&self) -> Progress {
        let mut verified = 0;
        let mut total = 0;
        for phase in &self.data.phases {
            for task in &phase.tasks {
                total += 1;
                if task.status == TaskStatus::Verified {
                    verified += 1;
                }
            }
        }
        let percentage = if total > 0 {
            ((verified as f64 / total as f64) * 100.0).round() as u32
        } else {
            0
        };
        Progress {
            verified,
            total,
            percentage,
        }
    }

    // ── Prompt-facing renderings ──────────────────────────────────────

    pub fn phase_summary(&self) -> String {
        let mut lines = Vec::new();
        for phase in &self.data.phases {
            let total = phase.tasks.len();
            let count = |s: TaskStatus| phase.tasks.iter().filter(|t| t.status == s).count();
            let verified = count(TaskStatus::Verified);
            let implemented = count(TaskStatus::Implemented);
            let failed = count(TaskStatus::Failed);
            let pending = count(TaskStatus::Pending) + count(TaskStatus::InProgress);

            let mut parts = Vec::new();
            if verified > 0 {
                parts.push(format!("{verified} verified"));
            }
            if implemented > 0 {
                parts.push(format!("{implemented} implemented"));
            }
            if failed > 0 {
                parts.push(format!("{failed} failed"));
            }
            if pending > 0 {
                parts.push(format!("{pending} pending"));
            }
            let status = if parts.is_empty() {
                "no tasks".to_string()
            } else {
                parts.join(", ")
            };

            let icon = match phase.status {
                PhaseStatus::Completed => "[x]",
                PhaseStatus::InProgress => "[~]",
                PhaseStatus::Pending => "[ ]",
            };
            lines.push(format!(
                "{icon} **{}** ({}): {total} tasks — {status}",
                phase.name, phase.id
            ));

            for task in &phase.tasks {
                let task_icon = match task.status {
                    TaskStatus::Verified => "x",
                    TaskStatus::Failed => "!",
                    _ => " ",
                };
                lines.push(format!(
                    "  - [{task_icon}] {}: {}",
                    task.id, task.description
                ));
            }
        }
        lines.join("\n")
    }

    pub fn to_markdown(&self) -> String {
        let progress = self.progress();
        let mut lines = vec![
            format!("# Checklist: {}", self.data.project_name),
            String::new(),
            format!(
                "**Progress:** {}/{} ({}%)",
                progress.verified, progress.total, progress.percentage
            ),
            String::new(),
        ];

        for phase in &self.data.phases {
            let phase_icon = match phase.status {
                PhaseStatus::Completed => "[x]",
                PhaseStatus::InProgress => "[~]",
                PhaseStatus::Pending => "[ ]",
            };
            lines.push(format!("## {phase_icon} {} ({})", phase.name, phase.id));
            if let Some(description) = &phase.description {
                lines.push(description.clone());
            }
            lines.push(String::new());

            for task in &phase.tasks {
                let icon = match task.status {
                    TaskStatus::Verified => "[x]",
                    TaskStatus::Implemented => "[~]",
                    TaskStatus::InProgress => "[>]",
                    TaskStatus::Failed => "[!]",
                    TaskStatus::Pending => "[ ]",
                };
                let mut line = format!("- {icon} **{}**: {}", task.id, task.description);
                if let Some(reason) = &task.fail_reason {
                    line.push_str(&format!(" *(failed: {reason})*"));
                }
                lines.push(line);
                for criterion in &task.acceptance_criteria {
                    lines.push(format!("  - {criterion}"));
                }
            }
            lines.push(String::new());
        }

        lines.join("\n")
    }

    pub fn format_task_for_worker(&self, task_id: &str) -> String {
        let Some(task) = self.task(task_id) else {
            return String::new();
        };
        let mut lines = vec![
            format!("## Task {}: {}", task.id, task.description),
            String::new(),
        ];
        if let Some(guidelines) = &task.guidelines {
            lines.push("### Guidelines".to_string());
            lines.push(guidelines.clone());
            lines.push(String::new());
        }
        if !task.acceptance_criteria.is_empty() {
            lines.push("### Acceptance Criteria".to_string());
            for criterion in &task.acceptance_criteria {
                lines.push(format!("- {criterion}"));
            }
            lines.push(String::new());
        }
        if task.batch > 1 {
            lines.push(format!("### Batch: {}", task.batch));
            lines.push(String::new());
        }
        lines.join("\n")
    }

    // ── Auto-repair / validation (on the raw JSON) ────────────────────

    /// Fix the structural mistakes planners actually make: missing ids and
    /// statuses, absent cycle_config, duplicate task ids, legacy depends_on.
    pub fn repair(raw: &mut Value) -> Vec<String> {
        let mut fixes = Vec::new();

        let Some(obj) = raw.as_object_mut() else {
            return fixes;
        };

        if !obj.contains_key("cycle_config") && !obj.contains_key("cycleConfig") {
            obj.insert(
                "cycle_config".to_string(),
                serde_json::json!({
                    "validators": [],
                    "shell_checks": [],
                    "commit_format": "feat(<scope>): <description>",
                }),
            );
            fixes.push("Added default cycle_config".to_string());
        }

        let Some(phases) = obj.get_mut("phases").and_then(Value::as_array_mut) else {
            return fixes;
        };

        let mut global_task_ids: BTreeSet<String> = BTreeSet::new();

        for (pi, phase) in phases.iter_mut().enumerate() {
            let Some(phase) = phase.as_object_mut() else {
                continue;
            };
            if phase
                .get("id")
                .and_then(Value::as_str)
                .unwrap_or("")
                .is_empty()
            {
                let id = format!("phase-{}", pi + 1);
                fixes.push(format!("Phase {pi}: generated id '{id}'"));
                phase.insert("id".to_string(), Value::String(id));
            }
            {
                let id = phase
                    .get("id")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_string();
                let safe = sanitize_id(&id);
                if safe != id {
                    fixes.push(format!("Phase {pi}: sanitized id '{id}' to '{safe}'"));
                    phase.insert("id".to_string(), Value::String(safe));
                }
            }
            if phase
                .get("name")
                .and_then(Value::as_str)
                .unwrap_or("")
                .is_empty()
            {
                let name = format!("Phase {}", pi + 1);
                fixes.push(format!("Phase {pi}: generated name '{name}'"));
                phase.insert("name".to_string(), Value::String(name));
            }
            if phase.get("status").and_then(Value::as_str).is_none() {
                phase.insert("status".to_string(), Value::String("pending".to_string()));
            }

            let Some(tasks) = phase.get_mut("tasks").and_then(Value::as_array_mut) else {
                continue;
            };

            for (ti, task) in tasks.iter_mut().enumerate() {
                let Some(task) = task.as_object_mut() else {
                    continue;
                };
                if task
                    .get("id")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .is_empty()
                {
                    let id = format!("{}.{}", pi + 1, ti + 1);
                    fixes.push(format!("Phase {pi}, task {ti}: generated id '{id}'"));
                    task.insert("id".to_string(), Value::String(id));
                }
                {
                    let id = task
                        .get("id")
                        .and_then(Value::as_str)
                        .unwrap_or("")
                        .to_string();
                    let safe = sanitize_id(&id);
                    if safe != id {
                        fixes.push(format!("Task: sanitized id '{id}' to '{safe}'"));
                        task.insert("id".to_string(), Value::String(safe));
                    }
                }
                let has_criteria = task
                    .get("acceptance_criteria")
                    .or_else(|| task.get("acceptanceCriteria"))
                    .map(Value::is_array)
                    .unwrap_or(false);
                if !has_criteria {
                    let tid = task
                        .get("id")
                        .and_then(Value::as_str)
                        .unwrap_or("?")
                        .to_string();
                    task.insert("acceptance_criteria".to_string(), Value::Array(Vec::new()));
                    fixes.push(format!("Task {tid}: added empty acceptance_criteria"));
                }
                if task.get("status").and_then(Value::as_str).is_none() {
                    task.insert("status".to_string(), Value::String("pending".to_string()));
                }

                // Duplicate ids across all phases get a -N suffix.
                let tid = task
                    .get("id")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_string();
                if global_task_ids.contains(&tid) {
                    let mut suffix = 2;
                    while global_task_ids.contains(&format!("{tid}-{suffix}")) {
                        suffix += 1;
                    }
                    let new_id = format!("{tid}-{suffix}");
                    fixes.push(format!("Renamed duplicate task ID '{tid}' to '{new_id}'"));
                    task.insert("id".to_string(), Value::String(new_id.clone()));
                    global_task_ids.insert(new_id);
                } else {
                    global_task_ids.insert(tid);
                }

                // Legacy depends_on → batch 1.
                let has_deps = task.contains_key("depends_on") || task.contains_key("dependsOn");
                if has_deps && !task.contains_key("batch") {
                    let tid = task
                        .get("id")
                        .and_then(Value::as_str)
                        .unwrap_or("?")
                        .to_string();
                    task.insert("batch".to_string(), Value::from(1));
                    task.remove("depends_on");
                    task.remove("dependsOn");
                    fixes.push(format!("Task {tid}: migrated from depends_on to batch 1"));
                }

                let batch_valid = task
                    .get("batch")
                    .and_then(Value::as_u64)
                    .map(|n| n >= 1)
                    .unwrap_or(false);
                if !batch_valid {
                    let tid = task
                        .get("id")
                        .and_then(Value::as_str)
                        .unwrap_or("?")
                        .to_string();
                    task.insert("batch".to_string(), Value::from(1));
                    fixes.push(format!(
                        "Task {tid}: set batch to 1 (was missing or invalid)"
                    ));
                }
            }
        }

        fixes
    }

    /// Hard errors and soft warnings on raw checklist JSON. Run repair first.
    pub fn validate(raw: &Value) -> (Vec<String>, Vec<String>) {
        let mut errors = Vec::new();
        let mut warnings = Vec::new();

        let Some(obj) = raw.as_object() else {
            return (vec!["Data must be an object".to_string()], warnings);
        };

        match obj.get("phases").and_then(Value::as_array) {
            None => errors.push("Missing or invalid 'phases' array".to_string()),
            Some(phases) if phases.is_empty() => {
                errors.push("Must have at least 1 phase".to_string())
            }
            Some(phases) => {
                let mut all_ids: BTreeSet<String> = BTreeSet::new();
                for (pi, phase) in phases.iter().enumerate() {
                    let phase = phase.as_object();
                    let get = |key: &str| {
                        phase
                            .and_then(|p| p.get(key))
                            .and_then(Value::as_str)
                            .unwrap_or("")
                    };
                    if get("id").is_empty() {
                        errors.push(format!("Phase {pi}: missing 'id'"));
                    }
                    if get("name").is_empty() {
                        errors.push(format!("Phase {pi}: missing 'name'"));
                    }
                    let Some(tasks) = phase.and_then(|p| p.get("tasks")).and_then(Value::as_array)
                    else {
                        errors.push(format!("Phase {pi}: missing or invalid 'tasks' array"));
                        continue;
                    };
                    for (ti, task) in tasks.iter().enumerate() {
                        let task = task.as_object();
                        let id = task
                            .and_then(|t| t.get("id"))
                            .and_then(Value::as_str)
                            .unwrap_or("");
                        if id.is_empty() {
                            errors.push(format!("Phase {pi}, task {ti}: missing 'id'"));
                        } else {
                            if all_ids.contains(id) {
                                errors.push(format!("Duplicate task ID: {id}"));
                            }
                            all_ids.insert(id.to_string());
                        }
                        let description = task
                            .and_then(|t| t.get("description"))
                            .and_then(Value::as_str)
                            .unwrap_or("");
                        if description.is_empty() {
                            errors.push(format!("Phase {pi}, task {ti}: missing 'description'"));
                        }
                        match task.and_then(|t| t.get("batch")) {
                            None | Some(Value::Null) => warnings.push(format!(
                                "Task {}: missing batch (will default to 1)",
                                if id.is_empty() {
                                    format!("phase-{pi}")
                                } else {
                                    id.to_string()
                                }
                            )),
                            Some(batch) => {
                                let ok = batch.as_u64().map(|n| n >= 1).unwrap_or(false);
                                if !ok {
                                    errors.push(format!(
                                        "Task {id}: batch must be a positive integer (got {batch})"
                                    ));
                                }
                            }
                        }
                        let has_criteria = task
                            .and_then(|t| {
                                t.get("acceptance_criteria")
                                    .or_else(|| t.get("acceptanceCriteria"))
                            })
                            .map(Value::is_array)
                            .unwrap_or(false);
                        if !has_criteria {
                            warnings.push(format!(
                                "Task {}: missing acceptance_criteria",
                                if id.is_empty() {
                                    format!("{pi}.{ti}")
                                } else {
                                    id.to_string()
                                }
                            ));
                        }
                    }
                }
            }
        }

        let cycle = obj.get("cycle_config").or_else(|| obj.get("cycleConfig"));
        match cycle.and_then(Value::as_object) {
            None => warnings.push("Missing cycle_config — using defaults".to_string()),
            Some(cc) => {
                let has_validators = cc
                    .get("validators")
                    .and_then(Value::as_array)
                    .map(|a| !a.is_empty())
                    .unwrap_or(false);
                let has_checks = cc
                    .get("shell_checks")
                    .or_else(|| cc.get("shellChecks"))
                    .and_then(Value::as_array)
                    .map(|a| !a.is_empty())
                    .unwrap_or(false);
                if !has_validators && !has_checks {
                    warnings.push(
                        "cycle_config has no validators or shell checks — validation gates will be skipped"
                            .to_string(),
                    );
                }
            }
        }

        (errors, warnings)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sample() -> Value {
        serde_json::json!({
            "project_name": "demo",
            "cycle_config": {
                "validators": [{"template": "reviewer", "frequency": "end_of_phase"}],
                "shell_checks": [{"command": "cargo test", "frequency": "every_batch", "name": "tests"}],
                "commit_format": "feat(<scope>): <description>"
            },
            "phases": [{
                "id": "phase-1",
                "name": "Build",
                "status": "pending",
                "tasks": [
                    {"id": "1.1", "description": "a", "status": "pending", "acceptance_criteria": ["works"], "batch": 1},
                    {"id": "1.2", "description": "b", "status": "pending", "acceptance_criteria": [], "batch": 2}
                ]
            }]
        })
    }

    #[test]
    fn parses_batches_and_state_transitions() {
        let mut checklist = Checklist::from_value(&sample()).unwrap();
        let batches = checklist.batches("phase-1");
        assert_eq!(batches.len(), 2);
        assert_eq!(batches[0][0].id, "1.1");
        assert_eq!(batches[1][0].id, "1.2");

        checklist.mark_in_progress("1.1");
        checklist.mark_implemented("1.1");
        checklist.mark_verified(&["1.1".to_string()]);
        assert_eq!(checklist.task("1.1").unwrap().status, TaskStatus::Verified);
        assert!(!checklist.is_phase_complete("phase-1"));
        checklist.mark_verified(&["1.2".to_string()]);
        assert!(checklist.is_phase_complete("phase-1"));

        let progress = checklist.progress();
        assert_eq!((progress.verified, progress.total), (2, 2));
    }

    #[test]
    fn repair_fills_ids_statuses_and_dedupes() {
        let mut raw = serde_json::json!({
            "phases": [{
                "tasks": [
                    {"description": "a"},
                    {"id": "1.1", "description": "b", "depends_on": ["x"]},
                    {"id": "1.1", "description": "c"}
                ]
            }]
        });
        let fixes = Checklist::repair(&mut raw);
        assert!(fixes.iter().any(|f| f.contains("cycle_config")));
        assert!(fixes.iter().any(|f| f.contains("generated id")));
        assert!(fixes.iter().any(|f| f.contains("depends_on")));
        assert!(fixes.iter().any(|f| f.contains("duplicate")));

        let checklist = Checklist::from_value(&raw).unwrap();
        let ids: Vec<&str> = checklist.data.phases[0]
            .tasks
            .iter()
            .map(|t| t.id.as_str())
            .collect();
        assert_eq!(ids, vec!["1.1", "1.1-2", "1.1-3"]);
        let (errors, _warnings) = Checklist::validate(&raw);
        assert!(errors.is_empty(), "post-repair errors: {errors:?}");
    }

    /// CHECKLIST.json ids come from an LLM reacting to a user-supplied plan
    /// (or a hand-edited file); phase ids become filesystem paths and task
    /// ids become worktree/branch names, so a hostile id must never survive
    /// repair with separators in it.
    #[test]
    fn hostile_ids_cannot_traverse_paths() {
        assert_eq!(sanitize_id("phase-1"), "phase-1");
        assert_eq!(sanitize_id("1.2"), "1.2");
        assert_eq!(
            sanitize_id("../../../home/user/.ssh/evil"),
            "home-user-.ssh-evil"
        );
        assert_eq!(sanitize_id("/etc/passwd"), "etc-passwd");
        assert_eq!(sanitize_id("..\\..\\win"), "win");
        assert_eq!(sanitize_id("C:\\evil"), "C--evil");
        assert_eq!(sanitize_id("...."), "id");

        let mut raw = serde_json::json!({
            "phases": [{
                "id": "../../escape",
                "name": "P",
                "tasks": [{"id": "../task", "description": "d"}]
            }]
        });
        let fixes = Checklist::repair(&mut raw);
        assert!(
            fixes.iter().any(|f| f.contains("sanitized id")),
            "{fixes:?}"
        );
        assert_eq!(raw["phases"][0]["id"], "escape");
        assert_eq!(raw["phases"][0]["tasks"][0]["id"], "task");
    }

    /// The JSON written back must keep the TS-era snake_case shape — old
    /// sessions and the planner templates both speak it.
    #[test]
    fn round_trips_the_frozen_json_shape() {
        let checklist = Checklist::from_value(&sample()).unwrap();
        let out = serde_json::to_value(&checklist.data).unwrap();
        assert!(out.get("project_name").is_some());
        assert!(out.get("cycle_config").is_some());
        assert!(out["cycle_config"].get("shell_checks").is_some());
        assert!(out["cycle_config"].get("commit_format").is_some());
        assert!(out["phases"][0]["tasks"][0]
            .get("acceptance_criteria")
            .is_some());
        assert_eq!(out["phases"][0]["tasks"][0]["status"], "pending");
    }
}
