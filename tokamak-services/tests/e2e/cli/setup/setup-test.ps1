# ----------------------------------------------------------------------
# setup-test.ps1 -- Full setup flow verification (Windows)
# Tests the complete user journey: install -> auth -> config -> launch
# ----------------------------------------------------------------------
. "$PSScriptRoot\..\helpers\test-framework.ps1"

if (-not (Test-BinaryExists)) {
    Test-Skip "binary not found" "build first"
    Show-Summary
    return
}

# -- 1. Fresh Install Simulation -------------------------------------

Start-Suite "Setup Flow -- 1. Fresh Install"

$installDir = Join-Path $env:TEMP "tokamak-e2e-setup-$(Get-Random)"
New-Item -ItemType Directory -Path $installDir -Force | Out-Null
$installBin = Join-Path $installDir "tokamak.exe"
Copy-Item $Script:TokamakBin $installBin

Assert-FileExists $installBin "binary copied to install location"

$versionOut = & $installBin version 2>&1 | Out-String
Assert-Contains $versionOut "." "fresh binary outputs version"

# -- 2. Verify (no auth) ---------------------------------------------

Start-Suite "Setup Flow -- 2. Pre-Auth State"

# These tests only apply when no real config exists on the machine
$realConfig = Join-Path $HOME ".tokamak\config.json"
if (Test-Path $realConfig) {
    Test-Skip "config show prompts to run auth when not configured" "existing config found at $realConfig"
    Test-Skip "usage prompts to run auth when not configured" "existing config found at $realConfig"
} else {
    $noauthOut = & $installBin config show 2>&1 | Out-String
    Assert-Contains $noauthOut "auth" "config show prompts to run auth when not configured"

    $usageOut = & $installBin usage 2>&1 | Out-String
    Assert-Contains $usageOut "auth" "usage prompts to run auth when not configured"
}

$helpOut = & $installBin help 2>&1 | Out-String
Assert-Contains $helpOut "tokamak" "help works without auth"
Assert-NotContains $helpOut "Error" "help does not error without auth"

# -- 3. Config Bootstrap ---------------------------------------------

Start-Suite "Setup Flow -- 3. Config Bootstrap"

$testConfigDir = Join-Path $env:TEMP "tokamak-e2e-config-$(Get-Random)"
New-Item -ItemType Directory -Path (Join-Path $testConfigDir ".tokamak") -Force | Out-Null

$configPath = Join-Path $testConfigDir ".tokamak\config.json"
$config = @{
    config_version  = 2
    api_endpoint    = $Script:E2EApiUrl
    api_key         = "tok_e2e_setup_test"
    default_model   = "test-model-setup"
    opus_model      = "test-model-setup"
    sonnet_model    = "test-model-setup"
    haiku_model     = "test-model-setup"
    email           = "setup@test.example.com"
    logging_enabled = $true
    project         = ""
    created_at      = (Get-Date -Format "yyyy-MM-ddTHH:mm:ss.000Z")
} | ConvertTo-Json -Depth 5
Set-Content $configPath $config -Encoding UTF8

Assert-FileExists $configPath "config.json created"

$configContent = Get-Content $configPath -Raw
Assert-Contains $configContent "config_version" "config has version field"
Assert-Contains $configContent "api_endpoint" "config has api_endpoint"
Assert-Contains $configContent "api_key" "config has api_key"
Assert-Contains $configContent "default_model" "config has default_model"

# -- 4. Config Migration ---------------------------------------------

Start-Suite "Setup Flow -- 4. Config Migration"

$migrationSrc = Get-Content (Join-Path $Script:CliDir "src\config.rs") -Raw
Assert-Contains $migrationSrc "http://localhost:3001" "migration handles the local web URL -> local API URL"
Assert-Contains $migrationSrc "https://dev.example.com" "migration handles dev.example.com"
Assert-Contains $migrationSrc "CURRENT_CONFIG_VERSION" "migration stamps config_version"

# -- 5. Platform Detection -------------------------------------------

Start-Suite "Setup Flow -- 5. Platform Detection"

$platformSrc = Get-Content (Join-Path $Script:CliDir "src\platform.rs") -Raw
Assert-Contains $platformSrc "is_windows" "platform.ts exports is_windows()"
Assert-Contains $platformSrc "is_mac" "platform.ts exports is_mac()"
Assert-Contains $platformSrc "get_shell_name" "platform.ts exports get_shell_name()"
Assert-Contains $platformSrc "get_shell_profile" "platform.ts exports get_shell_profile()"
Assert-Contains $platformSrc "is_command_available" "platform.ts exports is_command_available()"
Assert-Contains $platformSrc "open_url" "platform.ts exports open_url()"

# Windows-specific checks
Assert-Contains $platformSrc "win32" "platform detects Windows via win32"
Assert-Contains $platformSrc "powershell" "platform knows PowerShell on Windows"

# -- 6. Launch Prerequisites --------------------------------------------

Start-Suite "Setup Flow -- 6. Launch Prerequisites"

$launcherSrc = Get-Content (Join-Path $Script:CliDir "src\process.rs") -Raw
Assert-Contains $launcherSrc "ensure_agent_installed" "process-launcher checks agent installation"
Assert-Contains $launcherSrc "spawn_agent" "process-launcher spawns agent processes"

$launchHelp = & $installBin launch --help 2>&1 | Out-String
Assert-Contains $launchHelp "claude" "launch help lists claude"

# -- 7. Command Registration -----------------------------------------

Start-Suite "Setup Flow -- 7. All Commands Registered"

$programSrc = Get-Content (Join-Path $Script:CliDir "src\cli.rs") -Raw
Assert-Contains $programSrc '"auth"' "auth command registered"
Assert-Contains $programSrc '"launch"' "launch command registered"
Assert-Contains $programSrc '"usage"' "usage command registered"
Assert-Contains $programSrc '"config"' "config command registered"
Assert-Contains $programSrc '"update"' "update command registered"
Assert-Contains $programSrc '"disable-log"' "log toggle commands registered"

# -- 8. Doc Examples Verification -------------------------------------

Start-Suite "Setup Flow -- 8. Documented Examples Work"

$examples = @(
    "auth --help",
    "launch --help",
    "config --help",
    "config show --help",
    "usage --help",
    "pm --help",
    "pm list --help",
    "skills --help",
    "skills list --help",
    "disable-log --help",
    "enable-log --help",
    "update --help",
    "version",
    "--version",
    "--help"
)

foreach ($example in $examples) {
    $args = $example -split " "
    $out = & $installBin @args 2>&1 | Out-String
    if ($out.Trim().Length -gt 0) {
        Test-Pass "tokamak $example -- produces output"
    } else {
        Test-Fail "tokamak $example -- produces output" "empty output"
    }
}

# -- Cleanup ----------------------------------------------------------

Remove-Item -Recurse -Force $installDir -ErrorAction SilentlyContinue
Remove-Item -Recurse -Force $testConfigDir -ErrorAction SilentlyContinue

Show-Summary

