use super::*;

#[test]
fn contended_connection_lock_waits_until_released() {
    let _home = crate::config::tests::isolated_home();
    let held = connection_lock("contention-test").unwrap();
    let (started_sender, started_receiver) = std::sync::mpsc::channel();
    let (result_sender, result_receiver) = std::sync::mpsc::channel();
    let worker = thread::spawn(move || {
        started_sender.send(()).unwrap();
        result_sender
            .send(connection_lock("contention-test"))
            .unwrap();
    });
    started_receiver
        .recv_timeout(Duration::from_secs(5))
        .unwrap();
    assert!(matches!(
        result_receiver.recv_timeout(Duration::from_millis(100)),
        Err(std::sync::mpsc::RecvTimeoutError::Timeout)
    ));
    drop(held);
    let acquired = result_receiver
        .recv_timeout(Duration::from_secs(5))
        .unwrap()
        .unwrap();
    drop(acquired);
    worker.join().unwrap();
}

#[test]
fn concurrent_refresh_reads_latest_secret_under_connection_lock() {
    let _home = crate::config::tests::isolated_home();
    let body = json!({"access_token":"tmcp_access_rotated", "refresh_token":"tmcp_refresh_rotated", "token_type":"Bearer", "expires_in":900, "user_email":"member@example.test", "organization_id":42, "grant_id":"synthetic-grant", "scope":SCOPES});
    let (address, server) = mock_http("200 OK", "application/json", &body.to_string());
    let entry = Arc::new(keyring::Entry::new_with_credential(Box::new(
        keyring::mock::MockCredential::default(),
    )));
    let mut stored = connection();
    stored.issuer = address.clone();
    stored.resource = format!("{address}/v1/mcp");
    stored.refresh_token = "tmcp_refresh_original".into();
    save_entry(&entry, &stored).unwrap();
    let mut workers = Vec::new();
    for _ in 0..8 {
        let entry = Arc::clone(&entry);
        workers.push(thread::spawn(move || {
            access_entry("concurrent-test", &entry)
                .unwrap()
                .access_token
        }));
    }
    for worker in workers {
        assert_eq!(worker.join().unwrap(), "tmcp_access_rotated");
    }
    let request = server.join().unwrap();
    assert!(request.starts_with("POST /auth/mcp/token "));
    assert!(request.contains("refresh_token=tmcp_refresh_original"));
    assert!(!crate::config::config_file().exists());
    assert_eq!(
        std::fs::metadata(crate::config::config_dir().join("mcp-concurrent-test.lock"))
            .unwrap()
            .len(),
        0
    );
    let current = access_entry("concurrent-test", &entry).unwrap();
    let mut changed = connection();
    changed.organization_id = 99;
    assert!(current.identity() != changed.identity());
}

#[test]
fn unavailable_secure_store_fails_without_plaintext_fallback() {
    let _home = crate::config::tests::isolated_home();
    let entry =
        keyring::Entry::new_with_credential(Box::new(keyring::mock::MockCredential::default()));
    assert!(access_entry("unavailable-test", &entry)
        .err()
        .unwrap()
        .contains("OS credential store"));
    assert!(!crate::config::config_file().exists());
}

fn connection() -> Connection {
    Connection {
        issuer: "https://gateway.example.test".into(),
        resource: "https://gateway.example.test/v1/mcp".into(),
        email: "member@example.test".into(),
        organization_id: 42,
        grant_id: String::new(),
        access_token: String::new(),
        refresh_token: String::new(),
        expires_at: 0,
        scope: SCOPES.into(),
    }
}

fn token() -> TokenResponse {
    TokenResponse {
        access_token: "tmcp_access_synthetic".into(),
        refresh_token: "tmcp_refresh_synthetic".into(),
        token_type: "Bearer".into(),
        expires_in: 900,
        user_email: "member@example.test".into(),
        organization_id: 42,
        grant_id: "synthetic-grant".into(),
        scope: SCOPES.into(),
    }
}

#[test]
fn validates_gateway_origin_without_silent_band_fallback() {
    for invalid in [
        "http://example.test",
        "https://user:pass@example.test",
        "https://example.test/v1/mcp",
        "https://example.test?token=secret",
        "https://example.test/#fragment",
        "file:///tmp/data",
    ] {
        assert!(origin(invalid).is_err(), "{invalid}");
    }
    assert_eq!(
        origin("https://custom.example.test/").unwrap(),
        "https://custom.example.test"
    );
    assert_eq!(
        origin("http://127.0.0.1:51234").unwrap(),
        "http://127.0.0.1:51234"
    );
    assert_eq!(origin("http://[::1]:51234").unwrap(), "http://[::1]:51234");
}

