#!/usr/bin/env pwsh
# install-prerequisites.ps1
# Install all infrastructure for native development mode

$ErrorActionPreference = "Stop"

Write-Host "========================================" -ForegroundColor Cyan
Write-Host "Installing Native Development Prerequisites" -ForegroundColor Cyan
Write-Host "========================================" -ForegroundColor Cyan
Write-Host ""

# Check if Chocolatey is installed
if (-not (Get-Command choco -ErrorAction SilentlyContinue)) {
    Write-Host "Installing Chocolatey..." -ForegroundColor Yellow
    Set-ExecutionPolicy Bypass -Scope Process -Force
    Invoke-Expression ((New-Object System.Net.WebClient).DownloadString('https://chocolatey.org/install.ps1'))
} else {
    Write-Host "✓ Chocolatey is already installed" -ForegroundColor Green
}

# Install PostgreSQL 18
Write-Host ""
Write-Host "Installing PostgreSQL 18..." -ForegroundColor Yellow
choco install postgresql18 --params '/Password:jan_password' -y --force

# Install Go tools for hot reload
Write-Host ""
Write-Host "Installing Go hot reload tool (air)..." -ForegroundColor Yellow
go install github.com/cosmtrek/air@latest

# Verify installations
Write-Host ""
Write-Host "========================================" -ForegroundColor Green
Write-Host "Prerequisites Installation Complete!" -ForegroundColor Green
Write-Host "========================================" -ForegroundColor Green
Write-Host ""
Write-Host "Next steps:" -ForegroundColor White
Write-Host "1. Configure PostgreSQL: Create 'tokamak' user and database" -ForegroundColor White
Write-Host "   SQL: CREATE USER tokamak WITH PASSWORD 'tokamak';" -ForegroundColor Gray
Write-Host "   SQL: CREATE DATABASE tokamak OWNER tokamak;" -ForegroundColor Gray
Write-Host ""
Write-Host "2. Set up GitHub OAuth App at https://github.com/settings/developers" -ForegroundColor White
Write-Host "   Callback URL: http://localhost:8080/auth/callback" -ForegroundColor Gray
Write-Host ""
Write-Host "3. Configure .env with JWT and GitHub OAuth credentials:" -ForegroundColor White
Write-Host "   JWT_SIGNING_SECRET=your-secret-key" -ForegroundColor Gray
Write-Host "   GITHUB_CONNECTOR_CLIENT_ID=your-client-id" -ForegroundColor Gray
Write-Host "   GITHUB_CONNECTOR_CLIENT_SECRET=your-client-secret" -ForegroundColor Gray
Write-Host ""
Write-Host "4. Run native services:" -ForegroundColor White
Write-Host "   make dev-run" -ForegroundColor Gray
Write-Host ""
Write-Host "Verification commands:" -ForegroundColor White
Write-Host "   psql --version" -ForegroundColor Gray
