// Git plumbing: smart staging, fallback commits, worktrees, merges.
// Port of src/orchestrator/git.ts.

use std::path::{Path, PathBuf};
use std::process::Command;

use crate::orchestrator::types::{FileChange, MergeOutcome, WorktreeInfo};

const WORKTREE_BASE: &str = ".tokamak/worktrees";

fn repo_bookkeeping_disabled() -> bool {
    std::env::var("TOKAMAK_DISABLE_REPO_BOOKKEEPING").as_deref() == Ok("1")
}

/// Run git with args in work_dir; Ok(stdout) only on exit 0.
fn git(work_dir: &Path, args: &[&str]) -> Result<String, String> {
    let mut command = Command::new("git");
    command.args(args);
    if args.first() == Some(&"commit") {
        if let Ok(id) = std::env::var("TOKAMAK_RUN_ID") {
            if id.len() == 36 && id.bytes().all(|c| c.is_ascii_hexdigit() || c == b'-') {
                command.args(["--trailer", &format!("Tokamak-Run: {id}")]);
            }
        }
    }
    let output = command
        .current_dir(work_dir)
        .output()
        .map_err(|err| err.to_string())?;
    if output.status.success() {
        Ok(String::from_utf8_lossy(&output.stdout).trim().to_string())
    } else {
        Err(String::from_utf8_lossy(&output.stderr).trim().to_string())
    }
}

pub fn is_git_repo(work_dir: &Path) -> bool {
    git(work_dir, &["rev-parse", "--git-dir"]).is_ok()
}

pub fn get_head_hash(work_dir: &Path) -> String {
    git(work_dir, &["rev-parse", "HEAD"]).unwrap_or_default()
}

pub fn get_current_branch(work_dir: &Path) -> String {
    git(work_dir, &["rev-parse", "--abbrev-ref", "HEAD"]).unwrap_or_else(|_| "main".to_string())
}

pub fn has_new_commits(work_dir: &Path, since_hash: &str) -> bool {
    let current = get_head_hash(work_dir);
    !current.is_empty() && current != since_hash
}

// ── Business-relevance filter (what a fallback commit may stage) ──────

const BUSINESS_EXTENSIONS: [&str; 26] = [
    ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs", ".go", ".py", ".pyi", ".rs",
    ".java", ".kt", ".scala", ".proto", ".sql", ".yaml", ".yml", ".toml", ".hcl", ".sh", ".c",
    ".h", ".cpp", ".hpp",
];

const IGNORED_EXACT: [&str; 17] = [
    "pnpm-lock.yaml",
    "yarn.lock",
    "package-lock.json",
    "bun.lock",
    "uv.lock",
    "poetry.lock",
    "requirements.txt",
    "Pipfile.lock",
    "go.sum",
    "go.mod",
    "swagger.json",
    "swagger.yaml",
    "openapi.json",
    "openapi.yaml",
    ".gitignore",
    ".gitattributes",
    "README.md",
];

const IGNORED_DIRS: [&str; 12] = [
    "dist/",
    "build/",
    "out/",
    ".next/",
    ".nuxt/",
    ".output/",
    "node_modules/",
    ".venv/",
    "venv/",
    ".vscode/",
    ".idea/",
    "docs/",
];

const IGNORED_SUFFIXES: [&str; 18] = [
    ".test.ts",
    ".test.tsx",
    ".spec.ts",
    ".spec.tsx",
    ".stories.tsx",
    ".stories.ts",
    ".pem",
    ".key",
    ".crt",
    ".p12",
    ".pfx",
    ".png",
    ".jpg",
    ".jpeg",
    ".gif",
    ".ico",
    ".svg",
    ".pdf",
];

pub fn is_business_relevant(file_path: &str) -> bool {
    let basename = file_path.rsplit('/').next().unwrap_or(file_path);

    if IGNORED_EXACT.contains(&basename) || basename == ".env" || basename.starts_with(".env.") {
        return false;
    }
    if IGNORED_DIRS.iter().any(|dir| file_path.contains(dir)) {
        return false;
    }
    if IGNORED_SUFFIXES.iter().any(|s| basename.ends_with(s)) {
        return false;
    }

    let Some(dot) = basename.rfind('.') else {
        return false;
    };
    BUSINESS_EXTENSIONS.contains(&&basename[dot..])
}

