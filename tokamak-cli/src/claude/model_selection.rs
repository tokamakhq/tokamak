// Port of lib/claude-model-selection.ts: the interactive per-tier catalog
// model picker used by `config claude --model-selection` and
// `launch claude --model-selection`.

use std::time::Duration;

use serde_json::Value;

use crate::claude::runtime::{hydrate_claude_model_metadata, resolve_claude_models, ModelInfo};
use crate::config::{load_saved_tokamak_config, save_tokamak_config, TokamakConfig};
use crate::http::api_get;
use crate::ui::logger::{log_info, log_success, log_warning};
use crate::ui::select::{opt, prompt_select, SelectConfig};
use crate::ui::style;

pub fn parse_models_payload(data: &Value) -> Vec<ModelInfo> {
    super::runtime::parse_model_listing(data)
}

fn select_model_for_tier(
    tier_label: &str,
    current_value: &str,
    models: &[ModelInfo],
) -> std::io::Result<String> {
    let mut options = vec![opt("Keep current selection", current_value.to_string())];
    let (grouped, _) = super::model_picker::picker_options(models, current_value, |model| {
        (model.id == current_value).then(|| "(default)".to_string())
    });
    options.extend(grouped);
    let selected = prompt_select(SelectConfig {
        current_value: Some(current_value.to_string()),
        ..SelectConfig::new(format!("Select model for {tier_label} tier"), options)
    })?;
    log_success(&format!("Selected {tier_label} model: {selected}"));
    Ok(selected)
}

pub fn run_claude_model_selection(config: &TokamakConfig) -> TokamakConfig {
    log_info("Fetching available models...");
    let models = api_get("/v1/models", config)
        .map(|response| parse_models_payload(&response.data))
        .unwrap_or_default();

    if models.is_empty() {
        log_warning("Could not fetch models. Keeping current selections.");
        return config.clone();
    }

    let resolved = resolve_claude_models(config);

    println!();
    println!("{}", style::bold("Tokamak Catalog Models"));
    println!("Choose the Tokamak model requested by each Claude Code tier.");
    println!(
        "{}",
        style::dim("These selections set model overrides for this launch or shell setup.")
    );
    println!(
        "{}",
        style::dim(&format!("  Opus default:   {}", resolved.opus_model))
    );
    println!(
        "{}",
        style::dim(&format!("  Sonnet default: {}", resolved.sonnet_model))
    );
    println!(
        "{}",
        style::dim(&format!("  Haiku default:  {}", resolved.haiku_model))
    );

    let opus_model = select_model_for_tier("Opus", &resolved.opus_model, &models)
        .unwrap_or_else(|_| resolved.opus_model.clone());
    let sonnet_model = select_model_for_tier("Sonnet", &resolved.sonnet_model, &models)
        .unwrap_or_else(|_| resolved.sonnet_model.clone());
    let haiku_model = select_model_for_tier("Haiku", &resolved.haiku_model, &models)
        .unwrap_or_else(|_| resolved.haiku_model.clone());

    let mut updated = config.clone();
    updated.default_model = sonnet_model.clone();
    updated.opus_model = Some(opus_model.clone());
    updated.sonnet_model = Some(sonnet_model.clone());
    updated.haiku_model = Some(haiku_model.clone());
    updated.claude_subagent_model = Some(sonnet_model.clone());

    hydrate_claude_model_metadata(
        &mut updated,
        &[
            opus_model.clone(),
            sonnet_model.clone(),
            haiku_model.clone(),
            sonnet_model.clone(),
        ],
        Duration::from_millis(2_500),
    );

    // Persist onto the SAVED config: `config` may be env-synthesized (the
    // TOKAMAK_API_KEY/TOKAMAK_BASE_URL bypass) and must never overwrite the
    // real credentials on disk.
    match load_saved_tokamak_config() {
        Ok(mut saved) => {
            saved.default_model = sonnet_model.clone();
            saved.opus_model = Some(opus_model);
            saved.sonnet_model = Some(sonnet_model.clone());
            saved.haiku_model = Some(haiku_model);
            saved.claude_subagent_model = Some(sonnet_model);
            saved.model_metadata = updated.model_metadata.clone();
            match save_tokamak_config(&saved) {
                Ok(()) => log_success("Catalog model selections saved to config"),
                Err(err) => log_warning(&format!(
                    "Could not save catalog model selections: {err} — they apply to this run only."
                )),
            }
        }
        Err(_) => {
            log_warning("No saved config file — selections apply to this run only.");
        }
    }
    updated
}
