// Build-time metadata stamping — the successor to inject-build-info.ts.
//
// Release workflows set TOKAMAK_CLI_VERSION (the git tag); dev builds fall
// back to Cargo.toml's version and an empty build date, mirroring the TS
// behavior where CLI_BUILD_DATE was only populated in compiled binaries.
// Unlike inject-build-info.ts this never rewrites checked-in sources.

fn main() {
    println!("cargo:rerun-if-env-changed=TOKAMAK_CLI_VERSION");
    println!("cargo:rerun-if-env-changed=TOKAMAK_CLI_BAND");

    // Compiled-in deployment band (`prod` | `dev` | `stag`), see src/band.rs.
    // Unset (every local `cargo build`) means prod — the historical behaviour.
    // The band workflows set it so a `tokamak-stag-*` release binary targets
    // staging even before it is renamed; a runtime TOKAMAK_BAND or an explicit
    // `tokamak-<band>` binary name still wins over this default.
    let band = std::env::var("TOKAMAK_CLI_BAND")
        .ok()
        .map(|b| b.trim().to_ascii_lowercase())
        .unwrap_or_default();
    match band.as_str() {
        "" | "prod" | "dev" | "stag" => {}
        other => panic!("TOKAMAK_CLI_BAND must be prod, dev or stag (got {other:?})"),
    }
    println!("cargo:rustc-env=TOKAMAK_CLI_BAND_DEFAULT={band}");

    let version_override = std::env::var("TOKAMAK_CLI_VERSION")
        .ok()
        .map(|v| v.trim().trim_start_matches(['v', 'V']).to_string())
        .filter(|v| !v.is_empty());

    let version = version_override
        .clone()
        .unwrap_or_else(|| env!("CARGO_PKG_VERSION").to_string());
    println!("cargo:rustc-env=TOKAMAK_CLI_VERSION_RESOLVED={version}");

    // ISO-8601 UTC with milliseconds, e.g. 2026-08-22T04:38:40.548Z — the same
    // shape Date.prototype.toISOString() produced.
    let build_date = if version_override.is_some() {
        chrono::Utc::now()
            .format("%Y-%m-%dT%H:%M:%S%.3fZ")
            .to_string()
    } else {
        String::new()
    };
    println!("cargo:rustc-env=TOKAMAK_CLI_BUILD_DATE={build_date}");
}
