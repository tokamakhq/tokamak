use base64::{engine::general_purpose::URL_SAFE_NO_PAD, Engine};
use clap::{Arg, ArgAction, ArgMatches, Command};
use fs2::FileExt;
use rand::{rngs::OsRng, RngCore};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use std::collections::HashMap;
use std::fs::{File, OpenOptions};
use std::io::{BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::sync::{Arc, RwLock};
use std::thread;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};
use url::Url;

const MAX_MESSAGE: usize = 64 << 10;
const MAX_RESPONSE: usize = 1 << 20;
const SCOPES: &str = "tokamak.usage.read tokamak.insights.read";
const CLIENT: &str = "tokamak-cli";

pub fn command() -> Command {
    let name = || {
        Arg::new("name")
            .long("name")
            .default_value("default")
            .help("Local connection name (isolated by CLI band)")
    };
    Command::new("mcp")
        .about("Read-only insights and usage MCP connections")
        .subcommand_required(true)
        .subcommand(
            Command::new("login")
                .about("Authorize one organization; save tokens in the OS credential store")
                .arg(name())
                .arg(
                    Arg::new("api-url")
                        .long("api-url")
                        .help("Gateway origin; HTTPS except loopback"),
                )
                .arg(
                    Arg::new("organization-id")
                        .long("organization-id")
                        .required(true),
                )
                .arg(
                    Arg::new("email")
                        .long("email")
                        .required(true)
                        .help("Your verified Tokamak email, not a target member"),
                )
                .arg(
                    Arg::new("summaries")
                        .long("summaries")
                        .action(ArgAction::SetTrue)
                        .help("Request optional generated-summary consent"),
                )
                .arg(
                    Arg::new("no-browser")
                        .long("no-browser")
                        .action(ArgAction::SetTrue),
                ),
        )
        .subcommand(
            Command::new("serve")
                .about("Bridge newline-delimited MCP stdio to authenticated HTTP")
                .arg(name()),
        )
        .subcommand(
            Command::new("forget")
                .about("Delete local credentials; revoke server access in MCP connections settings")
                .arg(name()),
        )
}

pub fn run(arguments: &ArgMatches) -> Result<(), String> {
    let (action, options) = arguments
        .subcommand()
        .ok_or("Choose login, serve or forget")?;
    let name = options
        .get_one::<String>("name")
        .ok_or("Missing connection name")?;
    validate_name(name)?;
    match action {
        "login" => login(name, options),
        "serve" => serve(name),
        "forget" => {
            let _lock = connection_lock(name)?;
            credential(name)?
                .delete_credential()
                .map_err(|_| "Could not delete OS credentials".to_string())?;
            eprintln!("Local credentials removed. Revoke the connection in Tokamak settings to invalidate server access.");
            Ok(())
        }
        _ => Err("Unknown MCP command".into()),
    }
}

fn validate_name(name: &str) -> Result<(), String> {
    if name.is_empty()
        || name.len() > 64
        || !name
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || byte == b'-' || byte == b'_')
    {
        return Err(
            "Connection names must contain 1–64 letters, digits, hyphens or underscores".into(),
        );
    }
    Ok(())
}

fn validate_email(email: &str) -> Result<String, String> {
    let normalized = email.trim().to_lowercase();
    if normalized.len() > 254
        || normalized.split('@').count() != 2
        || normalized.starts_with('@')
        || normalized.ends_with('@')
        || !normalized.is_ascii()
        || normalized
            .bytes()
            .any(|byte| byte.is_ascii_whitespace() || byte.is_ascii_control())
    {
        return Err("Provide your verified account email".into());
    }
    Ok(normalized)
}

fn origin(address: &str) -> Result<String, String> {
    let parsed = Url::parse(address).map_err(|_| "Invalid gateway URL")?;
    let loopback = matches!(parsed.host_str(), Some("127.0.0.1" | "localhost" | "[::1]"));
    if (parsed.scheme() != "https" && !(parsed.scheme() == "http" && loopback))
        || parsed.host_str().is_none()
        || !parsed.username().is_empty()
        || parsed.password().is_some()
        || parsed.query().is_some()
        || parsed.fragment().is_some()
        || parsed.path() != "/"
    {
        return Err("Use a gateway origin with HTTPS (HTTP allowed only on loopback), without credentials, paths or query parameters".into());
    }
    Ok(parsed.origin().ascii_serialization())
}

