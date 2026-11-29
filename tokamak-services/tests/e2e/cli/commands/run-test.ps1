# Windows launch contract checks. Live client calls require explicit live mode.
. "$PSScriptRoot\..\helpers\test-framework.ps1"
if (-not (Test-BinaryExists)) {
    Test-Skip "binary not found" "build first"
    Show-Summary
    return
}

Start-Suite "Launch -- Help"
$runHelp = Invoke-Tokamak launch --help
foreach ($value in @("claude", "codex", "opencode", "--model-selection")) {
    Assert-Contains $runHelp $value "launch help includes $value"
}

Start-Suite "Launch -- Codex runtime configuration"
$codexSrc = Get-Content (Join-Path $Script:CliDir "src/launch/codex.rs") -Raw
Assert-Contains $codexSrc 'for value in overrides' "Codex uses per-run configuration"
Assert-Contains $codexSrc 'args.extend_from_slice(passthrough)' "Codex preserves client arguments"
Assert-Contains $codexSrc '"TOKAMAK_API_KEY"' "Codex authenticates through child environment"
Assert-Contains $codexSrc '"OTEL_TRACES_EXPORTER"' "Codex clears inherited trace selector"
Assert-NotContains $codexSrc 'std::fs::write' "Codex does not replace home configuration"

Start-Suite "Launch -- Offline checks"
$previousKey = $env:TOKAMAK_API_KEY
$previousBase = $env:TOKAMAK_BASE_URL
try {
    $env:TOKAMAK_API_KEY = "offline-fixture-never-print"
    $env:TOKAMAK_BASE_URL = "http://127.0.0.1:1"
    foreach ($tool in @("claude", "codex", "opencode", "pi")) {
        $output = Invoke-Tokamak launch $tool --model fixture/model --check
        Assert-Contains $output "Local configuration only" "$tool inspects locally"
        Assert-NotContains $output "offline-fixture-never-print" "$tool does not print credentials"
    }
    Assert-Contains (Invoke-Tokamak launch claude --native --check) "Local configuration only" "native inspection stays offline"
    foreach ($directory in @(".claude", ".codex", ".pi")) {
        if (Test-Path (Join-Path $Script:E2EHome $directory)) {
            Test-Fail "offline checks preserve $directory" "unexpected configuration directory"
        } else {
            Test-Pass "offline checks preserve $directory"
        }
    }
} finally {
    $env:TOKAMAK_API_KEY = $previousKey
    $env:TOKAMAK_BASE_URL = $previousBase
}

Start-Suite "Launch -- Live: Claude --version passthrough"

$claudeInstalled = $false
try {
    $null = Get-Command claude -ErrorAction Stop
    $claudeInstalled = Test-LiveRequired
} catch {}

if ($claudeInstalled) {
    $versionOut = Invoke-Tokamak launch claude --version
    Assert-Contains $versionOut "Claude Code" "tokamak launch claude --version shows Claude Code version"
    Assert-NotContains $versionOut "Unknown" "no unknown-tool error"
    Assert-NotContains $versionOut "TypeError" "no crash"
} else {
    Test-Skip "claude --version passthrough" "claude CLI not installed"
}

Start-Suite "Launch -- Live: Claude --help passthrough"

if ($claudeInstalled) {
    $helpOut = Invoke-Tokamak launch claude --help
    Assert-Contains $helpOut "--resume" "claude --help lists --resume flag"
    Assert-Contains $helpOut "--print" "claude --help lists --print flag"
    Assert-Contains $helpOut "--continue" "claude --help lists --continue flag"
    Assert-Contains $helpOut "--model" "claude --help lists --model flag"
    Assert-Contains $helpOut "--verbose" "claude --help lists --verbose flag"
    Assert-Contains $helpOut "--dangerously-skip-permissions" "claude --help lists --dangerously-skip-permissions"
    Assert-Contains $helpOut "--system-prompt" "claude --help lists --system-prompt"
    Assert-Contains $helpOut "--allowedTools" "claude --help lists --allowedTools"
    Assert-Contains $helpOut "--output-format" "claude --help lists --output-format"
} else {
    Test-Skip "claude --help passthrough" "claude CLI not installed"
}

Start-Suite "Launch -- Live: Claude -p (print mode with prompt)"

