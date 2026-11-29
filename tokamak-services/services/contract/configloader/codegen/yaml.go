package codegen

import (
	"fmt"
	"os"
	"time"

	"tokamak/contract/configloader"

	"gopkg.in/yaml.v3"
)

// GenerateDefaultsYAML generates config/defaults.yaml from Go struct default tags
func GenerateDefaultsYAML(outputPath string) error {
	cfg := buildDefaultConfig()

	// Create YAML encoder
	f, err := os.Create(outputPath) //nolint:gosec // G304: output path is the generator CLI argument
	if err != nil {
		return fmt.Errorf("create output file: %w", err)
	}
	defer f.Close()

	// Write header comments
	header := `# Tokamak Default Configuration
# Generated from pkg/config/types.go
# DO NOT EDIT MANUALLY - this file is auto-generated
#
# To customize, create environment-specific overrides in:
#   - config/environments/development.yaml
#   - config/environments/staging.yaml
#   - config/environments/production.yaml

`
	if _, err := f.WriteString(header); err != nil {
		return fmt.Errorf("write header: %w", err)
	}

	// Encode YAML
	encoder := yaml.NewEncoder(f)
	encoder.SetIndent(2)

	if err := encoder.Encode(cfg); err != nil {
		return fmt.Errorf("encode yaml: %w", err)
	}

	fmt.Printf("✓ Generated %s\n", outputPath)
	return nil
}

// buildDefaultConfig creates a Config with all default values from struct tags
func buildDefaultConfig() *config.Config {
	return &config.Config{
		Meta: config.MetaConfig{
			Version:     "1.0.0",
			Environment: "development",
		},
		Infrastructure: config.InfrastructureConfig{
			Database: config.DatabaseConfig{
				Postgres: config.PostgresConfig{
					Host:            "api-db",
					Port:            5432,
					User:            "tokamak",
					Database:        "tokamak",
					Password:        "", // From secrets
					SSLMode:         "disable",
					MaxConnections:  100,
					MaxIdleConns:    5,
					MaxOpenConns:    15,
					ConnMaxLifetime: 30 * time.Minute,
				},
			},
			Auth: config.AuthConfig{
				JWT: config.JWTAuthConfig{
					SigningSecret:    "", // From secrets
					Issuer:           "tokamak",
					AccessTokenTTL:   1 * time.Hour,
					RefreshTokenTTL:  168 * time.Hour,
					AuthClockSkew:    60 * time.Second,
					OAuthRedirectURI: "http://localhost:8080/auth/callback",
				},
			},
		},
		Services: config.ServicesConfig{
			LLMAPI: config.LLMAPIConfig{ //nolint:gosec // G101: a config struct field name, not a credential
				HTTPPort:    8080,
				MetricsPort: 9091,
				LogLevel:    "info",
				LogFormat:   "json",
				AutoMigrate: true,
				APIKey: config.APIKeyConfig{
					Prefix:     "sk_live",
					DefaultTTL: 2160 * time.Hour,
					MaxTTL:     2160 * time.Hour,
					MaxPerUser: 100,
				},
				ModelProviderSecret:      "dev-only-model-provider-secret",
				ModelSyncEnabled:         true,
				ModelSyncIntervalMinutes: 60,
				MediaResolveURL:          "http://localhost:8080/media/v1/media/resolve",
				MediaResolveTimeout:      5 * time.Second,
			},
			ResponseAPI: config.ResponseAPIConfig{
				HTTPPort:     8082,
				LogLevel:     "info",
				LLMAPIURL:    "http://llm-api:8080",
				MaxToolDepth: 8,
				ToolTimeout:  45 * time.Second,
			},
		},
		Inference: config.InferenceConfig{},
		Monitoring: config.MonitoringConfig{
			OTEL: config.OTELConfig{
				Enabled:     false,
				ServiceName: "llm-api",
				Endpoint:    "http://otel-collector:4318",
				HTTPPort:    4318,
				GRPCPort:    4317,
			},
			Prometheus: config.PrometheusConfig{
				Port: 9090,
			},
			Grafana: config.GrafanaConfig{
				Port:          3001,
				AdminUser:     "admin",
				AdminPassword: "", // From secrets
			},
			Jaeger: config.JaegerConfig{
				UIPort: 16686,
			},
		},
	}
}