const SENSITIVE_EXACT: [&str; 6] = [
    "credentials.json",
    "secrets.json",
    "id_rsa",
    "id_ed25519",
    ".npmrc",
    ".pypirc",
];
const SENSITIVE_SUFFIXES: [&str; 6] = [".pem", ".key", ".p12", ".pfx", ".secret", ".env"];

/// Directories whose entire contents are off limits to a fallback commit.
const SENSITIVE_DIRS: [&str; 3] = ["secrets/", ".ssh/", ".gnupg/"];
/// Name fragments that make a file sensitive regardless of extension —
/// secrets.yaml, vault.hcl and credentials.toml all pass the extension
/// allowlist, so the name itself has to carry the decision. Erring toward
/// exclusion is safe here: a skipped file just isn't auto-committed; the
/// worker (a human-reviewed agent commit) can still include it deliberately.
const SENSITIVE_NAME_FRAGMENTS: [&str; 4] = ["secret", "credential", "vault", "keyring"];

fn is_sensitive(file_path: &str) -> bool {
    let basename = file_path.rsplit('/').next().unwrap_or(file_path);
    let lower = basename.to_lowercase();
    SENSITIVE_EXACT.contains(&basename)
        || basename == ".env"
        || basename.starts_with(".env.")
        || SENSITIVE_SUFFIXES.iter().any(|s| basename.ends_with(s))
        || SENSITIVE_DIRS.iter().any(|dir| file_path.contains(dir))
        || SENSITIVE_NAME_FRAGMENTS
            .iter()
            .any(|fragment| lower.contains(fragment))
}

/// Stage business-relevant, non-sensitive changes — tracked and untracked
/// alike. Tracked files get the same sensitivity gate as untracked ones: a
/// repo legitimately tracking secrets.yaml or vault.hcl (encrypted, SOPS,
/// templates) must not have a worker's edit to it auto-committed unreviewed.
fn smart_git_add(work_dir: &Path) -> Result<(), String> {
    let tracked = git(work_dir, &["diff", "--name-only"])?;
    for file in tracked
        .lines()
        .filter(|f| is_business_relevant(f) && !is_sensitive(f))
    {
        let _ = git(work_dir, &["add", "--", file]);
    }
    let untracked = git(work_dir, &["ls-files", "--others", "--exclude-standard"])?;
    for file in untracked
        .lines()
        .filter(|f| is_business_relevant(f) && !is_sensitive(f))
    {
        let _ = git(work_dir, &["add", "--", file]);
    }
    Ok(())
}

fn parse_numstat(output: &str) -> Vec<FileChange> {
    output
        .lines()
        .filter(|line| !line.is_empty())
        .filter_map(|line| {
            let mut parts = line.splitn(3, '\t');
            let additions = parts.next()?.parse().unwrap_or(0);
            let deletions = parts.next()?.parse().unwrap_or(0);
            let file = parts.next()?.to_string();
            Some(FileChange {
                file,
                additions,
                deletions,
            })
        })
        .collect()
}

pub fn get_changed_files_between(work_dir: &Path, from: &str, to: &str) -> Vec<FileChange> {
    git(work_dir, &["diff", "--numstat", from, to])
        .map(|out| parse_numstat(&out))
        .unwrap_or_default()
}

fn staged_diff_stats(work_dir: &Path) -> Vec<FileChange> {
    git(work_dir, &["diff", "--cached", "--numstat"])
        .map(|out| parse_numstat(&out))
        .unwrap_or_default()
}

/// If the worker didn't commit, commit for it (business-relevant files only).
pub fn git_commit_fallback(work_dir: &Path, task_id: &str, commit_format: &str) -> Option<String> {
    smart_git_add(work_dir).ok()?;

    // Anything staged?
    if git(work_dir, &["diff", "--cached", "--quiet"]).is_ok() {
        return None;
    }
    let _files = staged_diff_stats(work_dir);
    let scope = task_id.replace('.', "-");
    let message = commit_format
        .replace("<scope>", &scope)
        .replace("<description>", &format!("implement task {task_id}"));
    git(work_dir, &["commit", "-m", &message]).ok()?;
    git(work_dir, &["rev-parse", "HEAD"]).ok()
}

// ── Worktrees ────────────────────────────────────────────────────────

