// FROZEN CONTRACT (headers): every outbound request must carry the stable
// identity header set — User-Agent "tokamak/<ver> (+https://github.com/tokamakhq/tokamak)" and
// X-Tokamak-Client — to avoid default runtime user agents that edge WAF rules
// block, plus X-Tokamak-No-Log when logging is disabled. Port of
// lib/http-headers.ts + lib/api-client.ts.

use std::collections::HashMap;
use std::io::Read;
use std::sync::{Arc, Mutex, OnceLock};
use std::time::Duration;

use serde_json::Value;

use crate::config::TokamakConfig;
use crate::version::{CLI_NAME, CLI_VERSION};

pub fn tokamak_cli_user_agent() -> String {
    format!("{CLI_NAME}/{CLI_VERSION} (+https://github.com/tokamakhq/tokamak)")
}

pub fn tokamak_cli_client_id() -> String {
    format!("{CLI_NAME}/{CLI_VERSION}")
}

/// Ensure CLI outbound requests carry a stable identity header set.
pub fn with_tokamak_client_headers(mut headers: Vec<(String, String)>) -> Vec<(String, String)> {
    fn has(headers: &[(String, String)], name: &str) -> bool {
        headers
            .iter()
            .any(|(key, _)| key.eq_ignore_ascii_case(name))
    }
    if !has(&headers, "user-agent") {
        headers.push(("User-Agent".to_string(), tokamak_cli_user_agent()));
    }
    if !has(&headers, "x-tokamak-client") {
        headers.push(("X-Tokamak-Client".to_string(), tokamak_cli_client_id()));
    }
    headers
}

pub struct HttpResponse {
    pub status: u16,
    pub headers: std::collections::BTreeMap<String, String>,
    pub body: Vec<u8>,
}

impl HttpResponse {
    pub fn ok(&self) -> bool {
        (200..300).contains(&self.status)
    }

    pub fn text(&self) -> String {
        String::from_utf8_lossy(&self.body).to_string()
    }

    /// Parse the body as JSON, degrading to `{}` like `res.json().catch(() => ({}))`.
    pub fn json_or_empty(&self) -> Value {
        serde_json::from_slice(&self.body).unwrap_or_else(|_| Value::Object(Default::default()))
    }

    pub fn status_text(&self) -> &'static str {
        match self.status {
            400 => "Bad Request",
            401 => "Unauthorized",
            403 => "Forbidden",
            404 => "Not Found",
            405 => "Method Not Allowed",
            408 => "Request Timeout",
            409 => "Conflict",
            422 => "Unprocessable Entity",
            429 => "Too Many Requests",
            500 => "Internal Server Error",
            502 => "Bad Gateway",
            503 => "Service Unavailable",
            504 => "Gateway Timeout",
            _ => "",
        }
    }
}

/// Connect timeout for every request. A dead or black-holed host fails here
/// instead of after the operating system's own limit, which can be minutes.
pub const CONNECT_TIMEOUT: Duration = Duration::from_secs(10);
/// Longest wait for any single socket read or write. It bounds a stalled
/// transfer even for callers that set no overall deadline (downloads, login
/// polls) without capping a large body that keeps arriving.
pub const IO_TIMEOUT: Duration = Duration::from_secs(60);

/// The one HTTP agent this process uses. It is built on first use and keeps
/// idle connections, so the calls a launch makes to one host share a TCP and
/// TLS handshake instead of paying for a new one each time. The settings are
/// the ones the per-call agent had, plus the two timeouts above.
fn agent() -> &'static ureq::Agent {
    static AGENT: OnceLock<ureq::Agent> = OnceLock::new();
    AGENT.get_or_init(|| {
        let config = ureq::Agent::config_builder()
            // Any HTTP status is a response, not an error (fetch semantics).
            .http_status_as_error(false)
            .max_redirects(5)
            // Match what the TS client got from fetch: the Authorization header
            // follows a same-host redirect (the API answers /auth/me with a 308 to
            // /v1/me/identity and the bearer has to survive that hop) but is
            // stripped the moment a redirect crosses hosts, so a redirect to
            // another origin can never carry the API key. ureq's default is
            // `Never`, which is safe but would break that same-host hop.
            .redirect_auth_headers(ureq::config::RedirectAuthHeaders::SameHost)
            // ureq would otherwise send its own User-Agent; ours is set per-request.
            .user_agent(tokamak_cli_user_agent())
            .timeout_connect(Some(CONNECT_TIMEOUT))
            .timeout_per_read(Some(IO_TIMEOUT))
            .timeout_per_write(Some(IO_TIMEOUT))
            .build();
        ureq::Agent::new_with_config(config)
    })
}