fn random_secret() -> String {
    let mut bytes = [0u8; 32];
    OsRng.fill_bytes(&mut bytes);
    URL_SAFE_NO_PAD.encode(bytes)
}

fn now() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_secs()
}

fn agent() -> ureq::Agent {
    let config = ureq::Agent::config_builder()
        .max_redirects(0)
        .timeout_global(Some(Duration::from_secs(25)))
        .build();
    ureq::Agent::new_with_config(config)
}

fn bounded_json(response: ureq::http::Response<ureq::Body>, limit: usize) -> Result<Value, String> {
    if response
        .headers()
        .get("content-type")
        .and_then(|value| value.to_str().ok())
        .unwrap_or("")
        .split(';')
        .next()
        != Some("application/json")
    {
        return Err("Server did not return JSON".into());
    }
    let mut body = Vec::new();
    response
        .into_body()
        .into_reader()
        .take(limit as u64 + 1)
        .read_to_end(&mut body)
        .map_err(|_| "Could not read server response")?;
    if body.len() > limit {
        return Err("Server response exceeded the safety limit".into());
    }
    serde_json::from_slice(&body).map_err(|_| "Server returned invalid JSON".into())
}

fn http_error(error: ureq::Error) -> String {
    match error {
        ureq::Error::StatusCode(status) => format!("MCP HTTP {status}; check connection consent, email and membership (re-login if revoked or expired)"),
        _ => "MCP network request failed; no credential exchange was retried automatically".into(),
    }
}

#[derive(Serialize, Deserialize)]
struct Connection {
    issuer: String,
    resource: String,
    email: String,
    organization_id: u64,
    grant_id: String,
    access_token: String,
    refresh_token: String,
    expires_at: u64,
    scope: String,
}

#[derive(Deserialize)]
struct TokenResponse {
    access_token: String,
    refresh_token: String,
    token_type: String,
    expires_in: u64,
    user_email: String,
    organization_id: u64,
    grant_id: String,
    scope: String,
}

impl Connection {
    fn update(&mut self, response: TokenResponse) -> Result<(), String> {
        let scopes: Vec<_> = response.scope.split_whitespace().collect();
        if response.token_type != "Bearer"
            || response.organization_id != self.organization_id
            || validate_email(&response.user_email)? != self.email
            || response.grant_id.is_empty()
            || (!self.grant_id.is_empty() && self.grant_id != response.grant_id)
            || response.expires_in == 0
            || response.expires_in > 900
            || !response.access_token.starts_with("tmcp_access_")
            || !response.refresh_token.starts_with("tmcp_refresh_")
            || scopes.is_empty()
            || scopes.iter().any(|scope| {
                !self
                    .scope
                    .split_whitespace()
                    .any(|requested| requested == *scope)
            })
        {
            return Err("Token response did not match the approved identity, organization, consent or grant".into());
        }
        self.access_token = response.access_token;
        self.refresh_token = response.refresh_token;
        self.expires_at = now() + response.expires_in;
        self.grant_id = response.grant_id;
        self.scope = response.scope;
        Ok(())
    }
}

fn credential(name: &str) -> Result<keyring::Entry, String> {
    keyring::Entry::new(
        "tokamak-insights-mcp",
        &format!("{}:{name}", crate::band::current().token()),
    )
    .map_err(|_| "OS credential store unavailable; no plaintext fallback is supported".into())
}

