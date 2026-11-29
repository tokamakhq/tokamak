// Port of commands/auth.ts: browser-approval login (primary), paste-token
// fallback (`tokamak auth-token`, `--paste-token`, or old servers), and the
// `auth status` / `auth logout` subcommands.

use std::io::{IsTerminal, Read};
use std::time::Duration;

use serde_json::{json, Value};

use crate::claude::runtime::hydrate_claude_model_metadata;
use crate::config::{
    self, build_full_config, config_exists, config_file, load_saved_tokamak_config,
    load_tokamak_config, migrate_config, save_tokamak_config, MigrationResult,
    SaveFullConfigParams, TokamakConfig,
};
use crate::http::{api_delete_raw, api_get_raw, api_post_raw};
use crate::login::{
    build_authorize_url, create_cli_login_session_for_installation, decode_jwt_payload,
    generate_pkce_pair, generate_wake_state, poll_until_settled, start_wake_server,
};
use crate::platform::{is_windows, open_url};
use crate::ui::banner::print_banner;
use crate::ui::logger::{log_debug, log_error, log_info, log_success, log_warning};
use crate::ui::select::{ask, PromptInput};
use crate::ui::style;
use crate::urls::{resolve_urls, ResolvedUrls};
use crate::version::CLI_VERSION;

/// Interactive input source: /dev/tty on POSIX so prompts work under
/// `curl | bash` (where stdin is the pipe), plain stdin on Windows.
fn tty_input() -> PromptInput {
    if is_windows() {
        PromptInput::Stdin
    } else {
        PromptInput::DevTty
    }
}

/// The default model a login saves. A login does not ask for one: Claude Code
/// launches pick from the catalog themselves, and a launcher that needs a
/// catalog model (codex, pi, opencode, …) asks on first use and saves the pick.
/// A re-login keeps the default that was already saved.
fn default_model_for_login(previous: Option<&TokamakConfig>) -> String {
    previous
        .map(|config| config.default_model.trim().to_string())
        .unwrap_or_default()
}

pub struct AcquiredCredentials {
    pub organization_id: Option<i64>,
    pub api_url: String,
    pub web_url: String,
    pub api_key: String,
    pub key_id: Option<String>,
    pub key_expires_at: Option<String>,
    pub user_id: Option<String>,
    pub email: String,
}

#[derive(Default)]
pub struct AcquireOptions {
    pub organization_id: Option<i64>,
    pub organization: Option<String>,
    /// `--team <name-or-id>`, or "none". A key's team is fixed at creation, so
    /// this is the only chance to set it. Names resolve only on the token
    /// path, which holds a credential able to list teams; the browser path can
    /// forward a numeric id for the approval page to preselect, and otherwise
    /// leaves the choice to that page.
    pub team: Option<String>,
    /// Skip the browser-approval flow and go straight to token paste.
    pub paste_token: bool,
    /// A pre-supplied access token (`--token`, stdin, or TOKAMAK_ACCESS_TOKEN).
    /// Implies the paste flow and skips both the browser open and the /dev/tty
    /// read, which is what makes `tokamak auth-token` usable unattended.
    pub token: Option<String>,
}

/// Interactive credential acquisition. Preferred path: browser-approval login
/// (the server mints the API key after the user clicks Approve — nothing is
/// pasted and no token ever rides a URL). Falls back to the legacy
/// paste-the-access-token flow when the server predates the approval
/// endpoints. Shared by `tokamak auth` and the inline re-auth offered when a
/// launch hits a 401. Errors instead of exiting so callers decide whether the
/// failure is fatal.
pub fn acquire_api_credentials(
    base_url: Option<&str>,
    options: AcquireOptions,
) -> Result<AcquiredCredentials, String> {
    let urls = resolve_urls(base_url);
    log_info(&format!("API URL: {}", urls.api_url));
    println!();

    if !options.paste_token && options.token.is_none() {
        let pinned_team = match options.team.as_deref().map(str::trim) {
            None | Some("") => None,
            Some(team) if team.eq_ignore_ascii_case("none") => None,
            Some(team) => match team.parse::<i64>() {
                Ok(id) if id > 0 => Some(id),
                // The team list needs a credential, and on this path there is
                // none until the approval completes. Rather than mint a key
                // with the wrong attribution — which cannot be corrected
                // afterwards — say where the choice can be made.
                _ => {
                    return Err(format!(
                        "--team {team} cannot be resolved by name during browser approval; choose the team on the approval page, pass its numeric id, or use `tokamak auth-token --team {team}`."
                    ))
                }
            },
        };
        if let Some(creds) =
            acquire_via_browser_approval(&urls, options.organization_id, pinned_team)?
        {
            return Ok(creds);
        }
        log_info("This server does not support browser-approval login yet — falling back to token paste.");
        println!();
    }

    acquire_via_pasted_token(
        &urls,
        options.token.as_deref(),
        options.organization.as_deref(),
        options.organization_id,
        options.team.as_deref(),
    )
}

