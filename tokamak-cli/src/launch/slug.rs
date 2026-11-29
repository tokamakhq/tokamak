// Port of lib/launch-model-slug.ts: the /v1/models probe (doubles as the
// launch-time API-key health check) and three-tier slug matching.

use std::time::Duration;

use serde_json::Value;

use crate::claude::runtime::ModelInfo;
use crate::http::{shared_get, SharedResponse};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ModelsProbeStatus {
    Ok,
    Unauthorized,
    Unreachable,
}

#[derive(Debug, Clone)]
pub struct ModelsProbeResult {
    pub status: ModelsProbeStatus,
    pub models: Vec<ModelInfo>,
}

pub fn parse_models(data: &Value) -> Vec<ModelInfo> {
    crate::claude::runtime::parse_model_listing(data)
}

fn models_listing_request(api_endpoint: &str, api_key: &str) -> (String, Vec<(String, String)>) {
    let base_url = api_endpoint.trim_end_matches('/');
    (
        format!("{base_url}/v1/models"),
        vec![
            ("Authorization".to_string(), format!("Bearer {api_key}")),
            ("Content-Type".to_string(), "application/json".to_string()),
        ],
    )
}

/// `GET /v1/models` for this endpoint and key, fetched at most once per
/// process. The launch access probe, the native-routing probe, the model
/// metadata fallback and the Codex context window all read this one answer
/// (status, headers and body) instead of each making its own request.
pub fn fetch_models_listing(
    api_endpoint: &str,
    api_key: &str,
    timeout: Duration,
) -> SharedResponse {
    let (url, headers) = models_listing_request(api_endpoint, api_key);
    shared_get(&url, headers, Some(timeout))
}

/// Start [`fetch_models_listing`] on a background thread; the access probe
/// joins it. `timeout` must be the probe's own: the first caller's governs.
pub fn prefetch_models_listing(api_endpoint: &str, api_key: &str, timeout: Duration) {
    let (url, headers) = models_listing_request(api_endpoint, api_key);
    crate::http::prefetch_get(url, headers, Some(timeout));
}

// GET /v1/models doubles as the launch-time API-key health check: 401/403 →
// Unauthorized (the caller may offer an inline re-auth), any other failure →
// Unreachable (validation degrades to a warning — it never blocks a launch).
pub fn probe_tokamak_models(
    api_endpoint: &str,
    api_key: &str,
    timeout: Duration,
) -> ModelsProbeResult {
    let response = fetch_models_listing(api_endpoint, api_key, timeout);
    match response.as_ref() {
        Ok(response) if response.status == 401 || response.status == 403 => ModelsProbeResult {
            status: ModelsProbeStatus::Unauthorized,
            models: Vec::new(),
        },
        Ok(response) if response.ok() => ModelsProbeResult {
            status: ModelsProbeStatus::Ok,
            models: parse_models(&response.json_or_empty()),
        },
        _ => ModelsProbeResult {
            status: ModelsProbeStatus::Unreachable,
            models: Vec::new(),
        },
    }
}

#[derive(Debug, Clone, PartialEq)]
pub struct ModelSlugMatch {
    pub matched: Option<String>,
    pub candidates: Vec<String>,
}