fn connection_lock(name: &str) -> Result<File, String> {
    validate_name(name)?;
    crate::config::ensure_config_dir()?;
    let path = crate::config::config_dir().join(format!("mcp-{name}.lock"));
    let mut options = OpenOptions::new();
    options.create(true).read(true).write(true).truncate(false);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600).custom_flags(libc::O_NOFOLLOW);
    }
    let file = options
        .open(path)
        .map_err(|_| "Cannot open MCP connection lock")?;
    let deadline = Instant::now() + Duration::from_secs(30);
    loop {
        match file.try_lock_exclusive() {
            Ok(()) => return Ok(file),
            Err(error)
                if error.raw_os_error() == fs2::lock_contended_error().raw_os_error()
                    && Instant::now() < deadline =>
            {
                thread::sleep(Duration::from_millis(25))
            }
            Err(_) => return Err("MCP connection is busy or cannot be locked".into()),
        }
    }
}

fn save(name: &str, connection: &Connection) -> Result<(), String> {
    save_entry(&credential(name)?, connection)
}

fn save_entry(entry: &keyring::Entry, connection: &Connection) -> Result<(), String> {
    entry.set_password(&serde_json::to_string(connection).map_err(|_| "Could not encode connection")?)
        .map_err(|_| "Could not save OS credentials. Unlock your keychain; no plaintext fallback is supported. Re-login if token rotation already completed.".into())
}

fn access(name: &str) -> Result<Connection, String> {
    access_entry(name, &credential(name)?)
}

fn access_entry(name: &str, entry: &keyring::Entry) -> Result<Connection, String> {
    let _lock = connection_lock(name)?;
    let stored = entry.get_password().map_err(|_| {
        "MCP connection unavailable. Unlock your OS credential store or run mcp login"
    })?;
    let mut connection: Connection =
        serde_json::from_str(&stored).map_err(|_| "Invalid stored MCP connection; re-login")?;
    if origin(&connection.issuer)? != connection.issuer
        || connection.resource != format!("{}/v1/mcp", connection.issuer)
    {
        return Err("Invalid stored MCP endpoint; re-login".into());
    }
    connection.email = validate_email(&connection.email)?;
    if connection.expires_at <= now() + 60 {
        let response = agent()
            .post(&format!("{}/auth/mcp/token", connection.issuer))
            .send_form([
                ("grant_type", "refresh_token"),
                ("client_id", CLIENT),
                ("resource", &connection.resource),
                ("refresh_token", &connection.refresh_token),
            ])
            .map_err(http_error)?;
        connection.update(
            serde_json::from_value(bounded_json(response, 16 << 10)?)
                .map_err(|_| "Invalid token response")?,
        )?;
        save_entry(entry, &connection)?;
    }
    Ok(connection)
}

