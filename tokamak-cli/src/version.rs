// FROZEN CONTRACT: the independent CLI publisher (tokamak-cli-release.yml,
// via scripts/cli-assets.py) reads the exact
// CLAUDE_CODE_PINNED_VERSION constant out of this file by regex to stamp the
// manifest's claude_code_version. Keep the constant name and the quoted
// version literal on one line.

pub const CLI_NAME: &str = "tokamak";
pub const CLI_DESCRIPTION: &str =
    "Tokamak CLI — auth, usage, and agent launchers for the Tokamak AI API router";

/// Resolved at build time: the TOKAMAK_CLI_VERSION env var (release tag) when
/// set, else Cargo.toml's version. See build.rs.
pub const CLI_VERSION: &str = env!("TOKAMAK_CLI_VERSION_RESOLVED");

// Pinned Claude Code (`@anthropic-ai/claude-code`) version the CLI installs and
// reconciles to. This is the baked-in fallback / repo source of truth; at
// runtime it can be overridden by the server manifest's `claude_code_version`
// field (see src/claude/pin.rs). Bumping this constant is the durable way
// to advance the pin. A Tokamak-vetted version (between the npm `stable` and
// `latest` tags); check candidates with `npm view @anthropic-ai/claude-code dist-tags`.
pub const CLAUDE_CODE_PINNED_VERSION: &str = "2.1.321";

// ISO-8601 UTC timestamp stamped at build time by build.rs. Empty in dev
// builds (`cargo run`) — only populated when TOKAMAK_CLI_VERSION is set.
pub const CLI_BUILD_DATE: &str = env!("TOKAMAK_CLI_BUILD_DATE");
