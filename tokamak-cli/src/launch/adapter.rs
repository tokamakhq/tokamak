// Port of lib/launch/agent-adapter.ts — the small registry that lets the four
// launch paths (claude/codex/pi/opencode) share one install/spawn spine.

/// Agent backends `tokamak launch` knows how to install and spawn.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
#[allow(dead_code)] // Claude is pinned separately; the variant documents the registry
pub enum AgentName {
    Claude,
    Codex,
    Pi,
    Opencode,
    Copilot,
    Deepseek,
    Droid,
}

pub struct AgentInstall {
    pub pkg: &'static str,
    pub bin: &'static str,
    /// The exact npm version installed when the client is missing, so a fresh
    /// machine does not pick up whatever `latest` is that day. An existing
    /// install is never changed. Bump with the upstream release after
    /// checking it still launches; see the tokamak-tool-integration skill.
    pub version: &'static str,
}

/// The npm package + binary for a non-Claude agent (single source of truth for
/// ensure_agent_installed). Claude is version-pinned/reconciled separately
/// (see claude/pin.rs) rather than installed on demand.
///
/// Pins other than Codex's were npm `latest` on 2026-11-10.
pub fn agent_install(name: AgentName) -> AgentInstall {
    match name {
        AgentName::Codex => AgentInstall {
            pkg: "@openai/codex",
            bin: "codex",
            version: super::client_versions::CODEX_CLI_PINNED_VERSION,
        },
        AgentName::Pi => AgentInstall {
            pkg: "@earendil-works/pi-coding-agent",
            bin: "pi",
            version: "1.5.1",
        },
        AgentName::Opencode => AgentInstall {
            pkg: "opencode-ai",
            bin: "opencode",
            version: "1.19.5",
        },
        AgentName::Droid => AgentInstall {
            pkg: "droid",
            bin: "droid",
            version: "1.6.1",
        },
        AgentName::Deepseek => AgentInstall {
            pkg: "@deepseek-ai/dsh",
            bin: "dsh",
            // DeepSeek publishes only release candidates; this is npm `latest`.
            version: "0.2.2-rc.1",
        },
        AgentName::Copilot => AgentInstall {
            pkg: "@github/copilot",
            bin: "copilot",
            version: "1.0.108",
        },
        AgentName::Claude => {
            unreachable!("agent \"claude\" has no install descriptor (pinned separately)")
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn every_installed_agent_is_pinned_to_an_exact_version() {
        for name in [
            AgentName::Codex,
            AgentName::Pi,
            AgentName::Opencode,
            AgentName::Copilot,
            AgentName::Deepseek,
            AgentName::Droid,
        ] {
            let install = agent_install(name);
            assert!(
                crate::process::is_safe_version(install.version)
                    && install.version.starts_with(|c: char| c.is_ascii_digit()),
                "{} must pin an exact version, got {:?}",
                install.pkg,
                install.version
            );
        }
    }
}