/// Browser-approval login: open a session, send the user to the approve page,
/// poll until the server hands back a freshly minted API key. Returns Ok(None)
/// when the server does not expose the flow (older deployments).
fn acquire_via_browser_approval(
    urls: &ResolvedUrls,
    organization_id: Option<i64>,
    default_team_id: Option<i64>,
) -> Result<Option<AcquiredCredentials>, String> {
    let pair = generate_pkce_pair();
    let hostname = hostname();
    let client_name = format!("{hostname} (tokamak {CLI_VERSION})");
    // Any failure to OPEN a session — old server (None), WAF/proxy rejecting
    // the unrecognized route, rate limiting, network hiccup — degrades to the
    // paste flow, which works against every server. Only outcomes of a session
    // that actually started (denied, expired, timed out) abort the login.
    let session = match create_cli_login_session_for_installation(
        &urls.api_url,
        &pair.challenge,
        &client_name,
        Some(&crate::organizations::installation_id()?),
        organization_id,
        default_team_id,
    ) {
        Ok(Some(session)) => session,
        Ok(None) => return Ok(None),
        Err(err) => {
            log_warning(&format!("Browser-approval login unavailable ({err})."));
            return Ok(None);
        }
    };

    let state = generate_wake_state();
    let wake = start_wake_server(&state);
    let authorize_url = build_authorize_url(
        &urls.web_url,
        &session.user_code,
        wake.as_ref().map(|server| (server.port, state.as_str())),
    );

    println!(
        "{} Approve this login in your browser:",
        style::bold("Step 1:")
    );
    println!();
    println!("  {}", style::cyan(&authorize_url));
    println!();
    println!(
        "{} Check the code matches, then click {}:",
        style::bold("Step 2:"),
        style::bold("Approve")
    );
    println!();
    println!("  {}", style::bold_cyan(&session.user_code));
    println!();
    println!(
        "{}",
        style::dim(
            "On a remote or headless machine? Open the link on any device — even your phone."
        )
    );
    println!();

    open_url(&authorize_url);
    log_info("Waiting for browser approval...");

    let outcome = poll_until_settled(&urls.api_url, &session, &pair.verifier, wake)?;
    let email = outcome
        .user
        .email
        .clone()
        .filter(|email| !email.is_empty())
        .unwrap_or_else(|| "user".to_string());
    log_success(&format!("Authenticated as: {email}"));
    log_debug(&format!(
        "Created API key: {}",
        mask_key(&outcome.api_key.key)
    ));
    Ok(Some(AcquiredCredentials {
        organization_id: outcome.api_key.organization_id,
        api_url: urls.api_url.clone(),
        web_url: urls.web_url.clone(),
        api_key: outcome.api_key.key,
        key_id: outcome.api_key.id,
        key_expires_at: outcome.api_key.expires_at,
        user_id: outcome.user.id,
        email,
    }))
}

fn hostname() -> String {
    std::env::var("HOSTNAME")
        .ok()
        .filter(|name| !name.is_empty())
        .or_else(|| {
            std::process::Command::new("hostname")
                .output()
                .ok()
                .filter(|output| output.status.success())
                .map(|output| String::from_utf8_lossy(&output.stdout).trim().to_string())
                .filter(|name| !name.is_empty())
        })
        .unwrap_or_else(|| "unknown-host".to_string())
}

/// Legacy flow: browser login → paste access token → validate → mint a CLI API
/// key. Kept for servers that predate browser-approval login.
fn acquire_via_pasted_token(
    urls: &ResolvedUrls,
    preset_token: Option<&str>,
    organization: Option<&str>,
    organization_id: Option<i64>,
    team: Option<&str>,
) -> Result<AcquiredCredentials, String> {
    // Non-interactive path: the token already came from --token / stdin /
    // TOKAMAK_ACCESS_TOKEN, so skip the browser and the /dev/tty prompt
    // entirely. Everything downstream (validate, mint, return) is shared.
    if let Some(token) = preset_token
        .map(str::trim)
        .filter(|token| !token.is_empty())
    {
        return exchange_access_token(urls, token, organization, organization_id, team, false);
    }

    let login_url = format!("{}/login?type=cli", urls.web_url);
    log_info("Opening browser for login...");
    println!();
    println!(
        "{} Opening your browser to log in...",
        style::bold("Step 1:")
    );
    println!();
    println!("  {}", style::cyan(&login_url));
    println!();
    println!("{} Log in with your account.", style::bold("Step 2:"));
    println!();
    println!(
        "{} After login, copy the access token from the page.",
        style::bold("Step 3:")
    );
    println!();

    open_url(&login_url);

    let access_token = ask("Paste the access token here: ", tty_input())
        .map_err(|err| format!("Could not read the access token: {err}"))?;
    let access_token = access_token.trim();
    if access_token.is_empty() {
        return Err("No access token provided.".to_string());
    }
    exchange_access_token(
        urls,
        access_token,
        organization,
        organization_id,
        team,
        true,
    )
}