fn login(name: &str, options: &ArgMatches) -> Result<(), String> {
    let issuer = origin(
        options
            .get_one::<String>("api-url")
            .map(String::as_str)
            .unwrap_or(crate::band::current().api_url()),
    )?;
    let email = validate_email(options.get_one::<String>("email").ok_or("Missing email")?)?;
    let organization_id = options
        .get_one::<String>("organization-id")
        .and_then(|value| value.parse::<u64>().ok())
        .filter(|value| *value > 0 && *value <= i64::MAX as u64)
        .ok_or("Use a positive numeric organization ID")?;
    let resource = format!("{issuer}/v1/mcp");
    let client = agent();
    let metadata = bounded_json(
        client
            .get(&format!(
                "{issuer}/.well-known/oauth-protected-resource/v1/mcp"
            ))
            .call()
            .map_err(http_error)?,
        16 << 10,
    )?;
    let authorization = bounded_json(
        client
            .get(&format!("{issuer}/.well-known/oauth-authorization-server"))
            .call()
            .map_err(http_error)?,
        16 << 10,
    )?;
    validate_metadata(&issuer, &resource, &metadata, &authorization)?;
    let listener = TcpListener::bind("127.0.0.1:0").map_err(|_| "Cannot bind loopback callback")?;
    listener
        .set_nonblocking(true)
        .map_err(|_| "Cannot configure callback listener")?;
    let address = listener
        .local_addr()
        .map_err(|_| "Cannot read callback address")?;
    let redirect = format!("http://{address}/callback");
    let verifier = random_secret();
    let state = random_secret();
    let scope = if options.get_flag("summaries") {
        format!("{SCOPES} tokamak.insights.summaries.read")
    } else {
        SCOPES.into()
    };
    let mut authorize =
        Url::parse(&format!("{issuer}/auth/mcp/authorize")).map_err(|_| "Invalid issuer")?;
    authorize.query_pairs_mut().extend_pairs([
        ("client_id", CLIENT),
        ("redirect_uri", &redirect),
        ("response_type", "code"),
        (
            "code_challenge",
            &URL_SAFE_NO_PAD.encode(Sha256::digest(verifier.as_bytes())),
        ),
        ("code_challenge_method", "S256"),
        ("resource", &resource),
        ("state", &state),
        ("organization_id", &organization_id.to_string()),
        ("scope", &scope),
    ]);
    eprintln!("Authorize {email} for organization {organization_id}:\n{authorize}");
    if !options.get_flag("no-browser") {
        crate::platform::open_url(authorize.as_str());
    }
    let code = wait_callback(listener, &address.to_string(), &state, &issuer)?;
    let _lock = connection_lock(name)?;
    let response = client
        .post(&format!("{issuer}/auth/mcp/token"))
        .send_form([
            ("grant_type", "authorization_code"),
            ("client_id", CLIENT),
            ("resource", &resource),
            ("code", &code),
            ("redirect_uri", &redirect),
            ("code_verifier", &verifier),
        ])
        .map_err(http_error)?;
    let mut connection = Connection {
        issuer,
        resource,
        email,
        organization_id,
        grant_id: String::new(),
        access_token: String::new(),
        refresh_token: String::new(),
        expires_at: 0,
        scope,
    };
    connection.update(
        serde_json::from_value(bounded_json(response, 16 << 10)?)
            .map_err(|_| "Invalid token response")?,
    )?;
    save(name, &connection)?;
    eprintln!(
        "Connected. Configure your client to run: {} mcp serve --name {name}",
        crate::band::current().cli_name()
    );
    Ok(())
}

fn validate_metadata(
    issuer: &str,
    resource: &str,
    metadata: &Value,
    authorization: &Value,
) -> Result<(), String> {
    if metadata["resource"] != resource
        || metadata["authorization_servers"] != json!([issuer])
        || authorization["issuer"] != issuer
        || authorization["authorization_endpoint"] != format!("{issuer}/auth/mcp/authorize")
        || authorization["token_endpoint"] != format!("{issuer}/auth/mcp/token")
        || !authorization["code_challenge_methods_supported"]
            .as_array()
            .is_some_and(|methods| methods.contains(&json!("S256")))
    {
        return Err(
            "OAuth discovery does not match this gateway, resource or PKCE requirements".into(),
        );
    }
    Ok(())
}

fn callback_code(target: &str, state: &str, issuer: &str) -> Result<String, String> {
    if !target.starts_with("/callback?") {
        return Err("Unexpected callback path".into());
    }
    let parsed =
        Url::parse(&format!("http://127.0.0.1{target}")).map_err(|_| "Invalid callback")?;
    if parsed.fragment().is_some() {
        return Err("Invalid callback fragment".into());
    }
    let mut parameters = HashMap::new();
    for (key, value) in parsed.query_pairs() {
        if parameters
            .insert(key.into_owned(), value.into_owned())
            .is_some()
        {
            return Err("Duplicate callback parameter".into());
        }
    }
    if parameters.get("state").map(String::as_str) != Some(state)
        || parameters.get("iss").map(String::as_str) != Some(issuer)
    {
        return Err("Callback state or issuer did not match".into());
    }
    if parameters.contains_key("error") {
        return Err("Connection was denied; no credentials saved".into());
    }
    parameters
        .remove("code")
        .filter(|value| value.starts_with("tmcp_code_") && value.len() <= 128)
        .ok_or("Missing authorization code".into())
}

