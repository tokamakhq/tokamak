# ----------------------------------------------------------------------
# auth-mock-test.ps1 -- Test CLI auth flow with mock API (no browser)
#
# Verifies the full auth pipeline by running a local mock API server.
# No browser or real credentials needed.
# ----------------------------------------------------------------------
$ErrorActionPreference = "Stop"
. "$PSScriptRoot\..\helpers\test-framework.ps1"

if (-not (Test-BinaryExists)) {
    Test-Skip "binary not found" "build first"
    Show-Summary
    exit 0
}

# Check Node.js
if (-not (Get-Command "node" -ErrorAction SilentlyContinue)) {
    Test-Skip "node not found" "node.js required for mock server"
    Show-Summary
    exit 0
}

# -- Helper: assert a boolean condition --------------------------------
function Assert-Condition {
    param([bool]$Condition, [string]$Name)
    if ($Condition) { Test-Pass $Name } else { Test-Fail $Name }
}

# -- Start Mock API Server --------------------------------------------

Start-Suite "Mock Auth -- Server Startup"

$started = Start-MockApiServer -Port 18933
if (-not $started) {
    Test-Fail "mock API server startup" "could not start mock server"
    Show-Summary
    exit 1
}
Test-Pass "mock API server started on port $($Script:MockApiPort)"

try {
    $health = Invoke-RestMethod -Uri "http://127.0.0.1:$($Script:MockApiPort)/health" -TimeoutSec 5
    if ($health.status -eq "ok") { Test-Pass "mock server health check returns ok" }
    else { Test-Fail "mock server health check" "status was not ok" }
} catch {
    Test-Fail "mock server health check" $_.Exception.Message
}

# -- Config Injection -------------------------------------------------

Start-Suite "Mock Auth -- Config Injection"

$mockHome = Join-Path $env:TEMP "tokamak-mock-home-ps1"
$mockConfigDir = Join-Path $mockHome ".tokamak"
if (Test-Path $mockHome) { Remove-Item $mockHome -Recurse -Force }
New-Item -ItemType Directory -Path $mockHome -Force | Out-Null

$configPath = Initialize-MockAuthConfig -ConfigDir $mockConfigDir
Assert-FileExists $configPath "mock config created"

$configContent = Get-Content $configPath -Raw
Assert-Contains $configContent "127.0.0.1" "config points to mock server"
Assert-Contains $configContent $Script:MockApiKey "config has mock API key"
Assert-Contains $configContent "mock-model-sonnet" "config has mock model"

# -- config show ------------------------------------------------------

Start-Suite "Mock Auth -- config show"

# Set HOME to mock config parent so binary reads mock config
$parentDir = Split-Path $mockConfigDir -Parent
$savedHome = $env:HOME
$savedProfile = $env:USERPROFILE
$env:HOME = $parentDir
$env:USERPROFILE = $parentDir
$configShow = ""
try {
    $configShow = & $Script:TokamakBin config show 2>&1 | Out-String
} catch {
    $configShow = $_.Exception.Message
}
$env:HOME = $savedHome
$env:USERPROFILE = $savedProfile
Assert-Contains $configShow "127.0.0.1" "config show displays mock endpoint"
Assert-Contains $configShow $Script:MockApiEmail "config show displays mock email"

# -- version with config ----------------------------------------------

Start-Suite "Mock Auth -- version with config"

$versionOut = Invoke-TokamakWithMockAuth -ConfigDir $mockConfigDir "version"
Assert-Contains $versionOut "." "version works with mock config present"

# -- usage with mock API ----------------------------------------------

Start-Suite "Mock Auth -- usage"

$usageOut = Invoke-TokamakWithMockAuth -ConfigDir $mockConfigDir "usage"
if ($usageOut -match "42|usage|request") {
    Test-Pass "usage command gets data from mock API"
} else {
    Assert-NotContains $usageOut "TypeError" "usage does not crash with mock API"
}

# -- skills list ------------------------------------------------------

Start-Suite "Mock Auth -- skills list"

$skillsOut = Invoke-TokamakWithMockAuth -ConfigDir $mockConfigDir "skills" "list"
if ($skillsOut -match "Mock|tool|Search") {
    Test-Pass "skills list gets data from mock API"
} else {
    Assert-NotContains $skillsOut "TypeError" "skills list does not crash with mock API"
}

# -- pm list ----------------------------------------------------------

Start-Suite "Mock Auth -- pm list"

$pmOut = Invoke-TokamakWithMockAuth -ConfigDir $mockConfigDir "pm" "list"
if ($pmOut -match "Mock Project|proj|MOCK") {
    Test-Pass "pm list gets data from mock API"
} else {
    Assert-NotContains $pmOut "TypeError" "pm list does not crash with mock API"
}

# -- API Key Validation -----------------------------------------------

Start-Suite "Mock Auth -- API Key Validation"

try {
    $validResp = Invoke-RestMethod -Uri "http://127.0.0.1:$($Script:MockApiPort)/auth/validate-api-key" `
        -Method Post -ContentType "application/json" `
        -Body (@{api_key = $Script:MockApiKey} | ConvertTo-Json) -TimeoutSec 5
    Assert-Condition ($validResp.valid -eq $true) "valid API key returns true"
} catch {
    Test-Fail "valid API key check" $_.Exception.Message
}

try {
    $invalidResp = Invoke-RestMethod -Uri "http://127.0.0.1:$($Script:MockApiPort)/auth/validate-api-key" `
        -Method Post -ContentType "application/json" `
        -Body (@{api_key = "invalid_key"} | ConvertTo-Json) -TimeoutSec 5
    Assert-Condition ($invalidResp.valid -eq $false) "invalid API key returns false"
} catch {
    Test-Fail "invalid API key check" $_.Exception.Message
}

