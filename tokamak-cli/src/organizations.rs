//! Organization credentials live in the existing private config, partitioned
//! by API endpoint, account and payer. Switching never changes browser state.
use crate::config::{self, TokamakConfig};
use crate::http::api_get_raw;
use crate::ui::select::{opt, prompt_select, SelectConfig};
use rand::RngCore;
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

#[derive(Clone, Debug, Deserialize)]
pub struct Organization {
    pub id: i64,
    pub name: String,
    #[serde(default)]
    pub slug: String,
}

#[derive(Clone, Serialize, Deserialize)]
struct Profile {
    endpoint: String,
    user_id: String,
    organization_id: i64,
    organization_name: String,
    api_key: String,
    key_id: Option<String>,
    expires_at: Option<String>,
    email: String,
}

/// OS lock is released even after a crash. Hold through approval and saving so
/// two terminals cannot race to rotate the same installation credential.
pub fn lock() -> Result<std::fs::File, String> {
    config::ensure_config_dir()?;
    let file = std::fs::OpenOptions::new()
        .create(true)
        .truncate(false)
        .read(true)
        .write(true)
        .open(config::config_dir().join("credentials.lock"))
        .map_err(|e| e.to_string())?;
    fs2::FileExt::try_lock_exclusive(&file).map_err(|_| {
        "Another terminal is updating credentials. Finish that operation and retry.".to_string()
    })?;
    Ok(file)
}

pub fn installation_id() -> Result<String, String> {
    config::ensure_config_dir()?;
    let path = config::config_dir().join("installation-id");
    match std::fs::read_to_string(&path) {
        Ok(id) if id.trim().len() == 36 => return Ok(id.trim().to_string()),
        Ok(_) => {
            return Err(
                "Invalid installation-id file; restore it or remove it to register a new device."
                    .into(),
            )
        }
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
        Err(e) => return Err(e.to_string()),
    }
    let mut bytes = [0u8; 16];
    rand::thread_rng().fill_bytes(&mut bytes);
    bytes[6] = (bytes[6] & 0x0f) | 0x40;
    bytes[8] = (bytes[8] & 0x3f) | 0x80;
    let hex: String = bytes.iter().map(|b| format!("{b:02x}")).collect();
    let id = format!(
        "{}-{}-{}-{}-{}",
        &hex[..8],
        &hex[8..12],
        &hex[12..16],
        &hex[16..20],
        &hex[20..]
    );
    // The caller holds the credential lock; this contains no secret.
    std::fs::write(path, &id).map_err(|e| e.to_string())?;
    Ok(id)
}

pub fn current_id(config: &TokamakConfig) -> Option<i64> {
    config
        .extra
        .get("organization_id")
        .and_then(Value::as_i64)
        .filter(|id| *id > 0)
}

pub fn list(endpoint: &str, key: &str) -> Result<Vec<Organization>, String> {
    let response = api_get_raw(
        &format!("{}/v1/me/organizations", endpoint.trim_end_matches('/')),
        key,
    )?;
    serde_json::from_value(
        response
            .get("data")
            .cloned()
            .ok_or("Missing organization list")?,
    )
    .map_err(|e| format!("Invalid organization list: {e}"))
}

pub fn select(
    orgs: &[Organization],
    target: Option<&str>,
    interactive: bool,
) -> Result<i64, String> {
    if let Some(target) = target {
        let matches: Vec<_> = orgs
            .iter()
            .filter(|o| o.id.to_string() == target || o.name == target || o.slug == target)
            .collect();
        return match matches.as_slice() {
            [org] => Ok(org.id),
            [] => Err(format!("No membership matches organization {target}.")),
            _ => Err("Organization name is ambiguous; use its numeric ID.".into()),
        };
    }
    match orgs {
        [] => Ok(0),
        [org] => Ok(org.id),
        _ if !interactive => Err("More than one organization: pass --org <name-or-id>.".into()),
        _ => prompt_select(SelectConfig::new(
            "Select the organization that will pay for requests",
            orgs.iter()
                .map(|o| opt(format!("{} ({})", o.name, o.id), o.id.to_string()))
                .collect(),
        ))
        .map_err(|e| e.to_string())?
        .parse()
        .map_err(|_| "Invalid organization selection".into()),
    }
}

fn profiles(config: &TokamakConfig) -> Result<Vec<Profile>, String> {
    match config.extra.get("organization_profiles") {
        None => Ok(Vec::new()),
        Some(value) => serde_json::from_value(value.clone()).map_err(|_| {
            "Saved organization profiles are invalid; refusing to overwrite them.".into()
        }),
    }
}

