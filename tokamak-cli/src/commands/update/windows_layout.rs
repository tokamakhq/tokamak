//! Windows self-update without overwriting a running executable.
//!
//! Windows refuses to delete or overwrite a running `.exe`, so replacing
//! `bin\tokamak.exe` in place can only happen after every process using it has
//! exited. The old updater staged that replace in a detached PowerShell script
//! and reported success before it ran; when the script was killed or blocked,
//! nothing changed and nobody was told.
//!
//! Instead, every release gets its own directory and `bin` becomes a directory
//! junction pointing at the current one (the layout the Codex installer uses):
//!
//! ```text
//! %USERPROFILE%\.tokamak\
//!   versions\tokamak-v0.1.81\tokamak.exe
//!   bin  -> junction to versions\tokamak-v0.1.81   (the PATH entry, unchanged)
//!   update.lock
//! ```
//!
//! An update writes a new version directory, checks that its binary reports
//! the expected version, and retargets the junction in place. Running
//! processes keep their own directory; the next run resolves `bin` to the new
//! one. Retargeting needs no administrator rights and never leaves `bin`
//! missing. The first update of an install that predates this layout renames
//! the old `bin` directory aside and creates the junction; if Windows refuses
//! that rename (a shell whose working directory is `bin`, an antivirus
//! handle), it falls back to renaming the running exe aside and moving the
//! new one in, which Windows does allow, and migrates on a later update.

// Only a Windows binary installs this layout; elsewhere it is compiled for
// its tests, which run the same flow with symlinks.
#![cfg_attr(not(windows), allow(dead_code))]

use std::path::{Path, PathBuf};
use std::time::{Duration, Instant};

use crate::commands::update::compare_versions;

/// Waiting for another update to finish: long enough for a slow download's
/// final steps, short enough that a wedged process is reported.
const LOCK_WAIT: Duration = Duration::from_secs(60);
const LOCK_POLL: Duration = Duration::from_millis(250);
/// `<new binary> --version` should answer in well under a second; the bound
/// only stops a binary that hangs from wedging the update.
const PROBE_TIMEOUT: Duration = Duration::from_secs(30);
/// Wrappers from the npm era were named `tokamak.<ext>` and shadow the exe.
const STALE_WRAPPER_EXTENSIONS: [&str; 2] = [".ps1", ".cmd"];
const STAGING_PREFIX: &str = ".staging-";
const LEGACY_PREFIX: &str = "legacy-";
const OLD_SUFFIX: &str = ".old-";
/// A download nobody installed (the process died mid-way) is reaped after this.
const STALE_DOWNLOAD_AGE: Duration = Duration::from_secs(24 * 60 * 60);

/// One band's install: `root` is `%USERPROFILE%\.tokamak` (or the band's
/// directory), `exe_name` is `tokamak.exe` (or the band's file name).
#[derive(Debug, Clone)]
pub struct Layout {
    pub root: PathBuf,
    pub exe_name: String,
}

impl Layout {
    pub fn bin(&self) -> PathBuf {
        self.root.join("bin")
    }

    pub fn bin_exe(&self) -> PathBuf {
        self.bin().join(&self.exe_name)
    }

    pub fn versions(&self) -> PathBuf {
        self.root.join("versions")
    }

    fn lock_file(&self) -> PathBuf {
        self.root.join("update.lock")
    }

    fn downloads(&self) -> PathBuf {
        self.root.join("downloads")
    }

    /// Where a new download goes before [`install_release`] takes the lock:
    /// a directory of its own outside `bin`, so another updater retargeting
    /// the junction (or cleaning `versions`) meanwhile cannot move it.
    pub fn new_download_path(&self) -> PathBuf {
        self.downloads()
            .join(format!("{}-{}", std::process::id(), now_ms()))
            .join(&self.exe_name)
    }

    /// Whether `exe` is this install's binary, reached either through the
    /// `bin` junction or directly inside a version directory.
    pub fn owns(&self, exe: &Path) -> bool {
        let in_versions = exe
            .parent()
            .and_then(Path::parent)
            .is_some_and(|dir| same_path(dir, &self.versions()));
        same_path(exe, &self.bin_exe()) || in_versions
    }
}

/// How `bin` and its replacement are linked. Windows uses directory
/// junctions; the unit tests substitute symlinks so the whole flow, including
/// the migration, runs on every platform.
pub trait DirLink {
    fn is_link(&self, path: &Path) -> bool;
    fn create(&self, link: &Path, target: &Path) -> std::io::Result<()>;
    /// Point an existing link somewhere else without removing it first.
    fn retarget(&self, link: &Path, target: &Path) -> std::io::Result<()>;
}

/// Paths compare case-insensitively on Windows, and a canonical form also
/// resolves the junction, so both spellings of the same file match.
fn same_path(a: &Path, b: &Path) -> bool {
    let lower = |p: &Path| p.to_string_lossy().replace('/', "\\").to_lowercase();
    if lower(a) == lower(b) {
        return true;
    }
    match (std::fs::canonicalize(a), std::fs::canonicalize(b)) {
        (Ok(a), Ok(b)) => lower(&a) == lower(&b),
        _ => false,
    }
}

