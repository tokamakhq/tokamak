// Port of parseClaudeLaunchArgs + REMOVED_FLAGS from commands/launch.ts —
// the hand-rolled launch argv parser. `tokamak launch` bypasses clap entirely
// (main.rs pre-dispatches), exactly like the TS bypassed commander via
// allowUnknownOption + passThroughOptions: known launch flags are extracted
// wherever they appear before a bare `--`, everything else passes through to
// the agent verbatim.

#[derive(Debug, Clone, Default, PartialEq)]
pub struct ClaudeLaunchOptions {
    pub model_selection: bool,
    pub advanced_mode: bool,
    pub native: bool,
    pub tokamak: bool,
    pub agent_type: Option<String>,
    pub model: Option<String>,
    /// Bare `--model` with no value: interactively pick from the routed catalog.
    pub model_picker: bool,
    pub no_install_skills: bool,
    pub check: bool,
    pub debug: bool,
    /// Override the pinned Claude Code version (also via TOKAMAK_CLAUDE_VERSION).
    pub claude_version: Option<String>,
    /// Skip Claude Code version reconcile; use whatever is installed.
    pub no_pin_claude: bool,
    /// Raw `--tag` values in order (repeatable, each may be a comma list);
    /// normalised once by `telemetry::init_attribution`. Any agent.
    pub tags: Vec<String>,
    /// `--no-capture` (off) or `--capture=off|metadata`. Any agent.
    pub capture: Option<super::telemetry::CaptureMode>,
}

#[derive(Debug, Default, PartialEq)]
pub struct ParsedLaunchArgs {
    pub passthrough_args: Vec<String>,
    pub launch_options: ClaudeLaunchOptions,
    pub errors: Vec<String>,
}

// Flags that used to select a client-side agent pool or attach a board issue to
// the session. The pool is now a server-side credential source, so its flags
// explain that; the issue flags are plain removals. Either
// way: fail fast with the reason instead of silently leaking the flag into
// the agent's own argv.
const REMOVED_FLAGS: [(&str, bool, &str); 9] = [
    (
        "--pool",
        false,
        "the Claude Pool is server-side now: when your organization enables it, launches through the Tokamak API router are served on it automatically. Drop the flag.",
    ),
    (
        "--pool-suffix",
        true,
        "the Claude Pool is server-side now: when your organization enables it, launches through the Tokamak API router are served on it automatically. Drop the flag.",
    ),
    (
        "--issue",
        true,
        "board issue integration has been removed from the CLI.",
    ),
    (
        "--new-issue",
        true,
        "board issue integration has been removed from the CLI.",
    ),
    (
        "--no-issue",
        false,
        "board issue integration has been removed from the CLI.",
    ),
    (
        "--pick-issue",
        false,
        "board issue integration has been removed from the CLI.",
    ),
    (
        "--no-sync",
        false,
        "board issue integration has been removed from the CLI.",
    ),
    (
        "--no-track",
        false,
        "session tracking has been removed from the CLI.",
    ),
    (
        "--private",
        false,
        "session tracking has been removed from the CLI.",
    ),
];

#[allow(dead_code)] // exercised by the ported launch-command test spec
pub fn parse_claude_launch_args(tool: &str, command_args: &[String]) -> ParsedLaunchArgs {
    let without_tool: &[String] = match command_args.first() {
        Some(first) if first == tool => &command_args[1..],
        _ => command_args,
    };
    parse_core(without_tool, false).1
}

/// Parse a full `tokamak launch …` invocation: the first token that is not a
/// recognized launch flag (or a flag's value) and doesn't start with `-`
/// becomes the tool, mirroring commander's positional handling under
/// enablePositionalOptions + passThroughOptions.
pub fn parse_launch_invocation(args: &[String]) -> (Option<String>, ParsedLaunchArgs) {
    parse_core(args, true)
}

