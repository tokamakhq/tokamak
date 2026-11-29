param([int]$OrganizationId=1)
$ErrorActionPreference='Stop'
$uxRoot=Split-Path -Parent (Split-Path -Parent $PSScriptRoot)
$uxSessions=Get-Content -Raw (Join-Path $uxRoot 'todos/ux/sessions.json') | ConvertFrom-Json
$uxApi='http://localhost:38080'
function Assert-BudgetStatus($Role,$Path,$Expected,$Method='GET',$Body=$null){
 $uxArgs=@{Uri="$uxApi$Path";Method=$Method;Headers=@{Authorization='Bearer '+$uxSessions.$Role.access_token}}
 if($null -ne $Body){$uxArgs.ContentType='application/json';$uxArgs.Body=$Body|ConvertTo-Json -Depth 8}
 try{$uxResponse=Invoke-WebRequest @uxArgs;$uxActual=[int]$uxResponse.StatusCode}catch{$uxActual=[int]$_.Exception.Response.StatusCode}
 if($uxActual -ne $Expected){throw "$Role $Method $Path expected $Expected, got $uxActual"}
 Write-Host "PASS $Role $Method $Path $Expected"
}
$uxBase='/v1/admin/active-org/usage-limits'
Assert-BudgetStatus owner "$uxBase/workspace?expected_organization_id=$OrganizationId" 200
Assert-BudgetStatus billing "$uxBase/workspace?expected_organization_id=$OrganizationId" 200
Assert-BudgetStatus member "$uxBase/workspace?expected_organization_id=$OrganizationId" 403
Assert-BudgetStatus billing '/v1/admin/active-org/members' 403
Assert-BudgetStatus billing "$uxBase/workspace?expected_organization_id=999999" 409
Assert-BudgetStatus billing "$uxBase/policies?expected_organization_id=$OrganizationId" 403 POST @{scope_kind='team';scope_id=3;window_kind='calendar_month';limit_usd='10'}
Assert-BudgetStatus member "$uxBase/policies?expected_organization_id=$OrganizationId" 403 POST @{scope_kind='organization';scope_id=$OrganizationId;limit_usd='10'}
$uxWorkspace=Invoke-RestMethod -Uri "$uxApi$uxBase/workspace?expected_organization_id=$OrganizationId" -Headers @{Authorization='Bearer '+$uxSessions.billing.access_token}
if($uxWorkspace.organization_id -ne $OrganizationId){throw 'Workspace acting organization mismatch'}
if(-not @($uxWorkspace.targets|Where-Object {$_.scope_kind -eq 'team'}).Count){throw 'No selectable team fixture'}
foreach($uxTarget in $uxWorkspace.targets){if($uxTarget.PSObject.Properties.Name -contains 'email'){throw 'Budget target leaked contact field'}}
foreach($uxPolicy in $uxWorkspace.policies|Where-Object {$_.scope_kind -in @('team','user')}){if($uxPolicy.organization_id -ne $OrganizationId){throw 'Unanchored/foreign policy in tenant managed list'}}
Write-Host 'PASS budget target metadata and organization-bound managed policies'
