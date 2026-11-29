# ----------------------------------------------------------------------
# test-framework.ps1 -- PowerShell test framework for Tokamak CLI E2E
# ----------------------------------------------------------------------

$ErrorActionPreference = "Stop"

# -- Paths ------------------------------------------------------------
$Script:RepoRoot = Resolve-Path "$PSScriptRoot\..\..\..\..\..\"
$Script:CliDir = Join-Path $Script:RepoRoot "tokamak-cli"

# Hermetic HOME -- this must come before anything runs the binary.
#
# The CLI always reads its config from the home directory (USERPROFILE first on
# Windows, see platform.rs), so pointing TOKAMAK_E2E_CONFIG_DIR somewhere else
# bought no isolation on its own: any test that ran a mutating command (auth,
# config claude, the log toggles) wrote the developer's real config. And
# --api-url cannot make a run network-safe either, because the URL resolver
# maps every loopback address to the local gateway and everything else to
# dev/prod -- so a "should be unreachable" endpoint happily completes a real
# login against a local stack and overwrites real credentials. Isolation has to
# come from the home directory.
$Script:E2ETempHome = Join-Path ([System.IO.Path]::GetTempPath()) ("tokamak-e2e-home-" + [System.IO.Path]::GetRandomFileName())
$Script:E2EHome = if ($env:TOKAMAK_E2E_CONFIG_DIR) {
    # Anchor a relative value first: Split-Path -Parent on a bare name ("foo")
    # returns an empty string, which would make the New-Item below throw under
    # ErrorActionPreference = "Stop". Anchoring matches the bash framework,
    # where dirname yields "." for the same input.
    $requested = if ([System.IO.Path]::IsPathRooted($env:TOKAMAK_E2E_CONFIG_DIR)) {
        $env:TOKAMAK_E2E_CONFIG_DIR
    } else {
        Join-Path $PWD.Path $env:TOKAMAK_E2E_CONFIG_DIR
    }
    $parent = Split-Path -Parent $requested
    # Still empty only for a filesystem root ("C:\", "/"); fall back to temp.
    if ($parent) { $parent } else { $Script:E2ETempHome }
} else {
    $Script:E2ETempHome
}
New-Item -ItemType Directory -Path $Script:E2EHome -Force | Out-Null
$Script:E2ERealHome = if ($env:USERPROFILE) { $env:USERPROFILE } else { $HOME }

# Refuse to sandbox onto the real home -- the variable's previous documented
# default was <home>\.tokamak-test, so a caller following the old docs would
# land the sandbox exactly on the real home, making the redirect below a no-op
# and letting the mutating suites write real credentials.
if ((Resolve-Path -LiteralPath $Script:E2EHome).Path -eq (Resolve-Path -LiteralPath $Script:E2ERealHome).Path) {
    $Script:E2EHome = $Script:E2ETempHome
    New-Item -ItemType Directory -Path $Script:E2EHome -Force | Out-Null
    Write-Warning "TOKAMAK_E2E_CONFIG_DIR sits directly in your home directory, which would disable the sandbox; using $Script:E2EHome instead."
}
$env:TOKAMAK_E2E_REAL_HOME = $Script:E2ERealHome
$env:TOKAMAK_E2E_HOME = $Script:E2EHome
$env:HOME = $Script:E2EHome
$env:USERPROFILE = $Script:E2EHome
$Script:E2EConfigDir = Join-Path $Script:E2EHome ".tokamak"
$env:TOKAMAK_E2E_CONFIG_DIR = $Script:E2EConfigDir

# Never let a test run mutate the machine: no transparent CLI self-update
# before launches, and no Claude Code install reconciliation (launches use
# whatever `claude` is already on PATH). Mirrors the bash framework.
$env:TOKAMAK_DISABLE_AUTO_UPDATE = "1"
$env:TOKAMAK_SKIP_CLAUDE_PIN = "1"

$Script:E2EApiUrl = if ($env:TOKAMAK_E2E_API_URL) { $env:TOKAMAK_E2E_API_URL } else { "https://api-dev.example.com" }
$Script:E2ESkipLive = if ($env:TOKAMAK_E2E_SKIP_LIVE) { $env:TOKAMAK_E2E_SKIP_LIVE -eq "1" } else { $false }

# Binary path -- auto-detect or override
if ($env:TOKAMAK_E2E_BINARY) {
    $Script:TokamakBin = $env:TOKAMAK_E2E_BINARY
} else {
    $Script:TokamakBin = Join-Path $Script:CliDir "dist\tokamak-windows-x64.exe"
}

# -- Counters ---------------------------------------------------------
$Script:PassCount = 0
$Script:FailCount = 0
$Script:SkipCount = 0
$Script:SuiteName = ""
$Script:Failures = @()

# -- Framework Functions ----------------------------------------------

function Start-Suite {
    param([string]$Name)
    $Script:SuiteName = $Name
    Write-Host ""
    Write-Host "==== Suite: $Name ====" -ForegroundColor Cyan
    Write-Host ""
}