/// Turn a validated access token (Keycloak JWT or preview-local JWT) into a
/// durable API key. Identity is resolved via /v1/me/identity rather than the
/// older /auth/me (which now answers 308 → /v1/me/identity).
fn exchange_access_token(
    urls: &ResolvedUrls,
    token: &str,
    organization: Option<&str>,
    organization_id: Option<i64>,
    team: Option<&str>,
    interactive: bool,
) -> Result<AcquiredCredentials, String> {
    log_info("Validating access token...");
    let me = api_get_raw(&format!("{}/v1/me/identity", urls.api_url), token)
        .map_err(|err| format!("Token validation failed: {err}"))?;
    let has_identity = me
        .get("email")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        .is_some()
        || me
            .get("username")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .is_some();
    if !has_identity {
        return Err("Token validation failed: could not retrieve user info".to_string());
    }

    let payload = decode_jwt_payload(token).unwrap_or(Value::Null);
    let email = payload
        .get("email")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        .or_else(|| {
            payload
                .get("preferred_username")
                .and_then(Value::as_str)
                .filter(|s| !s.is_empty())
        })
        .unwrap_or("user")
        .to_string();
    log_success(&format!("Authenticated as: {email}"));

    let orgs = crate::organizations::list(&urls.api_url, token)?;
    let requested = organization_id.map(|id| id.to_string());
    let org =
        crate::organizations::select(&orgs, requested.as_deref().or(organization), interactive)?;
    // Same cascade as the web form: the organization first, then that
    // organization's teams. Asked here and nowhere later — the key's team is
    // immutable once minted.
    //
    // A cached-credential return below short-circuits before this, which is
    // correct: that path reuses an existing key rather than minting one, and
    // an existing key's team cannot be changed.
    let default_team_id = if org > 0 {
        match crate::teams::list(&urls.api_url, token, org) {
            Ok(teams) => crate::teams::select(&teams, team, interactive)?,
            // A key with no team attribution still works. Refusing the login
            // because the team list was unavailable would trade a reporting
            // gap for an outage — unless the caller NAMED a team, in which
            // case silently ignoring it would mis-attribute the key forever.
            Err(err) if team.is_some() => {
                return Err(format!("Could not list teams to resolve --team: {err}"))
            }
            Err(_) => 0,
        }
    } else {
        0
    };
    let installation = crate::organizations::installation_id()?;
    let user_id = me.get("id").map(|v| {
        v.as_str()
            .map(str::to_string)
            .unwrap_or_else(|| v.to_string())
    });
    if let Ok(mut saved) = load_saved_tokamak_config() {
        if saved.api_endpoint == urls.api_url
            && saved.user_id == user_id
            && crate::organizations::activate_cached(&mut saved, org)?
        {
            return Ok(AcquiredCredentials {
                organization_id: Some(org),
                api_url: urls.api_url.clone(),
                web_url: urls.web_url.clone(),
                api_key: saved.api_key,
                key_id: saved.key_id,
                key_expires_at: saved.key_expires_at,
                user_id,
                email,
            });
        }
    }
    // Only replace the same device's key with a compare-and-swap ID. Concurrent
    // requests cannot revoke a key minted by another request in the meantime.
    let existing = api_get_raw(&format!("{}/auth/api-keys", urls.api_url), token)?;
    let replace = existing
        .get("items")
        .and_then(Value::as_array)
        .and_then(|items| {
            items.iter().find(|k| {
                k.get("installation_id").and_then(Value::as_str) == Some(installation.as_str())
                    && k.get("organization_id").and_then(Value::as_i64) == Some(org)
                    && k.get("revoked_at").is_none_or(Value::is_null)
            })
        })
        .and_then(|k| k.get("id"))
        .cloned();
    log_info("Creating API key...");
    let key_name = format!("tokamak-cli-{}", chrono::Utc::now().timestamp_millis());
    let key_response = api_post_raw(
        &format!("{}/auth/cli/api-keys", urls.api_url),
        token,
        &json!({ "name": key_name, "organization_id": org, "default_team_id": default_team_id, "installation_id": installation, "client_name": hostname(), "replace_key_id": replace }),
    )?;

    let Some(api_key) = key_response
        .get("key")
        .and_then(Value::as_str)
        .filter(|key| !key.is_empty())
        .map(str::to_string)
    else {
        let detail = key_response
            .get("error_description")
            .and_then(Value::as_str)
            .or_else(|| key_response.get("error").and_then(Value::as_str))
            .unwrap_or("Unknown error");
        return Err(format!("Failed to create API key: {detail}"));
    };
    log_debug(&format!("Created API key: {}", mask_key(&api_key)));

    let string_field = |value: Option<&Value>| -> Option<String> {
        match value {
            Some(Value::String(s)) if !s.is_empty() => Some(s.clone()),
            Some(Value::Number(n)) => Some(n.to_string()),
            _ => None,
        }
    };
    Ok(AcquiredCredentials {
        organization_id: key_response.get("organization_id").and_then(Value::as_i64),
        api_url: urls.api_url.clone(),
        web_url: urls.web_url.clone(),
        api_key,
        key_id: string_field(key_response.get("id")),
        key_expires_at: string_field(key_response.get("expires_at")),
        user_id: string_field(me.get("id")),
        email,
    })
}

/// Show enough of a key to recognise it and not enough to use it: first 8,
/// last 4. Shared so the two places that display a key cannot drift apart.
pub fn mask_key(key: &str) -> String {
    if key.chars().count() >= 12 {
        let start: String = key.chars().take(8).collect();
        let end: String = key
            .chars()
            .rev()
            .take(4)
            .collect::<Vec<_>>()
            .into_iter()
            .rev()
            .collect();
        format!("{start}...{end}")
    } else {
        "***".to_string()
    }
}

fn resolve_configured_base_url(api_url_flag: Option<&str>) -> Option<String> {
    if let Some(flag) = api_url_flag {
        return Some(flag.to_string());
    }
    if let Ok(base) = std::env::var("TOKAMAK_BASE_URL") {
        if !base.is_empty() {
            return Some(base);
        }
    }
    if config_exists() {
        if let Ok(config) = load_tokamak_config() {
            return Some(config.api_endpoint);
        }
    }
    None
}

/// Read an access token from stdin when it is piped in. None for a TTY so the
/// interactive prompt still runs.
fn read_token_from_stdin() -> Option<String> {
    if std::io::stdin().is_terminal() {
        return None;
    }
    let mut raw = String::new();
    std::io::stdin().read_to_string(&mut raw).ok()?;
    let trimmed = raw.trim().to_string();
    if trimmed.is_empty() {
        None
    } else {
        Some(trimmed)
    }
}