fn read_callback(stream: &mut TcpStream, address: &str) -> Result<String, String> {
    stream
        .set_nonblocking(false)
        .map_err(|_| "Cannot configure callback stream")?;
    stream
        .set_read_timeout(Some(Duration::from_secs(1)))
        .map_err(|_| "Cannot set callback timeout")?;
    stream
        .set_write_timeout(Some(Duration::from_secs(1)))
        .map_err(|_| "Cannot set callback timeout")?;
    let mut reader = BufReader::new(stream.take(8193));
    let mut request = String::new();
    reader
        .read_line(&mut request)
        .map_err(|_| "Invalid callback request")?;
    let pieces: Vec<_> = request.split_whitespace().collect();
    if pieces.len() != 3 || pieces[0] != "GET" || pieces[2] != "HTTP/1.1" {
        return Err("Invalid callback method".into());
    }
    let target = pieces[1].to_owned();
    let mut host = None;
    let mut total = request.len();
    loop {
        let mut line = String::new();
        let size = reader
            .read_line(&mut line)
            .map_err(|_| "Invalid callback headers")?;
        total += size;
        if total > 8192 || size == 0 {
            return Err("Invalid callback headers".into());
        }
        if line == "\r\n" {
            break;
        }
        if let Some((key, value)) = line.split_once(':') {
            if key.eq_ignore_ascii_case("host") {
                if host.is_some() {
                    return Err("Duplicate callback host".into());
                }
                host = Some(value.trim().to_owned());
            }
        }
    }
    if host.as_deref() != Some(address) {
        return Err("Unexpected callback host".into());
    }
    Ok(target)
}

fn wait_callback(
    listener: TcpListener,
    address: &str,
    state: &str,
    issuer: &str,
) -> Result<String, String> {
    let deadline = Instant::now() + Duration::from_secs(300);
    while Instant::now() < deadline {
        match listener.accept() {
            Ok((mut stream, _)) => {
                let result = read_callback(&mut stream, address)
                    .and_then(|target| callback_code(&target, state, issuer));
                let message = if result.is_ok() {
                    "Authorization received. Return to your terminal to confirm secure credential storage."
                } else {
                    "Authorization not accepted. Return to your terminal or restart login."
                };
                let status = if result.is_ok() {
                    "200 OK"
                } else {
                    "400 Bad Request"
                };
                let _ = write!(stream, "HTTP/1.1 {status}\r\nContent-Type: text/plain\r\nCache-Control: no-store\r\nReferrer-Policy: no-referrer\r\nConnection: close\r\nContent-Length: {}\r\n\r\n{message}", message.len());
                if result.is_ok()
                    || result
                        .as_ref()
                        .err()
                        .is_some_and(|error| error.starts_with("Connection was denied"))
                {
                    return result;
                }
            }
            Err(error) if error.kind() == std::io::ErrorKind::WouldBlock => {
                thread::sleep(Duration::from_millis(25))
            }
            Err(_) => return Err("Callback listener failed".into()),
        }
    }
    Err("Authorization timed out; no credentials saved".into())
}

fn forward(
    connection: &Connection,
    message: &Value,
    protocol: &RwLock<String>,
) -> Result<Option<Value>, String> {
    let version = protocol
        .read()
        .map_err(|_| "Protocol lock unavailable")?
        .clone();
    let response = agent()
        .post(&connection.resource)
        .header(
            "Authorization",
            &format!("Bearer {}", connection.access_token),
        )
        .header("X-Tokamak-User-Email", &connection.email)
        .header("Content-Type", "application/json")
        .header("Accept", "application/json, text/event-stream")
        .header("MCP-Protocol-Version", &version)
        .send_json(message)
        .map_err(http_error)?;
    if message.get("id").is_none_or(|identity| identity.is_null()) {
        if response.status().as_u16() != 202 {
            return Err("Unexpected notification response".into());
        }
        return Ok(None);
    }
    let result = bounded_json(response, MAX_RESPONSE)?;
    if result["jsonrpc"] != "2.0"
        || result.get("id") != message.get("id")
        || (result.get("result").is_some() == result.get("error").is_some())
    {
        return Err("MCP server returned an invalid response envelope".into());
    }
    if message["method"] == "initialize" && result.get("result").is_some() {
        let selected = result["result"]["protocolVersion"]
            .as_str()
            .ok_or("Missing negotiated protocol version")?;
        if !["2025-11-25", "2025-06-18"].contains(&selected) {
            return Err("Unsupported negotiated protocol version".into());
        }
        *protocol.write().map_err(|_| "Protocol lock unavailable")? = selected.into();
    }
    Ok(Some(result))
}