// Resolve a user-typed slug against the catalog, in order of strictness:
//  1. exact id match            "minimaxai/minimax-m2.7"
//  2. exact last-segment match  "minimax-m2.7" → "minimaxai/minimax-m2.7"
//  3. family prefix match       "minimax" → all minimaxai/* models
// All case-insensitive. A family match counts when any path segment of the id
// starts with the input. A unique candidate resolves; multiple candidates are
// returned for the caller to disambiguate (interactive picker / error).
pub fn match_model_slug(input: &str, models: &[ModelInfo]) -> ModelSlugMatch {
    let needle = input.trim().to_lowercase();

    if let Some(exact) = models
        .iter()
        .find(|model| model.id.to_lowercase() == needle)
    {
        return ModelSlugMatch {
            matched: Some(exact.id.clone()),
            candidates: vec![exact.id.clone()],
        };
    }

    let segment_matches: Vec<&ModelInfo> = models
        .iter()
        .filter(|model| {
            model
                .id
                .to_lowercase()
                .split('/')
                .next_back()
                .is_some_and(|segment| segment == needle)
        })
        .collect();
    if segment_matches.len() == 1 {
        return ModelSlugMatch {
            matched: Some(segment_matches[0].id.clone()),
            candidates: vec![segment_matches[0].id.clone()],
        };
    }
    if segment_matches.len() > 1 {
        return ModelSlugMatch {
            matched: None,
            candidates: segment_matches.iter().map(|m| m.id.clone()).collect(),
        };
    }

    let family_matches: Vec<&ModelInfo> = models
        .iter()
        .filter(|model| {
            model
                .id
                .to_lowercase()
                .split('/')
                .any(|segment| segment.starts_with(&needle))
        })
        .collect();
    if family_matches.len() == 1 {
        return ModelSlugMatch {
            matched: Some(family_matches[0].id.clone()),
            candidates: vec![family_matches[0].id.clone()],
        };
    }

    ModelSlugMatch {
        matched: None,
        candidates: family_matches.iter().map(|m| m.id.clone()).collect(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testutil::{json, serve};

    fn models() -> Vec<ModelInfo> {
        [
            "minimaxai/minimax-m2.5",
            "minimaxai/minimax-m2.7",
            "google/gemma-4-31b-it",
            "qwen/qwen3.6-35b-a3b",
        ]
        .iter()
        .map(|id| ModelInfo {
            id: id.to_string(),
            owned_by: None,
            ..Default::default()
        })
        .collect()
    }

    #[test]
    fn matches_an_exact_model_id() {
        assert_eq!(
            match_model_slug("minimaxai/minimax-m2.7", &models()),
            ModelSlugMatch {
                matched: Some("minimaxai/minimax-m2.7".to_string()),
                candidates: vec!["minimaxai/minimax-m2.7".to_string()],
            }
        );
    }

    #[test]
    fn matches_case_insensitively() {
        assert_eq!(
            match_model_slug("MiniMaxAI/MiniMax-M2.7", &models())
                .matched
                .as_deref(),
            Some("minimaxai/minimax-m2.7")
        );
    }

    #[test]
    fn resolves_a_unique_last_segment_short_form() {
        assert_eq!(
            match_model_slug("minimax-m2.7", &models())
                .matched
                .as_deref(),
            Some("minimaxai/minimax-m2.7")
        );
        assert_eq!(
            match_model_slug("gemma-4-31b-it", &models())
                .matched
                .as_deref(),
            Some("google/gemma-4-31b-it")
        );
    }

    #[test]
    fn returns_no_match_for_unknown_slugs() {
        assert_eq!(
            match_model_slug("gpt-5.5", &models()),
            ModelSlugMatch {
                matched: None,
                candidates: vec![],
            }
        );
    }

    #[test]
    fn reports_ambiguity_when_a_short_form_matches_several_vendors() {
        let ambiguous = vec![
            ModelInfo {
                id: "vendor-a/shared-model".to_string(),
                owned_by: None,
                ..Default::default()
            },
            ModelInfo {
                id: "vendor-b/shared-model".to_string(),
                owned_by: None,
                ..Default::default()
            },
        ];
        assert_eq!(
            match_model_slug("shared-model", &ambiguous),
            ModelSlugMatch {
                matched: None,
                candidates: vec![
                    "vendor-a/shared-model".to_string(),
                    "vendor-b/shared-model".to_string()
                ],
            }
        );
    }

    #[test]
    fn resolves_a_unique_family_prefix() {
        assert_eq!(
            match_model_slug("qwen", &models()).matched.as_deref(),
            Some("qwen/qwen3.6-35b-a3b")
        );
        assert_eq!(
            match_model_slug("gemma", &models()).matched.as_deref(),
            Some("google/gemma-4-31b-it")
        );
    }

    #[test]
    fn returns_all_candidates_for_a_multi_model_family() {
        assert_eq!(
            match_model_slug("minimax", &models()),
            ModelSlugMatch {
                matched: None,
                candidates: vec![
                    "minimaxai/minimax-m2.5".to_string(),
                    "minimaxai/minimax-m2.7".to_string()
                ],
            }
        );
    }

    #[test]
    fn probe_returns_ok_with_the_model_list() {
        let server = serve(|req| {
            assert_eq!(req.path, "/v1/models");
            json(200, r#"{"data":[{"id":"minimaxai/minimax-m2.7"}]}"#)
        });
        // Trailing slash must be stripped from the endpoint.
        let result = probe_tokamak_models(
            &format!("{}/", server.url),
            "tok_test",
            Duration::from_secs(1),
        );
        assert_eq!(result.status, ModelsProbeStatus::Ok);
        assert_eq!(result.models.len(), 1);
        assert_eq!(result.models[0].id, "minimaxai/minimax-m2.7");
    }

    #[test]
    fn probe_maps_statuses() {
        for (status, expected) in [
            (401, ModelsProbeStatus::Unauthorized),
            (403, ModelsProbeStatus::Unauthorized),
            (500, ModelsProbeStatus::Unreachable),
        ] {
            let server = serve(move |_| json(status, "{}"));
            assert_eq!(
                probe_tokamak_models(&server.url, "k", Duration::from_secs(1)).status,
                expected
            );
        }
        // Network failure → unreachable instead of an error.
        let result = probe_tokamak_models("http://127.0.0.1:1", "k", Duration::from_secs(1));
        assert_eq!(result.status, ModelsProbeStatus::Unreachable);
    }

    #[test]
    fn probe_treats_a_malformed_body_as_an_empty_catalog() {
        let server = serve(|_| crate::testutil::TestResponse {
            headers: Vec::new(),
            status: 200,
            body: "not-json".to_string(),
            content_type: "text/plain",
        });
        let result = probe_tokamak_models(&server.url, "k", Duration::from_secs(1));
        assert_eq!(result.status, ModelsProbeStatus::Ok);
        assert!(result.models.is_empty());
    }
}