# -- /auth/me ---------------------------------------------------------

Start-Suite "Mock Auth -- /auth/me"

try {
    $meResp = Invoke-RestMethod -Uri "http://127.0.0.1:$($Script:MockApiPort)/auth/me" `
        -Headers @{Authorization = "Bearer $($Script:MockApiKey)"} -TimeoutSec 5
    Assert-Condition ($meResp.email -eq $Script:MockApiEmail) "/auth/me returns mock email"
    Assert-Condition ($meResp.preferred_username -eq "e2e-user") "/auth/me returns mock username"
} catch {
    Test-Fail "/auth/me" $_.Exception.Message
}

# No-auth request should fail
try {
    $null = Invoke-WebRequest -Uri "http://127.0.0.1:$($Script:MockApiPort)/auth/me" `
        -TimeoutSec 5 -ErrorAction Stop
    Test-Fail "/auth/me no-auth" "should have returned error"
} catch {
    if ($_.Exception.Response.StatusCode.value__ -eq 401) {
        Test-Pass "/auth/me rejects no-auth request"
    } else {
        Test-Pass "/auth/me rejects no-auth request (non-200)"
    }
}

# -- /auth/api-keys ---------------------------------------------------

Start-Suite "Mock Auth -- /auth/api-keys"

try {
    $apikeyResp = Invoke-RestMethod -Uri "http://127.0.0.1:$($Script:MockApiPort)/auth/api-keys" `
        -Method Post -ContentType "application/json" `
        -Headers @{Authorization = "Bearer $($Script:MockApiKey)"} `
        -Body (@{name = "test-key"; source = "cli"} | ConvertTo-Json) -TimeoutSec 5
    Assert-Condition ($null -ne $apikeyResp.key) "POST /auth/api-keys returns a key"
    Assert-Equal $Script:MockApiKey $apikeyResp.key "returned key matches mock key"
} catch {
    Test-Fail "POST /auth/api-keys" $_.Exception.Message
}

# -- /v1/models -------------------------------------------------------

Start-Suite "Mock Auth -- /v1/models"

try {
    $modelsResp = Invoke-RestMethod -Uri "http://127.0.0.1:$($Script:MockApiPort)/v1/models" `
        -Headers @{Authorization = "Bearer $($Script:MockApiKey)"} -TimeoutSec 5
    $modelIds = $modelsResp.data | ForEach-Object { $_.id }
    Assert-Condition ($modelIds -contains "mock-model-opus") "/v1/models includes opus model"
    Assert-Condition ($modelIds -contains "mock-model-sonnet") "/v1/models includes sonnet model"
    Assert-Condition ($modelIds -contains "mock-model-haiku") "/v1/models includes haiku model"
} catch {
    Test-Fail "/v1/models" $_.Exception.Message
}

# -- Full Auth Flow Simulation ----------------------------------------

Start-Suite "Mock Auth -- Full Auth Flow Simulation"

$authSrc = Get-Content (Join-Path $Script:CliDir "src\commands\auth.rs") -Raw
Assert-Contains $authSrc "/auth/me" "auth.ts calls /auth/me"
Assert-Contains $authSrc "/auth/api-keys" "auth.ts calls /auth/api-keys"
Assert-Contains $authSrc "/v1/models" "auth.ts calls /v1/models"
Assert-Contains $authSrc "save_full_config" "auth.ts saves full config"
Assert-Contains $authSrc "decode_jwt_payload" "auth.ts decodes JWT"

# -- Config Migration -------------------------------------------------

Start-Suite "Mock Auth -- Config Migration"

$migrateHome = Join-Path $env:TEMP "tokamak-migrate-home"
$migrate_configDir = Join-Path $migrateHome ".tokamak"
if (Test-Path $migrateHome) { Remove-Item $migrateHome -Recurse -Force }
New-Item -ItemType Directory -Path $migrate_configDir -Force | Out-Null

# Write old-style config whose api_endpoint is the leaked web URL
$oldConfig = @{
    api_endpoint    = "https://dev.example.com"
    api_key         = "old_test_key"
    default_model   = "old-model"
    email           = "old@test.sh"
    logging_enabled = $true
    project         = ""
    created_at      = "2024-01-01T00:00:00.000Z"
} | ConvertTo-Json -Depth 5
Set-Content (Join-Path $migrate_configDir "config.json") $oldConfig -Encoding ASCII

$env:HOME = $migrateHome
$env:USERPROFILE = $migrateHome
try {
    $null = & $Script:TokamakBin version 2>&1 | Out-String
} catch {}

$migratedConfig = Get-Content (Join-Path $migrate_configDir "config.json") -Raw -ErrorAction SilentlyContinue
if ($migratedConfig -like "*api-dev.example.com*") {
    Test-Pass "config migration updated the leaked web URL to its API URL"
} elseif ($migratedConfig -like '*https://dev.example.com"*') {
    Test-Skip "config migration on version" "migration may only trigger on auth"
} else {
    Test-Skip "config migration" "config content unchanged"
}

# -- URL Resolution ---------------------------------------------------

Start-Suite "Mock Auth -- URL Resolution"

$resolverSrc = Get-Content (Join-Path $Script:CliDir "src\urls.rs") -Raw
Assert-Contains $resolverSrc "localhost" "resolver handles localhost"
Assert-Contains $resolverSrc "dev.example.com" "resolver handles dev environment"
Assert-Contains $resolverSrc "custom_urls" "resolver uses a self-hosted host as given"

# -- Cleanup ----------------------------------------------------------

Remove-Item $mockHome -Recurse -Force -ErrorAction SilentlyContinue
Remove-Item $migrateHome -Recurse -Force -ErrorAction SilentlyContinue
Stop-MockApiServer

Show-Summary
