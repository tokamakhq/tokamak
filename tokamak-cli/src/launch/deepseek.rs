use super::external::PreparedLaunch;
use crate::config::TokamakConfig;
use serde_json::{json, Value};
use std::path::{Path, PathBuf};

/// The profile `tokamak launch` boots (`dsh web`).
const PROFILE: &str = "web";

/// Harness's home: `DSH_HOME`, else `~/.dsh`.
pub fn dsh_home() -> PathBuf {
    std::env::var_os("DSH_HOME")
        .filter(|s| !s.is_empty())
        .map(PathBuf::from)
        .unwrap_or_else(|| crate::platform::home_dir().join(".dsh"))
}

pub fn validate_args(args: &[String]) -> Result<(), String> {
    if args
        .iter()
        .any(|arg| arg == "--patch" || arg.starts_with("--patch="))
    {
        return Err(
            "Tokamak manages DeepSeek Harness --patch; remove the conflicting client option".into(),
        );
    }
    Ok(())
}

/// The port `dsh web` listens on: the client's own `--port`, else upstream's
/// default.
pub fn web_port(args: &[String]) -> u16 {
    let mut iter = args.iter();
    let mut port = None;
    while let Some(arg) = iter.next() {
        let value = match arg.strip_prefix("--port=") {
            Some(value) => Some(value.to_string()),
            None if arg == "--port" => iter.next().cloned(),
            None => None,
        };
        if let Some(parsed) = value.and_then(|v| v.parse::<u16>().ok()) {
            port = Some(parsed);
        }
    }
    port.unwrap_or(3080)
}

/// Whether this terminal is an SSH session, where the Web UI's 127.0.0.1
/// address is on the remote machine and no browser opens.
pub fn is_ssh_session(env: &dyn Fn(&str) -> Option<String>) -> bool {
    ["SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY"]
        .iter()
        .any(|name| env(name).is_some_and(|value| !value.is_empty()))
}

/// What to print before `dsh web` starts. Harness has no terminal UI: it
/// serves a Web UI and keeps running, so without this the launch looks like
/// it hangs after the `dsh web: <url>` line, especially over SSH.
pub fn web_notice(args: &[String], ssh: bool) -> Vec<String> {
    let port = web_port(args);
    let mut lines = vec![format!(
        "DeepSeek Harness runs in your browser, not in this terminal: open the `dsh web:` URL it prints (port {port}). It keeps running until you press Ctrl+C here."
    )];
    if ssh {
        lines.push(format!(
            "This is an SSH session, so that URL is on the remote machine and no browser opens. Forward the port from your computer first: ssh -L {port}:127.0.0.1:{port} <this host> (editors with port forwarding can forward {port} instead)."
        ));
    }
    lines
}

/// One Harness entry's config as the member's own layers leave it, below the
/// launch overlay: the home patch over the `web` profile patch.
///
/// Harness 0.1.7 replaced `settings.yaml` with these id-keyed patch lists and
/// stopped reading the document a `settings` entry points at, and a later
/// patch replaces an entry's config wholesale. So the overlay restates what it
/// keeps; a patch that only set the Tokamak fields would drop the member's
/// other providers for the run. The bundle layer below the member's sets no
/// `llm-pi-ai` config and only `provider` / `model` for `agent-default-model`,
/// both of which the overlay sets itself, so nothing built in is lost.
fn user_config(home: &Path, id: &str) -> Result<Value, String> {
    let mut config = None;
    for path in [
        home.join("profiles").join(PROFILE).join("cordis.patch.yml"),
        home.join("cordis.patch.yml"),
    ] {
        let raw = match std::fs::read_to_string(&path) {
            Ok(raw) => raw,
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => continue,
            Err(e) => return Err(e.to_string()),
        };
        let invalid = || format!("Invalid Harness patch: {}", path.display());
        let patches: serde_yaml::Value = serde_yaml::from_str(&raw).map_err(|_| invalid())?;
        let patches = match patches {
            serde_yaml::Value::Null => continue,
            serde_yaml::Value::Sequence(patches) => patches,
            _ => return Err(invalid()),
        };
        for patch in &patches {
            if patch.get("id").and_then(serde_yaml::Value::as_str) != Some(id)
                || patch.get("insert").is_some()
            {
                continue;
            }
            let Some(value) = patch.get("config") else {
                continue;
            };
            // A `!!js` expression has no JSON form to merge into.
            if has_tag(value) || names_expression(&raw, id) {
                return Err(format!(
                    "Harness {id} config in {} uses a !!js expression; Tokamak cannot merge it",
                    path.display()
                ));
            }
            config = Some(serde_json::to_value(value).map_err(|_| invalid())?);
        }
    }
    Ok(match config {
        None | Some(Value::Null) => json!({}),
        Some(config) => config,
    })
}