pub fn ensure_worktree_gitignore(work_dir: &Path) {
    if repo_bookkeeping_disabled() {
        return;
    }
    let gitignore = work_dir.join(".gitignore");
    let pattern = ".tokamak/worktrees/";
    match std::fs::read_to_string(&gitignore) {
        Ok(content) if content.contains(pattern) => {}
        Ok(content) => {
            let _ = std::fs::write(
                &gitignore,
                format!("{content}\n# tokamak ephemeral worktrees\n{pattern}\n"),
            );
        }
        Err(_) => {
            let _ = std::fs::write(
                &gitignore,
                format!("# tokamak ephemeral worktrees\n{pattern}\n"),
            );
        }
    }
}

pub fn create_worktree(
    work_dir: &Path,
    name: &str,
    base_branch: &str,
) -> Result<WorktreeInfo, String> {
    let worktree_path: PathBuf = work_dir.join(WORKTREE_BASE).join(name);
    let branch = format!("tokamak-wt-{name}");
    if let Some(parent) = worktree_path.parent() {
        std::fs::create_dir_all(parent).map_err(|err| err.to_string())?;
    }
    let path_str = worktree_path.display().to_string();
    git(
        work_dir,
        &["worktree", "add", "-b", &branch, &path_str, base_branch],
    )?;
    Ok(WorktreeInfo {
        path: path_str,
        branch,
        task_id: String::new(),
    })
}

pub fn remove_worktree(work_dir: &Path, worktree_path: &str) {
    if git(work_dir, &["worktree", "remove", "--force", worktree_path]).is_err() {
        let _ = std::fs::remove_dir_all(worktree_path);
        let _ = git(work_dir, &["worktree", "prune"]);
    }
    let branch_name = Path::new(worktree_path)
        .file_name()
        .map(|n| n.to_string_lossy().to_string())
        .unwrap_or_default();
    let _ = git(
        work_dir,
        &["branch", "-D", &format!("tokamak-wt-{branch_name}")],
    );
}

pub fn cleanup_orphaned_worktrees(work_dir: &Path) {
    let base = work_dir.join(WORKTREE_BASE);
    let Ok(entries) = std::fs::read_dir(&base) else {
        return;
    };
    for entry in entries.flatten() {
        if entry.file_type().map(|t| t.is_dir()).unwrap_or(false) {
            remove_worktree(work_dir, &entry.path().display().to_string());
        }
    }
    let _ = git(work_dir, &["worktree", "prune"]);
}

pub fn merge_worktree(work_dir: &Path, info: &WorktreeInfo) -> MergeOutcome {
    let message = format!("Merge task {}", info.task_id);
    if git(
        work_dir,
        &["merge", "--no-ff", &info.branch, "-m", &message],
    )
    .is_ok()
    {
        return MergeOutcome {
            success: true,
            conflicts: Vec::new(),
        };
    }
    let conflicts = git(work_dir, &["diff", "--name-only", "--diff-filter=U"])
        .map(|out| {
            out.lines()
                .filter(|l| !l.is_empty())
                .map(str::to_string)
                .collect::<Vec<_>>()
        })
        .unwrap_or_default();
    let _ = git(work_dir, &["merge", "--abort"]);
    MergeOutcome {
        success: false,
        conflicts: if conflicts.is_empty() {
            vec!["Unknown merge failure".to_string()]
        } else {
            conflicts
        },
    }
}

/// Restart the merge (for the conflict resolver to work on), then commit or
/// abort depending on whether conflicts remain afterwards.
pub fn begin_conflicted_merge(work_dir: &Path, branch: &str) {
    let _ = git(work_dir, &["merge", "--no-commit", branch]);
}

/// Does a file still carry merge conflict markers? `git add` clears a file's
/// unmerged stage the moment the resolver stages it, whether or not the
/// markers were actually removed — so an index check alone would commit a
/// half-resolved file to the user's branch as if the conflict were fixed.
/// The bare `=======` divider is common legitimate text (markdown underlines),
/// so only the unambiguous start/end markers decide.
fn has_conflict_markers(work_dir: &Path, file: &str) -> bool {
    let Ok(content) = std::fs::read_to_string(work_dir.join(file)) else {
        // Unreadable (binary, deleted): nothing texty to mis-commit.
        return false;
    };
    content
        .lines()
        .any(|line| line.starts_with("<<<<<<< ") || line.starts_with(">>>>>>> "))
}

