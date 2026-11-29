# Tokamak CLI E2E Tests

Cross-platform end-to-end tests for the Tokamak CLI — verifying build, install, launch, and setup flows on both **Windows** and **macOS/Linux**.

## Structure

```
tests/e2e/cli/
├── README.md
├── run-tests.ps1          # Windows test runner (PowerShell)
├── run-tests.sh           # macOS/Linux test runner (Bash)
├── helpers/
│   ├── test-framework.ps1 # PowerShell test helpers
│   └── test-framework.sh  # Bash test helpers
├── build/
│   ├── build-test.ps1     # Build verification (Windows)
│   └── build-test.sh      # Build verification (macOS/Linux)
├── install/
│   ├── install-test.ps1   # Install verification (Windows)
│   └── install-test.sh    # Install verification (macOS/Linux)
├── commands/
│   ├── version-test.ps1   # Version command tests (Windows)
│   ├── version-test.sh    # Version command tests (macOS/Linux)
│   ├── config-test.ps1    # Config commands tests (Windows)
│   ├── config-test.sh     # Config commands tests (macOS/Linux)
│   ├── auth-test.ps1      # Auth flow tests (Windows)
│   ├── auth-test.sh       # Auth flow tests (macOS/Linux)
│   ├── run-test.ps1       # Launch command tests (Windows)
│   ├── run-test.sh        # Launch command tests (macOS/Linux)
│   ├── pm-test.ps1        # Project management tests (Windows)
│   ├── pm-test.sh         # Project management tests (macOS/Linux)
│   ├── skills-test.ps1    # Skills command tests (Windows)
│   ├── skills-test.sh     # Skills command tests (macOS/Linux)
│   ├── usage-test.ps1     # Usage command tests (Windows)
│   ├── usage-test.sh      # Usage command tests (macOS/Linux)
│   ├── agent-pool-test.sh # Agent Pool command tests (macOS/Linux)
│   ├── log-toggle-test.ps1 # Log toggle tests (Windows)
│   ├── log-toggle-test.sh  # Log toggle tests (macOS/Linux)
│   ├── update-test.ps1    # Update command tests (Windows)
│   └── update-test.sh     # Update command tests (macOS/Linux)
└── setup/
    ├── setup-test.ps1     # Full setup flow (Windows)
    └── setup-test.sh      # Full setup flow (macOS/Linux)
```

## Running

### Windows (PowerShell)

```powershell
cd tests/e2e/cli
.\run-tests.ps1
# Run specific suite:
.\run-tests.ps1 -Suite build
.\run-tests.ps1 -Suite install
.\run-tests.ps1 -Suite commands
.\run-tests.ps1 -Suite setup
```

### macOS / Linux (Bash)

```bash
cd tests/e2e/cli
chmod +x run-tests.sh
./run-tests.sh
# Run specific suite:
./run-tests.sh --suite build
./run-tests.sh --suite install
./run-tests.sh --suite commands
./run-tests.sh --suite setup
```

## Environment

Tests use an isolated `$HOME/.tokamak-test` config directory to avoid touching real user config. Set `TOKAMAK_E2E_API_URL` to point tests at a live or mock API server.

| Variable | Default | Description |
|----------|---------|-------------|
| `TOKAMAK_E2E_API_URL` | `https://api-dev.example.com` | API endpoint for live tests |
| `TOKAMAK_E2E_SKIP_LIVE` | `0` | Set to `1` to skip tests that require a running API |
| `TOKAMAK_E2E_BINARY` | auto-detected | Path to pre-built tokamak binary |
| `TOKAMAK_E2E_CONFIG_DIR` | a fresh temp dir | Where the sandbox home lives. The suite always runs the CLI against a sandbox home and reads/writes `<sandbox home>/.tokamak`; setting this picks the location (its **parent** becomes the sandbox home) rather than pointing the CLI at an arbitrary directory. |

### Sandboxing

The suite never runs the CLI against your real home directory. `HOME` (and
`USERPROFILE` on Windows) is redirected to a throwaway sandbox before any test
runs, because the CLI always reads its config from the home directory — so a
config-dir variable alone bought no isolation, and any test running a mutating
command (`auth`, `config claude`, the log toggles) would have written your real
`~/.tokamak/config.json`.

This matters more than it looks: `--api-url` cannot make a run network-safe,
because the URL resolver maps every loopback address to the local gateway
(`:8080`) and everything else to dev/prod. With a local stack running, an
"unreachable endpoint" test completes a *real* login and saves the minted key.
The sandbox home is what makes that harmless.

The suite also exports `TOKAMAK_DISABLE_AUTO_UPDATE=1` and
`TOKAMAK_SKIP_CLAUDE_PIN=1` so a test run never self-updates the CLI or
reconciles the machine's Claude Code install.