/// Perform an HTTP request. Transport-level failures (DNS, refused, timeout)
/// return Err; any HTTP status returns Ok, mirroring fetch semantics.
///
/// `timeout` is an overall deadline for this one call. The shared agent's
/// connect and per-read limits apply with or without it.
pub fn http_request(
    method: &str,
    url: &str,
    headers: Vec<(String, String)>,
    body: Option<&str>,
    timeout: Option<Duration>,
) -> Result<HttpResponse, String> {
    let mut builder = ureq::http::Request::builder().method(method).uri(url);
    for (key, value) in with_tokamak_client_headers(headers) {
        builder = builder.header(key, value);
    }
    let request = builder
        .body(body.unwrap_or("").to_string())
        .map_err(|err| err.to_string())?;

    let mut configured = agent().configure_request(request);
    if let Some(t) = timeout {
        configured = configured.timeout_global(Some(t));
    }
    let response = agent()
        .run(configured.build())
        .map_err(|err| err.to_string())?;

    let status = response.status().as_u16();
    let headers = response
        .headers()
        .iter()
        .filter_map(|(name, value)| {
            value
                .to_str()
                .ok()
                .map(|value| (name.as_str().to_ascii_lowercase(), value.to_string()))
        })
        .collect();
    let mut body = Vec::new();
    response
        .into_body()
        .into_reader()
        .read_to_end(&mut body)
        .map_err(|err| err.to_string())?;
    Ok(HttpResponse {
        status,
        headers,
        body,
    })
}

pub fn http_get(
    url: &str,
    headers: Vec<(String, String)>,
    timeout: Option<Duration>,
) -> Result<HttpResponse, String> {
    http_request("GET", url, headers, None, timeout)
}

// ── Shared reads: one request per process for the same GET ─────────

/// A process-wide, single-flight memo. The first caller for a key computes
/// the value; a caller that arrives while that is still running waits for it
/// instead of starting its own; every later caller gets the stored value.
pub struct Memo<T> {
    entries: Mutex<HashMap<String, Arc<OnceLock<Arc<T>>>>>,
}

impl<T> Default for Memo<T> {
    fn default() -> Self {
        Self {
            entries: Mutex::new(HashMap::new()),
        }
    }
}

impl<T> Memo<T> {
    pub fn get_or_init(&self, key: &str, init: impl FnOnce() -> T) -> Arc<T> {
        self.get_or_init_keeping(key, init, |_| true)
    }

    /// Like [`Memo::get_or_init`], but a value `keep` rejects is only shared
    /// with the callers that were already waiting for it: the entry is then
    /// dropped, so a caller that arrives later computes it again.
    pub fn get_or_init_keeping(
        &self,
        key: &str,
        init: impl FnOnce() -> T,
        keep: impl Fn(&T) -> bool,
    ) -> Arc<T> {
        let lock = || {
            self.entries
                .lock()
                .unwrap_or_else(|poisoned| poisoned.into_inner())
        };
        let cell = lock().entry(key.to_string()).or_default().clone();
        // The map lock is released first, so a slow fetch for one key never
        // holds up a caller for another. OnceLock runs one initializer and
        // blocks concurrent callers until it has finished.
        let value = cell.get_or_init(|| Arc::new(init())).clone();
        if !keep(&value) {
            let mut entries = lock();
            // Only this attempt's entry: a retry may already have replaced it.
            if entries
                .get(key)
                .is_some_and(|current| Arc::ptr_eq(current, &cell))
            {
                entries.remove(key);
            }
        }
        value
    }
}