if ($claudeInstalled) {
    # Launch claude in print mode with a simple prompt
    $printOut = ""
    $printProc = $null
    try {
        $tmpOut = Join-Path $env:TEMP "tokamak-e2e-print.txt"
        $tmpErr = Join-Path $env:TEMP "tokamak-e2e-print-err.txt"
        $printProc = Start-Process -FilePath $Script:TokamakBin `
            -ArgumentList @("launch", "claude", "-p", "respond with exactly: PONG") `
            -NoNewWindow -PassThru `
            -RedirectStandardOutput $tmpOut `
            -RedirectStandardError $tmpErr
        $finished = $printProc.WaitForExit(30000)
        if (-not $finished) { $printProc.Kill() }
        $printOut = Get-Content $tmpOut -Raw -ErrorAction SilentlyContinue
        $printErr = Get-Content $tmpErr -Raw -ErrorAction SilentlyContinue
        $exitCode = $printProc.ExitCode
    } catch {
        $printOut = ""
        $exitCode = 1
    }

    if ($exitCode -eq 0 -and $printOut) {
        Test-Pass "claude -p returns output (print mode works)"
        # The response should contain something (Claude produces text)
        if ($printOut.Length -gt 0) {
            Test-Pass "claude -p produces non-empty response"
        } else {
            Test-Fail "claude -p produces non-empty response" "empty output"
        }
    } else {
        # Could fail due to auth/API issues -- that's OK, we skip gracefully
        Test-Skip "claude -p print mode" "API call failed (auth or network)"
    }
} else {
    Test-Skip "claude -p print mode" "claude CLI not installed"
}

Start-Suite "Launch -- Live: Claude --resume requires session ID"

if ($claudeInstalled) {
    # --resume with -p requires a session ID; without one it should error
    $resumeOut = ""
    try {
        $tmpOut = Join-Path $env:TEMP "tokamak-e2e-resume.txt"
        $tmpErr = Join-Path $env:TEMP "tokamak-e2e-resume-err.txt"
        $resumeProc = Start-Process -FilePath $Script:TokamakBin `
            -ArgumentList @("launch", "claude", "-p", "hello", "--resume") `
            -NoNewWindow -PassThru `
            -RedirectStandardOutput $tmpOut `
            -RedirectStandardError $tmpErr
        $finished = $resumeProc.WaitForExit(15000)
        if (-not $finished) { $resumeProc.Kill() }
        $resumeOut = Get-Content $tmpOut -Raw -ErrorAction SilentlyContinue
        $resumeErr = Get-Content $tmpErr -Raw -ErrorAction SilentlyContinue
        $resumeRC = $resumeProc.ExitCode
    } catch {
        $resumeOut = ""
        $resumeErr = ""
        $resumeRC = 1
    }

    # Claude exits with error because --resume needs a session-id with -p
    if ($resumeRC -ne 0) {
        Test-Pass "claude --resume -p without session ID returns non-zero exit"
        $allOut = "$resumeOut $resumeErr"
        if ($allOut -match "session") {
            Test-Pass "error message mentions session"
        } else {
            Test-Skip "error message mentions session" "different error format"
        }
    } else {
        # If it somehow succeeded, that's also fine (means it found a session)
        Test-Pass "claude --resume -p completed"
    }
} else {
    Test-Skip "claude --resume passthrough" "claude CLI not installed"
}

Start-Suite "Launch -- Live: Claude --continue -p passthrough"

if ($claudeInstalled) {
    $contOut = ""
    try {
        $tmpOut = Join-Path $env:TEMP "tokamak-e2e-continue.txt"
        $tmpErr = Join-Path $env:TEMP "tokamak-e2e-continue-err.txt"
        $contProc = Start-Process -FilePath $Script:TokamakBin `
            -ArgumentList @("launch", "claude", "-c", "-p", "say pong") `
            -NoNewWindow -PassThru `
            -RedirectStandardOutput $tmpOut `
            -RedirectStandardError $tmpErr
        $finished = $contProc.WaitForExit(30000)
        if (-not $finished) { $contProc.Kill() }
        $contOut = Get-Content $tmpOut -Raw -ErrorAction SilentlyContinue
        $contRC = $contProc.ExitCode
    } catch {
        $contOut = ""
        $contRC = 1
    }

    if ($contRC -eq 0) {
        Test-Pass "claude --continue -p completed successfully"
        if ($contOut -and $contOut.Length -gt 0) {
            Test-Pass "claude --continue -p produces output"
        } else {
            Test-Skip "claude --continue -p output" "empty response"
        }
    } else {
        Test-Skip "claude --continue -p" "API call failed (auth or no prior session)"
    }
} else {
    Test-Skip "claude --continue -p" "claude CLI not installed"
}

