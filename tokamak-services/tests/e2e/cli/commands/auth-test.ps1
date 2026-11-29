# ----------------------------------------------------------------------
# auth-test.ps1 -- Verify tokamak auth command (Windows)
# ----------------------------------------------------------------------
. "$PSScriptRoot\..\helpers\test-framework.ps1"

if (-not (Test-BinaryExists)) {
    Test-Skip "binary not found" "build first"
    Show-Summary
    return
}

Start-Suite "Auth -- Help"

$authHelp = Invoke-Tokamak auth --help
Assert-Contains $authHelp "Authenticate" "auth --help shows description"
Assert-Contains $authHelp "--api-url" "auth --help lists --api-url option"

Start-Suite "Auth -- Source Validation"

$authSrc = Get-Content (Join-Path $Script:CliDir "src\commands\auth.rs") -Raw

Assert-Contains $authSrc "pkce" "auth imports pkce module"
Assert-Contains $authSrc "decode_jwt_payload" "auth decodes JWT"
Assert-Contains $authSrc "migrate_config" "auth triggers config migration"
Assert-Contains $authSrc "config_exists" "auth checks if config exists"
Assert-Contains $authSrc "api_url" "auth supports --api-url flag"
Assert-Contains $authSrc "TOKAMAK_BASE_URL" "auth reads TOKAMAK_BASE_URL env"
Assert-Contains $authSrc "resolve_urls" "auth uses URL resolver"
# Login no longer asks for a default model (agents that need one ask at first
# launch); it checks readiness instead: models, credits, Claude Code.
Assert-Contains $authSrc "readiness::check" "auth runs the readiness check"
Assert-NotContains $authSrc "Select a default model" "auth does not ask for a default model"
# Login ends with a guide and never starts an agent (an installer-launched child
# had no usable terminal and left orphaned sessions).
Assert-NotContains $authSrc "current_exe()" "auth does not re-run itself to launch an agent"
Assert-Contains $authSrc "getting-started/coding-agents" "auth links the coding-agent guides"

Start-Suite "Auth -- Config Migration Output"

Assert-Contains $authSrc "Migrated existing config" "auth shows migration message"
Assert-Contains $authSrc "api_endpoint" "migration shows api_endpoint changes"

Start-Suite "Auth -- Auth Without Config (Error Handling)"

$authOut = Invoke-Tokamak auth --api-url "http://localhost:99999"
Assert-NotContains $authOut "TypeError" "auth does not throw TypeError"
Assert-NotContains $authOut "undefined is not" "auth handles missing config gracefully"

Start-Suite "Auth -- PKCE Module"

$pkceSrc = Get-Content (Join-Path $Script:CliDir "src\login.rs") -Raw
Assert-Contains $pkceSrc "decode_jwt_payload" "pkce exports decode_jwt_payload"

Start-Suite "Auth -- URL Resolver"

$urlSrc = Get-Content (Join-Path $Script:CliDir "src\urls.rs") -Raw
Assert-Contains $urlSrc "resolve_urls" "url-resolver exports resolve_urls"

Show-Summary
