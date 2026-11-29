# ----------------------------------------------------------------------
# config-test.ps1 -- Verify tokamak config commands (Windows)
# ----------------------------------------------------------------------
. "$PSScriptRoot\..\helpers\test-framework.ps1"

if (-not (Test-BinaryExists)) {
    Test-Skip "binary not found" "build first"
    Show-Summary
    return
}

Start-Suite "Config -- config show"

Initialize-TestConfig

$configHelp = Invoke-Tokamak config --help
Assert-Contains $configHelp "show" "config --help lists 'show' subcommand"
Assert-Contains $configHelp "claude" "config --help lists 'claude' subcommand"

Start-Suite "Config -- config show --help"

$showHelp = Invoke-Tokamak config show --help
Assert-Contains $showHelp "Display" "config show --help shows description"

Start-Suite "Config -- config claude --help"

$claudeHelp = Invoke-Tokamak config claude --help
Assert-Contains $claudeHelp "Claude" "config claude --help references Claude"

Start-Suite "Config -- Config File Structure"

$configSrc = Get-Content (Join-Path $Script:CliDir "src\config.rs") -Raw
Assert-Contains $configSrc "config_version" "config interface has config_version"
Assert-Contains $configSrc "api_endpoint" "config interface has api_endpoint"
Assert-Contains $configSrc "api_key" "config interface has api_key"
Assert-Contains $configSrc "default_model" "config interface has default_model"
Assert-Contains $configSrc "opus_model" "config interface has opus_model"
Assert-Contains $configSrc "sonnet_model" "config interface has sonnet_model"
Assert-Contains $configSrc "haiku_model" "config interface has haiku_model"
Assert-Contains $configSrc "email" "config interface has email"
Assert-Contains $configSrc "logging_enabled" "config interface has logging_enabled"
Assert-Contains $configSrc "created_at" "config interface has created_at"

Start-Suite "Config -- Migration Logic"

Assert-Contains $configSrc "DEPRECATED_ENDPOINTS" "config has deprecated endpoint mapping"
Assert-Contains $configSrc "https://dev.example.com" "migrates a leaked web URL"
Assert-Contains $configSrc "https://api-dev.example.com" "migrates it to the API URL"
Assert-Contains $configSrc "CURRENT_CONFIG_VERSION" "config has version tracking"

Start-Suite "Config -- Config File Permissions"

Assert-Contains $configSrc "0o600" "config file saved with 0o600 permissions"

Start-Suite "Config -- Config Directory Convention"

Assert-Contains $configSrc ".tokamak" "config directory is ~\.tokamak"
Assert-Contains $configSrc "config.json" "config filename is config.json"

Remove-TestConfig
Show-Summary
