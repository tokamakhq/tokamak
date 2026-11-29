// Grouped, labelled rows for the two model pickers (`launch claude` and the
// per-tier picker in `config`).
//
// A row's group comes from the server when `/v1/models` sends one (the
// `group: {id, name, order}` object designed for the server). Until a server
// does, a built-in table groups by vendor, with Codex split out of OpenAI the same way the server's seed patterns do. The server's group order decides the order
// of the groups; inside a group models sort A→Z (numbers numerically).
//
// An id ending in a bracketed tag (`anthropic/claude-opus-5-5[1m]`) is a
// published alias: model ids never carry brackets (NormalizeModelKey strips
// them), and the plain listing shows an alias in place of its model's id.

use crate::claude::runtime::{ModelGroup, ModelInfo};
use crate::ui::select::{opt_in, SelectOption};
use crate::ui::style;

type Matcher = fn(&str) -> bool;

/// Groups for vendors the pickers know, in display order. First match wins.
const BUILTIN_GROUPS: &[(&str, &str, Matcher)] = &[
    ("claude", "Claude", |id| {
        id.starts_with("anthropic/") || id.contains("claude")
    }),
    ("codex", "Codex", |id| {
        id.starts_with("openai/") && id.contains("codex")
    }),
    ("openai", "OpenAI", |id| id.starts_with("openai/")),
    ("deepseek", "DeepSeek", |id| id.starts_with("deepseek/")),
    ("gemini", "Gemini", |id| {
        id.starts_with("google/") || id.contains("gemini")
    }),
    ("jan", "Jan", |id| id.starts_with("jan/")),
];

/// Unknown vendors sort after every known group, by name.
const OTHER_GROUP_ORDER: i64 = 1_000;

/// The heading a model sits under: the server's group, else the built-in
/// table, else its vendor prefix (`mistral/x` → "Mistral"), else "Other".
pub fn group_for(model: &ModelInfo) -> ModelGroup {
    if let Some(group) = &model.group {
        return group.clone();
    }
    let id = model.id.to_ascii_lowercase();
    if let Some((index, (key, name, _))) = BUILTIN_GROUPS
        .iter()
        .enumerate()
        .find(|(_, (_, _, matches))| matches(&id))
    {
        return ModelGroup {
            key: (*key).to_string(),
            name: (*name).to_string(),
            order: index as i64 + 1,
        };
    }
    let vendor = id.split_once('/').map(|(vendor, _)| vendor).unwrap_or("");
    let mut chars = vendor.chars();
    let Some(first) = chars.next() else {
        return ModelGroup {
            key: "other".into(),
            name: "Other".into(),
            order: OTHER_GROUP_ORDER + 1,
        };
    };
    ModelGroup {
        key: vendor.to_string(),
        name: first.to_ascii_uppercase().to_string() + chars.as_str(),
        order: OTHER_GROUP_ORDER,
    }
}

/// `models` in picker order: by group (order, then name), then A→Z inside
/// each group. The server's listing order comes from admin order numbers that
/// synced rows mostly leave at their default, so inside a group it reads as
/// random; a predictable A→Z order is easier to scan.
pub fn grouped(models: &[ModelInfo]) -> Vec<(&ModelInfo, ModelGroup)> {
    let mut rows: Vec<(&ModelInfo, ModelGroup)> = models
        .iter()
        .map(|model| (model, group_for(model)))
        .collect();
    rows.sort_by(|(a_model, a), (b_model, b)| {
        a.order
            .cmp(&b.order)
            .then_with(|| a.name.cmp(&b.name))
            .then_with(|| compare_ids(&a_model.id, &b_model.id))
    });
    rows
}

/// A→Z for model ids: case-insensitive, digit runs compared as numbers
/// (`gpt-9` before `gpt-10`), and an alias (`x[1m]`) right after its base `x`.
pub fn compare_ids(a: &str, b: &str) -> std::cmp::Ordering {
    fn base(id: &str) -> &str {
        match id.rfind('[') {
            Some(at) if id.ends_with(']') => &id[..at],
            _ => id,
        }
    }
    natural(base(a), base(b))
        .then_with(|| is_alias(a).cmp(&is_alias(b)))
        .then_with(|| natural(a, b))
        .then_with(|| a.cmp(b))
}

fn natural(a: &str, b: &str) -> std::cmp::Ordering {
    use std::cmp::Ordering;
    let (mut a, mut b) = (a.chars().peekable(), b.chars().peekable());
    loop {
        match (a.peek().copied(), b.peek().copied()) {
            (None, None) => return Ordering::Equal,
            (None, Some(_)) => return Ordering::Less,
            (Some(_), None) => return Ordering::Greater,
            (Some(x), Some(y)) if x.is_ascii_digit() && y.is_ascii_digit() => {
                let take = |chars: &mut std::iter::Peekable<std::str::Chars>| {
                    let mut run = String::new();
                    while let Some(c) = chars.peek().copied().filter(char::is_ascii_digit) {
                        run.push(c);
                        chars.next();
                    }
                    run.trim_start_matches('0').to_string()
                };
                let (x, y) = (take(&mut a), take(&mut b));
                let order = x.len().cmp(&y.len()).then_with(|| x.cmp(&y));
                if order != Ordering::Equal {
                    return order;
                }
            }
            (Some(x), Some(y)) => {
                let order = x.to_ascii_lowercase().cmp(&y.to_ascii_lowercase());
                if order != Ordering::Equal {
                    return order;
                }
                a.next();
                b.next();
            }
        }
    }
}

