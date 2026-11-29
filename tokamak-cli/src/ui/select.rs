// Port of lib/terminal-select.ts: a raw-mode arrow-key select menu with a
// numbered-list fallback (plus alias words) on non-interactive input.
//
// Interactive input can come from stdin or directly from /dev/tty — the
// latter matters under `curl | bash`, where stdin is the pipe (the same
// reason the TS opened /dev/tty explicitly).

use std::io::{BufRead, IsTerminal, Write};

use crossterm::event::{Event, KeyCode, KeyEventKind, KeyModifiers};
use crossterm::terminal;

use crate::ui::style;

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum PromptInput {
    Stdin,
    /// Read interactive input from the controlling terminal even when stdin
    /// is a pipe (POSIX only; falls back to stdin on Windows).
    DevTty,
}

pub struct SelectOption<T> {
    pub label: String,
    pub value: T,
    /// A heading drawn above the first option of each run of equal groups.
    /// Headings are not options: arrow keys and the numbered fallback skip
    /// them, so grouping never changes which value an index selects.
    pub group: Option<String>,
}

pub struct SelectConfig<T> {
    pub title: String,
    pub current_value: Option<String>,
    pub options: Vec<SelectOption<T>>,
    pub default_index: usize,
    pub input: PromptInput,
    pub help_text: Option<String>,
    pub fallback_aliases: Vec<(String, T)>,
}

impl<T> SelectConfig<T> {
    pub fn new(title: impl Into<String>, options: Vec<SelectOption<T>>) -> Self {
        SelectConfig {
            title: title.into(),
            current_value: None,
            options,
            default_index: 0,
            input: PromptInput::Stdin,
            help_text: None,
            fallback_aliases: Vec::new(),
        }
    }
}

pub fn opt<T>(label: impl Into<String>, value: T) -> SelectOption<T> {
    SelectOption {
        label: label.into(),
        value,
        group: None,
    }
}

/// An option under a group heading (see `SelectOption::group`).
pub fn opt_in<T>(group: impl Into<String>, label: impl Into<String>, value: T) -> SelectOption<T> {
    SelectOption {
        label: label.into(),
        value,
        group: Some(group.into()),
    }
}

/// The heading line for `group`, e.g. `── Claude ─────`.
fn group_heading(group: &str) -> String {
    let rule = "─".repeat(40usize.saturating_sub(group.chars().count() + 4).max(3));
    style::dim(&format!("  ── {group} {rule}"))
}

/// The heading to print before `options[index]`, when a new group starts there.
fn heading_before<T>(options: &[SelectOption<T>], index: usize) -> Option<&str> {
    let group = options[index].group.as_deref()?;
    let previous = index
        .checked_sub(1)
        .and_then(|prev| options[prev].group.as_deref());
    (previous != Some(group)).then_some(group)
}

pub fn input_is_interactive(input: PromptInput) -> bool {
    match input {
        PromptInput::Stdin => std::io::stdin().is_terminal(),
        PromptInput::DevTty => {
            #[cfg(unix)]
            {
                std::fs::File::open("/dev/tty").is_ok()
            }
            #[cfg(not(unix))]
            {
                std::io::stdin().is_terminal()
            }
        }
    }
}

/// Read one line of free-text input from the given source (used by the
/// numbered fallback and by `ask`). Returns an empty string on EOF.
pub fn read_line_from(input: PromptInput) -> std::io::Result<String> {
    let mut line = String::new();
    match input {
        PromptInput::Stdin => {
            std::io::stdin().lock().read_line(&mut line)?;
        }
        PromptInput::DevTty => {
            #[cfg(unix)]
            {
                match std::fs::File::open("/dev/tty") {
                    Ok(file) => {
                        std::io::BufReader::new(file).read_line(&mut line)?;
                    }
                    Err(_) => {
                        std::io::stdin().lock().read_line(&mut line)?;
                    }
                }
            }
            #[cfg(not(unix))]
            {
                std::io::stdin().lock().read_line(&mut line)?;
            }
        }
    }
    Ok(line.trim_end_matches(['\r', '\n']).to_string())
}

/// Print `question` (no newline) and read the answer from `input`.
pub fn ask(question: &str, input: PromptInput) -> std::io::Result<String> {
    let mut stdout = std::io::stdout();
    write!(stdout, "{question}")?;
    stdout.flush()?;
    read_line_from(input)
}

fn render_menu_block<T>(
    title: &str,
    current_value: Option<&str>,
    options: &[SelectOption<T>],
    selected_index: usize,
    help_text: &str,
) -> Vec<String> {
    let mut lines = vec![String::new(), style::bold(title)];
    if let Some(current) = current_value {
        lines.push(format!("  Current: {}", style::cyan(current)));
    }
    for (index, option) in options.iter().enumerate() {
        if let Some(group) = heading_before(options, index) {
            lines.push(group_heading(group));
        }
        let selected = index == selected_index;
        let prefix = if selected {
            style::cyan("  > ")
        } else {
            "    ".to_string()
        };
        let label = if selected {
            style::inverse(&option.label)
        } else {
            option.label.clone()
        };
        lines.push(format!("{prefix}{label}"));
    }
    lines.push(style::dim(&format!("  {help_text}")));
    lines
}

