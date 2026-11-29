// Line-based orchestrator display.
//
// The TS orchestrator had two fronts: an Ink/React TUI and this — the plain
// event-to-line renderer it fell back to without a TTY. The Rust port keeps
// only the line renderer: every engine event still reaches the terminal, in
// order, and the output is identical whether interactive or piped to a log.
// Parallel workers print through a shared lock so lines never interleave.

use std::io::Write;
use std::sync::Mutex;

use crate::orchestrator::types::TaskStatus;
use crate::ui::style;

pub struct Display {
    lock: Mutex<()>,
}

impl Display {
    pub fn new() -> Display {
        Display {
            lock: Mutex::new(()),
        }
    }

    fn line(&self, text: &str) {
        let _guard = self.lock.lock();
        let mut stdout = std::io::stdout().lock();
        let _ = writeln!(stdout, "{text}");
        let _ = stdout.flush();
    }

    pub fn info(&self, message: &str) {
        self.line(&format!("{} {message}", style::blue("i")));
    }

    pub fn success(&self, message: &str) {
        self.line(&format!("{} {message}", style::green("✓")));
    }

    pub fn warn(&self, message: &str) {
        self.line(&format!("{} {message}", style::yellow("!")));
    }

    pub fn error(&self, message: &str) {
        self.line(&format!("{} {message}", style::red("✗")));
    }

    pub fn phase_header(&self, title: &str) {
        self.line("");
        self.line(&style::bold_cyan(&format!("━━━━ {title} ━━━━")));
        self.line("");
    }

    pub fn batch_header(&self, batch_id: &str, task_ids: &[String], parallel: bool) {
        let mode = if parallel { "parallel" } else { "sequential" };
        self.line(&format!(
            "{} {batch_id} [{mode}]: {}",
            style::cyan("▶"),
            task_ids.join(", ")
        ));
    }

    pub fn task_status(&self, task_id: &str, description: &str, status: TaskStatus) {
        let icon = match status {
            TaskStatus::Verified => style::green("✓"),
            TaskStatus::Implemented => style::cyan("◆"),
            TaskStatus::InProgress => style::yellow("…"),
            TaskStatus::Failed => style::red("✗"),
            TaskStatus::Pending => style::dim("·"),
        };
        let label = match status {
            TaskStatus::Verified => "verified",
            TaskStatus::Implemented => "implemented",
            TaskStatus::InProgress => "in progress",
            TaskStatus::Failed => "failed",
            TaskStatus::Pending => "pending",
        };
        self.line(&format!(
            "  {icon} {task_id} {} — {label}",
            style::dim(description)
        ));
    }

    pub fn shell_check_result(&self, name: &str, passed: bool, detail: &str) {
        if passed {
            self.line(&format!("    {} {name}", style::green("✓")));
        } else {
            let tail = if detail.is_empty() {
                String::new()
            } else {
                format!(" — {}", style::dim(detail))
            };
            self.line(&format!("    {} {name}{tail}", style::red("✗")));
        }
    }

    pub fn merge_result(&self, task_id: &str, success: bool, conflicts: &[String]) {
        if success {
            self.line(&format!("  {} merged {task_id}", style::green("✓")));
        } else {
            self.line(&format!(
                "  {} merge conflict on {task_id}: {}",
                style::red("✗"),
                conflicts.join(", ")
            ));
        }
    }

    pub fn run_start(&self, label: &str, prompt_chars: usize, context: &str) {
        let context_part = if context.is_empty() {
            String::new()
        } else {
            format!(" [{context}]")
        };
        self.line(&format!(
            "  {} {label}{context_part} ({prompt_chars} chars)",
            style::dim("→ claude")
        ));
    }

    pub fn run_end(&self, label: &str, ok: bool, duration_seconds: f64) {
        if ok {
            self.line(&format!(
                "  {} {label} completed ({duration_seconds:.1}s)",
                style::green("✓")
            ));
        } else {
            self.line(&format!("  {} {label} failed", style::red("✗")));
        }
    }

    pub fn progress_bar(&self, verified: usize, total: usize) {
        if total == 0 {
            return;
        }
        const WIDTH: usize = 30;
        let filled = (verified * WIDTH) / total;
        let bar: String = "█".repeat(filled) + &"░".repeat(WIDTH - filled);
        self.line(&format!(
            "  {} {verified}/{total} tasks verified",
            style::green(&bar)
        ));
    }
}
