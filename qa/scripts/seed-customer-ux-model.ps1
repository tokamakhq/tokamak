# Creates only a deterministic, locally routed provider and catalog prices.
$ErrorActionPreference='Stop'
$uxRoot=Split-Path -Parent (Split-Path -Parent $PSScriptRoot)
$uxSessions=Get-Content -Raw (Join-Path $uxRoot 'todos/ux/sessions.json') | ConvertFrom-Json
$uxApi='http://localhost:38080'
$uxHeaders=@{Authorization='Bearer '+$uxSessions.owner.access_token}
function Invoke-UxCatalog($Path,$Method='GET',$Body=$null){
 $uxArgs=@{Uri="$uxApi$Path";Headers=$uxHeaders;Method=$Method}
 if($null -ne $Body){$uxArgs.ContentType='application/json';$uxArgs.Body=$Body|ConvertTo-Json -Depth 12}
 Invoke-RestMethod @uxArgs
}
$uxProviders=Invoke-UxCatalog '/v1/admin/providers'
$uxProvider=@($uxProviders | Where-Object name -eq 'UX local inference')[0]
if(-not $uxProvider){
 $uxProvider=Invoke-UxCatalog '/v1/admin/providers' 'POST' @{name='UX local inference';vendor='openai';base_url='http://usagestub:9876/v1';api_key='stub-key-not-checked';active=$true;category='llm';auto_enable_new_models=$true;selected_model_ids=@('usagestub-mini','usagestub-error')}
} else {
 $null=Invoke-UxCatalog "/v1/admin/providers/$($uxProvider.id)/sync" 'POST' @{auto_enable_new_models=$true;selected_model_ids=@('usagestub-mini','usagestub-error')}
}
$uxRows=Invoke-UxCatalog '/v1/admin/models/provider-models'
if($uxRows.data){$uxRows=$uxRows.data}
$uxMatching=@($uxRows | Where-Object provider_id -eq $uxProvider.id)
if(-not $uxMatching.Count){throw 'Local model registration produced no provider models'}
# Prices and activation go through the catalog admin API: the price is
# an OVERRIDE on the offering itself, because only an edit that targets an
# offering writes its legacy billing price when that is still empty (a model
# default is not mirrored into such an offering, which then stays unbillable).
# The offering is activated after it is priced. An offering already on this
# price with a populated billing price gets no new version.
$uxPrice=@{lines=@(@{unit='per_1k_prompt_tokens';amount_micro_usd=1000000;currency='USD'},@{unit='per_1k_completion_tokens';amount_micro_usd=2000000;currency='USD'})}
$uxReason='seed-customer-ux-model: local inference fixture'
function Get-UxPriceKey($Price){ (@($Price.lines) | ForEach-Object { "$($_.unit)=$($_.amount_micro_usd)" } | Sort-Object) -join ';' }
foreach($uxRow in $uxMatching){
 $uxFound=$null
 $uxCandidates=(Invoke-UxCatalog "/v1/admin/models/manage/models?q=$([uri]::EscapeDataString($uxRow.model_public_id))").data | Sort-Object { $_.public_id -ne $uxRow.model_public_id }
 foreach($uxCandidate in @($uxCandidates)){
  $uxDetail=Invoke-UxCatalog "/v1/admin/models/manage/models/$($uxCandidate.id)"
  $uxOffering=@($uxDetail.offerings | Where-Object public_id -eq $uxRow.id)[0]
  if($uxOffering){$uxFound=@{model=$uxDetail.model;offering=$uxOffering};break}
 }
 if(-not $uxFound){throw "Offering $($uxRow.id) is not in the catalog admin API"}
 $uxHistory=Invoke-UxCatalog "/v1/admin/models/manage/models/$($uxFound.model.id)/prices"
 $uxGroup=@($uxHistory.overrides | Where-Object offering_id -eq $uxFound.offering.id)[0]
 $uxOpen=@($uxGroup.versions | Where-Object open -eq $true)[0]
 function Get-UxBilling(){
  $r=Invoke-UxCatalog '/v1/admin/models/provider-models'
  if($r.data){$r=$r.data}
  @($r | Where-Object id -eq $uxRow.id)[0].pricing
 }
 if(-not ($uxOpen -and (Get-UxPriceKey $uxOpen.price) -eq (Get-UxPriceKey $uxPrice) -and (Get-UxPriceKey (Get-UxBilling)) -eq (Get-UxPriceKey $uxPrice))){
  $null=Invoke-UxCatalog "/v1/admin/models/manage/models/$($uxFound.model.id)/prices" 'POST' @{offering_id=$uxFound.offering.id;price=$uxPrice;reason=$uxReason}
 }
 if(-not $uxFound.offering.active){
  $null=Invoke-UxCatalog "/v1/admin/models/manage/offerings/$($uxFound.offering.id)" 'PATCH' @{active=$true;reason=$uxReason}
 }
 if((Get-UxPriceKey (Get-UxBilling)) -ne (Get-UxPriceKey $uxPrice)){throw "Offering $($uxRow.id) has no billing price after the fixture override"}
}
$uxModel=@($uxMatching | Where-Object provider_original_model_id -eq 'usagestub-mini')[0]
if(-not $uxModel){throw 'Deterministic inference model missing'}
@{provider_id=$uxProvider.id;model_id=$uxModel.model_public_id} | ConvertTo-Json | Set-Content (Join-Path $uxRoot 'todos/ux/model.json') -Encoding utf8
Write-Host 'PASS local inference provider registered and every served model priced; public fixture IDs saved under todos/ux/model.json'