fn parse_core(without_tool: &[String], extract_tool: bool) -> (Option<String>, ParsedLaunchArgs) {
    let separator_index = without_tool.iter().position(|arg| arg == "--");
    let (before_separator, after_separator) = match separator_index {
        Some(index) => (&without_tool[..index], &without_tool[index + 1..]),
        None => (without_tool, &[] as &[String]),
    };

    let mut tool: Option<String> = None;
    let mut options = ClaudeLaunchOptions::default();
    let mut passthrough_args: Vec<String> = Vec::new();
    let mut errors: Vec<String> = Vec::new();

    // Commander accepted both `--flag value` and `--flag=value`; matching
    // tokens exactly would drop the whole `--model=foo` token into passthrough,
    // silently ignoring the pin and handing the agent a foreign argument. Split
    // the equals form up front so the match arms below see the bare flag, and
    // remember the inline value so a flag can take it without consuming the
    // next token.
    let mut i = 0;
    while i < before_separator.len() {
        let token = before_separator[i].as_str();
        let (arg, inline_value) = match token.split_once('=') {
            Some((flag, value)) if flag.starts_with("--") && flag.len() > 2 => {
                (flag, Some(value.to_string()))
            }
            _ => (token, None),
        };

        if let Some((_, takes_value, reason)) =
            REMOVED_FLAGS.iter().find(|(flag, _, _)| *flag == arg)
        {
            if *takes_value && inline_value.is_none() && i + 1 < before_separator.len() {
                i += 1;
            }
            errors.push(format!("Unknown option '{arg}' — {reason}"));
            i += 1;
            continue;
        }

        match arg {
            "--model-selection" => options.model_selection = true,
            "--advanced-mode" | "--advance-mode" => options.advanced_mode = true,
            "--native" => options.native = true,
            "--tokamak" => options.tokamak = true,
            // Single-dash forms were never valid; they used to leak into the
            // agent's argv. Fail fast with the canonical guidance instead.
            "-pool" => errors.push(
                "Unknown option '-pool'. The Claude Pool is server-side now and applied automatically. Drop the flag."
                    .to_string(),
            ),
            "-model-selection" | "-advanced-mode" | "-advance-mode" | "-native" | "-tokamak" => {
                errors.push(format!("Unknown option '{arg}' — use '-{arg}'."));
            }
            "--agent-type" => match inline_value {
                Some(value) => options.agent_type = Some(value),
                None => {
                    if i + 1 < before_separator.len() {
                        i += 1;
                        options.agent_type = Some(before_separator[i].clone());
                    }
                }
            },
            "--model" => match inline_value {
                // `--model=` with an empty value is a value, not a picker
                // request — commander treated it the same way.
                Some(value) => options.model = Some(value),
                // Value is optional: a bare `--model` opens the interactive
                // picker for the routed catalog.
                None => match before_separator.get(i + 1) {
                    Some(next) if !next.starts_with('-') => {
                        i += 1;
                        options.model = Some(before_separator[i].clone());
                    }
                    _ => options.model_picker = true,
                },
            },
            "--no-install-skills" => options.no_install_skills = true,
            "--claude-version" => match inline_value {
                Some(value) => options.claude_version = Some(value),
                None => {
                    if i + 1 < before_separator.len() {
                        i += 1;
                        options.claude_version = Some(before_separator[i].clone());
                    }
                }
            },
            "--no-pin-claude" => options.no_pin_claude = true,
            "--tag" => match inline_value {
                Some(value) => options.tags.push(value),
                None => {
                    if i + 1 < before_separator.len() {
                        i += 1;
                        options.tags.push(before_separator[i].clone());
                    } else {
                        errors.push("Option '--tag' needs a value: --tag <tag>".to_string());
                    }
                }
            },
            "--no-capture" => options.capture = Some(super::telemetry::CaptureMode::Off),
            "--capture" => {
                let value = match inline_value {
                    Some(value) => Some(value),
                    None if i + 1 < before_separator.len() => {
                        i += 1;
                        Some(before_separator[i].clone())
                    }
                    None => None,
                };
                match value.as_deref().and_then(super::telemetry::CaptureMode::parse) {
                    Some(mode) => options.capture = Some(mode),
                    None => errors.push(format!(
                        "Option '--capture' takes off or metadata, got '{}'",
                        value.unwrap_or_default()
                    )),
                }
            }
            "--check" => options.check = true,
            "--debug" => options.debug = true,
            _ => {
                // Unrecognised: hand the agent the token exactly as typed,
                // equals form included.
                if extract_tool && tool.is_none() && !token.starts_with('-') {
                    tool = Some(token.to_string());
                } else {
                    passthrough_args.push(token.to_string());
                }
            }
        }
        i += 1;
    }

    passthrough_args.extend(after_separator.iter().cloned());

    (
        tool,
        ParsedLaunchArgs {
            passthrough_args,
            launch_options: options,
            errors,
        },
    )
}