fn now_ms() -> i64 {
    chrono::Utc::now().timestamp_millis()
}

/// The directory name for a release: the manifest version when it is a plain
/// token, else a timestamped placeholder. Never a path separator or `..`.
pub fn release_dir_name(version: Option<&str>, stamp: i64) -> String {
    match version.map(str::trim) {
        Some(v)
            if !v.is_empty()
                && !v.starts_with('.')
                && v.chars()
                    .all(|c| c.is_ascii_alphanumeric() || matches!(c, '.' | '-' | '_' | '+')) =>
        {
            v.to_string()
        }
        _ => format!("unversioned-{stamp}"),
    }
}

/// Whether `--version` output names the release the manifest promised. Any
/// output is accepted when the manifest names no version.
pub fn version_output_matches(output: &str, expected: Option<&str>) -> bool {
    let Some(reported) = output.split_whitespace().last() else {
        return false;
    };
    match expected {
        None => true,
        Some(expected) => compare_versions(reported, expected) == Some(std::cmp::Ordering::Equal),
    }
}

/// Run `<exe> --version` and require it to report `expected`. The child must
/// not try to update itself.
pub fn probe_version(exe: &Path, expected: Option<&str>) -> Result<(), String> {
    use std::io::Read;
    use std::process::{Command, Stdio};

    let mut child = Command::new(exe)
        .arg("--version")
        .env("TOKAMAK_SKIP_AUTO_UPDATE", "1")
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .spawn()
        .map_err(|err| format!("could not run the new binary {}: {err}", exe.display()))?;
    let started = Instant::now();
    let status = loop {
        match child.try_wait() {
            Ok(Some(status)) => break status,
            Ok(None) if started.elapsed() < PROBE_TIMEOUT => {
                std::thread::sleep(Duration::from_millis(50));
            }
            Ok(None) => {
                let _ = child.kill();
                let _ = child.wait();
                return Err(format!(
                    "the new binary {} did not answer --version",
                    exe.display()
                ));
            }
            Err(err) => return Err(format!("could not wait for the new binary: {err}")),
        }
    };
    let mut output = String::new();
    if let Some(mut stdout) = child.stdout.take() {
        let _ = stdout.read_to_string(&mut output);
    }
    if !status.success() {
        return Err(format!(
            "the new binary {} failed to start ({status})",
            exe.display()
        ));
    }
    if !version_output_matches(&output, expected) {
        return Err(format!(
            "the new binary reports {:?}, expected {}",
            output.trim(),
            expected.unwrap_or("a version")
        ));
    }
    Ok(())
}

/// Hold the per-install update lock, so two updates (a launch's auto-update
/// in one terminal, `tokamak update` in another) never race on `bin`.
fn lock(layout: &Layout) -> Result<std::fs::File, String> {
    use fs2::FileExt;
    std::fs::create_dir_all(&layout.root).map_err(|err| err.to_string())?;
    let file = std::fs::OpenOptions::new()
        .create(true)
        .truncate(false)
        .write(true)
        .open(layout.lock_file())
        .map_err(|err| format!("could not open {}: {err}", layout.lock_file().display()))?;
    let started = Instant::now();
    while file.try_lock_exclusive().is_err() {
        if started.elapsed() >= LOCK_WAIT {
            return Err(
                "another Tokamak update is still running; try again when it finishes".into(),
            );
        }
        std::thread::sleep(LOCK_POLL);
    }
    Ok(file)
}

/// Install the verified download at `downloaded` as a new release of
/// `layout` and point `bin` at it. Returns the path new runs should use.
///
/// `probe` checks the installed binary before anything is switched; `keep`
/// lists directories that must survive cleanup (the running binary's).
pub fn install_release(
    layout: &Layout,
    downloaded: &Path,
    version: Option<&str>,
    link: &dyn DirLink,
    probe: &dyn Fn(&Path) -> Result<(), String>,
    keep: &[PathBuf],
) -> Result<PathBuf, String> {
    let _lock = lock(layout)?;
    let versions = layout.versions();
    std::fs::create_dir_all(&versions).map_err(|err| err.to_string())?;

    // Stage under versions\ so the final move is a rename on one volume.
    let stamp = now_ms();
    let staging = versions.join(format!("{STAGING_PREFIX}{}-{stamp}", std::process::id()));
    std::fs::create_dir_all(&staging).map_err(|err| err.to_string())?;
    let staged = std::fs::rename(downloaded, staging.join(&layout.exe_name));
    if downloaded
        .parent()
        .is_some_and(|dir| dir.parent() == Some(layout.downloads().as_path()))
    {
        if let Some(dir) = downloaded.parent() {
            let _ = std::fs::remove_dir_all(dir);
        }
    }
    if let Err(err) = staged {
        let _ = std::fs::remove_dir_all(&staging);
        let _ = std::fs::remove_file(downloaded);
        return Err(format!("could not stage the download: {err}"));
    }

    // A directory for this release may exist (a reinstall with --force, or
    // the running version); never touch it, use a fresh name instead.
    let mut release = versions.join(release_dir_name(version, stamp));
    if release.exists() {
        release = versions.join(format!("{}.{stamp}", release_dir_name(version, stamp)));
    }
    if let Err(err) = std::fs::rename(&staging, &release) {
        let _ = std::fs::remove_dir_all(&staging);
        return Err(format!("could not install {}: {err}", release.display()));
    }
    let release_exe = release.join(&layout.exe_name);
    if let Err(err) = probe(&release_exe) {
        let _ = std::fs::remove_dir_all(&release);
        return Err(err);
    }

    switch_bin(layout, &release, link)?;

    let mut keep = keep.to_vec();
    keep.push(release);
    cleanup(layout, link, &keep);
    Ok(layout.bin_exe())
}