pub fn finish_or_abort_merge(work_dir: &Path, task_id: &str, conflicted_files: &[String]) -> bool {
    let remaining = git(work_dir, &["diff", "--name-only", "--diff-filter=U"]).unwrap_or_default();
    let markers_left = conflicted_files
        .iter()
        .any(|file| has_conflict_markers(work_dir, file));
    if remaining.trim().is_empty() && !markers_left {
        let message = format!("Merge task {task_id} (conflict resolved)");
        let _ = git(work_dir, &["commit", "-m", &message]);
        return true;
    }
    let _ = git(work_dir, &["merge", "--abort"]);
    false
}

/// Stage + commit the session history directory (best effort).
pub fn commit_history_update(work_dir: &Path, history_dir: &str) {
    if repo_bookkeeping_disabled() || history_dir.is_empty() || !is_git_repo(work_dir) {
        return;
    }
    if git(work_dir, &["add", "--", history_dir]).is_err() {
        return;
    }
    if git(work_dir, &["diff", "--cached", "--quiet"]).is_ok() {
        return;
    }
    let _ = git(work_dir, &["commit", "-m", "chore: update project history"]);
}

pub fn changed_files_summary(work_dir: &Path) -> String {
    git(work_dir, &["diff", "--stat", "HEAD~10..HEAD"])
        .or_else(|_| git(work_dir, &["diff", "--stat"]))
        .unwrap_or_default()
}