pub fn is_alias(id: &str) -> bool {
    id.ends_with(']') && id.contains('[')
}

/// A context window the way catalogs write it: `1000000` → `1M`, `1050000` →
/// `1.05M`, `200000` → `200k`, `128000` → `128k`. A binary size (a multiple
/// of 1024 that is not a round thousand) uses binary units, so `131072` →
/// `128k` and `1048576` → `1M`. Below 1000 the count is shown as is.
pub fn format_context(tokens: i64) -> String {
    fn trim(value: f64) -> String {
        let text = format!("{value:.2}");
        text.trim_end_matches('0').trim_end_matches('.').to_string()
    }
    let (kilo, mega) = if tokens >= 1024 && tokens % 1024 == 0 && tokens % 1000 != 0 {
        (1024.0, 1024.0 * 1024.0)
    } else {
        (1_000.0, 1_000_000.0)
    };
    let value = tokens as f64;
    if value >= mega {
        format!("{}M", trim(value / mega))
    } else if value >= kilo {
        format!("{}k", trim(value / kilo))
    } else {
        tokens.to_string()
    }
}

/// Whether `name` only repeats the id: the whole id, or the id without its
/// vendor prefix and alias tag (synced rows often carry `claude-fable-5` as
/// the display name of `anthropic/claude-fable-5`).
fn repeats_id(name: &str, id: &str) -> bool {
    let bare = id.split_once('/').map(|(_, rest)| rest).unwrap_or(id);
    let bare = bare.split_once('[').map(|(head, _)| head).unwrap_or(bare);
    name.eq_ignore_ascii_case(id) || name.eq_ignore_ascii_case(bare)
}

/// One picker row: the id padded to `id_width`, then the display name (when
/// it says more than the id), the context window and an `alias` tag, the last
/// two dimmed. `note` (for example "(saved default)") follows the display name.
pub fn row_label(model: &ModelInfo, id_width: usize, note: Option<&str>) -> String {
    let mut label = format!("{:<id_width$}", model.id);
    let display = model
        .display_name
        .as_deref()
        .filter(|name| !repeats_id(name, &model.id));
    if let Some(display) = display {
        label.push_str("  ");
        label.push_str(display);
    }
    if let Some(note) = note {
        label.push_str("  ");
        label.push_str(&style::dim(note));
    }
    if let Some(tokens) = model.context_length {
        label.push_str("  ");
        label.push_str(&style::dim(&format_context(tokens)));
    }
    if is_alias(&model.id) {
        label.push_str("  ");
        label.push_str(&style::dim("alias"));
    }
    label
}

