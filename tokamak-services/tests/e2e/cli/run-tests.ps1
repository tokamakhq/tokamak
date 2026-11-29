# ----------------------------------------------------------------------
# run-tests.ps1 -- Master test runner for Tokamak CLI E2E (Windows)
#
# Usage:
#   .\run-tests.ps1                  # Run all suites
#   .\run-tests.ps1 -Suite build     # Run only build suite
#   .\run-tests.ps1 -Suite install   # Run only install suite
#   .\run-tests.ps1 -Suite commands  # Run only command tests
#   .\run-tests.ps1 -Suite setup     # Run only setup flow
#   .\run-tests.ps1 -List            # List available suites
# ----------------------------------------------------------------------
param(
    [string]$Suite = "",
    [switch]$List,
    [switch]$Help
)

$ErrorActionPreference = "Continue"
$ScriptDir = $PSScriptRoot

$TotalPass = 0
$TotalFail = 0
$TotalSuites = 0
$FailedSuites = @()

# Suite definitions
$Suites = @{
    install            = "$ScriptDir\install\install-test.ps1"
    commands_version   = "$ScriptDir\commands\version-test.ps1"
    commands_config    = "$ScriptDir\commands\config-test.ps1"
    commands_auth      = "$ScriptDir\commands\auth-test.ps1"
    commands_launch    = "$ScriptDir\commands\run-test.ps1"
    commands_usage     = "$ScriptDir\commands\usage-test.ps1"
    commands_log_toggle = "$ScriptDir\commands\log-toggle-test.ps1"
    commands_update    = "$ScriptDir\commands\update-test.ps1"
    setup              = "$ScriptDir\setup\setup-test.ps1"
}

if ($Help) {
    Write-Host "Usage: .\run-tests.ps1 [-Suite <name>] [-List]"
    Write-Host ""
    Write-Host "Suites: build, install, commands, setup"
    Write-Host ""
    Write-Host "Environment:"
    Write-Host "  TOKAMAK_E2E_API_URL      API endpoint (default: https://api-dev.example.com)"
    Write-Host "  TOKAMAK_E2E_SKIP_LIVE    Set to 1 to skip live API tests"
    Write-Host "  TOKAMAK_E2E_BINARY       Path to pre-built binary"
    Write-Host "  TOKAMAK_E2E_CONFIG_DIR   Sandbox location (its parent becomes the sandbox home;"
    Write-Host "                           default: a fresh temp dir). The suite never uses your real home."
    exit 0
}

if ($List) {
    Write-Host "Available Test Suites:" -ForegroundColor Cyan
    Write-Host ""
    Write-Host "  build       -- Build pipeline (bun, embedded assets, compilation)"
    Write-Host "  install     -- Install flow (binary, paths, upgrades)"
    Write-Host "  commands    -- All command tests (version, config, auth, launch, pm, skills, usage, log, update)"
    Write-Host "  setup       -- Full setup journey (install -> auth -> config -> launch)"
    Write-Host ""
    Write-Host "Individual command tests:"
    foreach ($key in $Suites.Keys | Sort-Object) {
        if ($key.StartsWith("commands_")) {
            Write-Host "  $key"
        }
    }
    exit 0
}

function Invoke-Suite {
    param([string]$Name, [string]$Script)

    if (-not (Test-Path $Script)) {
        Write-Host "Suite script not found: $Script" -ForegroundColor Red
        return $false
    }

    Write-Host ""
    Write-Host "+==============================================+" -ForegroundColor Cyan
    Write-Host "|  Running: $Name" -ForegroundColor Cyan
    Write-Host "+==============================================+" -ForegroundColor Cyan

    $script:TotalSuites++

    try {
        # Run in a child process to isolate exit codes
        $result = & powershell -NoProfile -ExecutionPolicy Bypass -File $Script 2>&1
        $exitCode = $LASTEXITCODE
        if ($null -eq $exitCode) { $exitCode = 0 }

        # Display output
        $result | ForEach-Object { Write-Host $_ }

        if ($exitCode -eq 0) {
            $script:TotalPass++
            return $true
        } else {
            $script:TotalFail++
            $script:FailedSuites += $Name
            return $false
        }
    } catch {
        Write-Host "Suite $Name threw an exception: $_" -ForegroundColor Red
        $script:TotalFail++
        $script:FailedSuites += $Name
        return $false
    }
}

# -- Banner -----------------------------------------------------------

Write-Host ""
Write-Host "+=======================================================+" -ForegroundColor Cyan
Write-Host "|          Tokamak CLI E2E Test Suite                   |" -ForegroundColor Cyan
Write-Host "|          Platform: Windows $($env:PROCESSOR_ARCHITECTURE)                      |" -ForegroundColor Cyan
Write-Host "+=======================================================+" -ForegroundColor Cyan
Write-Host ""

$startTime = Get-Date

if ($Suite) {
    switch ($Suite) {
        "build" {
            Invoke-Suite "Build" $Suites["build"]
        }
        "install" {
            Invoke-Suite "Install" $Suites["install"]
        }
        "commands" {
            foreach ($key in $Suites.Keys | Sort-Object) {
                if ($key.StartsWith("commands_")) {
                    Invoke-Suite $key $Suites[$key]
                }
            }
        }
        "setup" {
            Invoke-Suite "Setup" $Suites["setup"]
        }
        default {
            if ($Suites.ContainsKey($Suite)) {
                Invoke-Suite $Suite $Suites[$Suite]
            } else {
                Write-Host "Unknown suite: $Suite" -ForegroundColor Red
                Write-Host "Available: build, install, commands, setup"
                exit 1
            }
        }
    }
} else {
    # Run all suites in order
    $orderedSuites = @(
        @{ Name = "Build";       Script = $Suites["build"] }
        @{ Name = "Install";     Script = $Suites["install"] }
        @{ Name = "Version";     Script = $Suites["commands_version"] }
        @{ Name = "Config";      Script = $Suites["commands_config"] }
        @{ Name = "Auth";        Script = $Suites["commands_auth"] }
        @{ Name = "Launch";      Script = $Suites["commands_launch"] }
        @{ Name = "Usage";       Script = $Suites["commands_usage"] }
        @{ Name = "Log Toggle";  Script = $Suites["commands_log_toggle"] }
        @{ Name = "Update";      Script = $Suites["commands_update"] }
        @{ Name = "Setup Flow";  Script = $Suites["setup"] }
    )

    foreach ($s in $orderedSuites) {
        Invoke-Suite $s.Name $s.Script
    }
}

$endTime = Get-Date
$duration = [math]::Round(($endTime - $startTime).TotalSeconds)

Write-Host ""
Write-Host "=======================================================" -ForegroundColor White
Write-Host "  FINAL RESULTS" -ForegroundColor White
Write-Host "=======================================================" -ForegroundColor White
Write-Host "  Suites: $TotalPass passed, $TotalFail failed ($TotalSuites total)"
Write-Host "  Duration: ${duration}s"

if ($FailedSuites.Count -gt 0) {
    Write-Host ""
    Write-Host "  Failed suites:" -ForegroundColor Red
    foreach ($f in $FailedSuites) {
        Write-Host "    [FAIL] $f" -ForegroundColor Red
    }
}

Write-Host "=======================================================" -ForegroundColor White

if ($TotalFail -gt 0) {
    exit 1
}
exit 0
