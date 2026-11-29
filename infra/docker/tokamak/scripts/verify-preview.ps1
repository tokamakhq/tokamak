# Windows implementation of `make verify-preview`.
#
# The Makefile target previously printed "skipped on Windows" and returned 0, so
# `make start-preview` reported success on Windows having verified nothing at
# all. This mirrors the bash branch check-for-check.
#
# Verifies the preview-login flow the browser actually exercises:
#   1. core advertises auth_mode "preview_local" on /v1/auth-config
#   2. auth mints a token on POST /auth/preview-login
#   3. the gateway returns credentialed CORS headers (reflected Origin +
#      Allow-Credentials) so the browser fetch from :3001 isn't blocked

$ErrorActionPreference = 'Stop'

$Base   = 'http://localhost:8080'
$Origin = 'http://localhost:3001'

function Fail($msg) { Write-Host "  FAIL $msg"; exit 1 }

# Windows PowerShell 5.1 returns header values as string arrays; normalise.
function HeaderValue($response, $name) {
    if (-not $response.Headers.ContainsKey($name)) { return $null }
    return ($response.Headers[$name] | Select-Object -First 1)
}

Write-Host 'Verifying preview-mode flow...'

try {
    $cfg = (Invoke-WebRequest -Uri "$Base/v1/auth-config" -UseBasicParsing -TimeoutSec 10).Content
} catch {
    Fail "/v1/auth-config unreachable"
}
if ($cfg -notmatch '"auth_mode"\s*:\s*"preview_local"') {
    Fail "auth_mode is not preview_local: $cfg"
}
Write-Host '  OK  /v1/auth-config -> auth_mode preview_local'

try {
    $resp = Invoke-WebRequest -Uri "$Base/auth/preview-login" -Method Post `
        -Headers @{ Origin = $Origin } -UseBasicParsing -TimeoutSec 15
} catch {
    Fail "/auth/preview-login request failed"
}
if ($resp.Content -notmatch 'access_token') {
    Fail "preview-login returned no access_token: $($resp.Content)"
}
Write-Host '  OK  /auth/preview-login -> access_token issued'

if ((HeaderValue $resp 'Access-Control-Allow-Credentials') -ne 'true') {
    Fail 'missing Access-Control-Allow-Credentials: true (browser would block)'
}
if ((HeaderValue $resp 'Access-Control-Allow-Origin') -ne $Origin) {
    Fail "Origin not reflected for credentialed CORS (got '$(HeaderValue $resp 'Access-Control-Allow-Origin')')"
}
Write-Host '  OK  gateway CORS reflects Origin + allows credentials'
Write-Host '  Preview-mode login verified.'