#[test]
fn bounds_connection_names_and_email_headers() {
    for invalid in ["", "../other", "a/b", "a\\b", "space name", "name\n"] {
        assert!(validate_name(invalid).is_err());
    }
    assert!(validate_name("org-42_personal").is_ok());
    for invalid in [
        "",
        "@host",
        "name@",
        "name@@host",
        "name@host\r\nInjected:value",
        "name @host",
    ] {
        assert!(validate_email(invalid).is_err());
    }
    assert_eq!(
        validate_email(" Member+tag@Example.test ").unwrap(),
        "member+tag@example.test"
    );
}

#[test]
fn pkce_secrets_have_required_entropy_and_encoding() {
    let first = random_secret();
    let second = random_secret();
    assert_ne!(first, second);
    assert_eq!(first.len(), 43);
    assert_eq!(URL_SAFE_NO_PAD.decode(&first).unwrap().len(), 32);
    assert_eq!(
        URL_SAFE_NO_PAD
            .encode(Sha256::digest(first.as_bytes()))
            .len(),
        43
    );
}

#[test]
fn callback_waits_for_delayed_bytes_on_nonblocking_accepted_stream() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let address = listener.local_addr().unwrap();
    let mut client = TcpStream::connect(address).unwrap();
    let (mut accepted, _) = listener.accept().unwrap();
    accepted.set_nonblocking(true).unwrap();
    let sender = thread::spawn(move || {
        thread::sleep(Duration::from_millis(100));
        write!(
            client,
            "GET /callback?state=delayed HTTP/1.1\r\nHost: {address}\r\n\r\n"
        )
        .unwrap();
    });
    let result = read_callback(&mut accepted, &address.to_string());
    sender.join().unwrap();
    assert_eq!(result.unwrap(), "/callback?state=delayed");
}

#[test]
fn callback_binds_state_issuer_path_and_single_values() {
    let valid =
        "/callback?state=expected&iss=https%3A%2F%2Fgateway.example.test&code=tmcp_code_synthetic";
    assert_eq!(
        callback_code(valid, "expected", "https://gateway.example.test").unwrap(),
        "tmcp_code_synthetic"
    );
    for invalid in [
        valid.replace("expected", "wrong"),
        valid.replace("gateway.example", "other.example"),
        valid.replace("/callback?", "/other?"),
        format!("{valid}&state=expected"),
        format!("{valid}#fragment"),
        valid.replace("tmcp_code_synthetic", "wrong"),
    ] {
        assert!(callback_code(&invalid, "expected", "https://gateway.example.test").is_err());
    }
    assert!(callback_code(
        "/callback?state=expected&iss=https%3A%2F%2Fgateway.example.test&error=access_denied",
        "expected",
        "https://gateway.example.test"
    )
    .unwrap_err()
    .starts_with("Connection was denied"));
}

#[test]
fn token_response_cannot_retarget_identity_org_grant_or_consent() {
    let mut stored = connection();
    stored.update(token()).unwrap();
    assert!(stored.expires_at > now());
    type TokenMutation = Box<dyn Fn(&mut TokenResponse)>;
    let mutations: Vec<TokenMutation> = vec![
        Box::new(|value| value.organization_id = 99),
        Box::new(|value| value.user_email = "owner@example.test".into()),
        Box::new(|value| value.grant_id = "other".into()),
        Box::new(|value| value.token_type = "Basic".into()),
        Box::new(|value| value.expires_in = 901),
        Box::new(|value| value.expires_in = 0),
        Box::new(|value| value.scope = "tokamak.insights.summaries.read".into()),
        Box::new(|value| value.access_token = "sk_inference".into()),
    ];
    for mutate in mutations {
        let mut response = token();
        mutate(&mut response);
        assert!(stored.update(response).is_err());
    }
    let mut reduced = token();
    reduced.scope = "tokamak.usage.read".into();
    stored.update(reduced).unwrap();
    assert!(stored.update(token()).is_err());
}

#[test]
fn discovery_cannot_send_tokens_to_another_host() {
    let issuer = "https://gateway.example.test";
    let resource = format!("{issuer}/v1/mcp");
    let metadata = json!({"resource":resource, "authorization_servers":[issuer]});
    let mut authorization = json!({"issuer":issuer, "authorization_endpoint":format!("{issuer}/auth/mcp/authorize"), "token_endpoint":format!("{issuer}/auth/mcp/token"), "code_challenge_methods_supported":["S256"]});
    validate_metadata(issuer, &resource, &metadata, &authorization).unwrap();
    authorization["token_endpoint"] = json!("https://attacker.example.test/token");
    assert!(validate_metadata(issuer, &resource, &metadata, &authorization).is_err());
}