pub fn recent_changed_files(work_dir: &Path) -> String {
    git(work_dir, &["diff", "--name-only", "HEAD~10", "HEAD"]).unwrap_or_default()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn business_relevance_matches_the_ts_filter() {
        assert!(is_business_relevant("src/main.rs"));
        assert!(is_business_relevant("api/handler.go"));
        assert!(is_business_relevant("schema.sql"));
        assert!(!is_business_relevant("pnpm-lock.yaml"));
        assert!(!is_business_relevant("dist/bundle.js"));
        assert!(!is_business_relevant(".env.production"));
        assert!(!is_business_relevant("src/thing.test.ts"));
        assert!(!is_business_relevant("logo.png"));
        assert!(!is_business_relevant("README.md"));
        assert!(
            !is_business_relevant("Makefile"),
            "no extension → not staged"
        );
    }

    #[test]
    fn sensitive_files_never_ride_a_fallback_commit() {
        assert!(is_sensitive(".env"));
        assert!(is_sensitive("config/.env.local"));
        assert!(is_sensitive("server.pem"));
        assert!(is_sensitive("deploy/id_rsa"));
        assert!(is_sensitive("credentials.json"));
        assert!(!is_sensitive("src/main.rs"));
    }

    /// `git add` clears a file's conflict stage whether or not the resolver
    /// actually removed the markers; the content check is what stops a
    /// half-resolved file being committed as a successful merge.
    #[test]
    fn leftover_conflict_markers_abort_the_merge() {
        let dir = tempfile::tempdir().unwrap();
        let repo = dir.path();
        for args in [
            vec!["init", "-q", "-b", "main"],
            vec!["config", "user.email", "t@t.t"],
            vec!["config", "user.name", "t"],
        ] {
            git(repo, &args).unwrap();
        }
        std::fs::write(repo.join("f.rs"), "base\n").unwrap();
        git(repo, &["add", "."]).unwrap();
        git(repo, &["commit", "-q", "-m", "base"]).unwrap();

        // Two branches touching the same line.
        git(repo, &["switch", "-qc", "side"]).unwrap();
        std::fs::write(repo.join("f.rs"), "side\n").unwrap();
        git(repo, &["commit", "-qam", "side"]).unwrap();
        git(repo, &["switch", "-q", "main"]).unwrap();
        std::fs::write(repo.join("f.rs"), "main\n").unwrap();
        git(repo, &["commit", "-qam", "main"]).unwrap();

        // Conflicted merge; "resolver" stages the file WITH markers left in.
        begin_conflicted_merge(repo, "side");
        let conflicted = std::fs::read_to_string(repo.join("f.rs")).unwrap();
        assert!(conflicted.contains("<<<<<<< "), "merge should conflict");
        git(repo, &["add", "f.rs"]).unwrap();
        let files = vec!["f.rs".to_string()];
        assert!(
            !finish_or_abort_merge(repo, "1.1", &files),
            "markers left in the file must abort, not commit"
        );
        let last = git(repo, &["log", "-1", "--format=%s"]).unwrap();
        assert_eq!(last, "main", "no merge commit was created");

        // A genuinely resolved file commits.
        begin_conflicted_merge(repo, "side");
        std::fs::write(repo.join("f.rs"), "merged\n").unwrap();
        git(repo, &["add", "f.rs"]).unwrap();
        assert!(finish_or_abort_merge(repo, "1.1", &files));
        let last = git(repo, &["log", "-1", "--format=%s"]).unwrap();
        assert!(last.contains("conflict resolved"));
    }

    /// secrets.yaml and vault.hcl pass the extension allowlist; the name and
    /// directory checks are what keep them out of fallback commits.
    #[test]
    fn secretlike_names_and_dirs_are_sensitive() {
        assert!(is_sensitive("secrets.yaml"));
        assert!(is_sensitive("config/vault.hcl"));
        assert!(is_sensitive("app/credentials.toml"));
        assert!(is_sensitive("secrets/anything.yaml"));
        assert!(is_sensitive(".ssh/config"));
        assert!(is_sensitive("Keyring.toml"));
        assert!(!is_sensitive("src/main.rs"));
        assert!(!is_sensitive("docker-compose.yaml"));
    }

    #[test]
    fn worktree_lifecycle_against_a_real_repo() {
        let dir = tempfile::tempdir().unwrap();
        let repo = dir.path();
        for args in [
            vec!["init", "-q", "-b", "main"],
            vec!["config", "user.email", "t@t.t"],
            vec!["config", "user.name", "t"],
        ] {
            assert!(git(repo, &args).is_ok(), "git {args:?}");
        }
        std::fs::write(repo.join("a.rs"), "fn main() {}\n").unwrap();
        git(repo, &["add", "."]).unwrap();
        git(repo, &["commit", "-q", "-m", "init"]).unwrap();
        assert!(is_git_repo(repo));
        let base = get_current_branch(repo);

        let wt = create_worktree(repo, "phase-1-B1-1-1", &base).unwrap();
        assert!(Path::new(&wt.path).is_dir());

        // Commit in the worktree, merge it back.
        std::fs::write(Path::new(&wt.path).join("b.rs"), "pub fn b() {}\n").unwrap();
        git(Path::new(&wt.path), &["add", "."]).unwrap();
        git(Path::new(&wt.path), &["commit", "-q", "-m", "task"]).unwrap();
        let mut info = wt.clone();
        info.task_id = "1.1".to_string();
        let merged = merge_worktree(repo, &info);
        assert!(merged.success, "conflicts: {:?}", merged.conflicts);
        assert!(repo.join("b.rs").exists());

        remove_worktree(repo, &wt.path);
        assert!(!Path::new(&wt.path).exists());

        // A TRACKED sensitive file: committed once by a human, then modified
        // by a "worker". The fallback commit must not pick the edit up — the
        // tracked path used to skip the sensitivity gate entirely.
        std::fs::write(repo.join("secrets.yaml"), "key: placeholder\n").unwrap();
        git(repo, &["add", "secrets.yaml"]).unwrap();
        git(repo, &["commit", "-q", "-m", "track secrets template"]).unwrap();
        std::fs::write(repo.join("secrets.yaml"), "key: leaked-by-worker\n").unwrap();

        // Fallback commit stages relevant files only.
        std::fs::write(repo.join("c.rs"), "pub fn c() {}\n").unwrap();
        std::fs::write(repo.join(".env"), "SECRET=1\n").unwrap();
        let hash = git_commit_fallback(repo, "1.2", "feat(<scope>): <description>");
        assert!(hash.is_some());
        let last_message = git(repo, &["log", "-1", "--format=%s"]).unwrap();
        assert_eq!(last_message, "feat(1-2): implement task 1.2");
        let committed = git(repo, &["show", "--name-only", "--format=", "HEAD"]).unwrap();
        assert!(committed.contains("c.rs"));
        assert!(
            !committed.contains(".env"),
            ".env must never be auto-committed"
        );
        assert!(
            !committed.contains("secrets.yaml"),
            "a tracked sensitive file's edit must not ride the fallback commit"
        );
        let still_dirty = git(repo, &["diff", "--name-only"]).unwrap();
        assert!(
            still_dirty.contains("secrets.yaml"),
            "the edit stays in the working tree for a human to review"
        );
    }
}