/// Select options for `models`, grouped, with `note_for` adding a per-row note.
/// Returns the options and the index of `default_id` among them, if listed.
pub fn picker_options(
    models: &[ModelInfo],
    default_id: &str,
    note_for: impl Fn(&ModelInfo) -> Option<String>,
) -> (Vec<SelectOption<String>>, Option<usize>) {
    let rows = grouped(models);
    let id_width = rows
        .iter()
        .map(|(model, _)| model.id.chars().count())
        .max()
        .unwrap_or(0);
    let default_index = rows.iter().position(|(model, _)| model.id == default_id);
    let options = rows
        .into_iter()
        .map(|(model, group)| {
            let note = note_for(model);
            opt_in(
                group.name,
                row_label(model, id_width, note.as_deref()),
                model.id.clone(),
            )
        })
        .collect();
    (options, default_index)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn model(id: &str) -> ModelInfo {
        ModelInfo {
            id: id.into(),
            ..Default::default()
        }
    }

    fn plain(text: &str) -> String {
        // style::dim wraps in ANSI codes when colour is on; compare the text.
        let mut out = String::new();
        let mut chars = text.chars();
        while let Some(c) = chars.next() {
            if c == '\x1b' {
                for c in chars.by_ref() {
                    if c == 'm' {
                        break;
                    }
                }
            } else {
                out.push(c);
            }
        }
        out
    }

    #[test]
    fn vendors_group_in_a_fixed_order_and_codex_leaves_openai() {
        let models = [
            model("openai/gpt-6-sol"),
            model("mistral/large"),
            model("openai/gpt-5-codex"),
            model("anthropic/claude-opus-5-5[1m]"),
            model("google/gemini-3-pro"),
            model("bare-id"),
            model("anthropic/claude-haiku-4-5"),
        ];
        let order: Vec<(String, String)> = grouped(&models)
            .into_iter()
            .map(|(model, group)| (group.name, model.id.clone()))
            .collect();
        let want: Vec<(String, String)> = [
            ("Claude", "anthropic/claude-haiku-4-5"),
            ("Claude", "anthropic/claude-opus-5-5[1m]"),
            ("Codex", "openai/gpt-5-codex"),
            ("OpenAI", "openai/gpt-6-sol"),
            ("Gemini", "google/gemini-3-pro"),
            ("Mistral", "mistral/large"),
            ("Other", "bare-id"),
        ]
        .iter()
        .map(|(group, id)| (group.to_string(), id.to_string()))
        .collect();
        assert_eq!(order, want, "groups in order, A→Z inside a group");
    }

    #[test]
    fn models_sort_a_to_z_with_numbers_and_aliases_in_place() {
        let models = [
            model("openai/gpt-10"),
            model("anthropic/claude-sonnet-5"),
            model("openai/GPT-9"),
            model("anthropic/claude-opus-5-5[1m]"),
            model("anthropic/claude-opus-5-10"),
            model("anthropic/claude-opus-5-5"),
            model("anthropic/claude-haiku-4-5"),
        ];
        let order: Vec<&str> = grouped(&models)
            .into_iter()
            .map(|(model, _)| model.id.as_str())
            .collect();
        assert_eq!(
            order,
            [
                "anthropic/claude-haiku-4-5",
                "anthropic/claude-opus-5-5",
                "anthropic/claude-opus-5-5[1m]",
                "anthropic/claude-opus-5-10",
                "anthropic/claude-sonnet-5",
                "openai/GPT-9",
                "openai/gpt-10",
            ]
        );
    }

    #[test]
    fn a_server_group_wins_over_the_builtin_table() {
        let mut featured = model("openai/gpt-6-sol");
        featured.group = Some(ModelGroup {
            key: "featured".into(),
            name: "Featured".into(),
            order: 0,
        });
        let models = [model("anthropic/claude-sonnet-5"), featured];
        let rows = grouped(&models);
        assert_eq!(rows[0].1.name, "Featured");
        assert_eq!(rows[1].1.name, "Claude");
    }

    #[test]
    fn labels_carry_display_name_context_and_the_alias_tag() {
        let mut alias = model("anthropic/claude-opus-5-5[1m]");
        alias.display_name = Some("Claude Opus 5.5".into());
        alias.context_length = Some(1_000_000);
        assert_eq!(
            plain(&row_label(&alias, 32, Some("(saved default)"))),
            "anthropic/claude-opus-5-5[1m]     Claude Opus 5.5  (saved default)  1M  alias"
        );

        let mut same = model("anthropic/claude-haiku-4-5");
        // A display name equal to the id is not repeated.
        same.display_name = Some("anthropic/claude-haiku-4-5".into());
        same.context_length = Some(200_000);
        assert_eq!(
            plain(&row_label(&same, 0, None)),
            "anthropic/claude-haiku-4-5  200k"
        );

        // Nor is the id without its vendor and alias tag, as synced rows carry.
        let mut synced = model("anthropic/claude-fable-5[1m]");
        synced.display_name = Some("claude-fable-5".into());
        synced.context_length = Some(1_000_000);
        assert_eq!(
            plain(&row_label(&synced, 0, None)),
            "anthropic/claude-fable-5[1m]  1M  alias"
        );
    }

    #[test]
    fn context_sizes_read_like_the_catalog() {
        assert_eq!(format_context(1_000_000), "1M");
        assert_eq!(format_context(1_050_000), "1.05M");
        assert_eq!(format_context(1_500_000), "1.5M");
        assert_eq!(format_context(200_000), "200k");
        assert_eq!(format_context(128_000), "128k");
        assert_eq!(
            format_context(131_072),
            "128k",
            "binary sizes in binary units"
        );
        assert_eq!(format_context(1_048_576), "1M");
        assert_eq!(format_context(512), "512");
    }

    #[test]
    fn picker_options_find_the_default_in_grouped_order() {
        let models = [
            model("openai/gpt-6-sol"),
            model("anthropic/claude-sonnet-5"),
        ];
        let (options, default_index) = picker_options(&models, "openai/gpt-6-sol", |_| None);
        assert_eq!(options[0].value, "anthropic/claude-sonnet-5");
        assert_eq!(options[0].group.as_deref(), Some("Claude"));
        assert_eq!(default_index, Some(1));
    }

    #[test]
    fn a_listing_row_parses_group_display_name_and_context() {
        let row = serde_json::json!({
            "id": "anthropic/claude-opus-5-5[1m]",
            "display_name": "Claude Opus 5.5",
            "context_length": 1_000_000,
            "group": {"id": "claude", "name": "Claude", "order": 1}
        });
        let info = ModelInfo::from_listing_row(&row).expect("row with an id");
        assert_eq!(info.display_name.as_deref(), Some("Claude Opus 5.5"));
        assert_eq!(info.context_length, Some(1_000_000));
        assert_eq!(info.group.map(|g| g.key), Some("claude".into()));

        let bare =
            ModelInfo::from_listing_row(&serde_json::json!({"id": "x/y", "group": {"id": ""}}))
                .expect("row with an id");
        assert!(
            bare.group.is_none() && bare.display_name.is_none() && bare.context_length.is_none()
        );
        assert!(
            ModelInfo::from_listing_row(&serde_json::json!({"display_name": "no id"})).is_none()
        );
    }
}