fn has_tag(value: &serde_yaml::Value) -> bool {
    match value {
        serde_yaml::Value::Tagged(_) => true,
        serde_yaml::Value::Sequence(items) => items.iter().any(has_tag),
        serde_yaml::Value::Mapping(map) => map.iter().any(|(k, v)| has_tag(k) || has_tag(v)),
        _ => false,
    }
}

/// serde_yaml drops `!!` tags and keeps the expression's source as a plain
/// string, so look for one in the raw text of the top-level item whose own
/// `id:` is the entry. Items start at the indentation of the document's first
/// `-`; an item's own keys sit at its key column, the column of the text after
/// its `- ` (or of its first key line when the dash stands alone), so an `id:`
/// nested deeper, another entry that merely mentions this one, or a comment
/// does not count. A flow-style document has no block items and is read as one.
fn names_expression(raw: &str, id: &str) -> bool {
    let is_expression = |text: &str| text.contains("!!js") || text.contains("tag:yaml.org,2002:js");
    let indent_of = |line: &str| line.len() - line.trim_start().len();
    let is_item = |line: &str| {
        let t = line.trim_start();
        t == "-" || t.starts_with("- ")
    };
    let Some(indent) = raw.lines().find(|l| is_item(l)).map(indent_of) else {
        return raw.contains(id) && is_expression(raw);
    };
    let own_id = |key: &str| {
        let value = key.strip_prefix("id:")?;
        let value = value.split(" #").next().unwrap_or("").trim();
        Some(value.trim_matches(|c| c == '\'' || c == '"').to_string())
    };
    struct Item {
        key_col: Option<usize>,
        named: bool,
        text: String,
    }
    let mut items: Vec<Item> = Vec::new();
    for line in raw.lines() {
        let starts_item = indent_of(line) == indent && is_item(line);
        if starts_item {
            let after_dash = line.trim_start()[1..].trim_start();
            let key_col = (!after_dash.is_empty()).then(|| line.len() - after_dash.len());
            items.push(Item {
                key_col,
                named: false,
                text: String::new(),
            });
        }
        let Some(item) = items.last_mut() else {
            continue;
        };
        let key = if starts_item {
            item.key_col.map(|col| &line[col..])
        } else if line.trim().is_empty() || line.trim_start().starts_with('#') {
            None
        } else {
            let col = *item.key_col.get_or_insert(indent_of(line));
            (indent_of(line) == col).then(|| line.trim_start())
        };
        if key.and_then(own_id).as_deref() == Some(id) {
            item.named = true;
        }
        item.text.push_str(line);
        item.text.push('\n');
    }
    items
        .iter()
        .any(|item| item.named && is_expression(&item.text))
}

