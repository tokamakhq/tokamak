use serde_json::{json, Value};
use std::io::{Read, Write};
use std::net::TcpListener;
use std::process::Command;

fn command(home: &std::path::Path) -> Command {
    let mut c = Command::new(env!("CARGO_BIN_EXE_tokamak"));
    c.env("HOME", home)
        .env("USERPROFILE", home)
        .env("TOKAMAK_BAND", "prod")
        .env_remove("TOKAMAK_API_KEY")
        .env_remove("TOKAMAK_BASE_URL");
    c
}

#[test]
fn switch_reuses_key_and_preserves_settings_without_minting() {
    let home = tempfile::tempdir().unwrap();
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let endpoint = format!("http://{}", listener.local_addr().unwrap());
    let path = home.path().join(".tokamak/config.json");
    std::fs::create_dir_all(path.parent().unwrap()).unwrap();
    let config = json!({"config_version":5,"api_endpoint":endpoint,"api_key":"old-fixture","user_id":"7","email":"fixture@example.invalid","default_model":"fixture/model","organization_id":1,"organization_name":"One","custom_setting":"preserve","organization_profiles":[{"endpoint":endpoint,"user_id":"7","organization_id":2,"organization_name":"Two","api_key":"new-fixture","key_id":"key-two","expires_at":null,"email":"fixture@example.invalid"}]});
    std::fs::write(&path, serde_json::to_vec(&config).unwrap()).unwrap();
    let thread = std::thread::spawn(move || {
        for _ in 0..3 {
            let (mut stream, _) = listener.accept().unwrap();
            stream
                .set_read_timeout(Some(std::time::Duration::from_secs(5)))
                .unwrap();
            let mut raw = [0; 8192];
            let size = stream.read(&mut raw).unwrap();
            let request = String::from_utf8_lossy(&raw[..size]);
            assert!(request.starts_with("GET "), "switch must never mint a key");
            let body = if request.starts_with("GET /v1/me/identity ") {
                assert!(request.contains("new-fixture"));
                json!({"id":"7","organization_id":2})
            } else {
                assert!(request.starts_with("GET /v1/me/organizations "));
                json!({"data":[{"id":1,"name":"One"},{"id":2,"name":"Two"}]})
            }
            .to_string();
            write!(stream,"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nConnection: close\r\nContent-Length: {}\r\n\r\n{}",body.len(),body).unwrap();
        }
    });
    let output = command(home.path())
        .args(["org", "switch", "Two"])
        .output()
        .unwrap();
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    thread.join().unwrap();
    let saved: Value = serde_json::from_slice(&std::fs::read(&path).unwrap()).unwrap();
    assert_eq!(saved["api_key"], "new-fixture");
    assert_eq!(saved["organization_id"], 2);
    assert_eq!(saved["custom_setting"], "preserve");
    assert_eq!(saved["default_model"], "fixture/model");
    assert_eq!(saved["organization_profiles"].as_array().unwrap().len(), 2);
    assert!(!String::from_utf8_lossy(&output.stdout).contains("new-fixture"));
    let before = std::fs::read(&path).unwrap();
    let output = command(home.path())
        .env("TOKAMAK_API_KEY", "env-fixture")
        .args(["switch", "One"])
        .output()
        .unwrap();
    assert!(!output.status.success());
    assert_eq!(before, std::fs::read(&path).unwrap());
}

#[test]
fn simultaneous_credentials_command_fails_without_changing_config() {
    let home = tempfile::tempdir().unwrap();
    let dir = home.path().join(".tokamak");
    std::fs::create_dir_all(&dir).unwrap();
    let lock = std::fs::OpenOptions::new()
        .read(true)
        .write(true)
        .create_new(true)
        .open(dir.join("credentials.lock"))
        .unwrap();
    fs2::FileExt::lock_exclusive(&lock).unwrap();
    let output = command(home.path())
        .args(["org", "current"])
        .output()
        .unwrap();
    assert!(!output.status.success());
    assert!(String::from_utf8_lossy(&output.stderr).contains("Another terminal"));
    assert!(!dir.join("config.json").exists());
}
