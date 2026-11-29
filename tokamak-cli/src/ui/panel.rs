// The shared visual language for the CLI's information screens.
//
// Before this module, every command drew its own furniture: `status` printed
// 20 ungrouped rows under a 33-dash ASCII rule, `usage` printed a ragged
// comma-separated model list, `usage limits` indented one block by three
// spaces and its neighbor by four, and money came out as $13.90 in one line
// and $0.4100 two lines later. One vocabulary now — titles, sections, aligned
// rows, state glyphs, meters — so every screen reads like the same tool.

use crate::ui::style;

/// Panel title: bold name over a dim rule, the width following the text.
pub fn title(text: &str) -> String {
    let rule = "─".repeat(text.chars().count().max(24));
    format!("{}\n{}", style::bold(text), style::dim(&rule))
}

/// A group heading inside a panel.
pub fn section(text: &str) -> String {
    style::bold_cyan(text).to_string()
}

/// One aligned `label: value` row. `width` is the label column width in
/// characters (label + colon are padded to it).
pub fn row(label: &str, value: &str, width: usize) -> String {
    let key = format!("{label}:");
    format!("  {key:<width$} {value}")
}

/// ✓ green / ✗ red states with a caller-supplied word.
pub fn state_good(text: &str) -> String {
    style::green(&format!("✓ {text}"))
}

pub fn state_bad(text: &str) -> String {
    style::red(&format!("✗ {text}"))
}

pub fn state_warn(text: &str) -> String {
    style::yellow(&format!("! {text}"))
}

/// A usage meter: `████████░░░░░░░` colored by how close `used` is to
/// `limit` (green under 70%, yellow under 90%, red at 90%+). The track is
/// dim so the filled portion carries the signal.
pub fn meter(used: f64, limit: f64, width: usize) -> String {
    if limit <= 0.0 || width == 0 {
        return String::new();
    }
    let fraction = (used / limit).clamp(0.0, 1.0);
    // A nonzero share always shows at least one cell: an all-track bar reads
    // as "unused", which $0.41 of real spend is not.
    let filled = ((fraction * width as f64).round() as usize)
        .max(usize::from(used > 0.0))
        .min(width);
    let bar = "█".repeat(filled);
    let track = "░".repeat(width - filled);
    let colored = if fraction >= 0.9 {
        style::red(&bar)
    } else if fraction >= 0.7 {
        style::yellow(&bar)
    } else {
        style::green(&bar)
    };
    format!("{colored}{}", style::dim(&track))
}

/// USD with thousands separators and two decimals ($1,234.56); amounts under
/// a dollar keep up to four significant decimals ($0.41, $0.0042) so small
/// per-model costs don't all collapse to $0.00.
pub fn money(value: f64) -> String {
    if value >= 1.0 || value == 0.0 {
        let whole = value.trunc() as i64;
        let cents = ((value - whole as f64) * 100.0).round() as i64;
        // Carry a rounded-up cent into the whole part (e.g. 1.999 → $2.00).
        let (whole, cents) = if cents >= 100 {
            (whole + 1, cents - 100)
        } else {
            (whole, cents)
        };
        format!("${}.{cents:02}", crate::fmt::format_number(whole))
    } else {
        let four = format!("{value:.4}");
        let trimmed = four.trim_end_matches('0');
        let trimmed = if trimmed.ends_with('.') {
            &four[..four.len() - 2]
        } else {
            trimmed
        };
        // Never fewer than two decimals: $0.4 reads like a typo.
        let decimals = trimmed.rsplit_once('.').map(|(_, f)| f.len()).unwrap_or(0);
        if decimals < 2 {
            format!("${value:.2}")
        } else {
            format!("${trimmed}")
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn plain(s: &str) -> String {
        // Strip SGR sequences for assertions.
        let mut out = String::new();
        let mut chars = s.chars();
        while let Some(c) = chars.next() {
            if c == '\u{1b}' {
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
    fn money_is_consistent_across_magnitudes() {
        assert_eq!(money(18.42), "$18.42");
        assert_eq!(money(13.9), "$13.90");
        assert_eq!(money(0.41), "$0.41");
        assert_eq!(money(0.415), "$0.415");
        assert_eq!(money(0.0042), "$0.0042");
        assert_eq!(money(1234.5), "$1,234.50");
        assert_eq!(money(0.0), "$0.00");
        assert_eq!(money(1.999), "$2.00");
        // The old formatter printed $0.4100 next to $13.90; four trailing
        // zeros never appear now.
        assert!(!money(0.41).contains("4100"));
    }

    #[test]
    fn meters_scale_and_color_by_pressure() {
        let low = plain(&meter(10.0, 100.0, 10));
        assert_eq!(low.matches('█').count(), 1);
        assert_eq!(low.matches('░').count(), 9);
        let full = plain(&meter(150.0, 100.0, 10));
        assert_eq!(full.matches('█').count(), 10);
        assert!(meter(1.0, 0.0, 10).is_empty(), "no limit → no meter");
        // Color escalates with the fraction (only when colors are on).
        if style::colors_enabled() {
            assert!(meter(95.0, 100.0, 10).contains("31m"), "red at 95%");
            assert!(meter(75.0, 100.0, 10).contains("33m"), "yellow at 75%");
            assert!(meter(10.0, 100.0, 10).contains("32m"), "green at 10%");
        }
    }

    #[test]
    fn rows_align_on_the_label_column() {
        assert_eq!(plain(&row("Email", "a@b.c", 12)), "  Email:       a@b.c");
        assert_eq!(plain(&row("Model", "m", 12)), "  Model:       m");
    }
}