/// Point `bin` at `release`: retarget the junction, create it, or migrate a
/// pre-junction `bin` directory.
fn switch_bin(layout: &Layout, release: &Path, link: &dyn DirLink) -> Result<(), String> {
    let bin = layout.bin();
    if link.is_link(&bin) {
        return link.retarget(&bin, release).map_err(|err| {
            format!(
                "could not switch {} to the new version: {err}",
                bin.display()
            )
        });
    }
    if !bin.exists() {
        return link
            .create(&bin, release)
            .map_err(|err| format!("could not create {}: {err}", bin.display()));
    }

    // A real directory from an older install, usually holding the running
    // exe. Windows will not rename or remove a directory while a file in it
    // is running, but it does let the running exe itself be renamed, so the
    // files move out one by one and the emptied directory is replaced.
    if migrate_legacy_bin(layout, release, link) {
        return Ok(());
    }
    swap_into_legacy_bin(layout, release)
}

/// Whether a file in a pre-junction `bin` is one Tokamak put there: the exe,
/// its download and aside copies, and npm-era wrappers. Anything else means
/// the directory is not ours to move.
fn is_install_file(name: &str, exe_name: &str) -> bool {
    let stem = exe_name
        .strip_suffix(".exe")
        .unwrap_or(exe_name)
        .to_lowercase();
    let name = name.to_lowercase();
    name == format!("{stem}.exe")
        || name.starts_with(&format!("{stem}.exe."))
        || STALE_WRAPPER_EXTENSIONS
            .iter()
            .any(|ext| name == format!("{stem}{ext}"))
}

/// Move a pre-junction `bin` into `versions\legacy-*` and put the junction in
/// its place. Returns false, with `bin` as it was, when that is not possible
/// now (a file Tokamak did not create, a shell whose working directory is
/// `bin`); the caller then swaps the exe and a later update tries again.
fn migrate_legacy_bin(layout: &Layout, release: &Path, link: &dyn DirLink) -> bool {
    let bin = layout.bin();
    let Ok(entries) = std::fs::read_dir(&bin) else {
        return false;
    };
    let mut files = Vec::new();
    for entry in entries {
        let Ok(entry) = entry else { return false };
        let name = entry.file_name().to_string_lossy().into_owned();
        if !entry.file_type().is_ok_and(|kind| kind.is_file())
            || !is_install_file(&name, &layout.exe_name)
        {
            return false;
        }
        files.push(name);
    }

    let legacy = layout
        .versions()
        .join(format!("{LEGACY_PREFIX}{}", now_ms()));
    if std::fs::create_dir_all(&legacy).is_err() {
        return false;
    }
    let restore = |moved: &[String]| {
        let _ = std::fs::create_dir_all(&bin);
        for name in moved {
            let _ = std::fs::rename(legacy.join(name), bin.join(name));
        }
        let _ = std::fs::remove_dir(&legacy);
    };

    let mut moved = Vec::new();
    for name in files {
        if std::fs::rename(bin.join(&name), legacy.join(&name)).is_err() {
            restore(&moved);
            return false;
        }
        moved.push(name);
    }
    if std::fs::remove_dir(&bin).is_err() {
        restore(&moved);
        return false;
    }
    if link.create(&bin, release).is_err() {
        restore(&moved);
        return false;
    }
    true
}

/// The fallback when `bin` cannot become a junction yet: replace the exe
/// inside it, migrating on a later update.
fn swap_into_legacy_bin(layout: &Layout, release: &Path) -> Result<(), String> {
    let target = layout.bin_exe();
    swap_in_place(&target, &release.join(&layout.exe_name), true)?;
    remove_stale_wrappers(&layout.bin(), &layout.exe_name);
    Ok(())
}

