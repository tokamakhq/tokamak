# Creates fresh, ignored local-only configuration. Never reads another checkout's env.
$ErrorActionPreference = 'Stop'
$uxRoot = (Resolve-Path (Join-Path $PSScriptRoot '../../../..')).Path
$uxEnvPath = Join-Path $uxRoot 'tokamak-services/.env'
if (Test-Path -LiteralPath $uxEnvPath) {
    throw 'This checkout already has .env. Preserve it and review its local configuration before using the UX stack.'
}
function New-UxSecret { [guid]::NewGuid().ToString('N') + [guid]::NewGuid().ToString('N') }
$uxSettings = [ordered]@{
    POSTGRES_USER = 'tokamak'
    POSTGRES_DB = 'tokamak'
    POSTGRES_PASSWORD = (New-UxSecret)
    POSTGRES_HOST = 'api-db'
    POSTGRES_PORT = '5432'
    GATEWAY_HTTP_PORT = '38080'
    GATEWAY_METRICS_PORT = '39092'
    WEB_PORT = '33001'
    ADMIN_PORT = '33003'
    DOCS_PORT = '33002'
    FAKESTRIPE_PORT = '32111'
    FAKESTRIPE_PUBLIC_URL = 'http://localhost:32111'
    TOKAMAK_CHECKOUT_ORIGINS = 'http://localhost:32111'
    WEB_API_BASE_URL = 'http://localhost:38080/'
    API_PUBLIC_URL = 'http://localhost:38080/'
    TOKAMAK_API_BASE_URL = 'http://localhost:38080/'
    ADMIN_BACKEND_URL = 'http://tokamak-gateway:38080'
    FRONTEND_OAUTH_REDIRECT_URI = 'http://localhost:33001/auth/callback'
    CORS_ALLOWED_ORIGINS = 'http://localhost:33001,http://localhost:33003'
    CORS_EXTRA_ORIGINS = 'http://localhost:33001,http://localhost:33003'
    PREVIEW_AUTH_MODE = 'local'
    PREVIEW_AUTH_EMAIL = 'preview@tokamak.local'
    SYSTEM_ADMIN_EMAIL = 'preview@tokamak.local'
    ADMIN_IMPERSONATION_ENABLED = 'true'
    JWT_SIGNING_SECRET = (New-UxSecret)
    TOKAMAK_AUTH_ENCRYPTION_SECRET = (New-UxSecret)
    TOKAMAK_AUTH_SERVICE_TOKEN = ('svc_' + (New-UxSecret))
    MODEL_PROVIDER_SECRET = (New-UxSecret)
    REMOTE_LLM_ENABLED = 'false'
    MODEL_SYNC_ENABLED = 'false'
    KEYCLOAK_ENABLED = 'false'
    MEDIA_STORAGE_BACKEND = 'local'
    MEDIA_PUBLIC_URL = 'http://localhost:38080'
    TOKAMAK_BILLING_INTERNAL_TOKENS = (New-UxSecret)
    TOKAMAK_BILLING_OPS_TOKENS = (New-UxSecret)
    TOKAMAK_BILLING_STRIPE_WEBHOOK_SECRET = ('whsec_' + (New-UxSecret))
    TOKAMAK_BILLING_DEPOSIT_BINDING_SECRETS = (New-UxSecret)
    TOKAMAK_BILLING_URL = 'http://tokamak-billing:8093'
    TOKAMAK_BILLING_CHECKOUT_APP_RETURN_URL = 'http://localhost:33001/settings/billing'
    TOKAMAK_BILLING_CHECKOUT_RETURN_BASE_URL = 'http://localhost:38080'
    TOKAMAK_STRIPE_ADAPTER = 'stub'
    ORG_PROVISIONING_ENABLED = 'true'
    LOG_LEVEL = 'info'
}
$uxLines = $uxSettings.GetEnumerator() | ForEach-Object { '{0}={1}' -f $_.Key, $_.Value }
[System.IO.File]::WriteAllLines($uxEnvPath, $uxLines, [System.Text.UTF8Encoding]::new($false))
Write-Host 'Created isolated local configuration with fresh secrets. No values printed.'
Write-Host 'Compose project: tokamak-customer-ux; customer :33001; admin :33003; API :38080; mail :38025.'
