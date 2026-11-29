# ----------------------------------------------------------------------
# update-test.ps1 -- Verify tokamak update command (Windows)
# ----------------------------------------------------------------------
. "$PSScriptRoot\..\helpers\test-framework.ps1"

if (-not (Test-BinaryExists)) {
    Test-Skip "binary not found" "build first"
    Show-Summary
    return
}

Start-Suite "Update -- Help"

$updateHelp = Invoke-Tokamak update --help
Assert-Contains $updateHelp "Update" "update --help shows description"

Start-Suite "Update -- Source: Platform Detection"

$updateSrc = Get-Content (Join-Path $Script:CliDir "src\commands\update.rs") -Raw
Assert-Contains $updateSrc "consts::OS" "update detects OS platform"
Assert-Contains $updateSrc "consts::ARCH" "update detects CPU architecture"

Start-Suite "Update -- Source: Binary Names"

Assert-Contains $updateSrc "-windows-x64.exe" "update knows Windows binary name"
Assert-Contains $updateSrc "-darwin-arm64" "update knows macOS ARM binary name"
Assert-Contains $updateSrc "-darwin-x64" "update knows macOS Intel binary name"
Assert-Contains $updateSrc "-linux-arm64" "update knows Linux ARM binary name"
Assert-Contains $updateSrc "-linux-x64" "update knows Linux x64 binary name"

Start-Suite "Update -- Source: Download & Install Flow"

Assert-Contains $updateSrc "manifest.json" "update fetches the CLI manifest"
Assert-Contains $updateSrc "download_cli_binary_to_file" "update downloads the single published binary"
Assert-Contains $updateSrc "write_all" "update writes binary to disk"
Assert-Contains $updateSrc "fs::rename" "update uses atomic rename"

Start-Suite "Update -- Source: Permissions"

Assert-Contains $updateSrc "set_permissions" "update sets executable permissions on Unix"
Assert-Contains $updateSrc "0o755" "update uses 0o755 permissions"

Start-Suite "Update -- Source: Install Path"

Assert-Contains $updateSrc ".local" "update installs to ~/.local/bin on Unix"
Assert-Contains $updateSrc ".tokamak" "update installs to ~/.tokamak/bin on Windows"

Start-Suite "Update -- Source: Stale Wrapper Cleanup (Windows)"

# The Windows install layout (release directories behind a bin junction)
# lives in its own module.
$windowsLayoutSrc = Get-Content (Join-Path $Script:CliDir "src\commands\update\windows_layout.rs") -Raw
Assert-Contains $windowsLayoutSrc ".ps1" "update removes stale .ps1 wrappers"
Assert-Contains $windowsLayoutSrc ".cmd" "update removes stale .cmd wrappers"
Assert-Contains $windowsLayoutSrc "FSCTL_SET_REPARSE_POINT" "update retargets the bin junction in place"

Start-Suite "Update -- Source: Temp File Safety"

Assert-Contains $updateSrc ".tmp" "update writes to .tmp first"
Assert-Contains $updateSrc "tmp_download_path" "update uses tmp_download_path for safe write"

Start-Suite "Update -- Source: Release Source"

Assert-Contains $updateSrc "release::releases_url" "update reads the release source"
Assert-Contains $updateSrc "release::asset_url" "update downloads the binary from the release source"

Show-Summary