struct RawModeGuard;

impl RawModeGuard {
    fn enable() -> std::io::Result<RawModeGuard> {
        terminal::enable_raw_mode()?;
        Ok(RawModeGuard)
    }
}

impl Drop for RawModeGuard {
    fn drop(&mut self) {
        let _ = terminal::disable_raw_mode();
    }
}

fn prompt_arrow_menu<T: Clone>(config: &SelectConfig<T>, help_text: &str) -> std::io::Result<T> {
    let mut selected_index = config.default_index.min(config.options.len() - 1);
    let mut rendered_line_count = 0usize;
    let mut stdout = std::io::stdout();

    // Raw mode disables output post-processing, so lines need explicit \r\n.
    let guard = RawModeGuard::enable()?;

    let mut render =
        |selected_index: usize, rendered_line_count: &mut usize| -> std::io::Result<()> {
            let lines = render_menu_block(
                &config.title,
                config.current_value.as_deref(),
                &config.options,
                selected_index,
                help_text,
            );
            let mut out = String::new();
            if *rendered_line_count > 0 {
                out.push_str(&format!("\x1b[{}A\r\x1b[0J", *rendered_line_count));
            }
            out.push_str(&lines.join("\r\n"));
            out.push_str("\r\n");
            stdout.write_all(out.as_bytes())?;
            stdout.flush()?;
            *rendered_line_count = lines.len();
            Ok(())
        };

    render(selected_index, &mut rendered_line_count)?;

    loop {
        let event = crossterm::event::read()?;
        let Event::Key(key) = event else { continue };
        if key.kind == KeyEventKind::Release {
            continue;
        }
        match (key.code, key.modifiers) {
            (KeyCode::Char('c'), KeyModifiers::CONTROL) => {
                drop(guard);
                std::process::exit(1);
            }
            (KeyCode::Up, _) => {
                selected_index = selected_index.saturating_sub(1);
                render(selected_index, &mut rendered_line_count)?;
            }
            (KeyCode::Down, _) => {
                selected_index = (selected_index + 1).min(config.options.len() - 1);
                render(selected_index, &mut rendered_line_count)?;
            }
            (KeyCode::Enter, _) => {
                return Ok(config.options[selected_index].value.clone());
            }
            _ => {}
        }
    }
}

pub fn prompt_select<T: Clone>(config: SelectConfig<T>) -> std::io::Result<T> {
    let help_text = config
        .help_text
        .clone()
        .unwrap_or_else(|| "Use ↑/↓ to move, Enter to select, Ctrl+C to cancel".to_string());
    if config.options.is_empty() {
        return Err(std::io::Error::other(
            "prompt_select requires at least one option",
        ));
    }
    let default_index = config.default_index.min(config.options.len() - 1);

    if input_is_interactive(config.input) {
        return prompt_arrow_menu(&config, &help_text);
    }

    loop {
        println!();
        println!("{}", style::bold(&config.title));
        if let Some(current) = &config.current_value {
            println!("  Current: {}", style::cyan(current));
        }
        for (index, option) in config.options.iter().enumerate() {
            if let Some(group) = heading_before(&config.options, index) {
                println!("{}", group_heading(group));
            }
            println!("  {}) {}", index + 1, option.label);
        }

        let answer = ask(
            &format!("Select option [default: {}]: ", default_index + 1),
            config.input,
        )?
        .trim()
        .to_lowercase();

        if answer.is_empty() {
            return Ok(config.options[default_index].value.clone());
        }

        if let Ok(numeric) = answer.parse::<usize>() {
            if numeric >= 1 && numeric <= config.options.len() {
                return Ok(config.options[numeric - 1].value.clone());
            }
        }

        if let Some((_, value)) = config
            .fallback_aliases
            .iter()
            .find(|(alias, _)| alias == &answer)
        {
            return Ok(value.clone());
        }

        println!("{}", style::yellow("Please choose a valid option."));
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_heading_opens_each_run_of_a_group_and_is_not_an_option() {
        let options = vec![
            opt("Keep current selection", 0),
            opt_in("Claude", "opus", 1),
            opt_in("Claude", "sonnet", 2),
            opt_in("OpenAI", "gpt", 3),
        ];
        let lines = render_menu_block("Pick", None, &options, 1, "help");
        let text: Vec<String> = lines.iter().map(|line| line.replace('\x1b', "")).collect();
        let headings = text.iter().filter(|line| line.contains("── ")).count();
        assert_eq!(
            headings, 2,
            "one heading per group, none for the ungrouped row: {text:?}"
        );
        assert!(text.iter().any(|line| line.contains("── Claude")));
        assert!(text.iter().any(|line| line.contains("── OpenAI")));
        // title + blank + 4 options + 2 headings + help
        assert_eq!(lines.len(), 9);
        assert_eq!(heading_before(&options, 0), None);
        assert_eq!(
            heading_before(&options, 2),
            None,
            "same group as the row above"
        );
    }
}