pub type SharedResponse = Arc<Result<HttpResponse, String>>;

fn shared_reads() -> &'static Memo<Result<HttpResponse, String>> {
    static READS: OnceLock<Memo<Result<HttpResponse, String>>> = OnceLock::new();
    READS.get_or_init(Memo::default)
}

/// The memo key: the URL plus every header, so a read made with another
/// credential never sees this one's answer.
fn shared_key(url: &str, headers: &[(String, String)]) -> String {
    let mut key = url.to_string();
    for (name, value) in headers {
        key.push('\n');
        key.push_str(&name.to_ascii_lowercase());
        key.push(':');
        key.push_str(value);
    }
    key
}

/// A GET whose answer is shared by every caller in this process that asks
/// for the same URL with the same headers, including callers that arrive
/// while it is still in flight. Any HTTP status is an answer and is kept. A
/// transport failure (refused, reset, timed out) reaches only the callers
/// already waiting on that request; a caller that asks afterwards sends the
/// request again, as it did before the memo, so one dropped connection on
/// the access probe does not also fail the routing check. The first caller's
/// `timeout` governs the request.
///
/// Only for reads whose answer cannot change in a way that matters during
/// one short-lived command (a launch). Unit tests bypass the memo: their
/// fixture servers reuse ports, and a stored answer would leak between tests.
pub fn shared_get(
    url: &str,
    headers: Vec<(String, String)>,
    timeout: Option<Duration>,
) -> SharedResponse {
    if cfg!(test) {
        return Arc::new(http_get(url, headers, timeout));
    }
    shared_reads().get_or_init_keeping(
        &shared_key(url, &headers),
        || http_get(url, headers, timeout),
        Result::is_ok,
    )
}

/// Start a [`shared_get`] on a background thread, so it runs while the caller
/// does other work; the caller's own `shared_get` for it later joins it.
pub fn prefetch_get(url: String, headers: Vec<(String, String)>, timeout: Option<Duration>) {
    if cfg!(test) {
        return;
    }
    std::thread::spawn(move || {
        shared_get(&url, headers, timeout);
    });
}

// ── Config-bound client (lib/api-client.ts) ─────────────────────────

pub struct ApiResponse {
    pub ok: bool,
    pub status: u16,
    pub data: Value,
}

fn config_headers(config: &TokamakConfig) -> Vec<(String, String)> {
    let mut headers = vec![
        (
            "Authorization".to_string(),
            format!("Bearer {}", config.api_key),
        ),
        ("Content-Type".to_string(), "application/json".to_string()),
    ];
    if !config.logging_enabled {
        headers.push(("X-Tokamak-No-Log".to_string(), "true".to_string()));
    }
    headers
}

fn api_request(
    method: &str,
    api_path: &str,
    config: &TokamakConfig,
    body: Option<&Value>,
) -> Result<ApiResponse, String> {
    let url = format!("{}{}", config.api_endpoint, api_path);
    let payload = body.map(|value| value.to_string());
    let response = http_request(
        method,
        &url,
        config_headers(config),
        payload.as_deref(),
        None,
    )?;
    Ok(ApiResponse {
        ok: response.ok(),
        status: response.status,
        data: response.json_or_empty(),
    })
}

pub fn api_get(path: &str, config: &TokamakConfig) -> Result<ApiResponse, String> {
    api_request("GET", path, config, None)
}

#[allow(dead_code)] // kept for parity with lib/api-client.ts
pub fn api_post(path: &str, config: &TokamakConfig, body: &Value) -> Result<ApiResponse, String> {
    api_request("POST", path, config, Some(body))
}

// ── Token-bound raw client (pre-config flows: login, key mint) ──────

fn token_headers(token: &str) -> Vec<(String, String)> {
    vec![
        ("Authorization".to_string(), format!("Bearer {token}")),
        ("Content-Type".to_string(), "application/json".to_string()),
    ]
}

/// GET that throws on non-2xx with the server's error detail — without this,
/// a 401 fell through as a normal object and surfaced as a vague downstream
/// message instead of the real cause.
pub fn api_get_raw(url: &str, token: &str) -> Result<Value, String> {
    api_get_raw_with_timeout(url, token, None)
}