pub fn remember(config: &mut TokamakConfig) -> Result<(), String> {
    let mut entries = profiles(config)?;
    if let (Some(org), Some(user)) = (current_id(config), &config.user_id) {
        if !config.api_key.is_empty() {
            entries.retain(|p| {
                !(p.endpoint == config.api_endpoint
                    && p.user_id == *user
                    && p.organization_id == org)
            });
            entries.push(Profile {
                endpoint: config.api_endpoint.clone(),
                user_id: user.clone(),
                organization_id: org,
                organization_name: config
                    .extra
                    .get("organization_name")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .into(),
                api_key: config.api_key.clone(),
                key_id: config.key_id.clone(),
                expires_at: config.key_expires_at.clone(),
                email: config.email.clone(),
            });
        }
    }
    config
        .extra
        .insert("organization_profiles".into(), json!(entries));
    Ok(())
}

pub fn forget_current(config: &mut TokamakConfig) -> Result<(), String> {
    let mut entries = profiles(config)?;
    entries.retain(|p| {
        !(p.endpoint == config.api_endpoint
            && Some(&p.user_id) == config.user_id.as_ref()
            && Some(p.organization_id) == current_id(config))
    });
    config
        .extra
        .insert("organization_profiles".into(), json!(entries));
    config.extra.remove("organization_id");
    config.extra.remove("organization_name");
    Ok(())
}

pub fn activate_cached(config: &mut TokamakConfig, org: i64) -> Result<bool, String> {
    remember(config)?;
    let Some(profile) = profiles(config)?.into_iter().find(|p| {
        p.endpoint == config.api_endpoint
            && Some(&p.user_id) == config.user_id.as_ref()
            && p.organization_id == org
    }) else {
        return Ok(false);
    };
    if profile
        .expires_at
        .as_deref()
        .and_then(crate::fmt::parse_iso_date)
        .is_some_and(|t| t <= chrono::Utc::now())
    {
        return Ok(false);
    }
    // Resolve the key's identity on the server before touching the active file.
    // A revoked key or removed membership fails here, preserving the old payer.
    let identity = api_get_raw(
        &format!("{}/v1/me/identity", profile.endpoint),
        &profile.api_key,
    )?;
    if identity
        .get("id")
        .map(|v| {
            v.as_str()
                .map(str::to_string)
                .unwrap_or_else(|| v.to_string())
        })
        .as_deref()
        != Some(profile.user_id.as_str())
    {
        return Err("Saved credential belongs to a different account; sign in again.".into());
    }
    if identity.get("organization_id").and_then(Value::as_i64) != Some(org) {
        return Err("Saved credential has a different server-side payer; sign in again.".into());
    }
    let memberships = list(&profile.endpoint, &profile.api_key)?;
    if !memberships.iter().any(|o| o.id == org) {
        return Err("You no longer belong to that organization.".into());
    }
    config.api_key = profile.api_key;
    config.key_id = profile.key_id;
    config.key_expires_at = profile.expires_at;
    config.email = profile.email;
    config.extra.insert("organization_id".into(), json!(org));
    config
        .extra
        .insert("organization_name".into(), json!(profile.organization_name));
    Ok(true)
}

pub fn display(config: &TokamakConfig) {
    println!("  {}", describe(config));
}

/// The organization line in plain words. "Payer" and "legacy credential" are
/// our terms, not the user's: say which organization is billed, or what to do
/// when this login never recorded one.
fn describe(config: &TokamakConfig) -> String {
    if let Some(id) = current_id(config) {
        let name = config
            .extra
            .get("organization_name")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|name| !name.is_empty());
        return match name {
            Some(name) => format!("Organization: {name} (billed for your requests)"),
            None => format!("Organization: #{id} (billed for your requests)"),
        };
    }
    if std::env::var("TOKAMAK_API_KEY").is_ok_and(|key| !key.trim().is_empty()) {
        return "Organization: whichever one TOKAMAK_API_KEY belongs to".to_string();
    }
    format!(
        "Organization: not recorded for this login. Run `{} auth` to choose which one is billed.",
        crate::band::current().cli_name()
    )
}