#[allow(dead_code)] // exercised by the ported launch-command test spec
pub fn get_passthrough_args(tool: &str, command_args: &[String]) -> Vec<String> {
    parse_claude_launch_args(tool, command_args).passthrough_args
}

#[cfg(test)]
mod tests {
    use super::*;

    fn args(list: &[&str]) -> Vec<String> {
        list.iter().map(|s| s.to_string()).collect()
    }

    // ── getPassthroughArgs ──────────────────────────────────────────

    #[test]
    fn removes_the_tool_argument_for_bare_launch() {
        assert!(get_passthrough_args("opencode", &args(&["opencode"])).is_empty());
    }

    #[test]
    fn removes_the_passthrough_separator_token() {
        assert_eq!(
            get_passthrough_args("opencode", &args(&["opencode", "--", "--help"])),
            args(&["--help"])
        );
    }

    #[test]
    fn keeps_normal_passthrough_flags() {
        assert_eq!(
            get_passthrough_args("claude", &args(&["claude", "-p", "hello"])),
            args(&["-p", "hello"])
        );
    }

    #[test]
    fn drops_tokamak_owned_flags_from_passthrough() {
        assert_eq!(
            get_passthrough_args(
                "claude",
                &args(&["claude", "--model-selection", "--", "--resume"])
            ),
            args(&["--resume"])
        );
        assert_eq!(
            get_passthrough_args(
                "claude",
                &args(&["claude", "--advanced-mode", "--", "--resume"])
            ),
            args(&["--resume"])
        );
        assert_eq!(
            get_passthrough_args("claude", &args(&["claude", "--native", "--", "--resume"])),
            args(&["--resume"])
        );
        assert_eq!(
            get_passthrough_args(
                "claude",
                &args(&["claude", "--pool", "--tokamak", "--", "--resume"])
            ),
            args(&["--resume"])
        );
    }

    #[test]
    fn keeps_tokamak_owned_flags_after_separator() {
        assert_eq!(
            get_passthrough_args("claude", &args(&["claude", "--", "--native", "--pool"])),
            args(&["--native", "--pool"])
        );
    }

    #[test]
    fn drops_value_taking_flags_and_their_values() {
        assert_eq!(
            get_passthrough_args(
                "claude",
                &args(&["claude", "--agent-type", "minimax", "--", "--resume"])
            ),
            args(&["--resume"])
        );
        assert_eq!(
            get_passthrough_args(
                "claude",
                &args(&[
                    "claude",
                    "--model",
                    "anthropic/claude-sonnet-4-5",
                    "--",
                    "--resume"
                ])
            ),
            args(&["--resume"])
        );
    }

    // ── parseClaudeLaunchArgs ───────────────────────────────────────

    #[test]
    fn recognizes_launch_mode_flags_after_the_tool_argument() {
        let result =
            parse_claude_launch_args("claude", &args(&["claude", "--native", "-p", "hello"]));
        assert_eq!(result.passthrough_args, args(&["-p", "hello"]));
        assert!(result.launch_options.native);
        assert!(result.errors.is_empty());
    }

    #[test]
    fn stops_interpreting_tokamak_flags_after_separator() {
        let result =
            parse_claude_launch_args("claude", &args(&["claude", "--native", "--", "--pool"]));
        assert_eq!(result.passthrough_args, args(&["--pool"]));
        assert!(result.launch_options.native);
        assert!(result.errors.is_empty());
    }

    #[test]
    fn recognizes_advanced_mode_aliases() {
        let result = parse_claude_launch_args(
            "claude",
            &args(&["claude", "--advance-mode", "-p", "hello"]),
        );
        assert_eq!(result.passthrough_args, args(&["-p", "hello"]));
        assert!(result.launch_options.advanced_mode);
        assert!(result.errors.is_empty());
    }