pub fn prepare(
    config: &TokamakConfig,
    model: &str,
    args: &[String],
    home: &Path,
) -> Result<PreparedLaunch, String> {
    validate_args(args)?;
    if model.trim().is_empty() {
        return Err("Select a model with --model <catalog-id>".into());
    }
    // Harness imports a leftover `settings.yaml` into the profile on its next
    // start, renaming the file first, and refuses writes to the entries this
    // overlay pins, so a launch would leave those two sections only in
    // `settings.yaml.imported`. Let Harness import it on a plain run first.
    let legacy = home.join("settings.yaml");
    if legacy.exists() {
        return Err(format!(
            "Harness has not imported {} yet; run `dsh web` once without `tokamak launch` so it moves your settings into its profile, then launch again",
            legacy.display()
        ));
    }
    let mut default_model = user_config(home, "agent-default-model")?;
    let mut llm = user_config(home, "llm-pi-ai")?;
    for (section, value) in [("agent-default-model", &default_model), ("llm-pi-ai", &llm)] {
        if !value.is_object() {
            return Err(format!("Harness {section} must be a mapping"));
        }
    }
    if llm.get("providers").is_some_and(|v| !v.is_object()) {
        return Err("Harness providers must be a mapping".into());
    }
    default_model["provider"] = json!("tokamak");
    default_model["model"] = json!(model);
    let mut provider = llm
        .pointer("/providers/tokamak")
        .cloned()
        .unwrap_or_else(|| json!({}));
    if !provider.is_object() {
        return Err("Harness tokamak provider must be a mapping".into());
    }
    if provider.get("modelOverrides").is_some() {
        return Err("Harness modelOverrides is not supported for the custom tokamak provider; configure models instead".into());
    }
    let mut models = match provider.get("models") {
        None => Vec::new(),
        Some(Value::Array(models)) => models.clone(),
        Some(_) => return Err("Harness tokamak models must be a list".into()),
    };
    let selected = models
        .iter()
        .position(|entry| entry.get("id").and_then(Value::as_str) == Some(model));
    let mut entry = selected
        .map(|index| models[index].clone())
        .unwrap_or_else(|| json!({"id": model, "name": model}));
    if let Some(context) = config
        .model_metadata_for(model)
        .and_then(|m| m.context_length)
        .filter(|v| *v > 0)
    {
        entry["contextWindow"] = json!(context);
    }
    if let Some(index) = selected {
        models[index] = entry;
    } else {
        models.push(entry);
    }
    // Keep configured reasoning, compatibility, retry and model capabilities;
    // only routing/authentication and the selected catalog metadata are managed.
    provider["displayName"] = json!("Tokamak");
    provider["apiKeyEnv"] = json!("TOKAMAK_API_KEY");
    provider["api"] = json!("openai-completions");
    provider["baseURL"] = json!(format!(
        "{}/v1",
        super::agents::normalize_api_endpoint(&config.api_endpoint)
    ));
    provider["models"] = json!(models);
    super::config_files::set_client_header(&mut provider, "headers", "deepseek-harness")?;
    llm["providers"]["tokamak"] = provider;
    let temp = tempfile::Builder::new()
        .prefix("tokamak-harness-")
        .tempdir()
        .map_err(|e| e.to_string())?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(temp.path(), std::fs::Permissions::from_mode(0o700))
            .map_err(|e| e.to_string())?;
    }
    // Launch-time overlay entries, applied after every home and profile
    // layer; Harness refuses Settings edits to an entry an overlay pins, so
    // the per-launch header never reaches the member's own profile.
    let patch_file = temp.path().join("patch.yaml");
    let patch = json!([
        {"id": "agent-default-model", "config": default_model},
        {"id": "llm-pi-ai", "config": llm},
    ]);
    std::fs::write(
        &patch_file,
        serde_yaml::to_string(&patch).map_err(|e| e.to_string())?,
    )
    .map_err(|e| e.to_string())?;
    let mut plan = PreparedLaunch::new(&[]);
    plan.args = vec![
        PROFILE.into(),
        "--patch".into(),
        patch_file.to_string_lossy().into_owned(),
    ];
    plan.args.extend_from_slice(args);
    plan.set("TOKAMAK_API_KEY", config.api_key.clone());
    plan.temporary.push(temp);
    Ok(plan)
}