/// The saved config a login starts from, read under the credentials lock.
struct PreviousLogin {
    config: Option<TokamakConfig>,
    migration: Option<MigrationResult>,
    /// The migration rewrote a deprecated endpoint (a leaked web URL)
    /// or a leaked web URL). The migrated copy then pairs the old host's key
    /// with the new endpoint.
    endpoint_moved: bool,
}

/// Read the saved config for a login: validate, migrate, then read again.
///
/// The organization profiles are validated on the file as it is, on a
/// throwaway copy, before `migrate_config` saves a rewritten one: an invalid
/// `organization_profiles` value survives that save untouched in `extra`, so
/// failing first is what leaves the file byte-identical and mints no key.
///
/// The login then works from the *migrated* copy, so the cached-organization
/// save writes the migrated file and the fresh path carries migrated fields.
/// When the migration moved the endpoint, that copy's key belongs to the old
/// host: filing it with `remember` would record it under the new endpoint and
/// the cached path would try it, so both are skipped and the login mints a
/// fresh key, as it did before the migration moved ahead of `remember`.
fn load_previous_for_login() -> Result<PreviousLogin, String> {
    if let Ok(mut snapshot) = load_saved_tokamak_config() {
        crate::organizations::remember(&mut snapshot)?;
    }
    let migration = config_exists().then(migrate_config);
    let endpoint_moved = migration.as_ref().is_some_and(|migration| {
        migration
            .changes
            .iter()
            .any(|change| change.starts_with("api_endpoint:"))
    });
    let mut config = load_saved_tokamak_config().ok();
    if !endpoint_moved {
        if let Some(config) = config.as_mut() {
            crate::organizations::remember(config)?;
        }
    }
    Ok(PreviousLogin {
        config,
        migration,
        endpoint_moved,
    })
}

/// A fresh credential keeps the Claude runtime preferences the user saved:
/// the timeout, the nonessential-traffic and experimental-beta switches and
/// the compact percentage. The seed from `build_full_config` fills only a
/// field the saved file lacks, which after the migration happens only when
/// there is no saved file or the migration could not save.
fn carry_claude_preferences(target: &mut TokamakConfig, previous: &TokamakConfig) {
    target.claude_timeout_ms = previous.claude_timeout_ms.or(target.claude_timeout_ms);
    target.claude_disable_nonessential_traffic = previous
        .claude_disable_nonessential_traffic
        .or(target.claude_disable_nonessential_traffic);
    target.claude_disable_experimental_betas = previous
        .claude_disable_experimental_betas
        .or(target.claude_disable_experimental_betas);
    target.auto_compact_pct = previous.auto_compact_pct.or(target.auto_compact_pct);
}

type AcquireFn<'a> =
    dyn Fn(Option<&str>, AcquireOptions) -> Result<AcquiredCredentials, String> + 'a;
type OrganizationsFn<'a> =
    dyn Fn(&str, &str) -> Result<Vec<crate::organizations::Organization>, String> + 'a;

/// The network calls a login makes, injectable so the flow can be tested.
struct LoginDeps<'a> {
    acquire: &'a AcquireFn<'a>,
    organizations: &'a OrganizationsFn<'a>,
}

enum LoginOutcome {
    /// A saved organization credential was reactivated; nothing was minted.
    Cached(TokamakConfig),
    /// A fresh credential was acquired and saved.
    Fresh {
        config: TokamakConfig,
        web_url: String,
        selected_model: String,
    },
}