/// `api_get_raw` with a request timeout, for best-effort reads that must not
/// hold a command open (the post-login readiness check).
pub fn api_get_raw_with_timeout(
    url: &str,
    token: &str,
    timeout: Option<std::time::Duration>,
) -> Result<Value, String> {
    raw_value(&http_get(url, token_headers(token), timeout)?)
}

/// [`api_get_raw_with_timeout`] through [`shared_get`]: a launch read that
/// [`prefetch_get_raw`] may already have started joins it instead of asking
/// again.
pub fn shared_get_raw(url: &str, token: &str, timeout: Duration) -> Result<Value, String> {
    match shared_get(url, token_headers(token), Some(timeout)).as_ref() {
        Ok(response) => raw_value(response),
        Err(err) => Err(err.clone()),
    }
}

/// Start a [`shared_get_raw`] on a background thread.
pub fn prefetch_get_raw(url: String, token: &str, timeout: Duration) {
    prefetch_get(url, token_headers(token), Some(timeout));
}

fn raw_value(response: &HttpResponse) -> Result<Value, String> {
    let body = response.json_or_empty();
    if !response.ok() {
        let detail = body
            .get("error_description")
            .and_then(Value::as_str)
            .or_else(|| body.get("error").and_then(Value::as_str))
            .map(|s| s.to_string())
            .unwrap_or_else(|| response.status_text().to_string());
        return Err(format!("HTTP {}: {detail}", response.status));
    }
    Ok(body)
}

pub fn api_post_raw(url: &str, token: &str, body: &Value) -> Result<Value, String> {
    let response = http_request(
        "POST",
        url,
        token_headers(token),
        Some(&body.to_string()),
        None,
    )?;
    Ok(response.json_or_empty())
}

