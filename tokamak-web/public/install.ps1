#Requires -Version 5.1
<#
.SYNOPSIS
    Tokamak CLI Installer for Windows

.DESCRIPTION
    Downloads the compiled Tokamak CLI binary and runs initial authentication.

.PARAMETER Url
    Override the base Tokamak URL (e.g., http://localhost:3001)

.PARAMETER ApiUrl
    Override the API URL directly (e.g., http://localhost:8080)

.EXAMPLE
    # The served script defaults to its deployment (prod/dev/stag).
    iwr -useb https://tokamak.sh/install.ps1 | iex

.EXAMPLE
    # Custom URL via environment variable
    $env:TOKAMAK_BASE_URL="http://localhost:3001"; iwr -useb https://tokamak.sh/install.ps1 | iex

.EXAMPLE
    # Local script with parameters
    .\install.ps1 -Url "http://localhost:3001"
#>

[CmdletBinding()]
param(
    [Parameter(Mandatory = $false)]
    [string]$Url,

    [Parameter(Mandatory = $false)]
    [string]$ApiUrl
)

# Ensure TLS 1.2
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

function Write-Banner {
    Write-Host ""
    Write-Host "tokamak" -ForegroundColor White
    Write-Host ""
}

function Write-Info    { param([string]$Message); Write-Host "[i] $Message" -ForegroundColor Blue }
function Write-Success { param([string]$Message); Write-Host "[+] $Message" -ForegroundColor Green }
function Write-Warn    { param([string]$Message); Write-Host "[!] $Message" -ForegroundColor Yellow }
function Write-ErrorMsg { param([string]$Message); Write-Host "[-] $Message" -ForegroundColor Red }
# Download details (URLs, parts, hashes) are for debugging, not for a first
# install: shown only with TOKAMAK_DEBUG set.
function Write-Detail  { param([string]$Message); if ($env:TOKAMAK_DEBUG) { Write-Host "    $Message" -ForegroundColor DarkGray } }

function Get-BaseUrl {
    if ($Url) { return $Url.TrimEnd('/') }
    if ($env:TOKAMAK_BASE_URL) { return $env:TOKAMAK_BASE_URL.TrimEnd('/') }
    # Rewritten for the deployment by the web build. iex cannot recover the
    # URL that Invoke-WebRequest fetched before piping this script into it.
    return "https://tokamak.sh" # TOKAMAK_INSTALLER_DEFAULT_URL
}

# Exclusive lock shared with the CLI's self-update (fs2 LockFileEx on the
# same file); waits up to a minute for an update in progress.
function Lock-Install {
    param([string]$Path)
    for ($i = 0; $i -lt 240; $i++) {
        try {
            $stream = [System.IO.File]::Open($Path, 'OpenOrCreate', 'ReadWrite', 'ReadWrite')
            try {
                $stream.Lock(0, 1)
                return $stream
            }
            catch {
                $stream.Dispose()
            }
        }
        catch { }
        Start-Sleep -Milliseconds 250
    }
    return $null
}

# The release number inside a tag: tokamak-v0.1.81, tokamak-stag-v0.1.81 and
# 0.1.81 all name 0.1.81 (mirrors release_number in commands/update.rs).
function Get-ReleaseNumber {
    param([string]$Value)
    return ($Value.Trim() -replace '^tokamak-(prod-|stag-|dev-)?', '' -replace '^[vV]', '')
}

function Get-ReleaseDirName {
    param([string]$Version, [long]$Stamp)
    if ($Version -and $Version -match '^[A-Za-z0-9_+-][A-Za-z0-9._+-]*$') { return $Version.Trim() }
    return "unversioned-$Stamp"
}

# Run `<exe> --version`; returns an error message, or nothing when it reports
# the expected release.
function Test-ReleaseBinary {
    param([string]$Exe, [string]$Expected)
    $hadSkip = Test-Path Env:\TOKAMAK_SKIP_AUTO_UPDATE
    $previousSkip = $env:TOKAMAK_SKIP_AUTO_UPDATE
    $env:TOKAMAK_SKIP_AUTO_UPDATE = "1"
    try {
        $output = (& $Exe --version 2>$null | Out-String).Trim()
        $exitCode = $LASTEXITCODE
    }
    catch {
        return "$_"
    }
    finally {
        if ($hadSkip) { $env:TOKAMAK_SKIP_AUTO_UPDATE = $previousSkip }
        else { Remove-Item Env:\TOKAMAK_SKIP_AUTO_UPDATE -ErrorAction SilentlyContinue }
    }
    if ($exitCode -ne 0) { return "exit code $exitCode" }
    if (-not $output) { return "no version output" }
    $reported = ($output -split '\s+')[-1]
    if ($Expected -and ((Get-ReleaseNumber $reported) -ne (Get-ReleaseNumber $Expected))) {
        return "it reports $reported, expected $Expected"
    }
    return $null
}

# Windows makes bin a junction (no administrator rights needed). PowerShell 7
# off Windows, where the install end-to-end test runs, has only symlinks.
function Get-BinLinkType {
    if ($null -ne $IsWindows -and -not $IsWindows) { return "SymbolicLink" }
    return "Junction"
}

function Test-IsJunction {
    param([string]$Path)
    $item = Get-Item -LiteralPath $Path -Force -ErrorAction SilentlyContinue
    return [bool]($item -and ($item.Attributes -band [IO.FileAttributes]::ReparsePoint))
}

# Point an existing junction at a new target by replacing its reparse data
# (FSCTL_SET_REPARSE_POINT), as tokamak-cli/src/commands/update/windows_layout.rs
# does. Deleting and recreating it would leave a moment with no bin at all.
function Set-JunctionTarget {
    param([string]$Link, [string]$Target)
    if (-not ([System.Management.Automation.PSTypeName]'TokamakInstaller.Junction').Type) {
        Add-Type -TypeDefinition @"
using System;
using System.ComponentModel;
using System.IO;
using System.Runtime.InteropServices;
using System.Text;
using Microsoft.Win32.SafeHandles;

namespace TokamakInstaller {
    public static class Junction {
        [DllImport("kernel32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
        static extern SafeFileHandle CreateFileW(string name, uint access, uint share, IntPtr security,
            uint disposition, uint flags, IntPtr template);

        [DllImport("kernel32.dll", SetLastError = true)]
        static extern bool DeviceIoControl(SafeFileHandle device, uint code, byte[] input, int inputSize,
            IntPtr output, int outputSize, out int returned, IntPtr overlapped);

        public static void SetTarget(string link, string target) {
            string full = Path.GetFullPath(target).TrimEnd('\\');
            if (full.StartsWith(@"\\?\")) { full = full.Substring(4); }
            byte[] substitute = Encoding.Unicode.GetBytes(@"\??\" + full);
            byte[] print = Encoding.Unicode.GetBytes(full);
            // Both names are NUL-terminated inside the path buffer.
            int dataLength = 8 + substitute.Length + 2 + print.Length + 2;
            if (8 + dataLength > 16 * 1024) { throw new ArgumentException("Junction target path is too long."); }
            byte[] buffer = new byte[8 + dataLength];
            BitConverter.GetBytes(0xA0000003u).CopyTo(buffer, 0);            // IO_REPARSE_TAG_MOUNT_POINT
            BitConverter.GetBytes((ushort)dataLength).CopyTo(buffer, 4);
            BitConverter.GetBytes((ushort)0).CopyTo(buffer, 8);              // SubstituteNameOffset
            BitConverter.GetBytes((ushort)substitute.Length).CopyTo(buffer, 10);
            BitConverter.GetBytes((ushort)(substitute.Length + 2)).CopyTo(buffer, 12); // PrintNameOffset
            BitConverter.GetBytes((ushort)print.Length).CopyTo(buffer, 14);
            substitute.CopyTo(buffer, 16);
            print.CopyTo(buffer, 16 + substitute.Length + 2);

            // GENERIC_WRITE, share all, OPEN_EXISTING,
            // FILE_FLAG_BACKUP_SEMANTICS | FILE_FLAG_OPEN_REPARSE_POINT.
            using (SafeFileHandle handle = CreateFileW(link, 0x40000000, 7, IntPtr.Zero, 3, 0x02200000, IntPtr.Zero)) {
                if (handle.IsInvalid) { throw new Win32Exception(Marshal.GetLastWin32Error()); }
                int returned;
                if (!DeviceIoControl(handle, 0x000900A4, buffer, buffer.Length, IntPtr.Zero, 0, out returned, IntPtr.Zero)) {
                    throw new Win32Exception(Marshal.GetLastWin32Error());
                }
            }
        }
    }
}
"@
    }
    [TokamakInstaller.Junction]::SetTarget($Link, $Target)
}

# Files Tokamak itself puts in a pre-junction bin directory.
function Test-IsInstallFile {
    param([string]$Name, [string]$ExeName)
    $stem = [IO.Path]::GetFileNameWithoutExtension($ExeName)
    return ($Name -ieq $ExeName) -or $Name.StartsWith("$ExeName.", [StringComparison]::OrdinalIgnoreCase) -or
        ($Name -ieq "$stem.ps1") -or ($Name -ieq "$stem.cmd")
}

# Point bin at the release: retarget the junction, create it, or migrate a
# bin directory from an older install. Falls back to renaming the (possibly
# running) exe aside and copying the new one in when bin cannot become a
# junction yet; a later update migrates it.
function Switch-BinDirectory {
    param([string]$BinDir, [string]$ReleaseDir, [string]$VersionsDir, [string]$ExeName, [long]$Stamp)

    if (Test-IsJunction $BinDir) {
        if ((Get-BinLinkType) -eq "Junction") {
            # In place, like the CLI's updater: bin never stops existing, so a
            # launch meanwhile (or an installer killed here) still finds it.
            try {
                Set-JunctionTarget $BinDir $ReleaseDir
                return $true
            }
            catch {
                Write-Warn "Could not switch $BinDir : $_"
                return $false
            }
        }
        # Symlinks (only off Windows, in the end-to-end test) are recreated.
        [System.IO.Directory]::Delete($BinDir)
        New-Item -ItemType SymbolicLink -Path $BinDir -Target $ReleaseDir | Out-Null
        return $true
    }

    if (-not (Test-Path -LiteralPath $BinDir)) {
        try {
            New-Item -ItemType (Get-BinLinkType) -Path $BinDir -Target $ReleaseDir -ErrorAction Stop | Out-Null
            return $true
        }
        catch {
            Write-Warn "Could not create $BinDir : $_"
            return $false
        }
    }

    # Windows will not move a directory while a file in it runs, but it does
    # let the running exe itself be renamed, so move the files one by one.
    $children = @(Get-ChildItem -LiteralPath $BinDir -Force)
    $ours = @($children | Where-Object { -not $_.PSIsContainer -and (Test-IsInstallFile $_.Name $ExeName) })
    if ($ours.Count -eq $children.Count) {
        $legacyDir = Join-Path $VersionsDir "legacy-$Stamp"
        New-Item -ItemType Directory -Path $legacyDir -Force | Out-Null
        $moved = @()
        try {
            foreach ($file in $ours) {
                Move-Item -LiteralPath $file.FullName -Destination (Join-Path $legacyDir $file.Name) -ErrorAction Stop
                $moved += $file.Name
            }
            Remove-Item -LiteralPath $BinDir -Force -ErrorAction Stop
            New-Item -ItemType (Get-BinLinkType) -Path $BinDir -Target $ReleaseDir -ErrorAction Stop | Out-Null
            return $true
        }
        catch {
            New-Item -ItemType Directory -Path $BinDir -Force | Out-Null
            foreach ($name in $moved) {
                Move-Item -LiteralPath (Join-Path $legacyDir $name) -Destination (Join-Path $BinDir $name) -ErrorAction SilentlyContinue
            }
            # Only once empty: anything still in it is a file we could not put back.
            if (-not (Get-ChildItem -LiteralPath $legacyDir -Force)) {
                Remove-Item -LiteralPath $legacyDir -Force -ErrorAction SilentlyContinue
            }
        }
    }

    $target = Join-Path $BinDir $ExeName
    $aside = "$target.old-$Stamp"
    $movedAside = $false
    try {
        if (Test-Path -LiteralPath $target) {
            Move-Item -LiteralPath $target -Destination $aside -ErrorAction Stop
            $movedAside = $true
        }
        Copy-Item -LiteralPath (Join-Path $ReleaseDir $ExeName) -Destination $target -ErrorAction Stop
    }
    catch {
        # Only once the original is safely aside: whatever is at $target now
        # is a partial copy (a full disk), never the working binary.
        if ($movedAside) {
            Remove-Item -LiteralPath $target -Force -ErrorAction SilentlyContinue
            Move-Item -LiteralPath $aside -Destination $target -ErrorAction SilentlyContinue
        }
        Write-Warn "Could not replace $target : $_"
        return $false
    }
    # Usually fails while the old exe runs; a later update reaps it.
    Remove-Item -LiteralPath $aside -Force -ErrorAction SilentlyContinue
    $stem = [IO.Path]::GetFileNameWithoutExtension($ExeName)
    foreach ($ext in @(".ps1", ".cmd")) {
        $stale = Join-Path $BinDir "$stem$ext"
        if (Test-Path -LiteralPath $stale) {
            Remove-Item -LiteralPath $stale -Force -ErrorAction SilentlyContinue
            Write-Info "Removed old wrapper: $stem$ext"
        }
    }
    return $true
}

# Drop releases nothing points at. A release whose exe is still running
# cannot be deleted; it is skipped and removed by a later update.
function Remove-UnusedReleases {
    param([string]$VersionsDir, [string]$KeepDir)
    foreach ($dir in @(Get-ChildItem -LiteralPath $VersionsDir -Directory -Force)) {
        if ($dir.FullName -ieq $KeepDir) { continue }
        Remove-Item -LiteralPath $dir.FullName -Recurse -Force -ErrorAction SilentlyContinue
    }
}

function Main {
    Write-Banner

    $baseUrl = Get-BaseUrl
    # API hosts map to the web host that serves the CLI (mirrors install.sh).
    switch -Wildcard ($baseUrl) {
        "*api.tokamak.sh*"      { $baseUrl = "https://tokamak.sh" }
        "*api-dev.example.com*"  { $baseUrl = "https://dev.example.com" }
        "*api-stag.example.com*" { $baseUrl = "https://stag.example.com" }
        "*localhost:8080*"      { $baseUrl = "http://localhost:3001" }
    }
    Write-Detail "Base URL: $baseUrl"

    # Deployment band, from the host: dev/stag install as tokamak-dev.exe /
    # tokamak-stag.exe under their own %USERPROFILE%\.tokamak-<band>\bin, from
    # tokamak-<band>-windows-x64.exe assets; prod keeps the historical names.
    # See tokamak-cli/src/band.rs.
    $cliName = "tokamak"
    $configDirName = ".tokamak"
    if ($baseUrl -like "*dev.example.com*") { $cliName = "tokamak-dev"; $configDirName = ".tokamak-dev" }
    elseif ($baseUrl -like "*stag.example.com*") { $cliName = "tokamak-stag"; $configDirName = ".tokamak-stag" }
    $label = switch ($cliName) { "tokamak-dev" { " (development)" } "tokamak-stag" { " (staging)" } default { "" } }
    # A non-standard host (localhost, a preview) is worth naming; the usual ones are not.
    if ($baseUrl -notmatch '^https://(dev\.|stag\.)?(tokamak\.sh|example\.com)/?$') { $label = "$label from $baseUrl" }

    $binaryName = "$cliName-windows-x64.exe"
    $manifestUrl = "$baseUrl/cli/manifest.json"

    Write-Info "Installing Tokamak$label..."

    # Download manifest
    try {
        $manifest = Invoke-RestMethod -Uri $manifestUrl -UseBasicParsing
    }
    catch {
        Write-ErrorMsg "Failed to download CLI manifest from $manifestUrl : $_"
        return
    }

    $chunkCount = $manifest.$binaryName
    if (-not $chunkCount -or $chunkCount -eq 0) {
        Write-ErrorMsg "No CLI binary available for Windows at $manifestUrl"
        return
    }

    # Checksum the manifest publishes as `sha256_<binary>`; absent on manifests
    # from before checksums were published.
    $expectedHash = $manifest."sha256_$binaryName"

    Write-Detail "Downloading $chunkCount part(s)"

    # Layout (see tokamak-cli/src/commands/update/windows_layout.rs): every
    # release in its own versions\<release> directory, and bin - the PATH
    # entry - a junction to the current one. A running tokamak.exe can then
    # stay where it is while the junction moves to the new release; Windows
    # refuses to overwrite or delete a running exe.
    $installRoot = Join-Path $env:USERPROFILE $configDirName
    $binDir = Join-Path $installRoot "bin"
    $versionsDir = Join-Path $installRoot "versions"
    $exeName = "$cliName.exe"
    $installPath = Join-Path $binDir $exeName
    New-Item -ItemType Directory -Path $versionsDir -Force | Out-Null

    # The CLI's self-update takes the same lock, so the two never race on bin.
    $lock = Lock-Install (Join-Path $installRoot "update.lock")
    if (-not $lock) {
        Write-ErrorMsg "Another Tokamak update is still running; try again when it finishes."
        return
    }
    try {
        $stamp = [DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds()
        $stagingDir = Join-Path $versionsDir ".staging-$PID-$stamp"
        New-Item -ItemType Directory -Path $stagingDir -Force | Out-Null
        $tmpPath = Join-Path $stagingDir $exeName
        # Download and concatenate chunks
        try {
            $stream = [System.IO.File]::Create($tmpPath)
            for ($i = 0; $i -lt $chunkCount; $i++) {
                $partName = "{0}.part-{1:D2}" -f $binaryName, $i
                $partUrl = "$baseUrl/cli/$partName"

                Write-Detail "Part $($i + 1)/$chunkCount : $partName"
                $partData = (Invoke-WebRequest -Uri $partUrl -UseBasicParsing).Content
                $stream.Write($partData, 0, $partData.Length)
            }
            $stream.Close()
        }
        catch {
            if ($stream) { $stream.Close() }
            Remove-Item -LiteralPath $stagingDir -Recurse -Force -ErrorAction SilentlyContinue
            Write-ErrorMsg "Failed to download CLI binary: $_"
            return
        }

        # Verify before installing. This is the one moment the user is piping a
        # remote script into their shell, so a tampered or truncated download must
        # never be moved into place and run.
        if ($expectedHash) {
            $actualHash = (Get-FileHash -Path $tmpPath -Algorithm SHA256).Hash
            # PowerShell's -ne on strings is case-insensitive, which is what we
            # want: Get-FileHash returns upper-case, the manifest lower-case.
            if ($actualHash -ne $expectedHash) {
                Remove-Item -LiteralPath $stagingDir -Recurse -Force -ErrorAction SilentlyContinue
                Write-ErrorMsg "Downloaded binary failed checksum verification."
                Write-Host "  expected sha256 $expectedHash"
                Write-Host "  got      sha256 $actualHash"
                return
            }
            Write-Detail "sha256 $actualHash"
            Write-Success "Downloaded and verified"
        }
        else {
            # Pre-checksum manifests have no entry, so refusing here would strand
            # every client that meets one. Warn rather than log quietly: someone
            # who can serve the manifest can also just drop the key to switch
            # verification off, and that should not pass unremarked.
            Write-Warn "Manifest publishes no checksum for $binaryName - installing unverified."
        }

        # A release directory that already exists may be the running version
        # (a reinstall); never touch it, use a fresh name.
        $releaseName = Get-ReleaseDirName $manifest.version $stamp
        $releaseDir = Join-Path $versionsDir $releaseName
        if (Test-Path -LiteralPath $releaseDir) { $releaseDir = "$releaseDir.$stamp" }
        Move-Item -LiteralPath $stagingDir -Destination $releaseDir -ErrorAction Stop
        $releaseExe = Join-Path $releaseDir $exeName
        # Off Windows (the end-to-end test) a download is not executable yet.
        if ((Get-BinLinkType) -eq "SymbolicLink") { & chmod +x $releaseExe }

        # The new binary must run and report the release the manifest promised
        # before anything on PATH changes.
        $probeError = Test-ReleaseBinary $releaseExe $manifest.version
        if ($probeError) {
            Remove-Item -LiteralPath $releaseDir -Recurse -Force -ErrorAction SilentlyContinue
            Write-ErrorMsg "The downloaded binary did not start correctly: $probeError"
            return
        }

        if (-not (Switch-BinDirectory $binDir $releaseDir $versionsDir $exeName $stamp)) {
            Write-ErrorMsg "Could not install $cliName into $binDir."
            return
        }
        Remove-UnusedReleases $versionsDir $releaseDir

        Write-Success "Installed $cliName ($installPath)"
    }
    finally {
        $lock.Dispose()
    }

    # Add to user PATH if needed
    $currentPath = [Environment]::GetEnvironmentVariable("PATH", "User")
    if (-not $currentPath -or $currentPath -notlike "*$binDir*") {
        if ($currentPath) {
            [Environment]::SetEnvironmentVariable("PATH", "$binDir;$currentPath", "User")
        }
        else {
            [Environment]::SetEnvironmentVariable("PATH", "$binDir", "User")
        }
        $env:PATH = "$binDir;$env:PATH"
        Write-Success "Added $binDir to your PATH"
        # This session already has it (set above); only other, already-open
        # terminals need a restart.
        Write-Info "'$cliName' works here now; terminals that were already open need a restart."
    }

    Write-Host ""

    # Run auth flow via the installed binary
    Write-Info "Signing in..."
    Write-Host ""

    # Scope TOKAMAK_BASE_URL to the auth child process only, then put the
    # session back exactly as we found it. This script is run via `iex`, so a
    # bare assignment persists for the rest of the caller's PowerShell session
    # and every later `tokamak` command. That matters because the value here is
    # the *web* host (https://tokamak.sh) needed to fetch the manifest, while
    # loadTokamakConfig() stamps TOKAMAK_BASE_URL over api_endpoint, so the
    # next command that writes the config persists the web host and API calls
    # start hitting the site instead of https://api.tokamak.sh. install.sh
    # avoids this with a per-command `VAR=value cmd` prefix; PowerShell has no
    # equivalent, so restore it in a finally block.
    $baseUrlWasSet = Test-Path Env:\TOKAMAK_BASE_URL
    $previousBaseUrl = if ($baseUrlWasSet) { $env:TOKAMAK_BASE_URL } else { $null }

    $env:TOKAMAK_BASE_URL = $baseUrl
    $authArgs = @("auth")
    if ($ApiUrl) {
        $authArgs += "--api-url"
        $authArgs += $ApiUrl
    }

    try {
        & $installPath @authArgs
    }
    finally {
        if ($baseUrlWasSet) {
            $env:TOKAMAK_BASE_URL = $previousBaseUrl
        }
        else {
            Remove-Item Env:\TOKAMAK_BASE_URL -ErrorAction SilentlyContinue
        }
    }

    Write-Host ""
    Write-Host "Setup complete!" -ForegroundColor Green
    Write-Host ""
}

try {
    Main
}
catch {
    Write-Host ""
    Write-Host "[-] Unexpected error: $_" -ForegroundColor Red
    Write-Host ""
}