/// Replace `target` with `replacement` while `target` may be running:
/// Windows lets a running exe be renamed, just not overwritten or deleted.
/// The old file is renamed aside first and put back if the replacement
/// cannot be moved (or copied) in, so `target` is never left missing.
pub fn swap_in_place(target: &Path, replacement: &Path, copy: bool) -> Result<(), String> {
    let aside = aside_path(target, now_ms());
    let had_target = target.exists();
    if had_target {
        std::fs::rename(target, &aside)
            .map_err(|err| format!("could not move {} aside: {err}", target.display()))?;
    }
    let placed = if copy {
        std::fs::copy(replacement, target).map(|_| ())
    } else {
        std::fs::rename(replacement, target)
    };
    if let Err(err) = placed {
        let _ = std::fs::remove_file(target);
        if had_target {
            let _ = std::fs::rename(&aside, target);
        }
        return Err(format!("could not replace {}: {err}", target.display()));
    }
    // Usually fails: the old exe is the one running. Reaped by a later run.
    if had_target {
        let _ = std::fs::remove_file(&aside);
    }
    Ok(())
}

/// Roll a swap back: put the file moved aside by [`swap_in_place`] back.
pub fn undo_swap(target: &Path) -> bool {
    let Some(aside) = newest_aside(target) else {
        return false;
    };
    let _ = std::fs::remove_file(target);
    std::fs::rename(aside, target).is_ok()
}

fn aside_path(target: &Path, stamp: i64) -> PathBuf {
    let mut name = target.as_os_str().to_os_string();
    name.push(format!("{OLD_SUFFIX}{stamp}"));
    PathBuf::from(name)
}

fn aside_files(target: &Path) -> Vec<PathBuf> {
    let (Some(dir), Some(name)) = (target.parent(), target.file_name()) else {
        return Vec::new();
    };
    let prefix = format!("{}{OLD_SUFFIX}", name.to_string_lossy()).to_lowercase();
    let Ok(entries) = std::fs::read_dir(dir) else {
        return Vec::new();
    };
    entries
        .filter_map(Result::ok)
        .filter(|entry| {
            entry
                .file_name()
                .to_string_lossy()
                .to_lowercase()
                .starts_with(&prefix)
        })
        .map(|entry| entry.path())
        .collect()
}

fn newest_aside(target: &Path) -> Option<PathBuf> {
    aside_files(target).into_iter().max()
}

/// Delete the files earlier swaps moved aside. Ones still running stay.
pub fn reap_aside_files(target: &Path) {
    for file in aside_files(target) {
        let _ = std::fs::remove_file(file);
    }
}

fn remove_stale_wrappers(bin: &Path, exe_name: &str) {
    let stem = exe_name.strip_suffix(".exe").unwrap_or(exe_name);
    for ext in STALE_WRAPPER_EXTENSIONS {
        let _ = std::fs::remove_file(bin.join(format!("{stem}{ext}")));
    }
}

/// Remove releases, staging and legacy directories nothing points at any
/// more. A directory whose exe is still running cannot be deleted on
/// Windows; it is skipped and retried by the next update.
fn cleanup(layout: &Layout, link: &dyn DirLink, keep: &[PathBuf]) {
    if !link.is_link(&layout.bin()) {
        reap_aside_files(&layout.bin_exe());
    }
    reap_stale_downloads(layout);
    let Ok(entries) = std::fs::read_dir(layout.versions()) else {
        return;
    };
    for entry in entries.filter_map(Result::ok) {
        let path = entry.path();
        if !path.is_dir() || keep.iter().any(|kept| same_path(kept, &path)) {
            continue;
        }
        let _ = std::fs::remove_dir_all(&path);
    }
}

/// Downloads are written before the lock is held, so one that is still in
/// progress must survive; only an old one was abandoned.
fn reap_stale_downloads(layout: &Layout) {
    let Ok(entries) = std::fs::read_dir(layout.downloads()) else {
        return;
    };
    for entry in entries.filter_map(Result::ok) {
        let stale = entry
            .metadata()
            .and_then(|meta| meta.modified())
            .ok()
            .and_then(|modified| modified.elapsed().ok())
            .is_some_and(|age| age >= STALE_DOWNLOAD_AGE);
        if stale {
            let _ = std::fs::remove_dir_all(entry.path());
        }
    }
}

/// The directory of the running binary, which cleanup must not delete. Only
/// meaningful when that binary lives inside `layout`.
pub fn running_release_dir(exe: &Path) -> Option<PathBuf> {
    std::fs::canonicalize(exe)
        .ok()
        .and_then(|path| path.parent().map(Path::to_path_buf))
}

#[cfg(windows)]
pub use junction::Junction;

#[cfg(windows)]
mod junction {
    //! Directory junctions through `FSCTL_SET_REPARSE_POINT`. Setting the
    //! reparse data on an existing junction replaces its target in place, so
    //! `bin` never disappears between the old and the new version.

    use std::os::windows::ffi::OsStrExt;
    use std::os::windows::fs::{MetadataExt, OpenOptionsExt};
    use std::os::windows::io::AsRawHandle;
    use std::path::Path;

    use super::DirLink;