    #[test]
    fn rejects_single_dash_mode_flags_with_a_pointer_to_the_canonical_form() {
        for flag in [
            "-native",
            "-tokamak",
            "-model-selection",
            "-advanced-mode",
            "-advance-mode",
        ] {
            let result = parse_claude_launch_args("claude", &args(&["claude", flag]));
            assert_eq!(result.launch_options, ClaudeLaunchOptions::default());
            assert_eq!(
                result.errors,
                vec![format!("Unknown option '{flag}' — use '-{flag}'.")]
            );
        }

        let pool = parse_claude_launch_args("claude", &args(&["claude", "-pool"]));
        assert_eq!(pool.launch_options, ClaudeLaunchOptions::default());
        assert_eq!(
            pool.errors,
            vec![
                "Unknown option '-pool'. The Claude Pool is server-side now and applied automatically. Drop the flag."
                    .to_string()
            ]
        );
    }

    #[test]
    fn leaves_single_dash_pool_after_separator_as_passthrough() {
        let result = parse_claude_launch_args("claude", &args(&["claude", "--", "-pool"]));
        assert_eq!(result.passthrough_args, args(&["-pool"]));
        assert!(result.errors.is_empty());
    }

    #[test]
    fn treats_bare_model_as_the_interactive_picker_flag() {
        let valueless = parse_claude_launch_args("claude", &args(&["claude", "--model"]));
        assert!(valueless.launch_options.model_picker);
        assert!(valueless.launch_options.model.is_none());

        let before_flag =
            parse_claude_launch_args("claude", &args(&["claude", "--model", "--native"]));
        assert!(before_flag.launch_options.model_picker);
        assert!(before_flag.launch_options.native);

        let with_value = parse_claude_launch_args(
            "claude",
            &args(&["claude", "--model", "qwen/qwen3.6-35b-a3b"]),
        );
        assert!(!with_value.launch_options.model_picker);
        assert_eq!(
            with_value.launch_options.model.as_deref(),
            Some("qwen/qwen3.6-35b-a3b")
        );
    }

    #[test]
    fn recognizes_agent_type_flag_with_value() {
        let result =
            parse_claude_launch_args("claude", &args(&["claude", "--agent-type", "minimax"]));
        assert_eq!(result.launch_options.agent_type.as_deref(), Some("minimax"));
        assert!(!result.passthrough_args.contains(&"minimax".to_string()));
        assert!(!result
            .passthrough_args
            .contains(&"--agent-type".to_string()));
    }

    #[test]
    fn recognizes_model_flag_with_value() {
        let result = parse_claude_launch_args(
            "claude",
            &args(&["claude", "--model", "anthropic/claude-sonnet-4-5"]),
        );
        assert_eq!(
            result.launch_options.model.as_deref(),
            Some("anthropic/claude-sonnet-4-5")
        );
        assert!(!result
            .passthrough_args
            .contains(&"anthropic/claude-sonnet-4-5".to_string()));
        assert!(!result.passthrough_args.contains(&"--model".to_string()));
    }

    #[test]
    fn rejects_the_removed_pool_flags_and_swallows_their_values() {
        let suffix = parse_claude_launch_args(
            "claude",
            &args(&["claude", "--pool-suffix", "xwAA", "-p", "hi"]),
        );
        assert_eq!(suffix.launch_options, ClaudeLaunchOptions::default());
        assert_eq!(suffix.errors.len(), 1);
        assert!(suffix.errors[0].contains("--pool-suffix"));
        assert_eq!(suffix.passthrough_args, args(&["-p", "hi"]));

        let pool = parse_claude_launch_args("claude", &args(&["claude", "--pool", "-p", "hi"]));
        assert_eq!(pool.errors.len(), 1);
        assert_eq!(pool.passthrough_args, args(&["-p", "hi"]));
    }

