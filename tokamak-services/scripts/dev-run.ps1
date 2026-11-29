#!/usr/bin/env pwsh
# dev-run.ps1 - Native development mode for Tokamak
# Runs all services natively (no Docker) with hot reload support

$ErrorActionPreference = "Stop"

$script:Jobs = @()

function Write-Header {
    param([string]$Message)
    Write-Host ""
    Write-Host "========================================" -ForegroundColor Cyan
    Write-Host $Message -ForegroundColor Cyan
    Write-Host "========================================" -ForegroundColor Cyan
    Write-Host ""
}

function Start-ServiceJob {
    param(
        [string]$Name,
        [string]$WorkingDir,
        [string]$Command,
        [string]$Description
    )

    Write-Host "Starting $Description..." -ForegroundColor Yellow

    try {
        $job = Start-Process -FilePath "powershell.exe" -ArgumentList "-Command", "& { Set-Location '$WorkingDir'; $Command }" -PassThru -NoNewWindow
        $script:Jobs += @{ Name = $Name; Process = $job }
        Write-Host "  ✓ $Description started" -ForegroundColor Green
    } catch {
        Write-Host "  ✗ Failed to start $Description: $_" -ForegroundColor Red
    }
}

function Stop-AllServices {
    Write-Header "Stopping Native Services"

    # Stop Go services
    $processes = @("gateway", "core", "air")
    foreach ($proc in $processes) {
        Get-Process -Name $proc -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
    }

    # Stop Node.js servers
    Write-Host "Stopping web dev servers..." -ForegroundColor Yellow
    Get-Process -Name "node" -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue

    Write-Host "All services stopped" -ForegroundColor Green
}

function Test-Infrastructure {
    Write-Host "Checking infrastructure..." -ForegroundColor Yellow

    $ready = $true

    # Check PostgreSQL
    try {
        $null = Invoke-WebRequest -Uri "http://localhost:5432" -UseBasicParsing -TimeoutSec 2 -ErrorAction Stop
        Write-Host "  ✓ PostgreSQL: healthy" -ForegroundColor Green
    } catch {
        Write-Host "  ✗ PostgreSQL: not running (required for API services)" -ForegroundColor Red
        $ready = $false
    }

    return $ready
}

function Start-InfraServices {
    Write-Header "Starting Infrastructure Services"
    Write-Host "Infrastructure services are managed externally (PostgreSQL)" -ForegroundColor Gray
}

function Start-APIServices {
    Write-Header "Starting API Services (gateway + core)"

    $coreDir = Join-Path $PWD "services/core"
    $gatewayDir = Join-Path $PWD "services/gateway"
    $coreCmd = '$env:HTTP_PORT="8090"; $env:METRICS_PORT="9091"; $env:TOKAMAK_CORE_ACCEPT_LEGACY_AUTH="1"; go run ./cmd/core'
    $gatewayCmd = '$env:HTTP_PORT="8080"; $env:METRICS_PORT="9092"; $env:TOKAMAK_CORE_URL="http://localhost:8090"; go run ./cmd/gateway'

    Start-ServiceJob -Name "core" -WorkingDir $coreDir -Command $coreCmd -Description "Tokamak Core (port 8090)"
    Start-Sleep -Seconds 2
    Start-ServiceJob -Name "gateway" -WorkingDir $gatewayDir -Command $gatewayCmd -Description "Tokamak Gateway (port 8080)"
}

function Start-WebServices {
    Write-Header "Starting Web Services"

    # Start Web App (Vite)
    Write-Host "Starting Web App (React + Vite)..." -ForegroundColor Yellow
    try {
        $job = Start-Process -FilePath "npm" -ArgumentList "run", "dev", "--", "--host", "0.0.0.0" -WorkingDirectory "$PWD/../tokamak-web" -PassThru -NoNewWindow
        $script:Jobs += @{ Name = "web"; Process = $job }
        Write-Host "  ✓ Web App started on port 3001" -ForegroundColor Green
    } catch {
        Write-Host "  ✗ Failed to start Web App" -ForegroundColor Red
    }
}

function Show-ServiceInfo {
    Write-Header "Native Development Services Running"
    Write-Host ""
    Write-Host "Infrastructure:" -ForegroundColor White
    Write-Host "  PostgreSQL:    localhost:5432" -ForegroundColor Gray
    Write-Host ""
    Write-Host "API Services:" -ForegroundColor White
    Write-Host "  Gateway:       http://localhost:8080 (public)" -ForegroundColor Gray
    Write-Host "  Core:          http://localhost:8090 (cluster-private)" -ForegroundColor Gray
    Write-Host ""
    Write-Host "Web Applications:" -ForegroundColor White
    Write-Host "  Web App:       http://localhost:3001" -ForegroundColor Gray
    Write-Host "  Platform:      http://localhost:3000" -ForegroundColor Gray
    Write-Host ""
    Write-Host "Test commands:" -ForegroundColor White
    Write-Host "  curl http://localhost:8080/v1/models        # Gateway" -ForegroundColor Gray
    Write-Host "  curl http://localhost:8080/healthz           # Gateway direct" -ForegroundColor Gray
    Write-Host ""
    Write-Host "Press Ctrl+C to stop all services" -ForegroundColor Yellow
}

function Wait-ForExit {
    Write-Host ""
    Write-Host "Waiting for services... (Ctrl+C to stop)" -ForegroundColor Cyan

    try {
        while ($true) {
            Start-Sleep -Seconds 1
        }
    } finally {
        Stop-AllServices
    }
}

# Main execution
$action = $args[0]

switch ($action) {
    "stop" {
        Stop-AllServices
        exit 0
    }
    "status" {
        $infraReady = Test-Infrastructure
        exit $(if (-not $infraReady) { 1 } else { 0 })
    }
    default {
        Write-Header "Tokamak - Native Development Mode"

        # Check prerequisites
        Write-Host "Checking prerequisites..." -ForegroundColor Yellow

        $prereqs_ok = $true

        # Check Go
        if (Get-Command go -ErrorAction SilentlyContinue) {
            $goVersion = (go version).Split()[2]
            Write-Host "  ✓ Go: $goVersion" -ForegroundColor Green
        } else {
            Write-Host "  ✗ Go not found" -ForegroundColor Red
            $prereqs_ok = $false
        }

        # Check Node.js
        if (Get-Command node -ErrorAction SilentlyContinue) {
            $nodeVersion = (node --version)
            Write-Host "  ✓ Node.js: $nodeVersion" -ForegroundColor Green
        } else {
            Write-Host "  ✗ Node.js not found" -ForegroundColor Red
            $prereqs_ok = $false
        }

        if (-not $prereqs_ok) {
            Write-Host ""
            Write-Host "Missing prerequisites. Run:" -ForegroundColor Red
            Write-Host "  pwsh scripts/install-prerequisites.ps1" -ForegroundColor Gray
            exit 1
        }

        # Check infrastructure
        $infraReady = Test-Infrastructure
        if (-not $infraReady) {
            Write-Host ""
            Write-Host "Infrastructure not ready. Please start:" -ForegroundColor Red
            Write-Host "  1. PostgreSQL: Native install or Docker" -ForegroundColor Gray
            exit 1
        }

        # Start services
        Start-InfraServices
        Start-APIServices
        Start-WebServices
        Show-ServiceInfo
        Wait-ForExit
    }
}
