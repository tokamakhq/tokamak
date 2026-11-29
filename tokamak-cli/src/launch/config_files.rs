//! Strict reads and atomic writes for client configuration.
use serde_json::{json, Value};
use std::io::Write;
use std::path::Path;

/// Why a managed client configuration could not be written.
///
/// `Conflict` is drift the reconcile flow can clear by rebuilding the managed
/// values from the recorded baseline; `Fatal` is an I/O failure that rebuilding
/// cannot fix, so the launcher stops instead of offering a repair it knows
/// would fail.
#[derive(Debug)]
pub enum ConfigError {
    Conflict(String),
    Fatal(String),
}

impl ConfigError {
    pub fn message(&self) -> &str {
        match self {
            ConfigError::Conflict(message) | ConfigError::Fatal(message) => message,
        }
    }
}

// Preflight refusals travel as plain strings through `?`; they describe
// reconcilable drift unless a call site marks them fatal.
impl From<String> for ConfigError {
    fn from(message: String) -> Self {
        ConfigError::Conflict(message)
    }
}

impl From<&str> for ConfigError {
    fn from(message: &str) -> Self {
        ConfigError::Conflict(message.to_string())
    }
}

/// Remove a file that may already be gone.
pub fn remove_optional(path: &Path) -> Result<(), String> {
    match std::fs::remove_file(path) {
        Ok(()) => Ok(()),
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(()),
        Err(e) => Err(e.to_string()),
    }
}

pub fn read_object(path: &Path) -> Result<Value, String> {
    match std::fs::read_to_string(path) {
        Ok(raw) => {
            let value: Value = serde_json::from_str(&raw)
                .map_err(|_| format!("Invalid JSON in {}; file left untouched", path.display()))?;
            if !value.is_object() {
                return Err(format!("{} must contain an object", path.display()));
            }
            Ok(value)
        }
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(json!({})),
        Err(e) => Err(format!("Cannot read {}: {e}", path.display())),
    }
}

pub fn private_temp(prefix: &str) -> Result<tempfile::TempDir, String> {
    let temp = tempfile::Builder::new()
        .prefix(prefix)
        .tempdir()
        .map_err(|e| e.to_string())?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(temp.path(), std::fs::Permissions::from_mode(0o700))
            .map_err(|e| e.to_string())?;
    }
    Ok(temp)
}

pub fn write_private(path: &Path, content: &[u8]) -> Result<(), String> {
    let parent = path
        .parent()
        .ok_or("Configuration path needs a parent directory")?;
    std::fs::create_dir_all(parent).map_err(|e| e.to_string())?;
    let mut temp = tempfile::NamedTempFile::new_in(parent).map_err(|e| e.to_string())?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        temp.as_file()
            .set_permissions(std::fs::Permissions::from_mode(0o600))
            .map_err(|e| e.to_string())?;
    }
    temp.write_all(content).map_err(|e| e.to_string())?;
    temp.as_file().sync_all().map_err(|e| e.to_string())?;
    temp.persist(path).map_err(|e| e.error.to_string())?;
    Ok(())
}

pub fn object_field(value: &mut Value, field: &str) -> Result<(), String> {
    if value.get(field).is_none() {
        value[field] = json!({});
    }
    if !value[field].is_object() {
        return Err(format!("Configuration field {field} must be an object"));
    }
    Ok(())
}

/// Set the two Tokamak-owned request headers — the client label and this
/// process's launch id — while preserving unrelated client headers. Header
/// names are case-insensitive; an old spelling must not create duplicates.
pub fn set_client_header(value: &mut Value, field: &str, client: &str) -> Result<(), String> {
    object_field(value, field)?;
    super::telemetry::set_json_headers(value[field].as_object_mut().unwrap(), client);
    Ok(())
}

/// Keep the original once, alongside the settings. Never replace an earlier backup.
///
/// A file that already holds exactly `content`, privately, is left alone:
/// rewriting it would only bump its mtime and wake the agent's file watcher.
/// A launcher keeps that true by writing nothing per-launch into a persistent
/// file (see `telemetry::LAUNCH_ENV`); a file that still carries the launch id
/// differs every launch and is rewritten as before.
pub fn write_with_backup(path: &Path, content: &[u8]) -> Result<(), String> {
    if path.exists() {
        let mut backup_name = path.as_os_str().to_os_string();
        backup_name.push(".tokamak-backup");
        let backup = std::path::PathBuf::from(backup_name);
        let old = std::fs::read(path).map_err(|e| e.to_string())?;
        if !backup.exists() {
            let parent = backup.parent().ok_or("Backup needs parent directory")?;
            let mut temp = tempfile::NamedTempFile::new_in(parent).map_err(|e| e.to_string())?;
            temp.write_all(&old).map_err(|e| e.to_string())?;
            match temp.persist_noclobber(&backup) {
                Ok(_) => (),
                Err(e) if e.error.kind() == std::io::ErrorKind::AlreadyExists => (),
                Err(e) => return Err(e.error.to_string()),
            }
        }
        if old == content && is_private(path) {
            return Ok(());
        }
    }
    write_private(path, content)
}

