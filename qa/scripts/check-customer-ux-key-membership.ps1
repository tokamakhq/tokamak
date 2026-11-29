# Exercise a disposable member's immutable default-team key through live auth.
$ErrorActionPreference = 'Stop'
$uxApi = 'http://localhost:38080'
$uxProject = docker inspect --format '{{ index .Config.Labels "com.docker.compose.project" }}' tokamak-customer-ux-api-db-1
if ($uxProject -ne 'tokamak-customer-ux') { throw 'Expected disposable customer UX stack.' }
$uxOwner = Invoke-RestMethod -Method Post "$uxApi/auth/preview-login" -ContentType application/json -Body '{}'
$uxHeaders = @{Authorization='Bearer '+$uxOwner.access_token}
Invoke-RestMethod -Method Put "$uxApi/v1/me/active-organization" -Headers $uxHeaders -ContentType application/json -Body '{"organization_id":1}' | Out-Null
$uxMember = Invoke-RestMethod -Method Post "$uxApi/v1/admin/users/impersonate" -Headers $uxHeaders -ContentType application/json -Body '{"email":"ux-member@example.invalid"}'
$uxMemberHeaders = @{Authorization='Bearer '+$uxMember.access_token}
$uxUserId = $uxMember.user.id
$uxRoster = (Invoke-RestMethod "$uxApi/v1/admin/active-org/teams/4/members" -Headers $uxHeaders).data
$uxMembership = $uxRoster | Where-Object user_id -eq $uxUserId
if (!$uxMembership -or $uxMembership.role -ne 'member') { throw 'Expected the disposable plain member in Atlas Browser Journey.' }
$uxKey = $null
$uxRemoved = $false
try {
    $uxKey = Invoke-RestMethod -Method Post "$uxApi/auth/api-keys" -Headers $uxMemberHeaders -ContentType application/json -Body '{"name":"UX membership boundary test","organization_id":1,"default_team_id":4}'
    $uxKeyHeaders = @{Authorization='Bearer '+$uxKey.key}
    Invoke-RestMethod "$uxApi/v1/models" -Headers $uxKeyHeaders | Out-Null
    Invoke-RestMethod -Method Delete "$uxApi/v1/admin/active-org/teams/4/members/$uxUserId" -Headers $uxHeaders | Out-Null
    $uxRemoved = $true
    # Core mirrors team membership to auth through its existing durable outbox.
    # Wait for that propagation; each key authentication then rechecks auth state.
    $uxRefused = $false
    for ($uxAttempt = 0; $uxAttempt -lt 30; $uxAttempt++) {
        try { Invoke-RestMethod "$uxApi/v1/models" -Headers $uxKeyHeaders | Out-Null }
        catch {
            if ($_.Exception.Response.StatusCode.value__ -ne 403 -or $_.ErrorDetails.Message -notmatch 'default_team_unavailable') { throw }
            $uxRefused = $true
            break
        }
        Start-Sleep -Milliseconds 500
    }
    if (!$uxRefused) { throw 'Removed membership did not propagate to key authentication.' }
    Write-Host 'PASS live default-team authentication refuses removed membership after outbox synchronization (403); no fallback to unassigned traffic.'
} finally {
    if ($uxRemoved) {
        Invoke-RestMethod -Method Put "$uxApi/v1/admin/active-org/teams/4/members/$uxUserId" -Headers $uxHeaders -ContentType application/json -Body '{"role":"member"}' | Out-Null
    }
    if ($uxKey) {
        Invoke-RestMethod -Method Delete "$uxApi/auth/api-keys/$($uxKey.id)" -Headers $uxMemberHeaders | Out-Null
    }
}
Write-Host 'Restored the fixture membership and revoked the disposable key.'
