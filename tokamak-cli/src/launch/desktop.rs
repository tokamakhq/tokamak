//! Native desktop startup metadata and shared telemetry environment cleanup.
use std::path::PathBuf;

#[derive(Clone, Copy)]
pub enum App {
    Codex,
    Claude,
}

pub fn startup(
    app: App,
    platform: &str,
    override_path: Option<PathBuf>,
) -> Result<(String, Vec<String>), String> {
    let (name, bundle, variable, package) = match app {
        App::Codex => (
            "Codex",
            "com.openai.codex",
            "TOKAMAK_CODEX_APP",
            "OpenAI.Codex",
        ),
        App::Claude => (
            "Claude",
            "com.anthropic.claudefordesktop",
            "TOKAMAK_CLAUDE_DESKTOP",
            "Claude",
        ),
    };
    if let Some(path) = override_path {
        if !path.is_absolute() || !path.is_file() {
            return Err(format!(
                "{variable} must name an existing absolute executable path"
            ));
        }
        return Ok((path.to_string_lossy().into_owned(), vec![]));
    }
    match platform {
        "macos" => Ok(("/usr/bin/open".into(), vec!["-b".into(), bundle.into()])),
        // Values interpolated here are fixed enum metadata, never user input.
        // The OpenAI.Codex package is displayed as ChatGPT in newer releases.
        // Match its installed package identity as well as the legacy app name.
        "windows" => Ok(("powershell.exe".into(), vec!["-NoProfile".into(), "-NonInteractive".into(), "-Command".into(), format!("$ErrorActionPreference = 'Stop'; $app = Get-StartApps | Where-Object {{ $_.AppID -like '{package}_*!*' -or $_.Name -eq '{name}' }} | Select-Object -First 1; if (!$app) {{ Write-Error '{name} app not found; set {variable} to its executable'; exit 1 }}; Start-Process ('shell:AppsFolder\\' + $app.AppID)")])),
        _ => Err(format!("Set {variable} to your installed desktop executable on this platform")),
    }
}

pub fn command(command: &str, args: &[String]) -> std::process::Command {
    let mut child = std::process::Command::new(command);
    child.args(args);
    for key in crate::claude::runtime::CLAUDE_OTEL_ENV_KEYS {
        child.env_remove(key);
    }
    child.env_remove("OTEL_TRACES_EXPORTER");
    child
}

#[cfg(test)]
mod tests {
    use super::*;
    #[cfg(windows)]
    #[test]
    fn windows_startup_finds_codex_under_its_current_chatgpt_display_name() {
        let (_, args) = startup(App::Codex, "windows", None).unwrap();
        let script = format!(
            "function Get-StartApps {{ [pscustomobject]@{{Name='Unrelated';AppID='Other!App'}}; [pscustomobject]@{{Name='ChatGPT';AppID='OpenAI.Codex_fixture!App'}} }}; function Start-Process($target) {{ Write-Output $target }}; {}",
            args.last().unwrap()
        );
        let output = std::process::Command::new("powershell.exe")
            .args(["-NoProfile", "-NonInteractive", "-Command", &script])
            .output()
            .unwrap();
        assert!(output.status.success());
        assert_eq!(
            String::from_utf8_lossy(&output.stdout).trim(),
            "shell:AppsFolder\\OpenAI.Codex_fixture!App"
        );
    }
    #[test]
    fn each_desktop_uses_its_own_bundle_start_menu_name_and_override_hint() {
        for (app, name, bundle, variable) in [
            (App::Codex, "Codex", "com.openai.codex", "TOKAMAK_CODEX_APP"),
            (
                App::Claude,
                "Claude",
                "com.anthropic.claudefordesktop",
                "TOKAMAK_CLAUDE_DESKTOP",
            ),
        ] {
            assert_eq!(startup(app, "macos", None).unwrap().1, ["-b", bundle]);
            let (_, windows) = startup(app, "windows", None).unwrap();
            assert!(windows.last().unwrap().contains(&format!("-eq '{name}'")));
            assert!(windows.last().unwrap().contains(variable));
            assert!(startup(app, "linux", None).unwrap_err().contains(variable));
            assert!(startup(app, "windows", Some(PathBuf::from("relative.exe")))
                .unwrap_err()
                .contains(variable));
        }
    }
}
