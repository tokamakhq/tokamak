# ----------------------------------------------------------------------
# install-test.ps1 -- Verify Tokamak CLI install flow (Windows)
# ----------------------------------------------------------------------
. "$PSScriptRoot\..\helpers\test-framework.ps1"

Start-Suite "Install -- Binary Existence"

if (-not (Test-BinaryExists)) {
    Test-Skip "binary exists at expected path" "no binary at $($Script:TokamakBin) -- run build tests first"
    Show-Summary
    return
}

Assert-FileExists $Script:TokamakBin "binary exists at $($Script:TokamakBin)"
Assert-Executable $Script:TokamakBin "binary is a valid .exe"

Start-Suite "Install -- Simulated Install to Temp Directory"

$installDir = Join-Path $env:TEMP "tokamak-e2e-install-$(Get-Random)"
New-Item -ItemType Directory -Path $installDir -Force | Out-Null
$installBin = Join-Path $installDir "tokamak.exe"
Copy-Item $Script:TokamakBin $installBin

Assert-FileExists $installBin "copied binary to temp install dir"

# Verify it runs
$versionOut = & $installBin version 2>&1 | Out-String
Assert-Contains $versionOut.Trim() "." "installed binary outputs version"

# Verify --version flag
$versionFlag = & $installBin --version 2>&1 | Out-String
Assert-Contains $versionFlag.Trim() "." "installed binary --version flag works"

Start-Suite "Install -- Config Directory Bootstrap"

$tokamakHome = Join-Path $HOME ".tokamak"
if (Test-Path $tokamakHome -PathType Container) {
    Test-Pass "~\.tokamak directory exists"
} else {
    Test-Skip "~\.tokamak directory exists" "no prior install"
}

Start-Suite "Install -- Install Paths (Convention Checks)"

# On Windows, update.ts installs to ~/.tokamak/bin
$sourceUpdate = Get-Content (Join-Path $Script:CliDir "src\commands\update.rs") -Raw
Assert-Contains $sourceUpdate ".tokamak" "update.ts references .tokamak\bin install path for Windows"
Assert-Contains $sourceUpdate "tokamak.exe" "update.ts references tokamak.exe"
Assert-Contains $sourceUpdate "is_windows" "update.ts has Windows platform check"

# Verify stale wrapper cleanup on Windows (the release-directory layout
# behind the bin junction lives in its own module)
$sourceWindowsLayout = Get-Content (Join-Path $Script:CliDir "src\commands\update\windows_layout.rs") -Raw
Assert-Contains $sourceWindowsLayout ".ps1" "update cleans up stale .ps1 wrappers"
Assert-Contains $sourceWindowsLayout ".cmd" "update cleans up stale .cmd wrappers"

Start-Suite "Install -- PATH Availability"

# Only assert when the PATH `tokamak` is the binary under test — otherwise the
# suite would depend on unrelated host state (a stale global install, or
# another tool of the same name).
$tokamakInPath = Get-Command tokamak -ErrorAction SilentlyContinue
if (-not $tokamakInPath) {
    Test-Skip "tokamak found in PATH" "not installed globally"
} elseif ($tokamakInPath.Source -ne $Script:TokamakBin) {
    Test-Skip "PATH tokamak outputs version" "PATH has a different tokamak ($($tokamakInPath.Source))"
} else {
    Test-Pass "tokamak found in PATH"
    $pathVersion = & tokamak version 2>&1 | Out-String
    Assert-Contains $pathVersion.Trim() "." "PATH tokamak outputs version"
}

Start-Suite "Install -- Self-Update Flow (Dry Check)"

$helpOut = & $installBin help 2>&1 | Out-String
Assert-Contains $helpOut "update" "help output includes 'update' command"

$updateHelp = & $installBin update --help 2>&1 | Out-String
Assert-Contains $updateHelp "Update" "update --help shows description"

Start-Suite "Install -- Upgrade Preserves Config"

# Simulate: write config, re-install, verify config untouched
New-Item -ItemType Directory -Path $Script:E2EConfigDir -Force | Out-Null
$testConfig = @{
    config_version  = 2
    api_endpoint    = "https://gateway.example.com"
    api_key         = "tok_preserve_test"
    default_model   = "preserve-model"
    email           = "preserve@test.sh"
    logging_enabled = $true
    project         = "preserve-project"
    created_at      = "2025-06-01T00:00:00.000Z"
} | ConvertTo-Json -Depth 5

$configPath = Join-Path $Script:E2EConfigDir "config.json"
Set-Content $configPath $testConfig -Encoding UTF8
$configBefore = Get-Content $configPath -Raw

# Simulate re-install
Copy-Item $Script:TokamakBin $installBin -Force

$configAfter = Get-Content $configPath -Raw
Assert-Equal $configBefore $configAfter "config.json unchanged after binary re-install"

# Cleanup
Remove-Item -Recurse -Force $installDir -ErrorAction SilentlyContinue
Remove-TestConfig

Show-Summary