pub fn api_delete_raw(url: &str, token: &str) -> Result<(), String> {
    let mut headers = token_headers(token);
    headers.retain(|(key, _)| !key.eq_ignore_ascii_case("content-type"));
    let response = http_request("DELETE", url, headers, None, None)?;
    if !response.ok() {
        return Err(format!(
            "DELETE {url} failed ({}): {}",
            response.status,
            response.text()
        ));
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::{BufRead, BufReader, Write};
    use std::sync::atomic::{AtomicUsize, Ordering};

    /// A keep-alive HTTP/1.1 server that counts the TCP connections it
    /// accepts, to see whether calls share one.
    fn keep_alive_server(connections: Arc<AtomicUsize>) -> String {
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let url = format!("http://{}", listener.local_addr().unwrap());
        std::thread::spawn(move || {
            for stream in listener.incoming() {
                let Ok(stream) = stream else { continue };
                connections.fetch_add(1, Ordering::SeqCst);
                std::thread::spawn(move || {
                    let mut writer = stream.try_clone().unwrap();
                    let mut reader = BufReader::new(stream);
                    loop {
                        let mut line = String::new();
                        if reader.read_line(&mut line).unwrap_or(0) == 0 {
                            return;
                        }
                        loop {
                            let mut header = String::new();
                            if reader.read_line(&mut header).unwrap_or(0) == 0 {
                                return;
                            }
                            if header.trim().is_empty() {
                                break;
                            }
                        }
                        let body = r#"{"ok":true}"#;
                        let _ = write!(
                            writer,
                            "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n{body}",
                            body.len()
                        );
                        let _ = writer.flush();
                    }
                });
            }
        });
        url
    }

    #[test]
    fn calls_to_one_host_reuse_the_shared_agents_connection() {
        let connections = Arc::new(AtomicUsize::new(0));
        let url = keep_alive_server(connections.clone());
        for path in ["/v1/models", "/v1/me/org-features", "/v1/models"] {
            let response = http_get(&format!("{url}{path}"), vec![], None).unwrap();
            assert_eq!(response.status, 200);
            assert_eq!(response.json_or_empty()["ok"], true);
        }
        assert_eq!(connections.load(Ordering::SeqCst), 1);
    }

    #[test]
    fn a_silent_server_fails_at_the_callers_deadline() {
        // Accepts and never answers: without a deadline this read would sit
        // on the shared agent's per-read limit.
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let url = format!("http://{}", listener.local_addr().unwrap());
        std::thread::spawn(move || {
            let _held: Vec<_> = listener.incoming().take(1).collect();
            std::thread::sleep(Duration::from_secs(10));
        });
        let start = std::time::Instant::now();
        assert!(http_get(&url, vec![], Some(Duration::from_millis(300))).is_err());
        assert!(start.elapsed() < Duration::from_secs(3));
    }

    #[test]
    fn a_memo_runs_one_fetch_for_concurrent_and_later_callers() {
        let memo: Memo<usize> = Memo::default();
        let runs = AtomicUsize::new(0);
        let values: Vec<usize> = std::thread::scope(|scope| {
            let handles: Vec<_> = (0..8)
                .map(|_| {
                    scope.spawn(|| {
                        *memo.get_or_init("GET /v1/models", || {
                            std::thread::sleep(Duration::from_millis(50));
                            runs.fetch_add(1, Ordering::SeqCst) + 41
                        })
                    })
                })
                .collect();
            handles.into_iter().map(|h| h.join().unwrap()).collect()
        });
        assert_eq!(runs.load(Ordering::SeqCst), 1);
        assert!(values.iter().all(|value| *value == 41));
        assert_eq!(*memo.get_or_init("GET /v1/models", || 0), 41);
        // Another key is another read.
        assert_eq!(*memo.get_or_init("GET /v1/version", || 7), 7);
    }

    #[test]
    fn a_rejected_value_reaches_waiting_callers_but_not_later_ones() {
        let memo: Memo<Result<usize, String>> = Memo::default();
        let runs = AtomicUsize::new(0);
        let fail = || {
            std::thread::sleep(Duration::from_millis(50));
            runs.fetch_add(1, Ordering::SeqCst);
            Err::<usize, String>("connection reset".into())
        };
        let values: Vec<_> = std::thread::scope(|scope| {
            let handles: Vec<_> = (0..4)
                .map(|_| scope.spawn(|| memo.get_or_init_keeping("k", fail, Result::is_ok)))
                .collect();
            handles.into_iter().map(|h| h.join().unwrap()).collect()
        });
        // Callers that were waiting share the one failed attempt.
        assert_eq!(runs.load(Ordering::SeqCst), 1);
        assert!(values.iter().all(|value| value.is_err()));
        // A later caller tries again; its success is then kept.
        let ok = memo.get_or_init_keeping("k", || Ok(5), Result::is_ok);
        assert_eq!(*ok, Ok(5));
        let again = memo.get_or_init_keeping("k", || Ok(6), Result::is_ok);
        assert_eq!(*again, Ok(5));
    }

    #[test]
    fn shared_keys_separate_credentials() {
        let key = |token: &str| {
            shared_key(
                "https://api.example.test/v1/models",
                &[("Authorization".into(), format!("Bearer {token}"))],
            )
        };
        assert_ne!(key("one"), key("two"));
        assert_eq!(key("one"), key("one"));
    }

    #[test]
    fn adds_identity_headers_without_clobbering_existing_ones() {
        let headers = with_tokamak_client_headers(vec![(
            "Authorization".to_string(),
            "Bearer x".to_string(),
        )]);
        assert!(headers.iter().any(|(k, v)| k == "User-Agent"
            && v.starts_with("tokamak/")
            && v.contains("+https://github.com/tokamakhq/tokamak")));
        assert!(headers
            .iter()
            .any(|(k, v)| k == "X-Tokamak-Client" && v.starts_with("tokamak/")));

        let overridden =
            with_tokamak_client_headers(vec![("user-agent".to_string(), "custom".to_string())]);
        assert_eq!(
            overridden
                .iter()
                .filter(|(k, _)| k.eq_ignore_ascii_case("user-agent"))
                .count(),
            1
        );
        assert!(overridden.iter().any(|(_, v)| v == "custom"));
    }
}
