//! `tokamak config set`: the persistent Claude Code nonessential-traffic
//! opt-in. It writes only the saved file, under the credentials lock, and
//! never creates or rewrites a config it cannot read.
use serde_json::{json, Value};
use std::path::{Path, PathBuf};
use std::process::{Command, Output};

const KEY: &str = "claude_disable_nonessential_traffic";

fn command(home: &Path) -> Command {
    let mut c = Command::new(env!("CARGO_BIN_EXE_tokamak"));
    c.env("HOME", home)
        .env("USERPROFILE", home)
        .env("TOKAMAK_BAND", "prod")
        .env_remove("TOKAMAK_API_KEY")
        .env_remove("TOKAMAK_BASE_URL");
    c
}

fn config_path(home: &Path) -> PathBuf {
    home.join(".tokamak/config.json")
}

fn write_config(home: &Path, config: &Value) {
    let path = config_path(home);
    std::fs::create_dir_all(path.parent().unwrap()).unwrap();
    std::fs::write(&path, serde_json::to_vec_pretty(config).unwrap()).unwrap();
}

fn saved(home: &Path) -> Value {
    serde_json::from_slice(&std::fs::read(config_path(home)).unwrap()).unwrap()
}

fn set(home: &Path, value: &str) -> Output {
    command(home)
        .args(["config", "set", KEY, value])
        .output()
        .unwrap()
}

fn fixture() -> Value {
    json!({
        "config_version": 5,
        "api_endpoint": "https://api.example.invalid",
        "api_key": "saved-fixture",
        "default_model": "fixture/model",
        "claude_timeout_ms": 1234,
        "claude_disable_nonessential_traffic": false,
        "email": "fixture@example.invalid",
        "logging_enabled": true,
        "created_at": "2026-01-01T00:00:00.000Z",
        "organization_id": 3,
        "custom_setting": "preserve"
    })
}

#[test]
fn set_writes_the_saved_file_and_survives_a_reload() {
    let home = tempfile::tempdir().unwrap();
    write_config(home.path(), &fixture());
    for (value, expected) in [("true", true), ("false", false), ("true", true)] {
        let output = set(home.path(), value);
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        let saved = saved(home.path());
        assert_eq!(saved[KEY], json!(expected));
        // Nothing else in the file moves.
        assert_eq!(saved["api_key"], "saved-fixture");
        assert_eq!(saved["claude_timeout_ms"], 1234);
        assert_eq!(saved["custom_setting"], "preserve");
        assert_eq!(saved["organization_id"], 3);
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let mode = std::fs::metadata(config_path(home.path()))
            .unwrap()
            .permissions()
            .mode();
        assert_eq!(mode & 0o777, 0o600);
    }
}

#[test]
fn set_under_the_env_login_still_writes_only_the_saved_file() {
    let home = tempfile::tempdir().unwrap();
    write_config(home.path(), &fixture());
    let output = command(home.path())
        .env("TOKAMAK_API_KEY", "env-fixture")
        .env("TOKAMAK_BASE_URL", "https://env.example.invalid")
        .args(["config", "set", KEY, "true"])
        .output()
        .unwrap();
    assert!(output.status.success());
    let saved = saved(home.path());
    assert_eq!(saved[KEY], true);
    // The env-synthesized config never reaches disk.
    assert_eq!(saved["api_key"], "saved-fixture");
    assert_eq!(saved["api_endpoint"], "https://api.example.invalid");
    let printed = format!(
        "{}{}",
        String::from_utf8_lossy(&output.stdout),
        String::from_utf8_lossy(&output.stderr)
    );
    assert!(printed.contains("keeps the default"), "{printed}");
}

#[test]
fn set_while_another_terminal_holds_the_credentials_lock_fails_untouched() {
    let home = tempfile::tempdir().unwrap();
    write_config(home.path(), &fixture());
    let before = std::fs::read(config_path(home.path())).unwrap();
    let lock = std::fs::OpenOptions::new()
        .read(true)
        .write(true)
        .create(true)
        .truncate(false)
        .open(home.path().join(".tokamak/credentials.lock"))
        .unwrap();
    fs2::FileExt::lock_exclusive(&lock).unwrap();
    let output = set(home.path(), "true");
    assert!(!output.status.success());
    assert!(String::from_utf8_lossy(&output.stderr)
        .contains("Another terminal is updating credentials"));
    assert_eq!(before, std::fs::read(config_path(home.path())).unwrap());
}

#[test]
fn set_without_a_saved_config_creates_none() {
    let home = tempfile::tempdir().unwrap();
    let output = set(home.path(), "true");
    assert!(!output.status.success());
    assert!(String::from_utf8_lossy(&output.stderr).contains("run `tokamak auth` first"));
    assert!(!config_path(home.path()).exists());
    // The lock itself creates the directory and its lock file; nothing else.
    let mut entries: Vec<String> = std::fs::read_dir(home.path().join(".tokamak"))
        .unwrap()
        .map(|entry| entry.unwrap().file_name().to_string_lossy().into_owned())
        .collect();
    entries.sort();
    assert_eq!(entries, ["credentials.lock"]);
}

#[test]
fn set_over_an_unparsable_config_leaves_it_byte_identical() {
    let home = tempfile::tempdir().unwrap();
    let path = config_path(home.path());
    std::fs::create_dir_all(path.parent().unwrap()).unwrap();
    std::fs::write(&path, b"{\"api_key\": broken").unwrap();
    let output = set(home.path(), "true");
    assert!(!output.status.success());
    assert!(String::from_utf8_lossy(&output.stderr).contains("Invalid configuration"));
    assert_eq!(std::fs::read(&path).unwrap(), b"{\"api_key\": broken");
}

#[test]
fn unknown_settings_and_values_are_rejected_before_any_write() {
    let home = tempfile::tempdir().unwrap();
    for args in [
        ["config", "set", "claude_timeout_ms", "true"],
        ["config", "set", KEY, "yes"],
    ] {
        let output = command(home.path()).args(args).output().unwrap();
        assert!(!output.status.success());
    }
    assert!(!home.path().join(".tokamak").exists());
}