    const GENERIC_WRITE: u32 = 0x4000_0000;
    const FILE_SHARE_ALL: u32 = 0x1 | 0x2 | 0x4;
    const FILE_FLAG_BACKUP_SEMANTICS: u32 = 0x0200_0000;
    const FILE_FLAG_OPEN_REPARSE_POINT: u32 = 0x0020_0000;
    const FILE_ATTRIBUTE_REPARSE_POINT: u32 = 0x400;
    const FSCTL_SET_REPARSE_POINT: u32 = 0x0009_00A4;
    const IO_REPARSE_TAG_MOUNT_POINT: u32 = 0xA000_0003;
    /// MAXIMUM_REPARSE_DATA_BUFFER_SIZE.
    const MAX_REPARSE_BUFFER: usize = 16 * 1024;

    #[link(name = "kernel32")]
    extern "system" {
        fn DeviceIoControl(
            device: *mut core::ffi::c_void,
            code: u32,
            in_buffer: *const core::ffi::c_void,
            in_size: u32,
            out_buffer: *mut core::ffi::c_void,
            out_size: u32,
            returned: *mut u32,
            overlapped: *mut core::ffi::c_void,
        ) -> i32;
    }

    pub struct Junction;

    fn utf16(value: &str) -> Vec<u16> {
        std::ffi::OsStr::new(value).encode_wide().collect()
    }

    /// The REPARSE_DATA_BUFFER for a mount point to `target`.
    pub(super) fn mount_point_buffer(target: &Path) -> std::io::Result<Vec<u8>> {
        let absolute = std::path::absolute(target)?;
        let mut target = absolute.to_string_lossy().into_owned();
        if let Some(rest) = target.strip_prefix(r"\\?\") {
            target = rest.to_string();
        }
        let target = target.trim_end_matches('\\').to_string();
        let substitute = utf16(&format!(r"\??\{target}"));
        let print = utf16(&target);
        let substitute_bytes = substitute.len() * 2;
        let print_bytes = print.len() * 2;
        // Both names are NUL-terminated inside the path buffer.
        let path_buffer = substitute_bytes + 2 + print_bytes + 2;
        let data_length = 8 + path_buffer;
        if 8 + data_length > MAX_REPARSE_BUFFER {
            return Err(std::io::Error::other("junction target path is too long"));
        }
        let mut buffer = Vec::with_capacity(8 + data_length);
        buffer.extend_from_slice(&IO_REPARSE_TAG_MOUNT_POINT.to_le_bytes());
        buffer.extend_from_slice(&(data_length as u16).to_le_bytes());
        buffer.extend_from_slice(&0u16.to_le_bytes());
        buffer.extend_from_slice(&0u16.to_le_bytes()); // SubstituteNameOffset
        buffer.extend_from_slice(&(substitute_bytes as u16).to_le_bytes());
        buffer.extend_from_slice(&((substitute_bytes + 2) as u16).to_le_bytes()); // PrintNameOffset
        buffer.extend_from_slice(&(print_bytes as u16).to_le_bytes());
        for unit in substitute.iter().chain(&[0]).chain(&print).chain(&[0]) {
            buffer.extend_from_slice(&unit.to_le_bytes());
        }
        Ok(buffer)
    }

    fn set_mount_point(link: &Path, target: &Path) -> std::io::Result<()> {
        let buffer = mount_point_buffer(target)?;
        let handle = std::fs::OpenOptions::new()
            .access_mode(GENERIC_WRITE)
            .share_mode(FILE_SHARE_ALL)
            .custom_flags(FILE_FLAG_BACKUP_SEMANTICS | FILE_FLAG_OPEN_REPARSE_POINT)
            .open(link)?;
        let mut returned = 0u32;
        // SAFETY: the handle is open for the duration of the call, the input
        // buffer is a fully initialised REPARSE_DATA_BUFFER of the given
        // length, and no output buffer or overlapped structure is used.
        let ok = unsafe {
            DeviceIoControl(
                handle.as_raw_handle(),
                FSCTL_SET_REPARSE_POINT,
                buffer.as_ptr().cast(),
                buffer.len() as u32,
                std::ptr::null_mut(),
                0,
                &mut returned,
                std::ptr::null_mut(),
            )
        };
        if ok == 0 {
            return Err(std::io::Error::last_os_error());
        }
        Ok(())
    }

    impl DirLink for Junction {
        fn is_link(&self, path: &Path) -> bool {
            std::fs::symlink_metadata(path)
                .is_ok_and(|meta| meta.file_attributes() & FILE_ATTRIBUTE_REPARSE_POINT != 0)
        }

        fn create(&self, link: &Path, target: &Path) -> std::io::Result<()> {
            std::fs::create_dir(link)?;
            if let Err(err) = set_mount_point(link, target) {
                let _ = std::fs::remove_dir(link);
                return Err(err);
            }
            Ok(())
        }

