# ----------------------------------------------------------------------
# usage-test.ps1 -- Verify tokamak usage command (Windows)
# ----------------------------------------------------------------------
. "$PSScriptRoot\..\helpers\test-framework.ps1"

if (-not (Test-BinaryExists)) {
    Test-Skip "binary not found" "build first"
    Show-Summary
    return
}

Start-Suite "Usage -- Help"

$usageHelp = Invoke-Tokamak usage --help
Assert-Contains $usageHelp "usage" "usage --help shows command"
Assert-Contains $usageHelp "--period" "usage --help lists --period option"
Assert-Contains $usageHelp "limits" "usage --help lists limits subcommand"

$limitsHelp = Invoke-Tokamak usage limits --help
Assert-Contains $limitsHelp "Usage" "usage limits --help shows command"
Assert-Contains $limitsHelp "--provider" "usage limits --help lists --provider option"
Assert-Contains $limitsHelp "--json" "usage limits --help lists --json option"

Start-Suite "Usage -- Source: Period Options"

$usageSrc = Get-Content (Join-Path $Script:CliDir "src\commands\usage.rs") -Raw
Assert-Contains $usageSrc '"day"' "usage supports day period"
Assert-Contains $usageSrc '"week"' "usage supports week period"
Assert-Contains $usageSrc '"month"' "usage supports month period"

Start-Suite "Usage -- Source: API Endpoint"

Assert-Contains $usageSrc "/v1/usage/me" "usage calls /v1/usage/me endpoint"
Assert-Contains $usageSrc "/v1/usage/limits/current" "usage limits calls current limits endpoint"
Assert-Contains $usageSrc "start_date" "usage sends start_date param"
Assert-Contains $usageSrc "end_date" "usage sends end_date param"

Start-Suite "Usage -- Source: Display Fields"

Assert-Contains $usageSrc "Total Tokens" "usage shows total tokens"
Assert-Contains $usageSrc "Input Tokens" "usage shows input tokens"
Assert-Contains $usageSrc "Output Tokens" "usage shows output tokens"
Assert-Contains $usageSrc "Requests" "usage shows request count"
Assert-Contains $usageSrc "Usage Limit Status" "usage limits shows status heading"
Assert-Contains $usageSrc "Retry After" "usage limits shows retry-after"
Assert-Contains $usageSrc "Reset At" "usage limits shows reset time"

Start-Suite "Usage -- Source: Error Handling"

Assert-Contains $usageSrc "Invalid period" "usage validates period parameter"
Assert-Contains $usageSrc "Failed to fetch" "usage handles API errors"

Show-Summary
