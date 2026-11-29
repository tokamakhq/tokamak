# Local test identities are data fixtures; membership and permissions use APIs.
param([int]$OrganizationId = 1)
$ErrorActionPreference = 'Stop'
$uxRoot = (Resolve-Path (Join-Path $PSScriptRoot '../..')).Path
$uxContainer = 'tokamak-customer-ux-api-db-1'
$uxProject = docker inspect --format '{{ index .Config.Labels "com.docker.compose.project" }}' $uxContainer
if ($LASTEXITCODE -ne 0 -or $uxProject -ne 'tokamak-customer-ux') { throw 'Expected the disposable customer UX database.' }
$uxApi = 'http://localhost:38080'
Get-Content -Raw (Join-Path $uxRoot 'qa/fixtures/customer-ux-users.sql') | docker exec -i $uxContainer psql -v ON_ERROR_STOP=1 -U tokamak -d tokamak | Out-Null
if ($LASTEXITCODE -ne 0) { throw 'Identity fixture failed.' }
$uxOwner = Invoke-RestMethod -Method Post -Uri "$uxApi/auth/preview-login" -ContentType application/json -Body '{}'
# Auth seeds the configured preview operator's durable platform owner grant at
# startup. A fresh database has no preview identity until the first login.
docker restart tokamak-customer-ux-tokamak-auth-1 | Out-Null
if ($LASTEXITCODE -ne 0) { throw 'Auth restart for configured operator bootstrap failed.' }
for ($uxAttempt = 0; $uxAttempt -lt 30; $uxAttempt++) {
    try {
        $uxOwner = Invoke-RestMethod -Method Post -Uri "$uxApi/auth/preview-login" -ContentType application/json -Body '{}'
        break
    } catch {
        if ($uxAttempt -eq 29) { throw }
        Start-Sleep -Seconds 1
    }
}
$uxHeaders = @{ Authorization = 'Bearer ' + $uxOwner.access_token }
Invoke-RestMethod -Method Put -Uri "$uxApi/v1/me/active-organization" -Headers $uxHeaders -ContentType application/json -Body (@{organization_id=$OrganizationId} | ConvertTo-Json) | Out-Null
$uxSessions = [ordered]@{ owner = $uxOwner }
foreach ($uxPerson in @('member', 'billing', 'custom', 'personal', 'recipient')) {
    # Platform admission is independent of tenant membership. Use the normal
    # platform API; never bypass the admission gate or insert RBAC grants.
    Invoke-RestMethod -Method Post -Uri "$uxApi/auth/admin/invites/ensure-approved" -Headers $uxHeaders -ContentType application/json -Body (@{email="ux-$uxPerson@example.invalid"} | ConvertTo-Json) | Out-Null
    $uxSession = Invoke-RestMethod -Method Post -Uri "$uxApi/v1/admin/users/impersonate" -Headers $uxHeaders -ContentType application/json -Body (@{email="ux-$uxPerson@example.invalid"} | ConvertTo-Json)
    $uxSessions[$uxPerson] = $uxSession
    if ($uxPerson -in @('member', 'billing', 'custom')) {
        $uxRole = if ($uxPerson -eq 'billing') { 'billing_admin' } else { 'member' }
        Invoke-RestMethod -Method Put -Uri "$uxApi/v1/admin/active-org/members/$($uxSession.user.id)" -Headers $uxHeaders -ContentType application/json -Body (@{role=$uxRole} | ConvertTo-Json) | Out-Null
        $uxPersonHeaders = @{ Authorization = 'Bearer ' + $uxSession.access_token }
        for ($uxAttempt = 0; $uxAttempt -lt 15; $uxAttempt++) {
            try {
                Invoke-RestMethod -Method Put -Uri "$uxApi/v1/me/active-organization" -Headers $uxPersonHeaders -ContentType application/json -Body (@{organization_id=$OrganizationId} | ConvertTo-Json) | Out-Null
                break
            } catch {
                if ($uxAttempt -eq 14 -or $_.Exception.Response.StatusCode.value__ -ne 403) { throw }
                Start-Sleep -Seconds 1
            }
        }
    }
}
$uxOutput = Join-Path $uxRoot 'todos/ux'
New-Item -ItemType Directory -Force -Path $uxOutput | Out-Null
$uxSessions | ConvertTo-Json -Depth 10 | Set-Content -LiteralPath (Join-Path $uxOutput 'sessions.json')
Write-Host 'Seeded disposable identities and organization memberships. Sessions saved only under ignored todos/ux.'
Write-Host 'The custom fixture is an ordinary member used to verify custom-role denial. Personal provisioning and teams use their journey APIs.'
