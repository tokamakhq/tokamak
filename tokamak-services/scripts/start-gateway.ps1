# Start Tokamak core + gateway with env vars from tokamak-services/.env.
$ErrorActionPreference = "Stop"

$serviceRoot = Resolve-Path (Join-Path $PSScriptRoot "..")
$envFile = Join-Path $serviceRoot ".env"
if (Test-Path $envFile) {
    Get-Content $envFile | ForEach-Object {
        if ($_ -match '^([^#=]+)=(.*)$') {
            $key = $matches[1].Trim()
            $value = $matches[2].Trim()
            [System.Environment]::SetEnvironmentVariable($key, $value, 'Process')
        }
    }
    Write-Host "Loaded $envFile"
}

$coreDir = Join-Path $serviceRoot "services\core"
$gatewayDir = Join-Path $serviceRoot "services\gateway"

Write-Host "Starting tokamak-core on port 8090..."
$core = Start-Process -FilePath "powershell.exe" `
    -ArgumentList "-NoExit", "-Command", "& { Set-Location '$coreDir'; `$env:HTTP_PORT='8090'; `$env:METRICS_PORT='9091'; `$env:TOKAMAK_CORE_ACCEPT_LEGACY_AUTH='1'; go run ./cmd/core }" `
    -PassThru

Start-Sleep -Seconds 2

Write-Host "Starting tokamak-gateway on port 8080..."
$env:HTTP_PORT = "8080"
$env:METRICS_PORT = "9092"
$env:TOKAMAK_CORE_URL = "http://localhost:8090"
Set-Location $gatewayDir
go run ./cmd/gateway

if (-not $core.HasExited) {
    Stop-Process -Id $core.Id -Force
}
