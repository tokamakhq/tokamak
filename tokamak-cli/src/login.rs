// Port of lib/cli-login.ts + lib/auth-pkce.ts.
//
// Client for the auth service's browser-approval login flow
// (POST /auth/cli/sessions → user approves at <web>/cli/authorize →
// POST /auth/cli/sessions/token polls until the API key is minted).
//
// The CLI generates a PKCE S256 pair: only the challenge travels at session
// creation, and revealing the verifier at claim time is what proves this
// process — not someone who merely saw the session id — is the requester.

use std::io::{BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc::{Receiver, RecvTimeoutError, Sender};
use std::sync::Arc;
use std::time::Duration;

use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use base64::Engine;
use rand::RngCore;
use serde_json::{json, Value};
use sha2::{Digest, Sha256};

use crate::http::http_request;

pub struct PkcePair {
    pub verifier: String,
    pub challenge: String,
}

pub fn generate_pkce_pair() -> PkcePair {
    let mut bytes = [0u8; 32];
    rand::thread_rng().fill_bytes(&mut bytes);
    let verifier = URL_SAFE_NO_PAD.encode(bytes);
    let challenge = URL_SAFE_NO_PAD.encode(Sha256::digest(verifier.as_bytes()));
    PkcePair {
        verifier,
        challenge,
    }
}

pub fn generate_wake_state() -> String {
    let mut bytes = [0u8; 16];
    rand::thread_rng().fill_bytes(&mut bytes);
    URL_SAFE_NO_PAD.encode(bytes)
}

/// Decode a JWT's payload segment without verifying the signature (the token
/// is validated server-side; this only extracts display claims).
pub fn decode_jwt_payload(token: &str) -> Result<Value, String> {
    let mut parts = token.split('.');
    let (_, payload) = (
        parts.next().ok_or("Invalid JWT token")?,
        parts.next().ok_or("Invalid JWT token")?,
    );
    let bytes = URL_SAFE_NO_PAD
        .decode(payload.trim_end_matches('='))
        .map_err(|_| "Invalid JWT token".to_string())?;
    serde_json::from_slice(&bytes).map_err(|_| "Invalid JWT token".to_string())
}

#[derive(Debug, Clone, PartialEq)]
pub struct CliLoginSession {
    pub session_id: String,
    pub user_code: String,
    /// Seconds until the session expires.
    pub expires_in: f64,
    /// Suggested poll interval in seconds.
    pub interval: f64,
}

// Reject non-finite and absurd values: Duration::from_secs_f64 panics on
// non-finite input, so a malicious auth server sending 1e400 must not crash
// the CLI. A week comfortably bounds any legitimate expires_in/interval.
const MAX_SESSION_SECONDS: f64 = 604_800.0;

fn positive_f64(value: Option<&Value>) -> Option<f64> {
    value
        .and_then(Value::as_f64)
        .filter(|v| v.is_finite() && *v > 0.0 && *v <= MAX_SESSION_SECONDS)
}

/// Open a login session. Returns Ok(None) when the server predates the flow
/// (404/405 from the auth proxy) so callers can fall back to the legacy
/// paste-token login.
#[cfg(test)]
pub fn create_cli_login_session(
    api_url: &str,
    code_challenge: &str,
    client_name: &str,
) -> Result<Option<CliLoginSession>, String> {
    create_cli_login_session_for_installation(
        api_url,
        code_challenge,
        client_name,
        None,
        None,
        None,
    )
}

pub fn create_cli_login_session_for_installation(
    api_url: &str,
    code_challenge: &str,
    client_name: &str,
    installation_id: Option<&str>,
    organization_id: Option<i64>,
    default_team_id: Option<i64>,
) -> Result<Option<CliLoginSession>, String> {
    let body = json!({ "code_challenge": code_challenge, "client_name": client_name, "installation_id": installation_id, "organization_id": organization_id, "default_team_id": default_team_id });
    let response = http_request(
        "POST",
        &format!("{api_url}/auth/cli/sessions"),
        vec![("Content-Type".to_string(), "application/json".to_string())],
        Some(&body.to_string()),
        None,
    )?;
    if response.status == 404 || response.status == 405 {
        return Ok(None);
    }
    if response.status == 429 {
        return Err("Too many login attempts — wait a minute and try again.".to_string());
    }
    let data = response.json_or_empty();
    let session_id = data.get("session_id").and_then(Value::as_str);
    let user_code = data.get("user_code").and_then(Value::as_str);
    if !response.ok() || session_id.is_none() || user_code.is_none() {
        let error = data
            .get("error")
            .and_then(Value::as_str)
            .unwrap_or("unexpected response");
        return Err(format!(
            "Could not start login ({}): {error}",
            response.status
        ));
    }
    Ok(Some(CliLoginSession {
        session_id: session_id.unwrap().to_string(),
        user_code: user_code.unwrap().to_string(),
        expires_in: positive_f64(data.get("expires_in")).unwrap_or(600.0),
        interval: positive_f64(data.get("interval")).unwrap_or(5.0),
    }))
}

#[derive(Debug, Clone, Default, PartialEq)]
pub struct CliLoginApiKey {
    pub organization_id: Option<i64>,
    pub id: Option<String>,
    pub key: String,
    pub expires_at: Option<String>,
}

#[derive(Debug, Clone, Default, PartialEq)]
pub struct LoginUser {
    pub id: Option<String>,
    pub email: Option<String>,
    pub name: Option<String>,
}

#[derive(Debug, Clone, PartialEq)]
pub enum CliLoginPollResult {
    Pending {
        interval: f64,
    },
    Denied,
    Expired,
    Approved {
        api_key: CliLoginApiKey,
        user: LoginUser,
    },
}

fn value_to_string(value: Option<&Value>) -> Option<String> {
    match value {
        Some(Value::String(s)) => Some(s.clone()),
        Some(Value::Number(n)) => Some(n.to_string()),
        _ => None,
    }
}

pub fn poll_cli_login_session(
    api_url: &str,
    session_id: &str,
    code_verifier: &str,
) -> Result<CliLoginPollResult, String> {
    let body = json!({ "session_id": session_id, "code_verifier": code_verifier });
    let response = http_request(
        "POST",
        &format!("{api_url}/auth/cli/sessions/token"),
        vec![("Content-Type".to_string(), "application/json".to_string())],
        Some(&body.to_string()),
        None,
    )?;
    let data = response.json_or_empty();
    if !response.ok() {
        let error = data
            .get("error")
            .and_then(Value::as_str)
            .unwrap_or("unexpected response");
        return Err(format!("Login poll failed ({}): {error}", response.status));
    }
    match data.get("status").and_then(Value::as_str) {
        Some("pending") => Ok(CliLoginPollResult::Pending {
            interval: positive_f64(data.get("interval")).unwrap_or(5.0),
        }),
        Some("denied") => Ok(CliLoginPollResult::Denied),
        Some("expired") => Ok(CliLoginPollResult::Expired),
        Some("approved") => {
            let api_key = data.get("api_key");
            let key = api_key
                .and_then(|k| k.get("key"))
                .and_then(Value::as_str)
                .map(|s| s.to_string());
            let Some(key) = key.filter(|k| !k.is_empty()) else {
                return Err("Login approved but the server returned no API key.".to_string());
            };
            let user = data.get("user");
            Ok(CliLoginPollResult::Approved {
                api_key: CliLoginApiKey {
                    organization_id: api_key
                        .and_then(|k| k.get("organization_id"))
                        .and_then(Value::as_i64),
                    id: value_to_string(api_key.and_then(|k| k.get("id"))),
                    key,
                    expires_at: value_to_string(api_key.and_then(|k| k.get("expires_at"))),
                },
                user: LoginUser {
                    id: value_to_string(user.and_then(|u| u.get("id"))),
                    email: value_to_string(user.and_then(|u| u.get("email"))),
                    name: value_to_string(user.and_then(|u| u.get("name"))),
                },
            })
        }
        // An unrecognized status is not a terminal outcome: a newer server may
        // add intermediate states, and treating them as expired would abort a
        // live login. Keep polling; the deadline still bounds the wait.
        _ => Ok(CliLoginPollResult::Pending { interval: 5.0 }),
    }
}

/// application/x-www-form-urlencoded encoding, matching URLSearchParams.
fn form_urlencode(value: &str) -> String {
    let mut out = String::new();
    for byte in value.bytes() {
        match byte {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'*' | b'-' | b'.' | b'_' => {
                out.push(byte as char)
            }
            b' ' => out.push('+'),
            _ => out.push_str(&format!("%{byte:02X}")),
        }
    }
    out
}

/// Build the browser approval URL. When a wake listener is running, its
/// loopback address and a random state ride along so the approve page can
/// bounce the browser back and complete the terminal instantly — the params
/// carry no secrets, and losing them only means the CLI finishes on its next
/// poll tick.
pub fn build_authorize_url(web_url: &str, user_code: &str, wake: Option<(u16, &str)>) -> String {
    let base = web_url.trim_end_matches('/');
    let mut url = format!("{base}/cli/authorize?code={}", form_urlencode(user_code));
    if let Some((port, state)) = wake {
        url.push_str(&format!(
            "&redirect={}&state={}",
            form_urlencode(&format!("http://127.0.0.1:{port}/done")),
            form_urlencode(state)
        ));
    }
    url
}

const WAKE_SUCCESS_PAGE: &str = r#"<!doctype html>
<html><head><meta charset="utf-8"><title>Tokamak CLI</title></head>
<body style="font-family: system-ui, sans-serif; display: flex; align-items: center; justify-content: center; height: 100vh; margin: 0; background: #fcf9f7; color: #030302;">
<div style="text-align: center;">
<div style="font-size: 2rem; margin-bottom: 0.5rem;">&#10003;</div>
<h1 style="font-size: 1.3rem; font-weight: 500; margin: 0 0 0.4rem;">Tokamak CLI authorized</h1>
<p style="color: rgba(0,0,0,0.6); margin: 0;">Return to your terminal. You can close this tab.</p>
</div>
</body></html>"#;

pub struct WakeServer {
    pub port: u16,
    receiver: Receiver<()>,
    shutdown: Arc<AtomicBool>,
    woken: bool,
}

impl WakeServer {
    /// Returns true when the browser pinged us, false on timeout. One-shot:
    /// once woken it keeps returning true immediately (callers drop the wake
    /// handle after the first wake, like the TS poll loop).
    pub fn wait_for_wake(&mut self, timeout: Duration) -> bool {
        if self.woken {
            return true;
        }
        match self.receiver.recv_timeout(timeout) {
            Ok(()) => {
                self.woken = true;
                true
            }
            Err(RecvTimeoutError::Timeout) | Err(RecvTimeoutError::Disconnected) => false,
        }
    }

    pub fn close(&self) {
        self.shutdown.store(true, Ordering::SeqCst);
        let _ = TcpStream::connect(("127.0.0.1", self.port));
    }
}

impl Drop for WakeServer {
    fn drop(&mut self) {
        self.close();
    }
}

fn parse_query_param(query: &str, name: &str) -> Option<String> {
    for pair in query.split('&') {
        let (key, value) = pair.split_once('=').unwrap_or((pair, ""));
        if key == name {
            // Values we care about are base64url wake states — no decoding
            // needed beyond '+'/percent, which those alphabets never contain.
            return Some(value.to_string());
        }
    }
    None
}

fn handle_wake_connection(mut stream: TcpStream, state: &str, sender: &Sender<()>) {
    // The accept loop is single-threaded: a connection that never finishes its
    // request must not block the wake listener for the rest of the login.
    let _ = stream.set_read_timeout(Some(Duration::from_secs(2)));
    let _ = stream.set_write_timeout(Some(Duration::from_secs(2)));
    let mut reader = BufReader::new(match stream.try_clone() {
        Ok(clone) => clone,
        Err(_) => return,
    });
    let mut request_line = String::new();
    if reader.read_line(&mut request_line).is_err() {
        return;
    }
    let mut parts = request_line.split_whitespace();
    let method = parts.next().unwrap_or("");
    let target = parts.next().unwrap_or("/");
    let (path, query) = target.split_once('?').unwrap_or((target, ""));

    // Drain headers (and any body) so the client sees a clean response.
    let mut content_length = 0usize;
    loop {
        let mut line = String::new();
        if reader.read_line(&mut line).is_err() || line.trim().is_empty() {
            break;
        }
        if let Some(value) = line
            .to_ascii_lowercase()
            .strip_prefix("content-length:")
            .map(|v| v.trim().to_string())
        {
            content_length = value.parse().unwrap_or(0);
        }
    }
    if content_length > 0 {
        let mut body = vec![0u8; content_length.min(65536)];
        let _ = reader.read_exact(&mut body);
    }

    // Chrome gates fetches from public HTTPS pages to loopback behind a
    // Private Network Access preflight — answer it so the approve page's
    // best-effort wake ping is allowed through.
    if method == "OPTIONS" {
        let _ = stream.write_all(
            b"HTTP/1.1 204 No Content\r\nAccess-Control-Allow-Origin: *\r\nAccess-Control-Allow-Methods: GET, OPTIONS\r\nAccess-Control-Allow-Private-Network: true\r\nConnection: close\r\n\r\n",
        );
        return;
    }

    if method == "GET"
        && path == "/done"
        && parse_query_param(query, "state").as_deref() == Some(state)
    {
        let _ = write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Type: text/html; charset=utf-8\r\nAccess-Control-Allow-Origin: *\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
            WAKE_SUCCESS_PAGE.len(),
            WAKE_SUCCESS_PAGE
        );
        let _ = sender.send(());
        return;
    }

    let _ = stream.write_all(
        b"HTTP/1.1 404 Not Found\r\nContent-Type: text/plain\r\nContent-Length: 9\r\nConnection: close\r\n\r\nnot found",
    );
}