function Test-Pass {
    param([string]$Name)
    $Script:PassCount++
    Write-Host "  [PASS] $Name" -ForegroundColor Green
}

function Test-Fail {
    param([string]$Name, [string]$Reason = "")
    $Script:FailCount++
    $Script:Failures += "${Script:SuiteName}: $Name"
    Write-Host "  [FAIL] $Name" -ForegroundColor Red
    if ($Reason) {
        Write-Host "    -> $Reason" -ForegroundColor Red
    }
}

function Test-Skip {
    param([string]$Name, [string]$Reason = "skipped")
    $Script:SkipCount++
    Write-Host "  [SKIP] $Name ($Reason)" -ForegroundColor Yellow
}

function Assert-Equal {
    param([string]$Expected, [string]$Actual, [string]$Name)
    if ($Expected -eq $Actual) {
        Test-Pass $Name
    } else {
        Test-Fail $Name "expected=[$Expected] actual=[$Actual]"
    }
}

function Assert-Contains {
    param([string]$Haystack, [string]$Needle, [string]$Name)
    if ($Haystack -like "*$Needle*") {
        Test-Pass $Name
    } else {
        Test-Fail $Name "output does not contain: $Needle"
    }
}

function Assert-NotContains {
    param([string]$Haystack, [string]$Needle, [string]$Name)
    if ($Haystack -notlike "*$Needle*") {
        Test-Pass $Name
    } else {
        Test-Fail $Name "output unexpectedly contains: $Needle"
    }
}

function Assert-FileExists {
    param([string]$FilePath, [string]$Name)
    if (Test-Path $FilePath -PathType Leaf) {
        Test-Pass $Name
    } else {
        Test-Fail $Name "file not found: $FilePath"
    }
}

function Assert-DirExists {
    param([string]$DirPath, [string]$Name)
    if (Test-Path $DirPath -PathType Container) {
        Test-Pass $Name
    } else {
        Test-Fail $Name "directory not found: $DirPath"
    }
}

function Assert-ExitCode {
    param([int]$Expected, [string]$Name, [scriptblock]$Command)
    $actual = 0
    try {
        & $Command *>&1 | Out-Null
        $actual = $LASTEXITCODE
        if ($null -eq $actual) { $actual = 0 }
    } catch {
        $actual = 1
    }
    if ($actual -eq $Expected) {
        Test-Pass $Name
    } else {
        Test-Fail $Name "expected exit code $Expected, got $actual"
    }
}

function Assert-Executable {
    param([string]$FilePath, [string]$Name)
    if (Test-Path $FilePath -PathType Leaf) {
        # On Windows, .exe is always executable
        if ($FilePath -like "*.exe") {
            Test-Pass $Name
        } else {
            Test-Pass $Name
        }
    } else {
        Test-Fail $Name "not found: $FilePath"
    }
}

# Run binary and capture output
function Invoke-Tokamak {
    param([Parameter(ValueFromRemainingArguments)][string[]]$Args)
    $output = ""
    try {
        $output = & $Script:TokamakBin @Args 2>&1 | Out-String
    } catch {
        $output = $_.Exception.Message
    }
    return $output
}

# Run binary and return exit code
function Invoke-TokamakRC {
    param([Parameter(ValueFromRemainingArguments)][string[]]$Args)
    try {
        & $Script:TokamakBin @Args *>&1 | Out-Null
        $rc = $LASTEXITCODE
        if ($null -eq $rc) { $rc = 0 }
        return $rc
    } catch {
        return 1
    }
}

# Check if live tests are enabled
function Test-LiveRequired {
    return -not $Script:E2ESkipLive
}

# Check if binary exists
function Test-BinaryExists {
    return Test-Path $Script:TokamakBin -PathType Leaf
}

# Create isolated test config
function Initialize-TestConfig {
    New-Item -ItemType Directory -Path $Script:E2EConfigDir -Force | Out-Null
    $config = @{
        config_version   = 2
        api_endpoint     = $Script:E2EApiUrl
        api_key          = "tok_test_e2e_key"
        default_model    = "test-model"
        opus_model       = "test-opus"
        sonnet_model     = "test-sonnet"
        haiku_model      = "test-haiku"
        email            = "e2e@test.example.com"
        logging_enabled  = $true
        project          = ""
        created_at       = "2025-01-01T00:00:00.000Z"
    }
    $config | ConvertTo-Json -Depth 5 | Set-Content (Join-Path $Script:E2EConfigDir "config.json") -Encoding UTF8
}

# Remove isolated test config
function Remove-TestConfig {
    if (Test-Path $Script:E2EConfigDir) {
        Remove-Item -Recurse -Force $Script:E2EConfigDir
    }
}

# Print summary and exit
function Show-Summary {
    $total = $Script:PassCount + $Script:FailCount + $Script:SkipCount
    Write-Host ""
    Write-Host "=========================================" -ForegroundColor White
    $msg = "Results: $($Script:PassCount) passed, $($Script:FailCount) failed, $($Script:SkipCount) skipped ($total total)"
    Write-Host $msg

    if ($Script:Failures.Count -gt 0) {
        Write-Host ""
        Write-Host "Failures:" -ForegroundColor Red
        foreach ($f in $Script:Failures) {
            Write-Host "  [FAIL] $f" -ForegroundColor Red
        }
    }

    Write-Host "=========================================" -ForegroundColor White
    Write-Host ""

    if ($Script:FailCount -gt 0) {
        exit 1
    }
    exit 0
}