/// Whether the file already has the mode `write_private` would give it, so
/// skipping an identical write never leaves a readable secret behind.
fn is_private(path: &Path) -> bool {
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        std::fs::metadata(path).is_ok_and(|meta| meta.permissions().mode() & 0o077 == 0)
    }
    #[cfg(not(unix))]
    {
        // write_private sets no mode off Unix; an identical file is as good.
        let _ = path;
        true
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn strict_objects_and_private_atomic_files() {
        let dir = private_temp("tokamak-config-test-").unwrap();
        let file = dir.path().join("settings.json");
        assert_eq!(read_object(&file).unwrap(), json!({}));
        for invalid in ["[]", "null", "secret-not-json"] {
            std::fs::write(&file, invalid).unwrap();
            let error = read_object(&file).unwrap_err();
            assert!(!error.contains("secret-not-json"));
            assert_eq!(std::fs::read_to_string(&file).unwrap(), invalid);
        }
        write_private(&file, br#"{"enabled":true}"#).unwrap();
        assert_eq!(read_object(&file).unwrap(), json!({"enabled":true}));
        assert_eq!(std::fs::read_dir(dir.path()).unwrap().count(), 1);
        let mut object = json!({"bad": []});
        assert!(object_field(&mut object, "bad").is_err());
        object_field(&mut object, "new").unwrap();
        assert_eq!(object["new"], json!({}));
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            assert_eq!(
                std::fs::metadata(dir.path()).unwrap().permissions().mode() & 0o777,
                0o700
            );
            assert_eq!(
                std::fs::metadata(&file).unwrap().permissions().mode() & 0o777,
                0o600
            );
        }
    }
    fn age(path: &Path) -> std::time::SystemTime {
        let old = std::time::UNIX_EPOCH + std::time::Duration::from_secs(1_000_000_000);
        std::fs::File::options()
            .write(true)
            .open(path)
            .unwrap()
            .set_modified(old)
            .unwrap();
        old
    }

    #[test]
    fn identical_content_is_not_rewritten_and_changed_content_is() {
        let dir = tempfile::tempdir().unwrap();
        let file = dir.path().join("models.yml");
        write_with_backup(&file, b"stable").unwrap();
        let old = age(&file);
        write_with_backup(&file, b"stable").unwrap();
        assert_eq!(std::fs::metadata(&file).unwrap().modified().unwrap(), old);
        assert_eq!(std::fs::read(&file).unwrap(), b"stable");
        write_with_backup(&file, b"changed").unwrap();
        assert_ne!(std::fs::metadata(&file).unwrap().modified().unwrap(), old);
        assert_eq!(std::fs::read(&file).unwrap(), b"changed");
    }

    /// Cfg-gated: off Unix there is no mode to check, so the skip holds.
    #[cfg(unix)]
    #[test]
    fn identical_content_with_a_readable_mode_is_rewritten_privately() {
        use std::os::unix::fs::PermissionsExt;
        let dir = tempfile::tempdir().unwrap();
        let file = dir.path().join("settings.json");
        std::fs::write(&file, b"same").unwrap();
        std::fs::set_permissions(&file, std::fs::Permissions::from_mode(0o644)).unwrap();
        write_with_backup(&file, b"same").unwrap();
        assert_eq!(
            std::fs::metadata(&file).unwrap().permissions().mode() & 0o777,
            0o600
        );
    }

    #[test]
    fn backups_keep_the_first_original_and_append_to_extensionless_names() {
        let dir = tempfile::tempdir().unwrap();
        for name in ["settings.json", "config"] {
            let file = dir.path().join(name);
            std::fs::write(&file, "original").unwrap();
            write_with_backup(&file, b"first").unwrap();
            write_with_backup(&file, b"second").unwrap();
            assert_eq!(std::fs::read_to_string(&file).unwrap(), "second");
            assert_eq!(
                std::fs::read_to_string(dir.path().join(format!("{name}.tokamak-backup"))).unwrap(),
                "original"
            );
        }
    }
}
