mod band;
mod claude;
mod cli;
mod commands;
mod config;
mod fmt;
mod http;
mod launch;
mod login;
mod mcp;
mod orchestrator;
mod organizations;
mod platform;
mod process;
mod readiness;
mod release;
mod skills;
mod teams;
mod testutil;
mod ui;
mod urls;
mod version;

fn main() {
    let argv: Vec<String> = std::env::args().collect();
    if argv.get(1).map(String::as_str) == Some("__provider-token") {
        match launch::codex_app::provider_token(&argv[2..]) {
            Ok(token) => {
                println!("{token}");
                return;
            }
            Err(message) => {
                eprintln!("{message}");
                std::process::exit(1);
            }
        }
    }

    // `launch` bypasses clap entirely: known launch flags are extracted
    // wherever they appear and everything else passes through to the agent
    // verbatim — semantics clap cannot express (see launch/args.rs).
    if argv.get(1).map(String::as_str) == Some("launch") {
        launch::run(&argv[2..]);
    }

    cli::run(argv);
}
