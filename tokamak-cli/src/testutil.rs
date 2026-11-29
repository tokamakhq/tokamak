// Test-only helper: a minimal local HTTP server, the Rust counterpart of the
// Bun.serve({ port: 0 }) fixtures the TS tests used.
#![cfg(test)]

use std::io::{BufRead, BufReader, Read, Write};
use std::net::TcpListener;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;

#[allow(dead_code)]
pub struct TestRequest {
    pub method: String,
    pub path: String,
    pub query: String,
    pub body: String,
}

pub struct TestResponse {
    pub headers: Vec<(String, String)>,
    pub status: u16,
    pub body: String,
    pub content_type: &'static str,
}

pub fn json(status: u16, body: impl ToString) -> TestResponse {
    TestResponse {
        headers: Vec::new(),
        status,
        body: body.to_string(),
        content_type: "application/json",
    }
}

pub struct TestServer {
    pub url: String,
    shutdown: Arc<AtomicBool>,
    port: u16,
}

impl Drop for TestServer {
    fn drop(&mut self) {
        self.shutdown.store(true, Ordering::SeqCst);
        // Unblock the accept loop.
        let _ = std::net::TcpStream::connect(("127.0.0.1", self.port));
    }
}

pub fn serve<F>(handler: F) -> TestServer
where
    F: Fn(TestRequest) -> TestResponse + Send + Sync + 'static,
{
    let listener = TcpListener::bind("127.0.0.1:0").expect("bind test server");
    let port = listener.local_addr().unwrap().port();
    let shutdown = Arc::new(AtomicBool::new(false));
    let shutdown_flag = Arc::clone(&shutdown);

    std::thread::spawn(move || {
        for stream in listener.incoming() {
            if shutdown_flag.load(Ordering::SeqCst) {
                break;
            }
            let Ok(mut stream) = stream else { continue };
            let mut reader = BufReader::new(stream.try_clone().unwrap());
            let mut request_line = String::new();
            if reader.read_line(&mut request_line).is_err() || request_line.trim().is_empty() {
                continue;
            }
            let mut parts = request_line.split_whitespace();
            let method = parts.next().unwrap_or("").to_string();
            let target = parts.next().unwrap_or("/").to_string();
            let (path, query) = match target.split_once('?') {
                Some((p, q)) => (p.to_string(), q.to_string()),
                None => (target.clone(), String::new()),
            };

            let mut content_length = 0usize;
            loop {
                let mut line = String::new();
                if reader.read_line(&mut line).is_err() {
                    break;
                }
                let trimmed = line.trim();
                if trimmed.is_empty() {
                    break;
                }
                if let Some(value) = trimmed
                    .to_ascii_lowercase()
                    .strip_prefix("content-length:")
                    .map(|v| v.trim().to_string())
                {
                    content_length = value.parse().unwrap_or(0);
                }
            }

            let mut body = vec![0u8; content_length];
            if content_length > 0 {
                let _ = reader.read_exact(&mut body);
            }

            let response = handler(TestRequest {
                method,
                path,
                query,
                body: String::from_utf8_lossy(&body).to_string(),
            });

            let headers: String = response
                .headers
                .iter()
                .map(|(key, value)| format!("{key}: {value}\r\n"))
                .collect();
            let _ = write!(
                stream,
                "HTTP/1.1 {} X\r\n{headers}Content-Type: {}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                response.status,
                response.content_type,
                response.body.len(),
                response.body
            );
            let _ = stream.flush();
        }
    });

    TestServer {
        url: format!("http://127.0.0.1:{port}"),
        shutdown,
        port,
    }
}