/// Start a loopback wake listener on an ephemeral port, bound to 127.0.0.1
/// only. It exists purely to cut poll latency to zero on desktop logins;
/// returns None when binding fails (the poll loop alone still completes the
/// login).
pub fn start_wake_server(state: &str) -> Option<WakeServer> {
    let listener = TcpListener::bind("127.0.0.1:0").ok()?;
    let port = listener.local_addr().ok()?.port();
    let (sender, receiver) = std::sync::mpsc::channel::<()>();
    let shutdown = Arc::new(AtomicBool::new(false));
    let shutdown_flag = Arc::clone(&shutdown);
    let state = state.to_string();

    std::thread::spawn(move || {
        for stream in listener.incoming() {
            if shutdown_flag.load(Ordering::SeqCst) {
                break;
            }
            if let Ok(stream) = stream {
                handle_wake_connection(stream, &state, &sender);
            }
        }
    });

    Some(WakeServer {
        port,
        receiver,
        shutdown,
        woken: false,
    })
}

#[derive(Debug)]
pub struct BrowserLoginOutcome {
    pub api_key: CliLoginApiKey,
    pub user: LoginUser,
}

/// Poll until the session settles. Wakes early when the browser pings the
/// loopback listener; otherwise sleeps the server-suggested interval between
/// polls. Errors on denial, expiry, and timeout.
pub fn poll_until_settled(
    api_url: &str,
    session: &CliLoginSession,
    verifier: &str,
    mut wake: Option<WakeServer>,
) -> Result<BrowserLoginOutcome, String> {
    let deadline = std::time::Instant::now() + Duration::from_secs_f64(session.expires_in);
    let mut interval = session.interval;

    while std::time::Instant::now() < deadline {
        // The wake signal is one-shot: once it fires, later iterations fall
        // back to plain interval sleeps, otherwise an already-fired wake would
        // turn a still-pending poll loop into a zero-delay busy loop.
        match wake.as_mut() {
            Some(server) => {
                if server.wait_for_wake(Duration::from_secs_f64(interval)) {
                    wake = None;
                }
            }
            None => std::thread::sleep(Duration::from_secs_f64(interval)),
        }
        match poll_cli_login_session(api_url, &session.session_id, verifier)? {
            CliLoginPollResult::Approved { api_key, user } => {
                return Ok(BrowserLoginOutcome { api_key, user });
            }
            CliLoginPollResult::Denied => {
                return Err("Login request was denied in the browser.".to_string());
            }
            CliLoginPollResult::Expired => {
                return Err(
                    "Login request expired before it was approved. Run `tokamak auth` again."
                        .to_string(),
                );
            }
            CliLoginPollResult::Pending { interval: next } => {
                interval = next;
            }
        }
    }
    Err("Timed out waiting for browser approval. Run `tokamak auth` again.".to_string())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testutil::{json, serve};
    use std::sync::atomic::AtomicUsize;

    #[test]
    fn pkce_pair_commits_the_verifier_via_s256() {
        let pair = generate_pkce_pair();
        assert!(pair.verifier.len() >= 43);
        assert!(pair
            .verifier
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || c == '_' || c == '-'));
        let expected = URL_SAFE_NO_PAD.encode(Sha256::digest(pair.verifier.as_bytes()));
        assert_eq!(pair.challenge, expected);

        assert_ne!(generate_pkce_pair().verifier, generate_pkce_pair().verifier);
        assert_ne!(generate_wake_state(), generate_wake_state());
    }

    #[test]
    fn decodes_jwt_payloads() {
        let payload = URL_SAFE_NO_PAD.encode(r#"{"email":"dev@tokamak.local"}"#);
        let token = format!("header.{payload}.sig");
        let decoded = decode_jwt_payload(&token).unwrap();
        assert_eq!(decoded["email"], "dev@tokamak.local");
        assert!(decode_jwt_payload("nodots").is_err());
    }

    #[test]
    fn creates_a_login_session() {
        let server = serve(|req| {
            assert_eq!(req.path, "/auth/cli/sessions");
            let body: Value = serde_json::from_str(&req.body).unwrap();
            assert!(body["code_challenge"].as_str().unwrap().len() >= 43);
            assert!(body["client_name"].as_str().unwrap().contains("test-host"));
            json(
                201,
                r#"{"session_id":"sess-1","user_code":"ABCD-2345","expires_in":600,"interval":5}"#,
            )
        });
        let pair = generate_pkce_pair();
        let session =
            create_cli_login_session(&server.url, &pair.challenge, "test-host (tokamak test)")
                .unwrap()
                .unwrap();
        assert_eq!(
            session,
            CliLoginSession {
                session_id: "sess-1".to_string(),
                user_code: "ABCD-2345".to_string(),
                expires_in: 600.0,
                interval: 5.0,
            }
        );
    }

    #[test]
    fn returns_none_when_the_server_predates_the_flow() {
        let server = serve(|_| json(404, r#"{"error":"auth route not found"}"#));
        let pair = generate_pkce_pair();
        assert!(
            create_cli_login_session(&server.url, &pair.challenge, "host")
                .unwrap()
                .is_none()
        );
    }

    #[test]
    fn friendly_error_on_rate_limiting() {
        let server = serve(|_| json(429, r#"{"error":"slow down"}"#));
        let pair = generate_pkce_pair();
        let err = create_cli_login_session(&server.url, &pair.challenge, "host").unwrap_err();
        assert!(err.contains("Too many login attempts"));
    }

    #[test]
    fn parses_each_poll_status() {
        let responses = [
            r#"{"status":"pending","interval":3}"#,
            r#"{"status":"denied"}"#,
            r#"{"status":"expired"}"#,
            r#"{"status":"approved","api_key":{"id":"key-1","key":"sk_live_abc","expires_at":"2026-11-18T00:00:00Z"},"user":{"id":"7","email":"dev@tokamak.local"}}"#,
        ];
        let call = AtomicUsize::new(0);
        let server = serve(move |_| {
            let index = call.fetch_add(1, Ordering::SeqCst);
            json(200, responses[index])
        });
        let verifier = "v".repeat(43);
        assert_eq!(
            poll_cli_login_session(&server.url, "s", &verifier).unwrap(),
            CliLoginPollResult::Pending { interval: 3.0 }
        );
        assert_eq!(
            poll_cli_login_session(&server.url, "s", &verifier).unwrap(),
            CliLoginPollResult::Denied
        );
        assert_eq!(
            poll_cli_login_session(&server.url, "s", &verifier).unwrap(),
            CliLoginPollResult::Expired
        );
        assert_eq!(
            poll_cli_login_session(&server.url, "s", &verifier).unwrap(),
            CliLoginPollResult::Approved {
                api_key: CliLoginApiKey {
                    organization_id: None,
                    id: Some("key-1".to_string()),
                    key: "sk_live_abc".to_string(),
                    expires_at: Some("2026-11-18T00:00:00Z".to_string()),
                },
                user: LoginUser {
                    id: Some("7".to_string()),
                    email: Some("dev@tokamak.local".to_string()),
                    name: None,
                },
            }
        );
    }

    #[test]
    fn rejects_non_finite_or_absurd_session_durations() {
        // serde_json rejects out-of-range literals like 1e400 outright, but a
        // finite-yet-absurd value would still turn the poll loop into a
        // decade-long sleep (and any future non-finite source would panic in
        // Duration::from_secs_f64) — both are clamped to the defaults.
        let server = serve(|_| {
            json(
                201,
                r#"{"session_id":"s","user_code":"C","expires_in":1e308,"interval":1e308}"#,
            )
        });
        let session = create_cli_login_session(&server.url, "c", "host")
            .unwrap()
            .unwrap();
        assert_eq!(session.expires_in, 600.0);
        assert_eq!(session.interval, 5.0);

        let huge = serve(|_| json(200, r#"{"status":"pending","interval":9e99}"#));
        assert_eq!(
            poll_cli_login_session(&huge.url, "s", &"v".repeat(43)).unwrap(),
            CliLoginPollResult::Pending { interval: 5.0 }
        );
    }

    #[test]
    fn keeps_polling_on_an_unrecognized_status() {
        let server = serve(|_| json(200, r#"{"status":"slow_down"}"#));
        assert_eq!(
            poll_cli_login_session(&server.url, "s", &"v".repeat(43)).unwrap(),
            CliLoginPollResult::Pending { interval: 5.0 }
        );
    }

    #[test]
    fn errors_on_a_verifier_rejection() {
        let server = serve(|_| json(401, r#"{"error":"code verifier does not match"}"#));
        let err = poll_cli_login_session(&server.url, "s", &"v".repeat(43)).unwrap_err();
        assert!(err.contains("401"));
    }

    #[test]
    fn builds_the_approve_url_with_an_optional_loopback_wake() {
        assert_eq!(
            build_authorize_url("https://app.example.com", "ABCD-2345", None),
            "https://app.example.com/cli/authorize?code=ABCD-2345"
        );
        let with_wake =
            build_authorize_url("https://app.example.com", "ABCD-2345", Some((5000, "st")));
        assert!(with_wake.starts_with("https://app.example.com/cli/authorize?code=ABCD-2345"));
        assert!(with_wake.contains("redirect=http%3A%2F%2F127.0.0.1%3A5000%2Fdone"));
        assert!(with_wake.contains("state=st"));
    }

    #[test]
    fn wake_server_wakes_on_matching_state_and_serves_the_success_page() {
        let state = generate_wake_state();
        let mut wake = start_wake_server(&state).expect("wake server binds");
        let port = wake.port;
        let response = crate::http::http_get(
            &format!("http://127.0.0.1:{port}/done?state={state}&result=approved"),
            vec![],
            Some(Duration::from_secs(2)),
        )
        .unwrap();
        assert_eq!(response.status, 200);
        assert!(response.text().contains("Return to your terminal"));
        assert!(wake.wait_for_wake(Duration::from_secs(2)));
        wake.close();
    }

    #[test]
    fn wake_server_rejects_wrong_state_and_unknown_paths() {
        let mut wake = start_wake_server("right").expect("wake server binds");
        let port = wake.port;
        let wrong = crate::http::http_get(
            &format!("http://127.0.0.1:{port}/done?state=wrong"),
            vec![],
            Some(Duration::from_secs(2)),
        )
        .unwrap();
        assert_eq!(wrong.status, 404);
        let favicon = crate::http::http_get(
            &format!("http://127.0.0.1:{port}/favicon.ico"),
            vec![],
            Some(Duration::from_secs(2)),
        )
        .unwrap();
        assert_eq!(favicon.status, 404);
        assert!(!wake.wait_for_wake(Duration::from_millis(50)));
        wake.close();
    }

    #[test]
    fn wake_server_answers_the_private_network_preflight() {
        let wake = start_wake_server("s").expect("wake server binds");
        let port = wake.port;
        let response = http_request(
            "OPTIONS",
            &format!("http://127.0.0.1:{port}/done"),
            vec![],
            None,
            Some(Duration::from_secs(2)),
        )
        .unwrap();
        assert_eq!(response.status, 204);
        wake.close();
    }

    #[test]
    fn polls_through_pending_to_approved() {
        let session = CliLoginSession {
            session_id: "s".to_string(),
            user_code: "ABCD-2345".to_string(),
            expires_in: 5.0,
            interval: 0.02,
        };
        let call = AtomicUsize::new(0);
        let server = serve(move |_| {
            let count = call.fetch_add(1, Ordering::SeqCst) + 1;
            if count < 3 {
                json(200, r#"{"status":"pending","interval":0.02}"#)
            } else {
                json(
                    200,
                    r#"{"status":"approved","api_key":{"id":"key-1","key":"sk_live_abc"},"user":{"email":"dev@tokamak.local"}}"#,
                )
            }
        });
        let outcome = poll_until_settled(&server.url, &session, &"v".repeat(43), None).unwrap();
        assert_eq!(outcome.api_key.key, "sk_live_abc");
        assert_eq!(outcome.user.email.as_deref(), Some("dev@tokamak.local"));
    }

    #[test]
    fn errors_when_denied_or_expired() {
        let session = CliLoginSession {
            session_id: "s".to_string(),
            user_code: "ABCD-2345".to_string(),
            expires_in: 5.0,
            interval: 0.02,
        };
        let denied = serve(|_| json(200, r#"{"status":"denied"}"#));
        assert!(
            poll_until_settled(&denied.url, &session, &"v".repeat(43), None)
                .unwrap_err()
                .contains("denied")
        );
        let expired = serve(|_| json(200, r#"{"status":"expired"}"#));
        assert!(
            poll_until_settled(&expired.url, &session, &"v".repeat(43), None)
                .unwrap_err()
                .contains("expired")
        );
    }
}