pub fn run(action: &str, target: Option<&str>) -> Result<(), String> {
    if std::env::var("TOKAMAK_API_KEY").is_ok_and(|v| !v.is_empty())
        || std::env::var("TOKAMAK_BASE_URL").is_ok_and(|v| !v.is_empty())
    {
        return Err(
            "Unset TOKAMAK_API_KEY and TOKAMAK_BASE_URL before managing saved organizations."
                .into(),
        );
    }
    let _lock = lock()?;
    let mut config = config::load_saved_tokamak_config()?;
    if action == "current" {
        display(&config);
        return Ok(());
    }
    let orgs = list(&config.api_endpoint, &config.api_key)?;
    if action == "list" {
        for o in orgs {
            println!(
                "{} {} ({})",
                if Some(o.id) == current_id(&config) {
                    "*"
                } else {
                    " "
                },
                o.name,
                o.id
            );
        }
        return Ok(());
    }
    use std::io::IsTerminal;
    let id = select(&orgs, target, std::io::stdin().is_terminal())?;
    if id == 0 {
        return Err("No organization is available; run tokamak auth.".into());
    }
    if !activate_cached(&mut config, id)? {
        let creds = crate::commands::auth::acquire_api_credentials(
            Some(&config.api_endpoint),
            crate::commands::auth::AcquireOptions {
                organization_id: Some(id),
                ..Default::default()
            },
        )?;
        if creds.user_id != config.user_id {
            return Err("Sign in with the current account to switch organizations.".into());
        }
        crate::launch::apply_credentials(&mut config, &creds);
    }
    if current_id(&config) != Some(id) {
        return Err("Server issued a credential for a different organization.".into());
    }
    config.extra.insert(
        "organization_name".into(),
        json!(orgs
            .iter()
            .find(|o| o.id == id)
            .map(|o| o.name.as_str())
            .unwrap_or("")),
    );
    remember(&mut config)?;
    config::save_tokamak_config(&config)?;
    display(&config);
    println!("New launches use this organization. Already running clients keep their original credentials.");
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_organization_line_says_who_is_billed_in_plain_words() {
        let _lock = crate::config::tests::ENV_LOCK
            .lock()
            .unwrap_or_else(|e| e.into_inner());
        let saved_key = std::env::var_os("TOKAMAK_API_KEY");
        std::env::remove_var("TOKAMAK_API_KEY");

        let mut config = TokamakConfig::default();
        config
            .extra
            .insert("organization_id".into(), serde_json::json!(1));
        config
            .extra
            .insert("organization_name".into(), serde_json::json!("Acme"));
        assert_eq!(
            describe(&config),
            "Organization: Acme (billed for your requests)"
        );
        config.extra.remove("organization_name");
        assert_eq!(
            describe(&config),
            "Organization: #1 (billed for your requests)"
        );

        let unrecorded = TokamakConfig::default();
        let line = describe(&unrecorded);
        assert!(
            line.contains("not recorded") && line.contains(" auth`"),
            "{line}"
        );
        assert!(
            !line.contains("legacy") && !line.contains("payer"),
            "{line}"
        );

        std::env::set_var("TOKAMAK_API_KEY", "sk_live_x");
        assert!(describe(&unrecorded).contains("TOKAMAK_API_KEY"));
        match saved_key {
            Some(key) => std::env::set_var("TOKAMAK_API_KEY", key),
            None => std::env::remove_var("TOKAMAK_API_KEY"),
        }
    }
    #[test]
    fn selection_requires_explicit_payer_and_rejects_ambiguous_names() {
        let orgs = vec![
            Organization {
                id: 1,
                name: "Team".into(),
                slug: "one".into(),
            },
            Organization {
                id: 2,
                name: "Team".into(),
                slug: "two".into(),
            },
        ];
        assert!(select(&orgs, None, false).is_err());
        assert!(select(&orgs, Some("Team"), false).is_err());
        assert_eq!(select(&orgs, Some("two"), false).unwrap(), 2);
        assert!(select(&orgs, Some("3"), false).is_err());
    }
    #[test]
    fn profiles_partition_accounts_endpoints_and_orgs_without_recursion() {
        let mut cfg = TokamakConfig {
            api_endpoint: "https://stag.example".into(),
            user_id: Some("1".into()),
            api_key: "fixture".into(),
            ..Default::default()
        };
        cfg.extra.insert("organization_id".into(), json!(7));
        remember(&mut cfg).unwrap();
        cfg.user_id = Some("2".into());
        remember(&mut cfg).unwrap();
        cfg.api_endpoint = "https://prod.example".into();
        remember(&mut cfg).unwrap();
        assert_eq!(profiles(&cfg).unwrap().len(), 3);
        forget_current(&mut cfg).unwrap();
        assert_eq!(profiles(&cfg).unwrap().len(), 2);
    }
}
