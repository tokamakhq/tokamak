// Port of commands/uninstall.ts — `tokamak uninstall [--force] [--purge]`.

use std::path::PathBuf;

use crate::commands::update::host_installed_binary_path;
use crate::config::{config_dir, config_file};
use crate::ui::logger::{log_error, log_info, log_success};
use crate::ui::select::{ask, PromptInput};

pub struct UninstallPaths {
    pub binary_path: PathBuf,
    pub config_file: PathBuf,
    pub config_dir: PathBuf,
}

pub fn default_uninstall_paths() -> UninstallPaths {
    UninstallPaths {
        binary_path: host_installed_binary_path(),
        config_file: config_file(),
        config_dir: config_dir(),
    }
}

/// Returns the process exit code instead of exiting, for testability.
pub fn run_uninstall_with(
    force: bool,
    purge: bool,
    paths: &UninstallPaths,
    confirm: &mut dyn FnMut() -> String,
) -> i32 {
    let binary_exists = paths.binary_path.exists();
    let has_config = paths.config_file.exists();

    if !binary_exists && !has_config {
        log_error("Tokamak does not appear to be installed.");
        return 1;
    }

    // Show summary of what will be removed.
    log_info("The following will be removed:");
    if binary_exists {
        log_info(&format!("  Binary: {}", paths.binary_path.display()));
    }
    if purge {
        log_info(&format!(
            "  Config directory: {}",
            paths.config_dir.display()
        ));
    } else if has_config {
        log_info(&format!("  Config file: {}", paths.config_file.display()));
    }

    // Prompt for confirmation unless --force.
    if !force {
        let answer = confirm().trim().to_lowercase();
        if answer != "y" && answer != "yes" {
            log_info("Uninstall cancelled.");
            return 0;
        }
    }

    if binary_exists {
        match std::fs::remove_file(&paths.binary_path) {
            Ok(()) => log_success(&format!("Removed binary: {}", paths.binary_path.display())),
            Err(err) => {
                log_error(&format!("Failed to remove binary: {err}"));
                return 1;
            }
        }
    }

    if purge {
        if paths.config_dir.exists() {
            match std::fs::remove_dir_all(&paths.config_dir) {
                Ok(()) => log_success(&format!(
                    "Removed config directory: {}",
                    paths.config_dir.display()
                )),
                Err(err) => {
                    log_error(&format!("Failed to remove config directory: {err}"));
                    return 1;
                }
            }
        }
    } else if paths.config_file.exists() {
        match std::fs::remove_file(&paths.config_file) {
            Ok(()) => log_success(&format!(
                "Removed config file: {}",
                paths.config_file.display()
            )),
            Err(err) => {
                log_error(&format!("Failed to remove config file: {err}"));
                return 1;
            }
        }
    }

    log_info(
        "If you added the binary to PATH manually, remember to remove it from your shell profile.",
    );
    log_success("Tokamak CLI uninstalled successfully.");
    0
}

pub fn run_uninstall(force: bool, purge: bool) {
    let paths = default_uninstall_paths();
    let mut confirm =
        || ask("Proceed? [y/N]: ", PromptInput::Stdin).unwrap_or_else(|_| "n".to_string());
    let code = run_uninstall_with(force, purge, &paths, &mut confirm);
    std::process::exit(code);
}

#[cfg(test)]
mod tests {
    use super::*;

    fn temp_paths(dir: &std::path::Path) -> UninstallPaths {
        UninstallPaths {
            binary_path: dir.join("tokamak"),
            config_file: dir.join(".tokamak").join("config.json"),
            config_dir: dir.join(".tokamak"),
        }
    }

    #[test]
    fn errors_when_nothing_is_installed() {
        let dir = tempfile::tempdir().unwrap();
        let paths = temp_paths(dir.path());
        let mut confirm = || "y".to_string();
        assert_eq!(run_uninstall_with(false, false, &paths, &mut confirm), 1);
    }

    #[test]
    fn cancels_on_a_negative_answer() {
        let dir = tempfile::tempdir().unwrap();
        let paths = temp_paths(dir.path());
        std::fs::write(&paths.binary_path, "bin").unwrap();
        let mut confirm = || "n".to_string();
        assert_eq!(run_uninstall_with(false, false, &paths, &mut confirm), 0);
        assert!(paths.binary_path.exists());
    }

    #[test]
    fn removes_binary_and_config_file_without_purge() {
        let dir = tempfile::tempdir().unwrap();
        let paths = temp_paths(dir.path());
        std::fs::create_dir_all(&paths.config_dir).unwrap();
        std::fs::write(&paths.binary_path, "bin").unwrap();
        std::fs::write(&paths.config_file, "{}").unwrap();
        std::fs::write(paths.config_dir.join("other.json"), "{}").unwrap();

        let mut confirm = || "yes".to_string();
        assert_eq!(run_uninstall_with(false, false, &paths, &mut confirm), 0);
        assert!(!paths.binary_path.exists());
        assert!(!paths.config_file.exists());
        // Without --purge the rest of ~/.tokamak stays.
        assert!(paths.config_dir.join("other.json").exists());
    }

    #[test]
    fn purge_removes_the_whole_config_directory_with_force() {
        let dir = tempfile::tempdir().unwrap();
        let paths = temp_paths(dir.path());
        std::fs::create_dir_all(&paths.config_dir).unwrap();
        std::fs::write(&paths.binary_path, "bin").unwrap();
        std::fs::write(&paths.config_file, "{}").unwrap();

        let mut confirm = || panic!("--force must skip the confirmation prompt");
        assert_eq!(run_uninstall_with(true, true, &paths, &mut confirm), 0);
        assert!(!paths.binary_path.exists());
        assert!(!paths.config_dir.exists());
    }
}
