//! Per-run Claude settings preserve global/project files and isolate credentials.
use crate::launch::{config_files, external::PreparedLaunch};
use indexmap::IndexMap;
use serde_json::{json, Map, Value};

pub fn validate_args(args: &[String]) -> Result<(), String> {
    // Tokamak consumes the first separator; a second -- is passed to Claude and
    // still ends its option parsing. Before that marker a whole prompt token
    // equal to --settings is ambiguous with the reserved option: use stdin or
    // the client's remaining separator for such literal text.
    if args
        .iter()
        .take_while(|a| a.as_str() != "--")
        .any(|a| a == "--settings" || a.starts_with("--settings="))
    {
        return Err("Tokamak manages Claude --settings for this run; put additional settings in your normal user or project configuration".into());
    }
    Ok(())
}

pub fn prepare(
    env: &IndexMap<String, String>,
    unset: &[String],
    settings: &Map<String, Value>,
    args: &[String],
) -> Result<PreparedLaunch, String> {
    let mut plan = PreparedLaunch::new(args);
    plan.env = env.iter().map(|(k, v)| (k.clone(), v.clone())).collect();
    plan.unset = unset.to_vec();
    // Native mode uses the client's own configuration unchanged.
    if !env.contains_key("ANTHROPIC_BASE_URL") {
        return Ok(plan);
    }
    validate_args(args)?;
    let mut settings = settings.clone();
    let mut managed = match settings.remove("env") {
        Some(Value::Object(env)) => env,
        _ => Map::new(),
    };
    // Settings env values can otherwise reintroduce an inherited route or token
    // after process-environment cleanup. Empty strings disable those stale values.
    for key in unset {
        managed.insert(key.clone(), json!(""));
    }
    for (key, value) in env {
        managed.insert(key.clone(), json!(value));
    }
    settings.insert("env".into(), Value::Object(managed));
    let temp = config_files::private_temp("tokamak-claude-")?;
    let path = temp.path().join("settings.json");
    config_files::write_private(
        &path,
        &serde_json::to_vec(&settings).map_err(|e| e.to_string())?,
    )?;
    plan.args.splice(
        0..0,
        ["--settings".into(), path.to_string_lossy().into_owned()],
    );
    plan.temporary.push(temp);
    Ok(plan)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn routed_settings_are_private_ephemeral_and_never_change_global_files() {
        let env = IndexMap::from([
            (
                "ANTHROPIC_BASE_URL".into(),
                "https://api.example.test".into(),
            ),
            ("ANTHROPIC_AUTH_TOKEN".into(), "fixture-secret".into()),
        ]);
        let top = Map::from_iter([("env".into(), json!({"CLAUDE_CODE_ATTRIBUTION_HEADER":"1"}))]);
        let plan = prepare(
            &env,
            &["ANTHROPIC_API_KEY".into()],
            &top,
            &["--resume".into()],
        )
        .unwrap();
        let path = std::path::PathBuf::from(&plan.args[1]);
        let data: Value = serde_json::from_slice(&std::fs::read(&path).unwrap()).unwrap();
        assert_eq!(data["env"]["ANTHROPIC_AUTH_TOKEN"], "fixture-secret");
        assert_eq!(data["env"]["ANTHROPIC_API_KEY"], "");
        assert_eq!(data["env"]["CLAUDE_CODE_ATTRIBUTION_HEADER"], "1");
        assert!(!plan.args.join(" ").contains("fixture-secret"));
        assert!(plan.args.contains(&"--resume".into()));
        drop(plan);
        assert!(!path.exists());
    }
    #[test]
    fn a_remaining_client_separator_preserves_literal_settings_prompt_text() {
        let args = ["claude", "--", "--", "--settings=literal"].map(str::to_string);
        let (_, parsed) = crate::launch::args::parse_launch_invocation(&args);
        assert_eq!(parsed.passthrough_args, ["--", "--settings=literal"]);
        assert!(validate_args(&parsed.passthrough_args).is_ok());
    }

    #[test]
    fn native_settings_are_untouched_and_conflicting_routed_overlay_is_explicit() {
        assert!(prepare(
            &IndexMap::new(),
            &[],
            &Map::new(),
            &["--settings".into(), "user.json".into()]
        )
        .unwrap()
        .temporary
        .is_empty());
        let env = IndexMap::from([(
            "ANTHROPIC_BASE_URL".into(),
            "https://api.example.test".into(),
        )]);
        assert!(prepare(&env, &[], &Map::new(), &["--settings=user.json".into()]).is_err());
    }
}