fn write_message(message: &Value) -> Result<(), String> {
    let stdout = std::io::stdout();
    let mut output = stdout.lock();
    serde_json::to_writer(&mut output, message).map_err(|_| "Cannot write MCP response")?;
    writeln!(output)
        .and_then(|_| output.flush())
        .map_err(|_| "Cannot flush MCP response".into())
}

#[derive(Clone, PartialEq, Eq)]
struct ConnectionIdentity {
    issuer: String,
    resource: String,
    email: String,
    organization_id: u64,
    grant_id: String,
}

impl Connection {
    fn identity(&self) -> ConnectionIdentity {
        ConnectionIdentity {
            issuer: self.issuer.clone(),
            resource: self.resource.clone(),
            email: self.email.clone(),
            organization_id: self.organization_id,
            grant_id: self.grant_id.clone(),
        }
    }
}

fn bridge_call(
    name: &str,
    message: Value,
    protocol: &RwLock<String>,
    identity: &ConnectionIdentity,
) -> Result<(), String> {
    let result = access(name).and_then(|connection| {
        if connection.identity() != *identity {
            return Err(
                "MCP connection identity changed. Restart your client to use the new connection."
                    .into(),
            );
        }
        forward(&connection, &message, protocol)
    });
    match result {
        Ok(Some(response)) => write_message(&response),
        Ok(None) => Ok(()),
        Err(error) => {
            eprintln!("{error}");
            if let Some(identity) = message.get("id").filter(|identity| !identity.is_null()) {
                write_message(
                    &json!({"jsonrpc":"2.0", "id":identity, "error":{"code":-32000,"message":error}}),
                )?;
            }
            Ok(())
        }
    }
}

fn serve(name: &str) -> Result<(), String> {
    let identity = access(name)?.identity();
    let protocol = Arc::new(RwLock::new("2025-11-25".into()));
    let mut workers: Vec<thread::JoinHandle<Result<(), String>>> = Vec::new();
    let stdin = std::io::stdin();
    let mut input = stdin.lock();
    loop {
        let mut line = Vec::new();
        let length = (&mut input)
            .take((MAX_MESSAGE + 2) as u64)
            .read_until(b'\n', &mut line)
            .map_err(|_| "Cannot read MCP input")?;
        if length == 0 {
            break;
        }
        if length > MAX_MESSAGE + 1 {
            return Err("MCP input exceeds 64 KiB".into());
        }
        let message: Value = serde_json::from_slice(&line)
            .map_err(|_| "MCP stdio requires newline-delimited JSON")?;
        if message["jsonrpc"] != "2.0" || !message["method"].is_string() || !message.is_object() {
            return Err("Invalid MCP request envelope".into());
        }
        let mut outstanding = Vec::new();
        for worker in workers.drain(..) {
            if worker.is_finished() {
                worker.join().map_err(|_| "MCP worker failed")??;
            } else {
                outstanding.push(worker);
            }
        }
        workers = outstanding;
        if message["method"] == "initialize" || message["method"] == "notifications/cancelled" {
            bridge_call(name, message, &protocol, &identity)?;
        } else if workers.len() >= 16 {
            if let Some(identity) = message.get("id").filter(|identity| !identity.is_null()) {
                write_message(
                    &json!({"jsonrpc":"2.0", "id":identity, "error":{"code":-32000,"message":"Too many concurrent MCP requests"}}),
                )?;
            }
        } else {
            let name = name.to_owned();
            let protocol = Arc::clone(&protocol);
            let identity = identity.clone();
            workers.push(thread::spawn(move || {
                bridge_call(&name, message, &protocol, &identity)
            }));
        }
    }
    for worker in workers {
        worker.join().map_err(|_| "MCP worker failed")??;
    }
    Ok(())
}

#[cfg(test)]
mod tests;