# -- Exports (dot-source this file) -----------------------------------
# Usage: . "$PSScriptRoot\..\helpers\test-framework.ps1"

# ==================================================================
# Mock API Server helpers
# ==================================================================

$Script:MockServerProcess = $null
$Script:MockApiPort = 18932
$Script:MockApiKey = "tok_e2e_mock_key"
$Script:MockApiEmail = "e2e@test.example.com"
$Script:MockApiToken = ""

# Start mock API server and wait for it to be ready
function Start-MockApiServer {
    param([int]$Port = 18932)
    $Script:MockApiPort = $Port
    $mockScript = Join-Path $PSScriptRoot "mock-api-server.mjs"

    if (-not (Test-Path $mockScript)) {
        Test-Fail "mock API server script" "not found: $mockScript"
        return $false
    }

    # Start the mock server as a background process
    $env:MOCK_PORT = "$Port"
    $env:MOCK_API_KEY = $Script:MockApiKey
    $env:MOCK_EMAIL = $Script:MockApiEmail

    $Script:MockServerProcess = Start-Process -FilePath "node" `
        -ArgumentList @($mockScript, "$Port") `
        -NoNewWindow -PassThru `
        -RedirectStandardOutput (Join-Path $env:TEMP "tokamak-mock-stdout.txt") `
        -RedirectStandardError (Join-Path $env:TEMP "tokamak-mock-stderr.txt")

    # Wait for server to be ready (up to 10 seconds)
    $ready = $false
    for ($i = 0; $i -lt 40; $i++) {
        Start-Sleep -Milliseconds 250
        try {
            $null = Invoke-RestMethod -Uri "http://127.0.0.1:$Port/health" -TimeoutSec 2
            $ready = $true
            break
        } catch {}
    }

    if (-not $ready) {
        Test-Fail "mock API server startup" "server did not respond on port $Port"
        Stop-MockApiServer
        return $false
    }

    # Read the startup line to get the mock token
    Start-Sleep -Milliseconds 200
    $stdout = Get-Content (Join-Path $env:TEMP "tokamak-mock-stdout.txt") -Raw -ErrorAction SilentlyContinue
    if ($stdout -match "token=([^\s|]+)") {
        $Script:MockApiToken = $Matches[1]
    }

    return $true
}

# Stop mock API server
function Stop-MockApiServer {
    if ($Script:MockServerProcess -and -not $Script:MockServerProcess.HasExited) {
        $Script:MockServerProcess.Kill()
        $Script:MockServerProcess.WaitForExit(3000)
    }
    $Script:MockServerProcess = $null
}

# Write a test config pointing at the mock API server
function Initialize-MockAuthConfig {
    param([string]$ConfigDir = "")
    if (-not $ConfigDir) { $ConfigDir = $Script:E2EConfigDir }

    New-Item -ItemType Directory -Path $ConfigDir -Force | Out-Null
    $config = @{
        config_version  = 2
        api_endpoint    = "http://127.0.0.1:$($Script:MockApiPort)"
        api_key         = $Script:MockApiKey
        default_model   = "mock-model-sonnet"
        opus_model      = "mock-model-opus"
        sonnet_model    = "mock-model-sonnet"
        haiku_model     = "mock-model-haiku"
        email           = $Script:MockApiEmail
        logging_enabled = $true
        project         = ""
        created_at      = "2025-01-01T00:00:00.000Z"
    }
    $configPath = Join-Path $ConfigDir "config.json"
    $jsonText = $config | ConvertTo-Json -Depth 5
    # Write without BOM — PS 5.1 Set-Content -Encoding UTF8 adds BOM which breaks JSON.parse
    [System.IO.File]::WriteAllText($configPath, $jsonText, (New-Object System.Text.UTF8Encoding $false))
    return $configPath
}

# Run the tokamak binary with HOME pointed at an isolated config
# so it reads the mock-auth config instead of the real one.
function Invoke-TokamakWithMockAuth {
    param(
        [string]$ConfigDir = "",
        [Parameter(ValueFromRemainingArguments)][string[]]$CmdArgs
    )
    if (-not $ConfigDir) { $ConfigDir = $Script:E2EConfigDir }

    # The CLI reads config from $HOME/.tokamak/config.json
    # We set HOME to the parent of our config dir
    $parentDir = Split-Path $ConfigDir -Parent
    $savedHome = $env:HOME
    $savedProfile = $env:USERPROFILE
    $env:HOME = $parentDir
    $env:USERPROFILE = $parentDir

    $output = ""
    try {
        $output = & $Script:TokamakBin @CmdArgs 2>$null | Out-String
    } catch {
        $output = $_.Exception.Message
    }
    $env:HOME = $savedHome
    $env:USERPROFILE = $savedProfile
    return $output
}
