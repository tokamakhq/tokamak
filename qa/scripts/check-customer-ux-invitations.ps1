# Read and refusal checks against the disposable invitation browser fixture.
param([int]$OrganizationId = 1)
$ErrorActionPreference = 'Stop'
$uxRoot = (Resolve-Path (Join-Path $PSScriptRoot '../..')).Path
$uxProject = docker inspect --format '{{ index .Config.Labels "com.docker.compose.project" }}' tokamak-customer-ux-api-db-1
if ($LASTEXITCODE -ne 0 -or $uxProject -ne 'tokamak-customer-ux') { throw 'Expected disposable customer UX stack.' }
$uxSessions = Get-Content -Raw (Join-Path $uxRoot 'todos/ux/sessions.json') | ConvertFrom-Json
$uxApi = 'http://localhost:38080'
$uxOwnerHeaders = @{Authorization='Bearer '+$uxSessions.owner.access_token}
$uxRows = (Invoke-RestMethod "$uxApi/v1/admin/active-org/invites" -Headers $uxOwnerHeaders).data
$uxMail = Invoke-RestMethod 'http://localhost:38025/api/v1/messages'
$uxInvite = $null
$uxMessage = $null
foreach ($uxCandidate in @($uxRows | Where-Object { $_.acceptance_completed_at -and $_.delivery_status -eq 'delivered' } | Sort-Object created_at -Descending)) {
    $uxMessage = $uxMail.messages | Where-Object { @($_.To | ForEach-Object { $_.Address }) -contains $uxCandidate.email -and $_.Subject -eq 'Join UX Atlas on Tokamak' } | Select-Object -First 1
    if ($uxMessage) { $uxInvite = $uxCandidate; break }
}
if (!$uxInvite -or !$uxMessage) { throw 'Complete a recipient invitation browser journey with a retained Mailpit message first.' }
$uxMembers = (Invoke-RestMethod "$uxApi/v1/admin/active-org/members" -Headers $uxOwnerHeaders).data
$uxRecipient = $uxMembers | Where-Object email -eq $uxInvite.email | Select-Object -First 1
if (!$uxRecipient) { throw 'Accepted recipient missing from organization.' }
$uxBody = Invoke-RestMethod ('http://localhost:38025/api/v1/message/' + $uxMessage.ID)
$uxMatch = [regex]::Match($uxBody.Text, 'http://localhost:33001/invites/(invtok_[a-z0-9]+)')
if (!$uxMatch.Success) { throw 'Local acceptance link missing from message.' }
$uxToken = $uxMatch.Groups[1].Value
function Assert-UxRefusal($uxMethod, $uxPath, $uxHeaders, $uxPayload, $uxExpected) {
    $uxArgs = @{Method=$uxMethod;Uri="$uxApi$uxPath";Headers=$uxHeaders;ContentType='application/json'}
    if ($null -ne $uxPayload) { $uxArgs.Body=$uxPayload | ConvertTo-Json -Depth 5 }
    try { Invoke-RestMethod @uxArgs | Out-Null; throw 'Unexpectedly allowed invitation operation.' }
    catch { if ($_.Exception.Response.StatusCode.value__ -ne $uxExpected) { throw } }
    Write-Host "PASS $uxMethod invitation check refused with $uxExpected"
}
Assert-UxRefusal Get "/v1/invites/$uxToken" $uxOwnerHeaders $null 403
Assert-UxRefusal Post '/v1/admin/active-org/invites' $uxOwnerHeaders @{email='ux-negative@example.invalid';role='owner';team_ids=@()} 400
Assert-UxRefusal Post '/v1/admin/active-org/invites' $uxOwnerHeaders @{email='ux-negative@example.invalid';role='member';team_ids=@(3)} 400
Assert-UxRefusal Patch "/v1/admin/active-org/invites/$($uxInvite.id)/teams" $uxOwnerHeaders @{team_ids=@()} 409
Assert-UxRefusal Post "/v1/admin/active-org/invites/$($uxInvite.id)/deliver" @{Authorization='Bearer '+$uxSessions.member.access_token} $null 403
foreach ($uxTeamId in $uxInvite.team_ids) {
    $uxRoster = (Invoke-RestMethod "$uxApi/v1/admin/active-org/teams/$uxTeamId/members" -Headers $uxOwnerHeaders).data
    if (!($uxRoster | Where-Object user_id -eq $uxRecipient.user_id)) { throw "Recipient missing from team $uxTeamId" }
}
Write-Host 'PASS Mailpit delivery, completed acceptance and selected team memberships.'