        fn retarget(&self, link: &Path, target: &Path) -> std::io::Result<()> {
            set_mount_point(link, target)
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Symlinks stand in for junctions; retarget swaps atomically by rename.
    #[cfg(unix)]
    struct Symlinks;

    #[cfg(unix)]
    impl DirLink for Symlinks {
        fn is_link(&self, path: &Path) -> bool {
            std::fs::symlink_metadata(path).is_ok_and(|meta| meta.file_type().is_symlink())
        }
        fn create(&self, link: &Path, target: &Path) -> std::io::Result<()> {
            std::os::unix::fs::symlink(target, link)
        }
        fn retarget(&self, link: &Path, target: &Path) -> std::io::Result<()> {
            let tmp = link.with_extension("retarget");
            std::os::unix::fs::symlink(target, &tmp)?;
            std::fs::rename(&tmp, link)
        }
    }

    #[cfg(windows)]
    use super::Junction as Symlinks;

    fn layout(root: &Path) -> Layout {
        Layout {
            root: root.to_path_buf(),
            exe_name: "tokamak.exe".to_string(),
        }
    }

    fn download(root: &Path, body: &str) -> PathBuf {
        let path = root.join("download.tmp");
        std::fs::write(&path, body).unwrap();
        path
    }

    fn download_into(layout: &Layout, body: &str) -> PathBuf {
        let path = layout.new_download_path();
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        std::fs::write(&path, body).unwrap();
        path
    }

    fn ok(_: &Path) -> Result<(), String> {
        Ok(())
    }

    fn entries(dir: &Path) -> Vec<String> {
        let mut names: Vec<String> = std::fs::read_dir(dir)
            .unwrap()
            .map(|e| e.unwrap().file_name().to_string_lossy().into_owned())
            .collect();
        names.sort();
        names
    }

    #[test]
    fn release_directories_are_named_after_safe_versions_only() {
        assert_eq!(
            release_dir_name(Some("tokamak-v0.1.81"), 7),
            "tokamak-v0.1.81"
        );
        assert_eq!(release_dir_name(Some(" 2.6.0 "), 7), "2.6.0");
        assert_eq!(release_dir_name(None, 7), "unversioned-7");
        assert_eq!(release_dir_name(Some("../evil"), 7), "unversioned-7");
        assert_eq!(release_dir_name(Some("a\\b"), 7), "unversioned-7");
        assert_eq!(release_dir_name(Some(".."), 7), "unversioned-7");
    }

    #[test]
    fn the_probe_requires_the_promised_version() {
        assert!(version_output_matches(
            "tokamak-v0.1.81\n",
            Some("tokamak-v0.1.81")
        ));
        assert!(version_output_matches(
            "tokamak-stag-v0.1.81",
            Some("0.1.81")
        ));
        assert!(!version_output_matches(
            "tokamak-v0.1.69\n",
            Some("tokamak-v0.1.81")
        ));
        assert!(!version_output_matches("", Some("tokamak-v0.1.81")));
        assert!(version_output_matches("2.6.0", None));
        assert!(!version_output_matches("   ", None));
    }

    #[cfg(unix)]
    #[test]
    fn the_probe_runs_the_binary_without_auto_update() {
        use std::os::unix::fs::PermissionsExt;
        let dir = tempfile::tempdir().unwrap();
        let script = |name: &str, body: &str| {
            let path = dir.path().join(name);
            std::fs::write(&path, format!("#!/bin/sh\n{body}\n")).unwrap();
            std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o755)).unwrap();
            path
        };
        let good = script(
            "good",
            r#"[ "$1" = --version ] && [ "$TOKAMAK_SKIP_AUTO_UPDATE" = 1 ] && echo tokamak-v0.1.81"#,
        );
        let old = script("old", "echo tokamak-v0.1.69");
        let crash = script("crash", "exit 3");

        assert_eq!(probe_version(&good, Some("tokamak-v0.1.81")), Ok(()));
        assert!(probe_version(&old, Some("tokamak-v0.1.81"))
            .unwrap_err()
            .contains("tokamak-v0.1.69"));
        assert!(probe_version(&crash, None)
            .unwrap_err()
            .contains("failed to start"));
        assert!(probe_version(&dir.path().join("missing"), None)
            .unwrap_err()
            .contains("could not run"));
    }

    #[test]
    fn layouts_recognise_their_binary_by_either_path() {
        let layout = Layout {
            root: PathBuf::from("C:/Users/me/.tokamak"),
            exe_name: "tokamak.exe".to_string(),
        };
        assert!(layout.owns(Path::new("C:/Users/me/.tokamak/bin/tokamak.exe")));
        assert!(layout.owns(Path::new("c:\\users\\me\\.tokamak\\bin\\tokamak.exe")));
        assert!(layout.owns(Path::new(
            "C:/Users/me/.tokamak/versions/tokamak-v0.1.81/tokamak.exe"
        )));
        assert!(!layout.owns(Path::new("D:/tools/tokamak.exe")));
        assert!(!layout.owns(Path::new("C:/Users/me/.tokamak-stag/bin/tokamak.exe")));
    }

    #[test]
    fn a_fresh_install_creates_the_link_to_the_release() {
        let dir = tempfile::tempdir().unwrap();
        let layout = layout(dir.path());
        let file = download(dir.path(), "v81");

        let exe =
            install_release(&layout, &file, Some("tokamak-v0.1.81"), &Symlinks, &ok, &[]).unwrap();

        assert_eq!(exe, layout.bin_exe());
        assert!(Symlinks.is_link(&layout.bin()));
        assert_eq!(std::fs::read_to_string(layout.bin_exe()).unwrap(), "v81");
        assert_eq!(entries(&layout.versions()), vec!["tokamak-v0.1.81"]);
        assert!(!file.exists());
    }

