// Previous-runs context for prompt injection. Port of src/orchestrator/context.ts.

use std::collections::BTreeSet;
use std::path::Path;

use crate::orchestrator::run_file::{extract_summary, list_run_files, read_run_body};

pub const NO_PREVIOUS_RUNS: &str = "(No previous runs)";
const NO_SUMMARY: &str = "(No summary available)";
const TRUNCATED_SUFFIX: &str = "\n\n... (context truncated)";

/// Validators get targeted context via phase_tasks; these three inject runs.
pub fn needs_previous_runs_context(template_name: &str) -> bool {
    matches!(template_name, "planner" | "worker" | "phase_planner")
}

/// Recent 3 runs in full, older runs as Summary only, capped at max_chars.
/// `phase_run_ids` (when non-empty) scopes the context to the current phase.
pub fn build_runs_context(
    runs_dir: &Path,
    max_chars: usize,
    current_run_id: u64,
    phase_run_ids: Option<&BTreeSet<u64>>,
) -> String {
    let run_files: Vec<_> = list_run_files(runs_dir)
        .into_iter()
        .filter(|rf| rf.run_id < current_run_id)
        .filter(|rf| match phase_run_ids {
            Some(ids) => ids.contains(&rf.run_id),
            None => true,
        })
        .collect();

    if run_files.is_empty() {
        return NO_PREVIOUS_RUNS.to_string();
    }

    let split = run_files.len().saturating_sub(3);
    let mut sections = Vec::new();

    for rf in &run_files[..split] {
        let body = read_run_body(&rf.file_path);
        let header = format!("### Run {:03} ({}) — Summary Only", rf.run_id, rf.template);
        let summary = extract_summary(&body).unwrap_or_else(|| NO_SUMMARY.to_string());
        sections.push(format!("{header}\n\n{summary}"));
    }
    for rf in &run_files[split..] {
        let body = read_run_body(&rf.file_path);
        let header = format!("### Run {:03} ({}) — Full Output", rf.run_id, rf.template);
        sections.push(format!("{header}\n\n{body}"));
    }

    let mut result = sections.join("\n\n---\n\n");
    if result.len() > max_chars {
        // Cut on a newline inside the cap; a UTF-8 boundary is guaranteed
        // because '\n' is single-byte.
        let head = &result[..floor_char_boundary(&result, max_chars)];
        let cut = head.rfind('\n').unwrap_or(head.len());
        result = format!("{}{TRUNCATED_SUFFIX}", &head[..cut]);
    }
    result
}

fn floor_char_boundary(s: &str, mut index: usize) -> usize {
    if index >= s.len() {
        return s.len();
    }
    while !s.is_char_boundary(index) {
        index -= 1;
    }
    index
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::orchestrator::run_file::write_run_folder;
    use crate::orchestrator::types::{RunResult, RunStatus};

    fn result(id: u64, output: &str) -> RunResult {
        RunResult {
            run_id: id,
            template: "worker".to_string(),
            profile_name: "default".to_string(),
            status: RunStatus::Success,
            started_at: String::new(),
            finished_at: String::new(),
            duration_seconds: 1.0,
            output: output.to_string(),
            error: String::new(),
            return_code: 0,
            commit_hash: String::new(),
            run_dir: None,
            files_changed: Vec::new(),
            input_tokens: 0,
            output_tokens: 0,
            cache_read_tokens: 0,
            validator_name: None,
            session_id: String::new(),
            attempts: 1,
        }
    }

    #[test]
    fn older_runs_shrink_to_summaries_and_the_cap_holds() {
        let dir = tempfile::tempdir().unwrap();
        for id in 1..=5 {
            write_run_folder(
                dir.path(),
                &result(id, &format!("full body {id}\n\n## Summary\nsummary {id}")),
                "p",
            );
        }
        let context = build_runs_context(dir.path(), 100_000, 6, None);
        // Runs 1-2 summary-only, 3-5 full.
        assert!(context.contains("Run 001 (worker) — Summary Only"));
        assert!(context.contains("summary 1"));
        assert!(!context.contains("full body 1"));
        assert!(context.contains("Run 005 (worker) — Full Output"));
        assert!(context.contains("full body 5"));

        // Phase scoping filters to the given ids.
        let ids: BTreeSet<u64> = [4, 5].into_iter().collect();
        let scoped = build_runs_context(dir.path(), 100_000, 6, Some(&ids));
        assert!(!scoped.contains("Run 003"));
        assert!(scoped.contains("Run 004"));

        // The cap truncates with the marker.
        let capped = build_runs_context(dir.path(), 80, 6, None);
        assert!(capped.ends_with("... (context truncated)"));

        // No runs before id 1.
        assert_eq!(
            build_runs_context(dir.path(), 100, 1, None),
            NO_PREVIOUS_RUNS
        );
    }
}
