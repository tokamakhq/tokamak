//! `tokamak update` on Windows, run by the real binary from an install that
//! predates the versioned layout. The running exe is locked, so this is the
//! case the old deferred PowerShell replace silently failed: the update must
//! migrate `bin` into a junction, point it at a new release directory that
//! answers `--version`, and do the same again from the junction.
#![cfg(windows)]

use std::io::{BufRead, BufReader, Write};
use std::net::TcpListener;
use std::os::windows::fs::MetadataExt;
use std::path::{Path, PathBuf};
use std::process::{Command, Output};

const BINARY: &str = "tokamak-windows-x64.exe";
const FILE_ATTRIBUTE_REPARSE_POINT: u32 = 0x400;

/// Serve the manifest and the binary as a release source, on a free loopback
/// port; the CLI is pointed at it with TOKAMAK_RELEASES_URL. Returns its URL.
fn serve(manifest: String, binary: Vec<u8>) -> String {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let url = format!("http://{}", listener.local_addr().unwrap());
    std::thread::spawn(move || {
        for stream in listener.incoming() {
            let Ok(stream) = stream else { continue };
            let mut writer = stream.try_clone().unwrap();
            let mut reader = BufReader::new(stream);
            let mut line = String::new();
            if reader.read_line(&mut line).unwrap_or(0) == 0 {
                continue;
            }
            loop {
                let mut header = String::new();
                if reader.read_line(&mut header).unwrap_or(0) == 0 || header.trim().is_empty() {
                    break;
                }
            }
            let path = line.split_whitespace().nth(1).unwrap_or("");
            let (status, body): (&str, &[u8]) = match path {
                "/manifest.json" => ("200 OK", manifest.as_bytes()),
                p if p == format!("/{BINARY}") => ("200 OK", &binary),
                _ => ("404 Not Found", b"not found"),
            };
            let _ = write!(
                writer,
                "HTTP/1.1 {status}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                body.len()
            );
            let _ = writer.write_all(body);
        }
    });
    url
}

fn sha256(bytes: &[u8]) -> String {
    use sha2::{Digest, Sha256};
    Sha256::digest(bytes)
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect()
}

fn run(exe: &Path, home: &Path, releases_url: &str, args: &[&str]) -> Output {
    Command::new(exe)
        .args(args)
        .env("HOME", home)
        .env("USERPROFILE", home)
        .env("TOKAMAK_BAND", "prod")
        .env("TOKAMAK_RELEASES_URL", releases_url)
        .env_remove("TOKAMAK_API_KEY")
        .env_remove("TOKAMAK_BASE_URL")
        .env_remove("TOKAMAK_SKIP_AUTO_UPDATE")
        .output()
        .unwrap()
}

fn text(output: &Output) -> String {
    format!(
        "{}{}",
        String::from_utf8_lossy(&output.stdout),
        String::from_utf8_lossy(&output.stderr)
    )
}

fn is_junction(path: &Path) -> bool {
    std::fs::symlink_metadata(path)
        .is_ok_and(|meta| meta.file_attributes() & FILE_ATTRIBUTE_REPARSE_POINT != 0)
}

fn names(dir: &Path) -> Vec<String> {
    let mut names: Vec<String> = std::fs::read_dir(dir)
        .unwrap()
        .map(|e| e.unwrap().file_name().to_string_lossy().into_owned())
        .collect();
    names.sort();
    names
}