fn mock_http(status: &str, content_type: &str, body: &str) -> (String, thread::JoinHandle<String>) {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let address = format!("http://{}", listener.local_addr().unwrap());
    let response = format!("HTTP/1.1 {status}\r\nContent-Type: {content_type}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}", body.len());
    let worker = thread::spawn(move || {
        let (mut stream, _) = listener.accept().unwrap();
        stream
            .set_read_timeout(Some(Duration::from_secs(3)))
            .unwrap();
        let mut reader = BufReader::new(&mut stream);
        let mut request = String::new();
        let mut content_length = 0;
        loop {
            let mut line = String::new();
            reader.read_line(&mut line).unwrap();
            request.push_str(&line);
            if let Some((key, value)) = line.split_once(':') {
                if key.eq_ignore_ascii_case("content-length") {
                    content_length = value.trim().parse::<usize>().unwrap();
                }
            }
            if line == "\r\n" {
                break;
            }
        }
        let mut body = vec![0; content_length];
        reader.read_exact(&mut body).unwrap();
        request.push_str(std::str::from_utf8(&body).unwrap());
        stream.write_all(response.as_bytes()).unwrap();
        request
    });
    (address, worker)
}

#[test]
fn every_http_message_has_actor_email_and_notifications_stay_silent() {
    for method in [
        "initialize",
        "tools/list",
        "tools/call",
        "ping",
        "notifications/initialized",
        "notifications/cancelled",
    ] {
        let notification = method.starts_with("notifications/");
        let body = if method == "initialize" {
            r#"{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18"}}"#
        } else {
            r#"{"jsonrpc":"2.0","id":1,"result":{}}"#
        };
        let (address, worker) = mock_http(
            if notification {
                "202 Accepted"
            } else {
                "200 OK"
            },
            "application/json",
            if notification { "" } else { body },
        );
        let mut stored = connection();
        stored.resource = format!("{address}/v1/mcp");
        stored.access_token = "tmcp_access_synthetic".into();
        let mut message = json!({"jsonrpc":"2.0","method":method});
        if !notification {
            message["id"] = json!(1);
        }
        let protocol = RwLock::new("2025-11-25".into());
        let response = forward(&stored, &message, &protocol).unwrap();
        assert_eq!(response.is_none(), notification);
        if method == "initialize" {
            assert_eq!(*protocol.read().unwrap(), "2025-06-18");
        }
        let received = worker.join().unwrap().to_lowercase();
        assert!(received.contains("x-tokamak-user-email: member@example.test\r\n"));
        assert!(received.contains("authorization: bearer tmcp_access_synthetic\r\n"));
        assert!(received.contains("mcp-protocol-version: 2025-11-25\r\n"));
    }
}

#[test]
fn bridge_rejects_foreign_ids_and_sanitizes_http_errors() {
    for body in [
        r#"{"jsonrpc":"2.0","id":2,"result":{}}"#,
        r#"{"jsonrpc":"2.0","id":1,"result":{},"error":{}}"#,
    ] {
        let (address, worker) = mock_http("200 OK", "application/json", body);
        let mut stored = connection();
        stored.resource = address;
        assert!(forward(
            &stored,
            &json!({"jsonrpc":"2.0","id":1,"method":"ping"}),
            &RwLock::new("2025-11-25".into())
        )
        .is_err());
        worker.join().unwrap();
    }
    let (address, worker) = mock_http(
        "403 Forbidden",
        "application/json",
        "secret internal diagnostic",
    );
    let failure = agent().get(&address).call().unwrap_err();
    let public = http_error(failure);
    assert!(public.contains("403"));
    assert!(!public.contains("secret"));
    worker.join().unwrap();
}

#[test]
fn response_reader_is_bounded() {
    let (address, worker) = mock_http("200 OK", "application/json", r#"{"value":"too long"}"#);
    assert!(bounded_json(agent().get(&address).call().unwrap(), 4).is_err());
    worker.join().unwrap();
}

#[test]
fn command_requires_identity_for_login_but_no_tokens_in_serve_arguments() {
    command()
        .try_get_matches_from([
            "mcp",
            "login",
            "--email",
            "member@example.test",
            "--organization-id",
            "42",
        ])
        .unwrap();
    assert!(command()
        .try_get_matches_from(["mcp", "login", "--email", "member@example.test"])
        .is_err());
    command()
        .try_get_matches_from(["mcp", "serve", "--name", "org-42"])
        .unwrap();
    assert!(command()
        .try_get_matches_from(["mcp", "serve", "--token", "secret"])
        .is_err());
}