    #[test]
    fn an_update_retargets_the_link_and_keeps_the_running_release() {
        let dir = tempfile::tempdir().unwrap();
        let layout = layout(dir.path());
        install_release(
            &layout,
            &download(dir.path(), "v80"),
            Some("tokamak-v0.1.80"),
            &Symlinks,
            &ok,
            &[],
        )
        .unwrap();
        install_release(
            &layout,
            &download(dir.path(), "v79"),
            Some("tokamak-v0.1.79"),
            &Symlinks,
            &ok,
            &[],
        )
        .unwrap();
        let running = layout.versions().join("tokamak-v0.1.79");

        install_release(
            &layout,
            &download(dir.path(), "v81"),
            Some("tokamak-v0.1.81"),
            &Symlinks,
            &ok,
            std::slice::from_ref(&running),
        )
        .unwrap();

        assert_eq!(std::fs::read_to_string(layout.bin_exe()).unwrap(), "v81");
        // The release the old process runs from survives; unreferenced ones go.
        assert_eq!(
            entries(&layout.versions()),
            vec!["tokamak-v0.1.79", "tokamak-v0.1.81"]
        );
    }

    #[test]
    fn a_download_survives_another_update_switching_bin_meanwhile() {
        let dir = tempfile::tempdir().unwrap();
        let layout = layout(dir.path());
        install_release(
            &layout,
            &download(dir.path(), "v80"),
            Some("tokamak-v0.1.80"),
            &Symlinks,
            &ok,
            &[],
        )
        .unwrap();

        // This update has downloaded but not yet taken the lock, while
        // another one (install.ps1, a second terminal) installs and cleans.
        let mine = download_into(&layout, "v82");
        install_release(
            &layout,
            &download(dir.path(), "v81"),
            Some("tokamak-v0.1.81"),
            &Symlinks,
            &ok,
            &[],
        )
        .unwrap();
        assert!(mine.exists());

        install_release(&layout, &mine, Some("tokamak-v0.1.82"), &Symlinks, &ok, &[]).unwrap();
        assert_eq!(std::fs::read_to_string(layout.bin_exe()).unwrap(), "v82");
        // Its download directory went with it.
        assert!(entries(&layout.downloads()).is_empty());
    }

    #[test]
    fn a_failed_probe_leaves_the_current_version_in_place() {
        let dir = tempfile::tempdir().unwrap();
        let layout = layout(dir.path());
        install_release(
            &layout,
            &download(dir.path(), "v80"),
            Some("tokamak-v0.1.80"),
            &Symlinks,
            &ok,
            &[],
        )
        .unwrap();

        let refuse = |_: &Path| -> Result<(), String> { Err("reports tokamak-v0.1.69".into()) };
        let err = install_release(
            &layout,
            &download(dir.path(), "bad"),
            Some("tokamak-v0.1.81"),
            &Symlinks,
            &refuse,
            &[],
        )
        .unwrap_err();

        assert!(err.contains("tokamak-v0.1.69"));
        assert_eq!(std::fs::read_to_string(layout.bin_exe()).unwrap(), "v80");
        assert_eq!(entries(&layout.versions()), vec!["tokamak-v0.1.80"]);
    }

    #[test]
    fn reinstalling_the_running_version_uses_a_fresh_directory() {
        let dir = tempfile::tempdir().unwrap();
        let layout = layout(dir.path());
        install_release(
            &layout,
            &download(dir.path(), "first"),
            Some("tokamak-v0.1.81"),
            &Symlinks,
            &ok,
            &[],
        )
        .unwrap();
        let running = layout.versions().join("tokamak-v0.1.81");

        install_release(
            &layout,
            &download(dir.path(), "second"),
            Some("tokamak-v0.1.81"),
            &Symlinks,
            &ok,
            std::slice::from_ref(&running),
        )
        .unwrap();

        assert_eq!(std::fs::read_to_string(layout.bin_exe()).unwrap(), "second");
        assert_eq!(
            std::fs::read_to_string(running.join("tokamak.exe")).unwrap(),
            "first"
        );
        assert_eq!(entries(&layout.versions()).len(), 2);
    }

    #[test]
    fn a_pre_junction_bin_directory_is_migrated() {
        let dir = tempfile::tempdir().unwrap();
        let layout = layout(dir.path());
        std::fs::create_dir_all(layout.bin()).unwrap();
        std::fs::write(layout.bin_exe(), "v69").unwrap();
        std::fs::write(layout.bin().join("tokamak.cmd"), "wrapper").unwrap();

        install_release(
            &layout,
            &download(dir.path(), "v81"),
            Some("tokamak-v0.1.81"),
            &Symlinks,
            &ok,
            &[],
        )
        .unwrap();

        assert!(Symlinks.is_link(&layout.bin()));
        assert_eq!(std::fs::read_to_string(layout.bin_exe()).unwrap(), "v81");
        // The wrapper left PATH with the old directory.
        assert!(!layout.bin().join("tokamak.cmd").exists());
        // Nothing runs from the old directory here, so cleanup removed it.
        assert_eq!(entries(&layout.versions()), vec!["tokamak-v0.1.81"]);
    }