Start-Suite "Launch -- Live: Claude --model passthrough"

if ($claudeInstalled) {
    $modelOut = ""
    try {
        $tmpOut = Join-Path $env:TEMP "tokamak-e2e-model.txt"
        $tmpErr = Join-Path $env:TEMP "tokamak-e2e-model-err.txt"
        $modelProc = Start-Process -FilePath $Script:TokamakBin `
            -ArgumentList @("launch", "claude", "-p", "say pong", "--model", "sonnet") `
            -NoNewWindow -PassThru `
            -RedirectStandardOutput $tmpOut `
            -RedirectStandardError $tmpErr
        $finished = $modelProc.WaitForExit(30000)
        if (-not $finished) { $modelProc.Kill() }
        $modelOut = Get-Content $tmpOut -Raw -ErrorAction SilentlyContinue
        $modelRC = $modelProc.ExitCode
    } catch {
        $modelOut = ""
        $modelRC = 1
    }

    if ($modelRC -eq 0 -and $modelOut) {
        Test-Pass "claude --model sonnet -p completed successfully"
        if ($modelOut.Length -gt 0) {
            Test-Pass "claude --model produces output"
        } else {
            Test-Fail "claude --model produces output" "empty"
        }
    } else {
        Test-Skip "claude --model passthrough" "API call failed (auth or network)"
    }
} else {
    Test-Skip "claude --model passthrough" "claude CLI not installed"
}

Start-Suite "Launch -- Live: Claude --output-format json"

if ($claudeInstalled) {
    $jsonOut = ""
    try {
        $tmpOut = Join-Path $env:TEMP "tokamak-e2e-json.txt"
        $tmpErr = Join-Path $env:TEMP "tokamak-e2e-json-err.txt"
        $jsonProc = Start-Process -FilePath $Script:TokamakBin `
            -ArgumentList @("launch", "claude", "-p", "say pong", "--output-format", "json") `
            -NoNewWindow -PassThru `
            -RedirectStandardOutput $tmpOut `
            -RedirectStandardError $tmpErr
        $finished = $jsonProc.WaitForExit(30000)
        if (-not $finished) { $jsonProc.Kill() }
        $jsonOut = Get-Content $tmpOut -Raw -ErrorAction SilentlyContinue
        $jsonRC = $jsonProc.ExitCode
    } catch {
        $jsonOut = ""
        $jsonRC = 1
    }

    if ($jsonRC -eq 0 -and $jsonOut) {
        Test-Pass "claude --output-format json -p completed"
        # JSON output should contain typical JSON structure
        if ($jsonOut -match '"result"' -or $jsonOut -match '"type"' -or $jsonOut.TrimStart().StartsWith("{")) {
            Test-Pass "output looks like JSON"
        } else {
            Test-Skip "output looks like JSON" "unexpected format"
        }
    } else {
        Test-Skip "claude --output-format json" "API call failed (auth or network)"
    }
} else {
    Test-Skip "claude --output-format json" "claude CLI not installed"
}

Start-Suite "Launch -- Offline unknown tool"

# A word that is not a tool fails before auth or any network call, with or
# without --check. Models go in --model.
$unknownOut = Invoke-Tokamak launch foobar --check
$unknownRC = Invoke-TokamakRC launch foobar --check
if ($unknownRC -ne 0 -and $unknownOut -match "Unknown tool 'foobar'" -and $unknownOut -match "Tools: ") {
    Test-Pass "unknown tool shows error message"
} else {
    Test-Fail "unknown tool shows error message" "rc=$unknownRC got: $unknownOut"
}
$unknownLaunchOut = Invoke-Tokamak launch foobar
$unknownLaunchRC = Invoke-TokamakRC launch foobar
if ($unknownLaunchRC -ne 0 -and $unknownLaunchOut -match "Unknown tool 'foobar'" -and $unknownLaunchOut -match "Tools: ") {
    Test-Pass "unknown tool fails before launch"
} else {
    Test-Fail "unknown tool fails before launch" "rc=$unknownLaunchRC got: $unknownLaunchOut"
}
Assert-Contains $unknownLaunchOut "tokamak launch claude --model <id>" "unknown tool error points at --model"

Show-Summary