/// Everything a login does while the caller holds the credentials lock:
/// read and migrate the saved config, reuse a cached organization credential
/// or acquire a new one, and save the result.
fn login_locked(
    api_url: Option<&str>,
    paste_token: bool,
    token: Option<String>,
    organization: Option<&str>,
    team: Option<&str>,
    deps: &LoginDeps,
) -> Result<LoginOutcome, String> {
    let PreviousLogin {
        config: mut previous,
        migration,
        endpoint_moved,
    } = load_previous_for_login()?;
    print_banner();
    if let Some(migration) = migration.filter(|migration| migration.migrated) {
        log_info("Migrated existing config:");
        for change in &migration.changes {
            println!("{}", style::yellow(&format!("  → {change}")));
        }
        println!();
    }

    // Resolve URLs: --api-url flag > TOKAMAK_BASE_URL env > existing config > defaults.
    let base_url = resolve_configured_base_url(api_url);

    let organization_id = match organization {
        Some(target) => match target.parse::<i64>().ok().filter(|id| *id > 0).or_else(|| {
            previous
                .as_ref()
                .and_then(|c| (deps.organizations)(&c.api_endpoint, &c.api_key).ok())
                .and_then(|orgs| crate::organizations::select(&orgs, Some(target), false).ok())
        }) {
            Some(id) => Some(id),
            None if paste_token || token.is_some() => None,
            None => {
                return Err("Use a numeric --org ID on first browser login; names can be resolved after signing in.".into());
            }
        },
        None => None,
    };
    if token.is_none() && !paste_token && !endpoint_moved {
        if let Some(saved) = previous.as_mut() {
            if base_url.as_deref() == Some(saved.api_endpoint.as_str())
                && saved.extra.contains_key("organization_id")
            {
                let id = organization_id
                    .or_else(|| crate::organizations::current_id(saved))
                    .unwrap_or(0);
                if crate::organizations::activate_cached(saved, id).unwrap_or(false) {
                    save_tokamak_config(saved)?;
                    return Ok(LoginOutcome::Cached(saved.clone()));
                }
            }
        }
    }
    let creds = (deps.acquire)(
        base_url.as_deref(),
        AcquireOptions {
            paste_token,
            token,
            organization_id,
            organization: organization.map(str::to_string),
            team: team.map(str::to_string),
        },
    )?;

    let selected_model = default_model_for_login(previous.as_ref());
    let web_url = creds.web_url.clone();

    // Save config. Hydrate the config object we just wrote rather than
    // re-loading via load_tokamak_config(): the installer runs auth with
    // TOKAMAK_BASE_URL set to the *web* URL (e.g. https://app.example.com) so it
    // can download the CLI binary, and load_tokamak_config() would re-apply
    // that env value over the resolved API endpoint — persisting the wrong
    // (web) host as api_endpoint.
    // A login that cannot be persisted is a failed login — never report
    // success for credentials that never reached disk.
    let mut saved_config = build_full_config(SaveFullConfigParams {
        api_endpoint: creds.api_url.clone(),
        api_key: creds.api_key,
        key_id: creds.key_id,
        key_expires_at: creds.key_expires_at,
        user_id: creds.user_id,
        model: selected_model.clone(),
        email: creds.email,
    });

    if let Some(previous) = previous {
        carry_claude_preferences(&mut saved_config, &previous);
        saved_config.extra = previous.extra;
        // Launch labels are the user's, not the credential's: a re-login keeps them.
        saved_config.default_tags = previous.default_tags;
    }
    saved_config.extra.remove("organization_name");
    saved_config
        .extra
        .insert("organization_id".into(), json!(creds.organization_id));
    if let Ok(orgs) = (deps.organizations)(&saved_config.api_endpoint, &saved_config.api_key) {
        if let Some(org) = orgs.iter().find(|o| Some(o.id) == creds.organization_id) {
            saved_config
                .extra
                .insert("organization_name".into(), json!(org.name));
        }
    }
    crate::organizations::remember(&mut saved_config)
        .and_then(|()| save_tokamak_config(&saved_config))?;
    Ok(LoginOutcome::Fresh {
        config: saved_config,
        web_url,
        selected_model,
    })
}

/// The whole post-credential pipeline: migrate config, acquire credentials,
/// pick a model, persist, print next steps. `tokamak auth` and
/// `tokamak auth-token` differ only in how credentials are acquired.
fn complete_login(
    api_url: Option<&str>,
    paste_token: bool,
    token: Option<String>,
    organization: Option<&str>,
    team: Option<&str>,
) {
    // Held while credentials are read, minted and saved; released before the
    // readiness check and the optional Claude Code launch (see below).
    let credentials_lock = crate::organizations::lock().unwrap_or_else(|e| {
        log_error(&e);
        std::process::exit(1)
    });
    let deps = LoginDeps {
        acquire: &acquire_api_credentials,
        organizations: &crate::organizations::list,
    };
    let outcome = login_locked(api_url, paste_token, token, organization, team, &deps)
        .unwrap_or_else(|e| {
            log_error(&e);
            std::process::exit(1)
        });
    let (mut saved_config, web_url, selected_model) = match outcome {
        LoginOutcome::Cached(saved) => {
            log_success(
                "Reusing the saved organization credential. Use tokamak org switch to change payer.",
            );
            crate::organizations::display(&saved);
            return;
        }
        LoginOutcome::Fresh {
            config,
            web_url,
            selected_model,
        } => (config, web_url, selected_model),
    };
    crate::organizations::display(&saved_config);
    if !selected_model.is_empty()
        && hydrate_claude_model_metadata(
            &mut saved_config,
            std::slice::from_ref(&selected_model),
            Duration::from_millis(2_500),
        )
    {
        // Metadata is a cache — a failure here does not invalidate the login.
        if let Err(err) = save_tokamak_config(&saved_config) {
            log_warning(&format!("Could not cache model metadata: {err}"));
        }
    }

    log_debug(&format!(
        "Configuration saved to {}",
        config_file().display()
    ));
    // The credentials are on disk; the readiness reads below need no lock.
    drop(credentials_lock);

    let readiness = crate::readiness::check(&saved_config.api_endpoint, &saved_config.api_key);
    crate::readiness::print(&readiness, &web_url);

    // Login ends here and never launches an agent itself: a child launched
    // from `auth` under an installer (`curl | bash`) had no usable terminal to
    // pick a model and left orphaned sessions behind. Say what to run instead.
    let cli = crate::band::current().cli_name();
    println!();
    println!("Start a coding agent through Tokamak:");
    println!("  {}", style::cyan(&format!("{cli} launch claude")));
    println!("  {}", style::cyan(&format!("{cli} launch codex")));
    println!("Guides for every agent: {}", style::cyan(AGENT_GUIDES_URL));
    println!();
    log_success("Authentication complete!");
}

/// The coding-agent guides, printed at the end of a login.
const AGENT_GUIDES_URL: &str = "https://github.com/tokamakhq/tokamak/tree/main/tokamak-docs/content/docs/getting-started/coding-agents";

pub fn run_auth(
    api_url: Option<&str>,
    paste_token: bool,
    organization: Option<&str>,
    team: Option<&str>,
) {
    complete_login(api_url, paste_token, None, organization, team);
}