#[test]
fn update_migrates_a_legacy_install_and_then_retargets_the_junction() {
    let built = PathBuf::from(env!("CARGO_BIN_EXE_tokamak"));
    let bytes = std::fs::read(&built).unwrap();
    let home = tempfile::tempdir().unwrap();
    let root = home.path().join(".tokamak");
    let bin = root.join("bin");

    let version_output = run(&built, home.path(), "http://127.0.0.1:9", &["--version"]);
    let version = String::from_utf8_lossy(&version_output.stdout)
        .trim()
        .to_string();
    assert!(!version.is_empty(), "{}", text(&version_output));

    let manifest = format!(
        r#"{{"version": "{version}", "sha256_{BINARY}": "{}"}}"#,
        sha256(&bytes)
    );
    let releases = serve(manifest, bytes.clone());

    // An install from before the layout: a real bin directory with the exe
    // and an npm-era wrapper, and a saved config.
    std::fs::create_dir_all(&bin).unwrap();
    std::fs::write(bin.join("tokamak.exe"), &bytes).unwrap();
    std::fs::write(bin.join("tokamak.cmd"), "@echo off\r\n").unwrap();
    std::fs::write(
        root.join("config.json"),
        r#"{"config_version": 5, "api_endpoint": "http://localhost:8080", "api_key": "fixture"}"#,
    )
    .unwrap();

    let first = run(
        &bin.join("tokamak.exe"),
        home.path(),
        &releases,
        &["update", "--force"],
    );
    assert!(first.status.success(), "{}", text(&first));
    assert!(
        text(&first).contains("Updated successfully"),
        "{}",
        text(&first)
    );
    assert!(is_junction(&bin), "bin was not migrated to a junction");
    assert!(!bin.join("tokamak.cmd").exists());
    let after_first = run(
        &bin.join("tokamak.exe"),
        home.path(),
        &releases,
        &["--version"],
    );
    assert_eq!(String::from_utf8_lossy(&after_first.stdout).trim(), version);
    let versions = root.join("versions");
    assert!(versions.join(&version).join("tokamak.exe").exists());

    // Again, now running through the junction: the running release stays,
    // the junction moves to a fresh directory, the legacy copy is reaped.
    let second = run(
        &bin.join("tokamak.exe"),
        home.path(),
        &releases,
        &["update", "--force"],
    );
    assert!(second.status.success(), "{}", text(&second));
    assert!(is_junction(&bin));
    let target = std::fs::canonicalize(&bin).unwrap();
    assert_ne!(
        target,
        std::fs::canonicalize(versions.join(&version)).unwrap(),
        "the junction did not move"
    );
    let left = names(&versions);
    assert!(
        left.iter().all(|name| !name.starts_with("legacy-")),
        "{left:?}"
    );
    assert_eq!(left.len(), 2, "{left:?}");
    let after_second = run(
        &bin.join("tokamak.exe"),
        home.path(),
        &releases,
        &["--version"],
    );
    assert_eq!(
        String::from_utf8_lossy(&after_second.stdout).trim(),
        version
    );
}

/// install.ps1 retargets an existing junction in place through an Add-Type
/// helper. Run that function from the shipped script in Windows PowerShell
/// 5.1, the shell `iwr | iex` installs use, against a real junction.
#[test]
fn install_ps1_retargets_a_junction_in_place() {
    let script = Path::new(env!("CARGO_MANIFEST_DIR")).join("../tokamak-web/public/install.ps1");
    let dir = tempfile::tempdir().unwrap();
    let (a, b, link) = (
        dir.path().join("a"),
        dir.path().join("b"),
        dir.path().join("bin"),
    );
    for (target, which) in [(&a, "a"), (&b, "b")] {
        std::fs::create_dir_all(target).unwrap();
        std::fs::write(target.join("which"), which).unwrap();
    }
    let command = format!(
        r#"$ErrorActionPreference = 'Stop'
$errors = $null; $tokens = $null
$ast = [System.Management.Automation.Language.Parser]::ParseFile('{script}', [ref]$tokens, [ref]$errors)
if ($errors.Count) {{ throw "parse: $errors" }}
foreach ($f in $ast.FindAll({{ $args[0] -is [System.Management.Automation.Language.FunctionDefinitionAst] }}, $false)) {{
    . ([scriptblock]::Create($f.Extent.Text))
}}
New-Item -ItemType Junction -Path '{link}' -Target '{a}' | Out-Null
Set-JunctionTarget '{link}' '{b}'
Get-Content -LiteralPath '{link}\which'"#,
        script = script.display(),
        link = link.display(),
        a = a.display(),
        b = b.display(),
    );
    let output = Command::new("powershell.exe")
        .args([
            "-NoProfile",
            "-ExecutionPolicy",
            "Bypass",
            "-Command",
            &command,
        ])
        .output()
        .unwrap();
    assert!(output.status.success(), "{}", text(&output));
    assert_eq!(
        String::from_utf8_lossy(&output.stdout).trim(),
        "b",
        "{}",
        text(&output)
    );
    assert!(is_junction(&link));
    std::fs::remove_dir(&link).unwrap();
    assert!(a.join("which").exists() && b.join("which").exists());
}