    #[test]
    fn a_bin_directory_holding_other_files_is_left_in_place() {
        let dir = tempfile::tempdir().unwrap();
        let layout = layout(dir.path());
        std::fs::create_dir_all(layout.bin()).unwrap();
        std::fs::write(layout.bin_exe(), "v69").unwrap();
        std::fs::write(layout.bin().join("tokamak.ps1"), "wrapper").unwrap();
        std::fs::write(layout.bin().join("notes.txt"), "mine").unwrap();

        install_release(
            &layout,
            &download(dir.path(), "v81"),
            Some("tokamak-v0.1.81"),
            &Symlinks,
            &ok,
            &[],
        )
        .unwrap();

        // Not migrated: the exe was swapped inside the existing directory.
        assert!(!Symlinks.is_link(&layout.bin()));
        assert_eq!(std::fs::read_to_string(layout.bin_exe()).unwrap(), "v81");
        assert_eq!(entries(&layout.bin()), vec!["notes.txt", "tokamak.exe"]);
    }

    #[test]
    fn install_files_are_recognised_per_band() {
        for name in [
            "tokamak.exe",
            "TOKAMAK.EXE",
            "tokamak.exe.tmp",
            "tokamak.exe.old-1",
            "tokamak.cmd",
            "tokamak.ps1",
        ] {
            assert!(is_install_file(name, "tokamak.exe"), "{name}");
        }
        assert!(is_install_file("tokamak-stag.exe", "tokamak-stag.exe"));
        assert!(!is_install_file("tokamak-stag.exe", "tokamak.exe"));
        assert!(!is_install_file("notes.txt", "tokamak.exe"));
        assert!(!is_install_file("tokamak.dll", "tokamak.exe"));
    }

    #[test]
    fn swapping_in_place_rolls_back_when_the_replacement_is_missing() {
        let dir = tempfile::tempdir().unwrap();
        let target = dir.path().join("tokamak.exe");
        std::fs::write(&target, "old").unwrap();

        let err = swap_in_place(&target, &dir.path().join("missing"), false).unwrap_err();

        assert!(err.contains("could not replace"));
        assert_eq!(std::fs::read_to_string(&target).unwrap(), "old");
        assert_eq!(entries(dir.path()), vec!["tokamak.exe"]);
    }

    #[test]
    fn swapping_in_place_replaces_and_can_be_undone() {
        let dir = tempfile::tempdir().unwrap();
        let target = dir.path().join("tokamak.exe");
        let new = dir.path().join("tokamak.exe.tmp");
        std::fs::write(&target, "old").unwrap();
        std::fs::write(&new, "new").unwrap();

        swap_in_place(&target, &new, false).unwrap();
        assert_eq!(std::fs::read_to_string(&target).unwrap(), "new");
        // On Unix (and for a non-running file on Windows) the old copy is
        // already gone, so there is nothing to undo.
        assert!(!undo_swap(&target));

        // A copy left aside (the running exe on Windows) is restorable.
        std::fs::write(aside_path(&target, 1), "older").unwrap();
        assert!(undo_swap(&target));
        assert_eq!(std::fs::read_to_string(&target).unwrap(), "older");
    }

    #[test]
    fn aside_files_are_reaped() {
        let dir = tempfile::tempdir().unwrap();
        let target = dir.path().join("tokamak.exe");
        std::fs::write(&target, "current").unwrap();
        std::fs::write(aside_path(&target, 1), "a").unwrap();
        std::fs::write(aside_path(&target, 2), "b").unwrap();

        reap_aside_files(&target);

        assert_eq!(entries(dir.path()), vec!["tokamak.exe"]);
    }

    #[cfg(windows)]
    #[test]
    fn junctions_point_at_their_target_and_retarget_in_place() {
        let dir = tempfile::tempdir().unwrap();
        let a = dir.path().join("a");
        let b = dir.path().join("b");
        std::fs::create_dir_all(&a).unwrap();
        std::fs::create_dir_all(&b).unwrap();
        std::fs::write(a.join("which"), "a").unwrap();
        std::fs::write(b.join("which"), "b").unwrap();
        let link = dir.path().join("bin");

        Junction.create(&link, &a).unwrap();
        assert!(Junction.is_link(&link));
        assert_eq!(std::fs::read_to_string(link.join("which")).unwrap(), "a");

        Junction.retarget(&link, &b).unwrap();
        assert_eq!(std::fs::read_to_string(link.join("which")).unwrap(), "b");

        // Removing the junction leaves its target alone.
        std::fs::remove_dir(&link).unwrap();
        assert!(a.join("which").exists() && b.join("which").exists());
    }
}