pub fn run_auth_token(
    api_url: Option<&str>,
    token: Option<&str>,
    stdin: bool,
    organization: Option<&str>,
    team: Option<&str>,
) {
    let mut token = token
        .map(str::trim)
        .filter(|t| !t.is_empty())
        .map(str::to_string)
        .or_else(|| {
            std::env::var("TOKAMAK_ACCESS_TOKEN")
                .ok()
                .map(|t| t.trim().to_string())
                .filter(|t| !t.is_empty())
        });
    if token.is_none() && stdin {
        token = read_token_from_stdin();
        if token.is_none() {
            log_error("--stdin was passed but no token arrived on stdin.");
            std::process::exit(1);
        }
    }
    complete_login(api_url, true, token, organization, team);
}

pub fn run_auth_status() {
    let env_key = std::env::var("TOKAMAK_API_KEY")
        .ok()
        .map(|v| v.trim().to_string())
        .filter(|v| !v.is_empty());
    let env_base = std::env::var("TOKAMAK_BASE_URL")
        .ok()
        .map(|v| v.trim().to_string())
        .filter(|v| !v.is_empty());
    if env_key.is_some() {
        if let Some(base) = env_base {
            log_info(&format!(
                "Authenticated via TOKAMAK_API_KEY / TOKAMAK_BASE_URL environment variables ({base})."
            ));
            return;
        }
    }
    if !config_exists() {
        log_warning("Not authenticated. Run `tokamak auth` to sign in.");
        std::process::exit(1);
    }
    let config = match load_tokamak_config() {
        Ok(config) => config,
        Err(err) => {
            log_warning(&err);
            std::process::exit(1);
        }
    };
    println!("  Endpoint:  {}", config.api_endpoint);
    println!(
        "  Account:   {}{}",
        if config.email.is_empty() {
            "(unknown)"
        } else {
            &config.email
        },
        config
            .user_id
            .as_deref()
            .map(|id| format!(" (user {id})"))
            .unwrap_or_default()
    );
    crate::organizations::display(&config);
    println!("  API key:   {}", mask_key(&config.api_key));
    if let Some(expires_at) = &config.key_expires_at {
        if let Some(expires) = crate::fmt::parse_iso_date(expires_at) {
            let days = ((expires - chrono::Utc::now()).num_milliseconds() as f64 / 86_400_000.0)
                .ceil() as i64;
            let suffix = if days > 0 {
                format!(" ({days} day{} left)", if days == 1 { "" } else { "s" })
            } else {
                " (expired)".to_string()
            };
            println!(
                "  Expires:   {}{suffix}",
                expires.format("%Y-%m-%dT%H:%M:%S%.3fZ")
            );
        }
    }
    if !config.default_model.is_empty() {
        println!("  Model:     {}", config.default_model);
    }
    if let Some(warning) = config::api_key_expiry_warning(&config, chrono::Utc::now()) {
        log_warning(&warning);
    }
    match api_get_raw(
        &format!("{}/v1/me/identity", config.api_endpoint),
        &config.api_key,
    ) {
        Ok(identity) => {
            if identity
                .get("email")
                .and_then(Value::as_str)
                .filter(|email| !email.is_empty())
                .is_some()
            {
                log_success("API key is valid.");
            } else {
                let detail = identity
                    .get("error")
                    .and_then(Value::as_str)
                    .map(|error| format!(" ({error})"))
                    .unwrap_or_default();
                log_warning(&format!(
                    "API key was rejected{detail} — run `tokamak auth` to sign in again."
                ));
                std::process::exit(1);
            }
        }
        Err(err) if err.starts_with("HTTP ") => {
            log_warning(&format!(
                "API key was rejected ({err}) — run `tokamak auth` to sign in again."
            ));
            std::process::exit(1);
        }
        Err(_) => {
            log_warning(&format!(
                "Could not reach {} to verify the key.",
                config.api_endpoint
            ));
        }
    }
}

pub fn run_auth_logout() {
    let _lock = crate::organizations::lock().unwrap_or_else(|e| {
        log_error(&e);
        std::process::exit(1)
    });
    if std::env::var("TOKAMAK_API_KEY")
        .map(|v| !v.trim().is_empty())
        .unwrap_or(false)
    {
        log_warning(
            "TOKAMAK_API_KEY is set in the environment — logout only clears the saved config file.",
        );
    }
    if !config_exists() {
        log_info("Not logged in — nothing to do.");
        return;
    }
    // Operate strictly on the saved file: load_tokamak_config()'s env shortcut
    // would hand us a synthetic config and writing that back would destroy the
    // real saved credentials without revoking anything.
    let config = match load_saved_tokamak_config() {
        Ok(config) => config,
        Err(_) => {
            log_info("Saved config has no usable credentials — nothing to revoke.");
            return;
        }
    };
    if config.api_key.is_empty() && config.key_id.is_none() {
        log_info("Already signed out.");
        return;
    }
    if let Some(key_id) = &config.key_id {
        if !config.api_key.is_empty() {
            match api_delete_raw(
                &format!("{}/auth/api-keys/{key_id}", config.api_endpoint),
                &config.api_key,
            ) {
                Ok(()) => log_success("Revoked the CLI API key on the server."),
                Err(_) => log_warning(
                    "Could not revoke the key on the server — it will expire on its own.",
                ),
            }
        }
    }
    let mut cleared = config;
    if let Err(e) = crate::organizations::forget_current(&mut cleared) {
        log_error(&e);
        std::process::exit(1);
    }
    cleared.api_key = String::new();
    cleared.key_id = None;
    cleared.key_expires_at = None;
    cleared.user_id = None;
    cleared.email = String::new();
    if let Err(err) = save_tokamak_config(&cleared) {
        log_error(&format!("Could not clear saved credentials: {err}"));
        std::process::exit(1);
    }
    log_success("Signed out. Run `tokamak auth` to sign in again.");
}