    #[test]
    fn rejects_the_removed_issue_and_tracking_flags() {
        let cases: [(&str, &[&str]); 7] = [
            ("--issue", &["ISS-1"]),
            ("--new-issue", &["a title"]),
            ("--no-issue", &[]),
            ("--pick-issue", &[]),
            ("--no-sync", &[]),
            ("--no-track", &[]),
            ("--private", &[]),
        ];
        for (flag, extra) in cases {
            let mut input = vec!["claude", flag];
            input.extend(extra);
            input.extend(["-p", "hi"]);
            let result = parse_claude_launch_args("claude", &args(&input));
            assert_eq!(result.launch_options, ClaudeLaunchOptions::default());
            assert_eq!(result.errors.len(), 1, "{flag}");
            assert!(result.errors[0].contains(flag));
            assert_eq!(result.passthrough_args, args(&["-p", "hi"]));
        }
    }

    #[test]
    fn leaves_pool_suffix_after_separator_as_passthrough() {
        let result =
            parse_claude_launch_args("claude", &args(&["claude", "--", "--pool-suffix", "xwAA"]));
        assert!(result.errors.is_empty());
        assert_eq!(result.passthrough_args, args(&["--pool-suffix", "xwAA"]));
    }

    #[test]
    fn recognizes_claude_version_flag_with_value() {
        let result = parse_claude_launch_args(
            "claude",
            &args(&["claude", "--claude-version", "2.1.153", "-p", "hi"]),
        );
        assert_eq!(
            result.launch_options.claude_version.as_deref(),
            Some("2.1.153")
        );
        assert_eq!(result.passthrough_args, args(&["-p", "hi"]));
    }

    #[test]
    fn recognizes_no_pin_claude_as_a_boolean_flag() {
        let result =
            parse_claude_launch_args("claude", &args(&["claude", "--no-pin-claude", "-p", "hi"]));
        assert!(result.launch_options.no_pin_claude);
        assert_eq!(result.passthrough_args, args(&["-p", "hi"]));
    }

    #[test]
    fn leaves_claude_version_after_separator_as_passthrough() {
        let result = parse_claude_launch_args(
            "claude",
            &args(&["claude", "--", "--claude-version", "9.9.9"]),
        );
        assert!(result.launch_options.claude_version.is_none());
        assert_eq!(
            result.passthrough_args,
            args(&["--claude-version", "9.9.9"])
        );
    }

    #[test]
    fn passes_agent_type_and_model_through_after_separator() {
        let result = parse_claude_launch_args(
            "claude",
            &args(&[
                "claude",
                "--",
                "--agent-type",
                "minimax",
                "--model",
                "test-model",
            ]),
        );
        assert!(result.launch_options.agent_type.is_none());
        assert!(result.launch_options.model.is_none());
        for expected in ["--agent-type", "minimax", "--model", "test-model"] {
            assert!(result.passthrough_args.contains(&expected.to_string()));
        }
    }

    #[test]
    fn accepts_the_equals_form_of_value_taking_flags() {
        // Commander parsed `--flag=value`; matching tokens exactly used to drop
        // the whole token into passthrough, silently ignoring the pin.
        let result = parse_claude_launch_args(
            "claude",
            &args(&["claude", "--model=qwen/qwen3.6-35b-a3b", "-p", "hi"]),
        );
        assert_eq!(
            result.launch_options.model.as_deref(),
            Some("qwen/qwen3.6-35b-a3b")
        );
        assert!(!result.launch_options.model_picker);
        assert_eq!(result.passthrough_args, args(&["-p", "hi"]));

        let result =
            parse_claude_launch_args("claude", &args(&["claude", "--agent-type=minimax", "-p"]));
        assert_eq!(result.launch_options.agent_type.as_deref(), Some("minimax"));
        assert_eq!(result.passthrough_args, args(&["-p"]));

        let result =
            parse_claude_launch_args("claude", &args(&["claude", "--claude-version=2.1.153"]));
        assert_eq!(
            result.launch_options.claude_version.as_deref(),
            Some("2.1.153")
        );
        assert!(result.passthrough_args.is_empty());
    }

