// Port of lib/embedded-skills.ts + lib/skill-installer.ts. The skill content
// is embedded at compile time (the successor to generate-embedded.ts).

use std::path::PathBuf;

use sha2::{Digest, Sha256};

use crate::platform::home_dir;
use crate::ui::logger::{log_step_quiet, StepStatus};

/// skills/tokamak_cli/SKILL.md, embedded verbatim into the binary.
pub const EMBEDDED_TOKAMAK_CLI_SKILL: &str = include_str!("../skills/tokamak_cli/SKILL.md");

const CLAUDE_SKILL_DIR_NAME: &str = "tokamak-cli";
const HASH_FILENAME: &str = ".tokamak-version";

// Hex, matching the TS crypto digest("hex") so existing .tokamak-version hash
// files stay valid across the rewrite.
fn hash_content_hex(content: &str) -> String {
    Sha256::digest(content.as_bytes())
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect()
}

pub fn claude_skill_dir() -> PathBuf {
    home_dir()
        .join(".claude")
        .join("skills")
        .join(CLAUDE_SKILL_DIR_NAME)
}

/// Installs the tokamak-cli Claude skill into the user's global skill
/// directory (`~/.claude/skills/tokamak-cli/SKILL.md`). Idempotent: only
/// rewrites when the embedded content changes. Fails silently — never blocks
/// launch.
pub fn install_tokamak_skill_for_claude() {
    let content = EMBEDDED_TOKAMAK_CLI_SKILL;
    let skill_dir = claude_skill_dir();
    let skill_file = skill_dir.join("SKILL.md");
    let hash_file = skill_dir.join(HASH_FILENAME);
    let content_hash = hash_content_hex(content);

    let install = || -> std::io::Result<()> {
        if skill_file.exists() && hash_file.exists() {
            let existing = std::fs::read_to_string(&hash_file)?;
            if existing.trim() == content_hash {
                log_step_quiet("Tokamak CLI skill — up to date", StepStatus::Done);
                return Ok(());
            }
        }
        std::fs::create_dir_all(&skill_dir)?;
        std::fs::write(&skill_file, content)?;
        std::fs::write(&hash_file, &content_hash)?;
        log_step_quiet(
            &format!("Install Tokamak CLI skill — {}", skill_file.display()),
            StepStatus::Done,
        );
        Ok(())
    };
    if install().is_err() {
        log_step_quiet("Install Tokamak CLI skill — skipped", StepStatus::Done);
    }
}

/// Installs a namespaced Codex skill without replacing global instructions.
pub fn install_tokamak_skill_for_codex(codex_home: &std::path::Path) {
    let dir = codex_home.join("skills").join("tokamak-cli");
    let install = || -> std::io::Result<()> {
        std::fs::create_dir_all(&dir)?;
        let path = dir.join("SKILL.md");
        // Preserve an existing user-maintained skill too. Version updates are explicit.
        use std::io::Write;
        match std::fs::OpenOptions::new()
            .write(true)
            .create_new(true)
            .open(&path)
        {
            Ok(mut file) => file.write_all(EMBEDDED_TOKAMAK_CLI_SKILL.as_bytes())?,
            Err(e) if e.kind() == std::io::ErrorKind::AlreadyExists => return Ok(()),
            Err(e) => return Err(e),
        }
        log_step_quiet(
            &format!("Install Tokamak CLI skill — {}", path.display()),
            StepStatus::Done,
        );
        Ok(())
    };
    if install().is_err() {
        log_step_quiet("Install Tokamak CLI skill — skipped", StepStatus::Done);
    }
}
#[cfg(test)]
fn strip_frontmatter(md: &str) -> String {
    if !md.starts_with("---") {
        return md.to_string();
    }
    let Some(end) = md[3..].find("\n---").map(|i| i + 3) else {
        return md.to_string();
    };
    let after_frontmatter = &md[end + 4..];
    // Strip the leading whitespace run through its last newline, like the TS
    // /^\s*\n/ replace (which greedily eats blank lines).
    let ws_len = after_frontmatter.len() - after_frontmatter.trim_start().len();
    let leading = &after_frontmatter[..ws_len];
    match leading.rfind('\n') {
        Some(last_newline) => after_frontmatter[last_newline + 1..].to_string(),
        None => after_frontmatter.to_string(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn embedded_skill_carries_the_frontmatter_and_reference() {
        assert!(EMBEDDED_TOKAMAK_CLI_SKILL.starts_with("---"));
        assert!(EMBEDDED_TOKAMAK_CLI_SKILL.contains("name: tokamak-cli"));
        assert!(EMBEDDED_TOKAMAK_CLI_SKILL.contains("tokamak launch claude"));
    }

    #[test]
    fn strips_frontmatter_for_codex_agents_md() {
        let stripped = strip_frontmatter("---\nname: x\n---\n\n# Body\n");
        assert_eq!(stripped, "# Body\n");
        assert_eq!(strip_frontmatter("no frontmatter"), "no frontmatter");
    }

    #[test]
    fn hex_hash_matches_the_node_crypto_format() {
        // sha256("abc") well-known vector.
        assert_eq!(
            hash_content_hex("abc"),
            "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
        );
    }
}

#[cfg(test)]
mod codex_preservation_tests {
    #[test]
    fn installation_preserves_instructions_and_existing_skill() {
        let home = tempfile::tempdir().unwrap();
        let agents = home.path().join("AGENTS.md");
        std::fs::write(&agents, "user instructions").unwrap();
        super::install_tokamak_skill_for_codex(home.path());
        let skill = home.path().join("skills/tokamak-cli/SKILL.md");
        assert!(skill.exists());
        std::fs::write(&skill, "user skill edit").unwrap();
        super::install_tokamak_skill_for_codex(home.path());
        assert_eq!(
            std::fs::read_to_string(agents).unwrap(),
            "user instructions"
        );
        assert_eq!(std::fs::read_to_string(skill).unwrap(), "user skill edit");
    }
}
