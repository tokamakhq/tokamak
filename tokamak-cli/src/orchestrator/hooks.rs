// Observational shell hooks at orchestrator events. Port of src/orchestrator/hooks.ts.
//
// Hooks receive the JSON payload on stdin and TOKAMAK_EVENT / TOKAMAK_WORK_DIR /
// TOKAMAK_SESSION_DIR in the environment. Failures log warnings, never abort.

use std::collections::BTreeMap;
use std::io::Write;
use std::process::Stdio;
use std::time::{Duration, Instant};

use serde_json::Value;

use crate::orchestrator::types::{HookDefinition, HookEntry, OrchestratorConfig};
use crate::platform::shell_command;
use crate::ui::logger::log_warning;

const DEFAULT_TIMEOUT_SECONDS: u64 = 30;

fn resolve_hook(
    entry: &HookEntry,
    definitions: &BTreeMap<String, HookDefinition>,
) -> Option<(String, u64)> {
    if let Some(command) = &entry.command {
        return Some((
            command.clone(),
            entry.timeout.unwrap_or(DEFAULT_TIMEOUT_SECONDS),
        ));
    }
    if let Some(name) = &entry.hook {
        let Some(def) = definitions.get(name) else {
            log_warning(&format!("Hook definition '{name}' not found — skipping"));
            return None;
        };
        return Some((
            def.command.clone(),
            entry
                .timeout
                .or(def.timeout)
                .unwrap_or(DEFAULT_TIMEOUT_SECONDS),
        ));
    }
    None
}

fn run_hook_command(
    command: &str,
    timeout_seconds: u64,
    payload: &Value,
    env: &[(String, String)],
) {
    let mut cmd = shell_command(command);
    cmd.stdin(Stdio::piped())
        .stdout(Stdio::null())
        .stderr(Stdio::null());
    for (key, value) in env {
        cmd.env(key, value);
    }
    let mut child = match cmd.spawn() {
        Ok(child) => child,
        Err(err) => {
            log_warning(&format!("Hook spawn error: {command} — {err}"));
            return;
        }
    };
    if let Some(mut stdin) = child.stdin.take() {
        let _ = stdin.write_all(payload.to_string().as_bytes());
    }
    let deadline = Instant::now() + Duration::from_secs(timeout_seconds);
    loop {
        match child.try_wait() {
            Ok(Some(status)) => {
                if !status.success() {
                    log_warning(&format!(
                        "Hook exited with code {}: {command}",
                        status.code().unwrap_or(-1)
                    ));
                }
                return;
            }
            Ok(None) => {
                if Instant::now() >= deadline {
                    let _ = child.kill();
                    let _ = child.wait();
                    log_warning(&format!(
                        "Hook timed out after {timeout_seconds}s: {command}"
                    ));
                    return;
                }
                std::thread::sleep(Duration::from_millis(100));
            }
            Err(_) => return,
        }
    }
}

pub fn fire_hooks(config: &OrchestratorConfig, event: &str, mut payload: Value) {
    let Some(entries) = config.hooks.get(event) else {
        return;
    };
    if let Some(obj) = payload.as_object_mut() {
        obj.insert("event".to_string(), Value::String(event.to_string()));
    }

    let mut env = vec![
        ("TOKAMAK_EVENT".to_string(), event.to_string()),
        ("TOKAMAK_WORK_DIR".to_string(), config.work_dir.clone()),
    ];
    if let Some(session_dir) = &config.session_dir {
        env.push(("TOKAMAK_SESSION_DIR".to_string(), session_dir.clone()));
    }

    for entry in entries {
        if let Some((command, timeout)) = resolve_hook(entry, &config.hook_definitions) {
            run_hook_command(&command, timeout, &payload, &env);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::orchestrator::config::default_config;

    #[cfg(unix)]
    #[test]
    fn hooks_receive_payload_on_stdin_and_event_env() {
        let dir = tempfile::tempdir().unwrap();
        let out = dir.path().join("hook-out.txt");
        let mut config = default_config();
        config.hooks.insert(
            "on_run_complete".to_string(),
            vec![HookEntry {
                command: Some(format!(
                    "cat > {} && printenv TOKAMAK_EVENT >> {}",
                    out.display(),
                    out.display()
                )),
                hook: None,
                timeout: Some(10),
            }],
        );

        fire_hooks(
            &config,
            "on_run_complete",
            serde_json::json!({"run_id": 7, "status": "success"}),
        );

        let written = std::fs::read_to_string(&out).unwrap();
        assert!(written.contains("\"run_id\":7"));
        assert!(written.contains("\"event\":\"on_run_complete\""));
        assert!(written.contains("on_run_complete\n"));
    }

    #[test]
    fn named_hooks_resolve_and_unknown_names_are_skipped() {
        let mut config = default_config();
        config.hook_definitions.insert(
            "known".to_string(),
            HookDefinition {
                command: "true".to_string(),
                timeout: Some(5),
            },
        );
        let known = HookEntry {
            command: None,
            hook: Some("known".to_string()),
            timeout: None,
        };
        let unknown = HookEntry {
            command: None,
            hook: Some("missing".to_string()),
            timeout: None,
        };
        assert_eq!(
            resolve_hook(&known, &config.hook_definitions),
            Some(("true".to_string(), 5))
        );
        assert_eq!(resolve_hook(&unknown, &config.hook_definitions), None);
        // Entries with neither command nor hook resolve to nothing.
        assert_eq!(
            resolve_hook(&HookEntry::default(), &config.hook_definitions),
            None
        );
    }
}