    #[test]
    fn equals_form_still_finds_the_tool_and_removed_flags() {
        // A tool positional after an equals-form flag must still be the tool,
        // not swallowed as that flag's value.
        let (tool, parsed) =
            parse_launch_invocation(&args(&["--model=some/model", "claude", "-p", "hi"]));
        assert_eq!(tool.as_deref(), Some("claude"));
        assert_eq!(parsed.launch_options.model.as_deref(), Some("some/model"));
        assert_eq!(parsed.passthrough_args, args(&["-p", "hi"]));

        // Removed flags fail fast in the equals form too, and must not eat the
        // following token as their value.
        let result = parse_claude_launch_args(
            "claude",
            &args(&["claude", "--pool-suffix=xwAA", "-p", "hi"]),
        );
        assert_eq!(result.errors.len(), 1);
        assert!(result.errors[0].contains("--pool-suffix"));
        assert_eq!(result.passthrough_args, args(&["-p", "hi"]));
    }

    #[test]
    fn equals_tokens_the_parser_does_not_own_pass_through_verbatim() {
        // An agent flag that happens to use the equals form must reach the
        // agent exactly as typed.
        let result = parse_claude_launch_args(
            "claude",
            &args(&["claude", "--settings=/tmp/s.json", "--", "--other=1"]),
        );
        assert!(result.errors.is_empty());
        assert_eq!(
            result.passthrough_args,
            args(&["--settings=/tmp/s.json", "--other=1"])
        );
    }

    #[test]
    fn handles_agent_type_and_model_together() {
        let result = parse_claude_launch_args(
            "claude",
            &args(&[
                "claude",
                "--agent-type",
                "claude",
                "--model",
                "anthropic/claude-sonnet-4-5",
            ]),
        );
        assert_eq!(result.launch_options.agent_type.as_deref(), Some("claude"));
        assert_eq!(
            result.launch_options.model.as_deref(),
            Some("anthropic/claude-sonnet-4-5")
        );
        assert!(result.passthrough_args.is_empty());
    }

    #[test]
    fn collects_repeated_and_equals_form_tags_for_any_agent() {
        let (tool, parsed) = parse_launch_invocation(&args(&[
            "codex",
            "--tag",
            "exp-42",
            "--tag=team:robotics,task:pick",
            "exec",
            "hi",
        ]));
        assert_eq!(tool.as_deref(), Some("codex"));
        assert_eq!(
            parsed.launch_options.tags,
            args(&["exp-42", "team:robotics,task:pick"])
        );
        // Codex's own `-p` is --profile; a native subcommand is the realistic tail.
        assert_eq!(parsed.passthrough_args, args(&["exec", "hi"]));
        assert!(parsed.errors.is_empty());
    }

    #[test]
    fn a_tag_after_the_separator_belongs_to_the_agent() {
        let result = parse_claude_launch_args("claude", &args(&["claude", "--", "--tag", "x"]));
        assert!(result.launch_options.tags.is_empty());
        assert_eq!(result.passthrough_args, args(&["--tag", "x"]));
    }

    #[test]
    fn a_bare_trailing_tag_is_an_error_not_a_passthrough() {
        let result = parse_claude_launch_args("claude", &args(&["claude", "--tag"]));
        assert_eq!(result.errors.len(), 1);
        assert!(result.errors[0].contains("--tag"));
        assert!(result.passthrough_args.is_empty());
    }

    #[test]
    fn parses_the_capture_opt_outs() {
        use super::super::telemetry::CaptureMode;
        let off = parse_claude_launch_args("claude", &args(&["claude", "--no-capture"]));
        assert_eq!(off.launch_options.capture, Some(CaptureMode::Off));
        let metadata =
            parse_claude_launch_args("claude", &args(&["claude", "--capture=metadata", "-p"]));
        assert_eq!(metadata.launch_options.capture, Some(CaptureMode::Metadata));
        assert_eq!(metadata.passthrough_args, args(&["-p"]));
        let spaced = parse_claude_launch_args("claude", &args(&["claude", "--capture", "OFF"]));
        assert_eq!(spaced.launch_options.capture, Some(CaptureMode::Off));
        let bad = parse_claude_launch_args("claude", &args(&["claude", "--capture=full"]));
        assert_eq!(bad.launch_options.capture, None);
        assert_eq!(bad.errors.len(), 1);
        assert!(bad.errors[0].contains("off or metadata"));
    }
}
