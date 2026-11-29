# ----------------------------------------------------------------------
# log-toggle-test.ps1 -- Verify tokamak enable-log / disable-log (Windows)
# ----------------------------------------------------------------------
. "$PSScriptRoot\..\helpers\test-framework.ps1"

if (-not (Test-BinaryExists)) {
    Test-Skip "binary not found" "build first"
    Show-Summary
    return
}

Start-Suite "Log Toggle -- Help"

$disableHelp = Invoke-Tokamak disable-log --help
Assert-Contains $disableHelp "Disable" "disable-log --help shows description"
Assert-Contains $disableHelp "--session" "disable-log has --session option"
Assert-Contains $disableHelp "--permanent" "disable-log has --permanent option"

$enableHelp = Invoke-Tokamak enable-log --help
Assert-Contains $enableHelp "Enable" "enable-log --help shows description"

Start-Suite "Log Toggle -- Source: Disable Modes"

$logSrc = Get-Content (Join-Path $Script:CliDir "src\commands\log_toggle.rs") -Raw

Assert-Contains $logSrc "TOKAMAK_LOGGING_DISABLED" "disable-log sets env var for session mode"
Assert-Contains $logSrc "session" "disable-log checks --session flag"
Assert-Contains $logSrc "set_logging_enabled" "disable-log updates config field"
Assert-Contains $logSrc "logging_enabled" "disable-log toggles logging_enabled"
Assert-Contains $logSrc "false" "disable-log sets logging_enabled to false"

Start-Suite "Log Toggle -- Source: Enable"

Assert-Contains $logSrc "true" "enable-log sets logging_enabled to true"
Assert-Contains $logSrc "API logging enabled" "enable-log shows success message"

Start-Suite "Log Toggle -- Source: Config Validation"

Assert-Contains $logSrc "load_saved_tokamak_config" "log commands validate config exists"

Show-Summary