#[cfg(test)]
pub(crate) mod tests {
    use super::*;
    #[test]
    fn the_web_notice_names_the_port_and_explains_ssh_forwarding() {
        let args = |list: &[&str]| list.iter().map(|s| s.to_string()).collect::<Vec<_>>();
        assert_eq!(web_port(&args(&[])), 3080);
        assert_eq!(web_port(&args(&["--port", "3081"])), 3081);
        assert_eq!(web_port(&args(&["--port=4000", "--no-open"])), 4000);
        assert_eq!(web_port(&args(&["--port", "nope"])), 3080);

        let local = web_notice(&args(&[]), false);
        assert_eq!(local.len(), 1);
        assert!(local[0].contains("port 3080") && local[0].contains("Ctrl+C"));
        let remote = web_notice(&args(&["--port", "3081"]), true);
        assert_eq!(remote.len(), 2);
        assert!(remote[1].contains("ssh -L 3081:127.0.0.1:3081"));

        let env = |pairs: &'static [(&'static str, &'static str)]| {
            move |name: &str| {
                pairs
                    .iter()
                    .find(|(k, _)| *k == name)
                    .map(|(_, v)| v.to_string())
            }
        };
        assert!(is_ssh_session(&env(&[(
            "SSH_CONNECTION",
            "10.0.0.2 5 10.0.0.1 22"
        )])));
        assert!(is_ssh_session(&env(&[("SSH_TTY", "/dev/pts/0")])));
        assert!(!is_ssh_session(&env(&[("SSH_TTY", "")])));
        assert!(!is_ssh_session(&env(&[])));
    }

    /// The config the launch overlay gives one Harness entry.
    pub(crate) fn overlay_config(plan: &PreparedLaunch, id: &str) -> Value {
        let patch: Value =
            serde_yaml::from_str(&std::fs::read_to_string(&plan.args[2]).unwrap()).unwrap();
        let entries = patch.as_array().unwrap();
        assert_eq!(entries.len(), 2);
        entries
            .iter()
            .find(|entry| entry["id"] == id)
            .map(|entry| entry["config"].clone())
            .unwrap()
    }

    #[test]
    fn overlay_restates_the_members_layers_and_never_serializes_tokamak_secret() {
        let home = tempfile::tempdir().unwrap();
        let profile = home.path().join("profiles/web");
        std::fs::create_dir_all(&profile).unwrap();
        let profile_patch = profile.join("cordis.patch.yml");
        // The profile's own entries, an older llm-pi-ai config the home patch
        // replaces, and a `!!js` expression on an entry the launch leaves alone.
        let original = "- id: llm-pi-ai\n  config: {providers: {stale: {api: openai-completions}}}\n- id: agent-default-model\n  config: {provider: custom, model: x, reasoning: high}\n- id: session-persistence-jsonl\n  config: {root: !!js dshHomePath('sessions')}\n";
        std::fs::write(&profile_patch, original).unwrap();
        let home_patch =
            "- id: llm-pi-ai\n  config:\n    providers:\n      custom: {api: anthropic-messages}\n";
        std::fs::write(home.path().join("cordis.patch.yml"), home_patch).unwrap();
        let config = TokamakConfig {
            api_key: "fixture-secret".into(),
            api_endpoint: "https://api.example.test".into(),
            ..Default::default()
        };
        let plan = prepare(
            &config,
            "model",
            &["--port".into(), "3081".into()],
            home.path(),
        )
        .unwrap();
        assert_eq!(&plan.args[..2], ["web", "--patch"]);
        assert_eq!(&plan.args[3..], ["--port", "3081"]);
        let default_model = overlay_config(&plan, "agent-default-model");
        assert_eq!(
            default_model,
            json!({"provider": "tokamak", "model": "model", "reasoning": "high"})
        );
        let llm = overlay_config(&plan, "llm-pi-ai");
        assert_eq!(llm["providers"]["custom"]["api"], "anthropic-messages");
        assert!(llm["providers"].get("stale").is_none());
        assert_eq!(
            llm["providers"]["tokamak"]["headers"]["X-Tokamak-Launch-Id"],
            super::super::telemetry::launch_id()
        );
        assert!(!std::fs::read_to_string(&plan.args[2])
            .unwrap()
            .contains("fixture-secret"));
        assert_eq!(std::fs::read_to_string(&profile_patch).unwrap(), original);
        assert!(prepare(&config, "m", &["--patch=other".into()], home.path()).is_err());
        let temp_path = plan.temporary[0].path().to_owned();
        drop(plan);
        assert!(!temp_path.exists());

        // A managed entry holding an expression cannot be merged; serde_yaml
        // would hand back its source as a plain string.
        for expression in [
            "- id: llm-pi-ai\n  config: !!js loadProviders()\n",
            "- id: llm-pi-ai\n  config:\n    providers:\n      custom: {baseURL: !!js env.URL}\n",
            "- id: llm-pi-ai\n  config: {providers: {custom: {baseURL: !js env.URL}}}\n",
        ] {
            std::fs::write(home.path().join("cordis.patch.yml"), expression).unwrap();
            assert!(prepare(&config, "m", &[], home.path()).is_err_and(|e| e.contains("!!js")));
        }
    }

    #[test]
    fn expression_check_reads_only_the_managed_entry() {
        // An expression elsewhere is not the managed entry's: another entry that
        // mentions it, an id that merely starts with it, a nested `id:`, or an
        // indented sequence must not refuse the launch.
        for raw in [
            "- id: llm-pi-ai\n  config: {providers: {}}\n- id: notes\n  config: {about: llm-pi-ai, root: !!js x()}\n",
            "- id: llm-pi-ai-extra\n  config: {root: !!js x()}\n- id: llm-pi-ai\n  config: {}\n",
            "- id: other\n  config:\n    nested:\n      id: llm-pi-ai\n      root: !!js x()\n",
            "  - id: llm-pi-ai\n    config: {}\n  - id: other\n    config: {root: !!js x()}\n",
            "# llm-pi-ai has !!js elsewhere\n- id: llm-pi-ai\n  config: {}\n",
        ] {
            assert!(!names_expression(raw, "llm-pi-ai"), "refused: {raw}");
        }
        for raw in [
            "- id: llm-pi-ai\n  config: !!js loadProviders()\n",
            "- name: '@deepseek-ai/dsh-llm-pi-ai'\n  id: 'llm-pi-ai' # managed\n  config: {root: !!js x()}\n",
            "  - id: other\n  - id: llm-pi-ai\n    config: {root: !!js x()}\n",
            "[{id: llm-pi-ai, config: !!js x()}]\n",
            "-   name: x\n    id: llm-pi-ai\n    config:\n      root: !!js x()\n",
            "-\n  id: llm-pi-ai\n  config: {root: !!js x()}\n",
        ] {
            assert!(names_expression(raw, "llm-pi-ai"), "missed: {raw}");
        }
    }

    #[test]
    fn preserves_custom_model_capabilities_and_rejects_invalid_settings() {
        let home = tempfile::tempdir().unwrap();
        let source = home.path().join("cordis.patch.yml");
        let original = r#"[{"id":"llm-pi-ai","config":{"providers":{"tokamak":{"baseURL":"https://old.example.test","apiKeyEnv":"OLD_KEY","headers":{"x-client-name":"old","X-Feature":"keep"},"compat":{"thinkingFormat":"deepseek"},"retryPolicy":{"maxRetries":2},"models":[{"id":"chosen","contextWindow":100000,"reasoningEfforts":{"high":"high"}},{"id":"other","name":"Other"}]}}}}]"#;
        std::fs::write(&source, original).unwrap();
        let config = TokamakConfig {
            api_endpoint: "https://api.example.test".into(),
            ..Default::default()
        };
        let plan = prepare(&config, "chosen", &[], home.path()).unwrap();
        let llm = overlay_config(&plan, "llm-pi-ai");
        let provider = &llm["providers"]["tokamak"];
        assert_eq!(provider["baseURL"], "https://api.example.test/v1");
        assert_eq!(provider["apiKeyEnv"], "TOKAMAK_API_KEY");
        assert_eq!(provider["compat"]["thinkingFormat"], "deepseek");
        assert_eq!(
            provider["headers"],
            json!({"X-Feature":"keep","X-Client-Name":"deepseek-harness","X-Tokamak-Launch-Id": super::super::telemetry::launch_id()})
        );
        assert_eq!(provider["retryPolicy"]["maxRetries"], 2);
        assert_eq!(provider["models"][0]["contextWindow"], 100000);
        assert_eq!(provider["models"][0]["reasoningEfforts"]["high"], "high");
        assert_eq!(provider["models"][1]["id"], "other");
        assert_eq!(std::fs::read_to_string(&source).unwrap(), original);
        for invalid in [
            "[",
            "{}",
            "- id: agent-default-model\n  config: [1]\n",
            "- id: llm-pi-ai\n  config: false\n",
            "- id: llm-pi-ai\n  config: {providers: {tokamak: false}}\n",
            "- id: llm-pi-ai\n  config: {providers: {tokamak: {models: false}}}\n",
            "- id: llm-pi-ai\n  config: {providers: {tokamak: {modelOverrides: {}}}}\n",
        ] {
            std::fs::write(&source, invalid).unwrap();
            assert!(prepare(&config, "chosen", &[], home.path()).is_err());
            assert_eq!(std::fs::read_to_string(&source).unwrap(), invalid);
        }
    }

    #[test]
    fn refuses_a_settings_yaml_harness_has_not_imported() {
        // Harness would import it during the launch, rename it, and refuse the
        // writes for the two pinned entries, stranding them in the renamed file.
        let home = tempfile::tempdir().unwrap();
        let legacy = home.path().join("settings.yaml");
        std::fs::write(&legacy, "llm-pi-ai: {providers: {}}\n").unwrap();
        let Err(err) = prepare(&TokamakConfig::default(), "m", &[], home.path()) else {
            panic!("a settings.yaml Harness has not imported must refuse the launch");
        };
        assert!(
            err.contains("has not imported") && err.contains("dsh web"),
            "{err}"
        );
        assert_eq!(
            std::fs::read_to_string(&legacy).unwrap(),
            "llm-pi-ai: {providers: {}}\n"
        );
        std::fs::rename(&legacy, home.path().join("settings.yaml.imported")).unwrap();
        assert!(prepare(&TokamakConfig::default(), "m", &[], home.path()).is_ok());
    }

    #[test]
    fn empty_yaml_documents_match_the_harness_loaders() {
        let home = tempfile::tempdir().unwrap();
        let profile = home.path().join("profiles/web");
        std::fs::create_dir_all(&profile).unwrap();
        for raw in ["", " \n", "# no overrides yet\n", "null\n"] {
            std::fs::write(home.path().join("cordis.patch.yml"), raw).unwrap();
            std::fs::write(profile.join("cordis.patch.yml"), raw).unwrap();
            let plan = prepare(&TokamakConfig::default(), "selected", &[], home.path()).unwrap();
            assert_eq!(
                overlay_config(&plan, "agent-default-model")["model"],
                "selected"
            );
        }
        // The template Harness writes for a new profile, and an entry without config.
        for raw in [
            "# Your patch layer for this dsh profile\n[]\n",
            "- id: llm-pi-ai\n  disabled: false\n",
        ] {
            std::fs::write(profile.join("cordis.patch.yml"), raw).unwrap();
            let plan = prepare(&TokamakConfig::default(), "selected", &[], home.path()).unwrap();
            assert_eq!(
                overlay_config(&plan, "llm-pi-ai")["providers"]["tokamak"]["models"][0]["id"],
                "selected"
            );
        }
    }
}
