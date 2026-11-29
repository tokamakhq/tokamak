// Port of commands/completion.ts. The TS walked the commander tree with a
// hand-written generator; completions are regenerated on every shell startup
// via `eval "$(tokamak completion zsh)"`, so the script shape is not a frozen
// contract — clap_complete produces richer completions from the same tree.

use clap_complete::Shell;

pub fn run_completion(shell: &str, name: Option<&str>) {
    let shell = match shell {
        "zsh" => Shell::Zsh,
        "bash" => Shell::Bash,
        other => {
            eprintln!("Unsupported shell: {other}. Use 'zsh' or 'bash'.");
            std::process::exit(1);
        }
    };
    let mut command = crate::cli::build_command();
    // Default to the band's own command name so `eval "$(tokamak-stag completion zsh)"`
    // completes `tokamak-stag`, not `tokamak`.
    let bin_name = name
        .unwrap_or_else(|| crate::band::current().cli_name())
        .to_string();
    clap_complete::generate(shell, &mut command, bin_name, &mut std::io::stdout());
}
