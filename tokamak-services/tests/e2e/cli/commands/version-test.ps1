# ----------------------------------------------------------------------
# version-test.ps1 -- Verify tokamak version command (Windows)
# ----------------------------------------------------------------------
. "$PSScriptRoot\..\helpers\test-framework.ps1"

if (-not (Test-BinaryExists)) {
    Test-Skip "binary not found" "build first"
    Show-Summary
    return
}

Start-Suite "Version -- Subcommand"

$versionOut = Invoke-Tokamak version
$versionContent = Get-Content (Join-Path $Script:CliDir "..\Cargo.toml") -Raw
$expectedVer = "unknown"
if ($versionContent -match '^version\s*=\s*\x22(\d+\.\d+\.\d+)\x22') { $expectedVer = $Matches[1] }

Assert-Contains $versionOut "." "version subcommand outputs semver-like string"
Assert-Contains $versionOut $expectedVer "version matches source ($expectedVer)"

Start-Suite "Version -- Flag (--version / -V)"

$versionFlag = Invoke-Tokamak --version
Assert-Contains $versionFlag $expectedVer "--version flag outputs $expectedVer"

Start-Suite "Version -- Help"

$helpOut = Invoke-Tokamak help
Assert-Contains $helpOut "tokamak" "help output contains CLI name"
Assert-Contains $helpOut "version" "help lists version command"
Assert-Contains $helpOut "auth" "help lists auth command"
Assert-Contains $helpOut "launch" "help lists launch command"
Assert-Contains $helpOut "config" "help lists config command"
Assert-Contains $helpOut "usage" "help lists usage command"
Assert-Contains $helpOut "update" "help lists update command"
Assert-Contains $helpOut "disable-log" "help lists disable-log command"
Assert-Contains $helpOut "enable-log" "help lists enable-log command"

Start-Suite "Version -- Help Flag (--help / -h)"

$helpFlag = Invoke-Tokamak --help
Assert-Contains $helpFlag "tokamak" "--help flag works"

Show-Summary