/// Exposed for the launch flow's inline re-auth.
pub fn reacquire_for_launch(config: &TokamakConfig) -> Result<AcquiredCredentials, String> {
    acquire_api_credentials(
        Some(&config.api_endpoint),
        AcquireOptions {
            organization_id: crate::organizations::current_id(config),
            ..Default::default()
        },
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_login_keeps_the_saved_default_model_and_never_invents_one() {
        assert_eq!(
            default_model_for_login(None),
            "",
            "a first login saves no default"
        );
        let previous = TokamakConfig {
            default_model: " anthropic/claude-sonnet-5 ".into(),
            ..Default::default()
        };
        assert_eq!(
            default_model_for_login(Some(&previous)),
            "anthropic/claude-sonnet-5",
            "a re-login keeps what was chosen before"
        );
    }

    #[test]
    fn masks_keys_like_the_ts() {
        // Fixture, not a credential (matches the shape the server mints).
        assert_eq!(mask_key("sk_live_abcdefghijklmnop"), "sk_live_...mnop"); // gitleaks:allow
        assert_eq!(mask_key("short"), "***");
    }
}

/// Re-login over an existing saved config: what carries over, what migrates,
/// and what a deprecated host or a broken file does to the flow.
#[cfg(test)]
mod relogin_tests {
    use super::*;
    use crate::config::tests::isolated_home;
    use std::cell::Cell;

    fn write_saved(config: &Value) {
        crate::config::ensure_config_dir().unwrap();
        std::fs::write(config_file(), serde_json::to_vec_pretty(config).unwrap()).unwrap();
    }

    fn fresh_creds(api_url: &str, organization_id: i64) -> AcquiredCredentials {
        AcquiredCredentials {
            organization_id: Some(organization_id),
            api_url: api_url.into(),
            web_url: "https://web.example.invalid".into(),
            api_key: "fresh-fixture".into(),
            key_id: Some("key-fresh".into()),
            key_expires_at: None,
            user_id: Some("7".into()),
            email: "fixture@example.invalid".into(),
        }
    }

    fn no_organizations(
        _: &str,
        _: &str,
    ) -> Result<Vec<crate::organizations::Organization>, String> {
        Ok(Vec::new())
    }

    fn login(acquire: &AcquireFn) -> Result<LoginOutcome, String> {
        login_locked(
            None,
            false,
            None,
            None,
            None,
            &LoginDeps {
                acquire,
                organizations: &no_organizations,
            },
        )
    }

    fn never_acquire(_: Option<&str>, _: AcquireOptions) -> Result<AcquiredCredentials, String> {
        panic!("this login must not mint a key");
    }

    fn profiles_of(config: &TokamakConfig) -> Vec<Value> {
        config.extra["organization_profiles"]
            .as_array()
            .cloned()
            .unwrap_or_default()
    }

    #[test]
    fn fresh_reauth_keeps_the_saved_claude_preferences() {
        let _home = isolated_home();
        write_saved(&json!({
            "config_version": 5,
            "api_endpoint": "https://api.example.invalid",
            "api_key": "old-fixture",
            "default_model": "fixture/model",
            "claude_timeout_ms": 1234,
            "claude_disable_nonessential_traffic": true,
            "claude_disable_experimental_betas": true,
            "auto_compact_pct": 55,
            "email": "fixture@example.invalid",
            "logging_enabled": true,
            "created_at": "2026-01-01T00:00:00.000Z"
        }));
        let acquire = |base: Option<&str>, _: AcquireOptions| {
            assert_eq!(base, Some("https://api.example.invalid"));
            Ok(fresh_creds("https://api.example.invalid", 2))
        };
        assert!(matches!(login(&acquire), Ok(LoginOutcome::Fresh { .. })));
        let saved = load_saved_tokamak_config().unwrap();
        assert_eq!(saved.api_key, "fresh-fixture");
        assert_eq!(saved.claude_disable_nonessential_traffic, Some(true));
        assert_eq!(saved.claude_disable_experimental_betas, Some(true));
        assert_eq!(saved.claude_timeout_ms, Some(1234));
        assert_eq!(saved.auto_compact_pct, Some(55));
        assert_eq!(saved.default_model, "fixture/model");
        // And the value survives a plain reload.
        assert_eq!(
            load_tokamak_config()
                .unwrap()
                .claude_disable_nonessential_traffic,
            Some(true)
        );
    }

    #[test]
    fn first_login_seeds_the_defaults() {
        let _home = isolated_home();
        let acquire =
            |_: Option<&str>, _: AcquireOptions| Ok(fresh_creds("https://api.example.invalid", 2));
        assert!(matches!(login(&acquire), Ok(LoginOutcome::Fresh { .. })));
        let saved = load_saved_tokamak_config().unwrap();
        assert_eq!(saved.claude_disable_nonessential_traffic, Some(false));
        assert_eq!(saved.claude_disable_experimental_betas, Some(false));
        assert_eq!(saved.claude_timeout_ms, Some(3_000_000));
        assert_eq!(saved.auto_compact_pct, Some(80));
    }

    /// A migration whose save failed leaves `previous` without the fills;
    /// the seed then supplies them, and set fields still win.
    #[test]
    fn carry_over_falls_back_to_the_seed_only_for_missing_fields() {
        let seed = || {
            build_full_config(SaveFullConfigParams {
                api_endpoint: "https://api.example.invalid".into(),
                api_key: "fresh-fixture".into(),
                key_id: None,
                key_expires_at: None,
                user_id: None,
                model: String::new(),
                email: String::new(),
            })
        };
        let mut target = seed();
        carry_claude_preferences(&mut target, &TokamakConfig::default());
        assert_eq!(target.claude_disable_nonessential_traffic, Some(false));
        assert_eq!(target.claude_timeout_ms, Some(3_000_000));
        assert_eq!(target.auto_compact_pct, Some(80));
        let mut target = seed();
        carry_claude_preferences(
            &mut target,
            &TokamakConfig {
                claude_disable_nonessential_traffic: Some(true),
                ..Default::default()
            },
        );
        assert_eq!(target.claude_disable_nonessential_traffic, Some(true));
        assert_eq!(target.claude_disable_experimental_betas, Some(false));
    }

    #[test]
    fn cached_organization_reauth_migrates_the_file_and_files_the_profile() {
        let server = crate::testutil::serve(|request| match request.path.as_str() {
            "/v1/me/identity" => crate::testutil::json(200, json!({"id":"7","organization_id":2})),
            "/v1/me/organizations" => {
                crate::testutil::json(200, json!({"data":[{"id":2,"name":"Two"}]}))
            }
            _ => crate::testutil::json(404, json!({})),
        });
        // An older-version file, and a current one that opted in.
        for (version, opt_in) in [(json!(3), None), (json!(5), Some(true))] {
            let _home = isolated_home();
            let mut file = json!({
                "config_version": version,
                "api_endpoint": server.url,
                "api_key": "cached-fixture",
                "user_id": "7",
                "default_model": "fixture/model",
                "email": "fixture@example.invalid",
                "logging_enabled": true,
                "created_at": "2026-01-01T00:00:00.000Z",
                "organization_id": 2,
                "organization_name": "Two"
            });
            if let Some(opt_in) = opt_in {
                file[crate::commands::config_cmd::SETTABLE_KEYS[0]] = json!(opt_in);
            }
            write_saved(&file);
            assert!(matches!(login(&never_acquire), Ok(LoginOutcome::Cached(_))));
            let saved = load_saved_tokamak_config().unwrap();
            assert_eq!(saved.config_version, Some(5));
            assert_eq!(saved.api_key, "cached-fixture");
            assert_eq!(
                saved.claude_disable_nonessential_traffic,
                Some(opt_in.unwrap_or(false))
            );
            assert_eq!(saved.claude_timeout_ms, Some(3_000_000));
            assert_eq!(saved.claude_disable_experimental_betas, Some(false));
            assert_eq!(saved.auto_compact_pct, Some(80));
            // `remember` ran on the migrated copy and filed this credential.
            let profiles = profiles_of(&saved);
            assert_eq!(profiles.len(), 1, "{profiles:?}");
            assert_eq!(profiles[0]["endpoint"], json!(server.url));
            assert_eq!(profiles[0]["api_key"], "cached-fixture");
            assert_eq!(profiles[0]["organization_id"], 2);
        }
    }

    #[test]
    fn deprecated_host_reauth_mints_a_fresh_key_and_files_no_stray_profile() {
        for picked in [2, 9] {
            let _home = isolated_home();
            write_saved(&json!({
                "config_version": 5,
                "api_endpoint": "https://dev.example.com",
                "api_key": "old-fixture",
                "user_id": "7",
                "default_model": "fixture/model",
                "claude_disable_nonessential_traffic": true,
                "email": "fixture@example.invalid",
                "logging_enabled": true,
                "created_at": "2026-01-01T00:00:00.000Z",
                "organization_id": 2,
                "organization_name": "Two"
            }));
            let minted = Cell::new(false);
            let acquire = |base: Option<&str>, _: AcquireOptions| {
                assert_eq!(base, Some("https://api-dev.example.com"));
                minted.set(true);
                Ok(fresh_creds("https://api-dev.example.com", picked))
            };
            assert!(matches!(login(&acquire), Ok(LoginOutcome::Fresh { .. })));
            assert!(minted.get(), "the old host's key must not be reused");
            let saved = load_saved_tokamak_config().unwrap();
            assert_eq!(saved.api_endpoint, "https://api-dev.example.com");
            assert_eq!(saved.api_key, "fresh-fixture");
            assert_eq!(saved.claude_disable_nonessential_traffic, Some(true));
            for profile in profiles_of(&saved) {
                assert!(
                    !(profile["api_key"] == "old-fixture"
                        && profile["endpoint"] == "https://api-dev.example.com"),
                    "old key filed under the new host: {profile}"
                );
            }
        }
    }

    #[test]
    fn invalid_profiles_fail_before_the_migration_and_the_browser_login() {
        let _home = isolated_home();
        write_saved(&json!({
            "config_version": 3,
            "api_endpoint": "https://dev.example.com",
            "api_key": "old-fixture",
            "user_id": "7",
            "default_model": "fixture/model",
            "email": "fixture@example.invalid",
            "logging_enabled": true,
            "created_at": "2026-01-01T00:00:00.000Z",
            "organization_id": 2,
            "organization_profiles": "not-a-list"
        }));
        let before = std::fs::read(config_file()).unwrap();
        let error = match login(&never_acquire) {
            Err(error) => error,
            Ok(_) => panic!("an invalid profile list must stop the login"),
        };
        assert!(
            error.contains("Saved organization profiles are invalid"),
            "{error}"
        );
        assert_eq!(std::fs::read(config_file()).unwrap(), before);
    }
}
