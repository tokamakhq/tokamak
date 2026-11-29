package config

import "time"

// Config is the root configuration structure for Tokamak.
// This is the canonical source of truth - all schemas, defaults, and documentation
// are generated from these struct definitions.
type Config struct {
	Meta           MetaConfig           `yaml:"meta" json:"meta" jsonschema:"required"`
	Infrastructure InfrastructureConfig `yaml:"infrastructure" json:"infrastructure" jsonschema:"required"`
	Services       ServicesConfig       `yaml:"services" json:"services" jsonschema:"required"`
	Inference      InferenceConfig      `yaml:"inference" json:"inference"`
	Monitoring     MonitoringConfig     `yaml:"monitoring" json:"monitoring"`
}

// MetaConfig contains metadata about the configuration itself
type MetaConfig struct {
	// Version of the configuration schema
	Version string `yaml:"version" json:"version" env:"CONFIG_VERSION" envDefault:"1.0.0" jsonschema:"required" description:"Configuration schema version"`

	// Environment name (development, staging, production, etc.)
	Environment string `yaml:"environment" json:"environment" env:"ENVIRONMENT" envDefault:"development" jsonschema:"required" description:"Deployment environment name"`
}

// InfrastructureConfig contains settings for core infrastructure services
type InfrastructureConfig struct {
	Database DatabaseConfig `yaml:"database" json:"database" jsonschema:"required"`
	Auth     AuthConfig     `yaml:"auth" json:"auth" jsonschema:"required"`
}

// DatabaseConfig contains PostgreSQL database settings
type DatabaseConfig struct {
	Postgres PostgresConfig `yaml:"postgres" json:"postgres" jsonschema:"required"`
}

// PostgresConfig contains PostgreSQL-specific settings
type PostgresConfig struct {
	// Database host (Docker internal DNS or FQDN)
	Host string `yaml:"host" json:"host" env:"POSTGRES_HOST" envDefault:"api-db" jsonschema:"required" description:"PostgreSQL host (Docker service name or FQDN)"`

	// Database port
	Port int `yaml:"port" json:"port" env:"POSTGRES_PORT" envDefault:"5432" jsonschema:"required,minimum=1,maximum=65535" description:"PostgreSQL port"`

	// Database user
	User string `yaml:"user" json:"user" env:"POSTGRES_USER" envDefault:"tokamak" jsonschema:"required" description:"PostgreSQL username"`

	// Database name
	Database string `yaml:"database" json:"database" env:"POSTGRES_DB" envDefault:"tokamak" jsonschema:"required" description:"PostgreSQL database name"`

	// Database password (loaded from secrets)
	Password string `yaml:"password,omitempty" json:"password,omitempty" env:"POSTGRES_PASSWORD" jsonschema:"required" description:"PostgreSQL password (from secret provider)"`

	// SSL mode (disable, require, verify-ca, verify-full)
	SSLMode string `yaml:"ssl_mode" json:"ssl_mode" env:"POSTGRES_SSL_MODE" envDefault:"disable" jsonschema:"enum=disable,enum=require,enum=verify-ca,enum=verify-full" description:"PostgreSQL SSL mode"`

	// Maximum number of open connections
	MaxConnections int `yaml:"max_connections" json:"max_connections" env:"POSTGRES_MAX_CONNECTIONS" envDefault:"100" jsonschema:"minimum=1,maximum=1000" description:"Maximum number of database connections"`

	// Maximum idle connections
	MaxIdleConns int `yaml:"max_idle_conns" json:"max_idle_conns" env:"DB_MAX_IDLE_CONNS" envDefault:"5" jsonschema:"minimum=1" description:"Maximum idle connections in pool"`

	// Maximum open connections
	MaxOpenConns int `yaml:"max_open_conns" json:"max_open_conns" env:"DB_MAX_OPEN_CONNS" envDefault:"15" jsonschema:"minimum=1" description:"Maximum open connections in pool"`

	// Connection max lifetime
	ConnMaxLifetime time.Duration `yaml:"conn_max_lifetime" json:"conn_max_lifetime" env:"DB_CONN_MAX_LIFETIME" envDefault:"30m" description:"Maximum connection lifetime"`
}

// AuthConfig contains authentication and authorization settings
type AuthConfig struct {
	JWT JWTAuthConfig `yaml:"jwt" json:"jwt" jsonschema:"required"`
}

// JWTAuthConfig contains JWT authentication settings (GitHub OAuth + self-signed HS256)
type JWTAuthConfig struct {
	// JWT signing secret (min 32 bytes, HS256)
	SigningSecret string `yaml:"signing_secret,omitempty" json:"signing_secret,omitempty" env:"JWT_SIGNING_SECRET" jsonschema:"required" description:"JWT signing secret (min 32 bytes, HS256)"`

	// JWT issuer claim
	Issuer string `yaml:"issuer" json:"issuer" env:"JWT_ISSUER" envDefault:"tokamak" jsonschema:"required" description:"JWT issuer claim"`

	// Access token TTL
	AccessTokenTTL time.Duration `yaml:"access_token_ttl" json:"access_token_ttl" env:"JWT_ACCESS_TOKEN_TTL" envDefault:"1h" description:"JWT access token TTL"`

	// Refresh token TTL
	RefreshTokenTTL time.Duration `yaml:"refresh_token_ttl" json:"refresh_token_ttl" env:"JWT_REFRESH_TOKEN_TTL" envDefault:"168h" description:"JWT refresh token TTL"`

	// Auth clock skew tolerance
	AuthClockSkew time.Duration `yaml:"auth_clock_skew" json:"auth_clock_skew" env:"AUTH_CLOCK_SKEW" envDefault:"60s" description:"Clock skew tolerance for auth"`

	// OAuth redirect URI
	OAuthRedirectURI string `yaml:"oauth_redirect_uri" json:"oauth_redirect_uri" env:"OAUTH_REDIRECT_URI" envDefault:"http://localhost:8080/auth/callback" jsonschema:"required,format=uri" description:"OAuth redirect URI"`

	// System admin emails (comma-separated)
	SystemAdminEmail string `yaml:"system_admin_email" json:"system_admin_email" env:"SYSTEM_ADMIN_EMAIL" description:"Comma-separated system admin emails"`
}

// ServicesConfig contains settings for all Tokamak services
type ServicesConfig struct {
	LLMAPI      LLMAPIConfig      `yaml:"llm_api" json:"llm_api" jsonschema:"required"`
	ResponseAPI ResponseAPIConfig `yaml:"response_api" json:"response_api" jsonschema:"required"`
	MemoryTools MemoryToolsConfig `yaml:"memory_tools" json:"memory_tools" jsonschema:"required"`
}

// LLMAPIConfig contains settings for the LLM API service
type LLMAPIConfig struct {
	// HTTP port
	HTTPPort int `yaml:"http_port" json:"http_port" env:"HTTP_PORT" envDefault:"8080" jsonschema:"minimum=1,maximum=65535" description:"LLM API HTTP port"`

	// Metrics port
	MetricsPort int `yaml:"metrics_port" json:"metrics_port" env:"METRICS_PORT" envDefault:"9091" jsonschema:"minimum=1,maximum=65535" description:"Metrics port"`

	// Log level
	LogLevel string `yaml:"log_level" json:"log_level" env:"LOG_LEVEL" envDefault:"info" jsonschema:"enum=debug,enum=info,enum=warn,enum=error" description:"Log level"`

	// Log format
	LogFormat string `yaml:"log_format" json:"log_format" env:"LOG_FORMAT" envDefault:"json" jsonschema:"enum=json,enum=console" description:"Log format"`

	// Auto-migrate database on startup
	AutoMigrate bool `yaml:"auto_migrate" json:"auto_migrate" env:"AUTO_MIGRATE" envDefault:"true" description:"Auto-migrate database on startup"`

	// API key settings
	APIKey APIKeyConfig `yaml:"api_key" json:"api_key"`

	// Model provider secret
	ModelProviderSecret string `yaml:"model_provider_secret,omitempty" json:"model_provider_secret,omitempty" env:"MODEL_PROVIDER_SECRET" envDefault:"dev-only-model-provider-secret" description:"Model provider secret"`

	// Model sync settings
	ModelSyncEnabled         bool   `yaml:"model_sync_enabled" json:"model_sync_enabled" env:"MODEL_SYNC_ENABLED" envDefault:"true" description:"Enable model synchronization"`
	ModelSyncIntervalMinutes int    `yaml:"model_sync_interval_minutes" json:"model_sync_interval_minutes" env:"MODEL_SYNC_INTERVAL_MINUTES" envDefault:"60" jsonschema:"minimum=1" description:"Model sync interval in minutes"`
	CatalogSyncMode          string `yaml:"catalog_sync_mode" json:"catalog_sync_mode" env:"CATALOG_SYNC_MODE" envDefault:"legacy" jsonschema:"enum=legacy,enum=inbox" description:"What a provider sync writes: legacy creates models and offerings; inbox only records discovered models (restart required)"`
	PriceSource              string `yaml:"price_source" json:"price_source" env:"PRICE_SOURCE" envDefault:"legacy" jsonschema:"enum=legacy,enum=shadow,enum=offerings" description:"Where inference reads a price from: legacy reads provider_models.pricing; shadow also compares the offering price versions; offerings charges from them (restart required)"`

	// Media integration
	MediaResolveURL     string        `yaml:"media_resolve_url" json:"media_resolve_url" env:"MEDIA_RESOLVE_URL" envDefault:"http://localhost:8080/media/v1/media/resolve" jsonschema:"format=uri" description:"Media resolve URL"`
	MediaResolveTimeout time.Duration `yaml:"media_resolve_timeout" json:"media_resolve_timeout" env:"MEDIA_RESOLVE_TIMEOUT" envDefault:"5s" description:"Media resolve timeout"`
}

// APIKeyConfig contains API key management settings
type APIKeyConfig struct {
	// API key prefix
	Prefix string `yaml:"prefix" json:"prefix" env:"API_KEY_PREFIX" envDefault:"sk_live" description:"API key prefix"`

	// Default TTL for new API keys
	DefaultTTL time.Duration `yaml:"default_ttl" json:"default_ttl" env:"API_KEY_DEFAULT_TTL" envDefault:"2160h" description:"Default API key TTL (90 days)"`

	// Maximum TTL for API keys
	MaxTTL time.Duration `yaml:"max_ttl" json:"max_ttl" env:"API_KEY_MAX_TTL" envDefault:"2160h" description:"Maximum API key TTL"`

	// Maximum API keys per user
	MaxPerUser int `yaml:"max_per_user" json:"max_per_user" env:"API_KEY_MAX_PER_USER" envDefault:"100" jsonschema:"minimum=1" description:"Maximum API keys per user"`
}

// S3Config contains S3/object storage settings
type S3Config struct {
	// S3 endpoint URL
	Endpoint string `yaml:"endpoint" json:"endpoint" env:"MEDIA_S3_ENDPOINT" envDefault:"https://s3.example.com" jsonschema:"format=uri" description:"S3 endpoint URL"`

	// S3 public endpoint (for presigned URLs)
	PublicEndpoint string `yaml:"public_endpoint" json:"public_endpoint" env:"MEDIA_S3_PUBLIC_ENDPOINT" jsonschema:"format=uri" description:"S3 public endpoint URL"`

	// S3 region
	Region string `yaml:"region" json:"region" env:"MEDIA_S3_REGION" envDefault:"us-west-2" description:"S3 region"`

	// S3 bucket name
	Bucket string `yaml:"bucket" json:"bucket" env:"MEDIA_S3_BUCKET" envDefault:"platform-dev" description:"S3 bucket name"`

	// S3 access key (from secrets)
	AccessKey string `yaml:"access_key,omitempty" json:"access_key,omitempty" env:"MEDIA_S3_ACCESS_KEY_ID" description:"S3 access key ID (AWS standard naming)"`

	// S3 secret key (from secrets)
	SecretKey string `yaml:"secret_key,omitempty" json:"secret_key,omitempty" env:"MEDIA_S3_SECRET_ACCESS_KEY" description:"S3 secret access key (AWS standard naming)"`

	// Use path-style addressing
	UsePathStyle bool `yaml:"use_path_style" json:"use_path_style" env:"MEDIA_S3_USE_PATH_STYLE" envDefault:"true" description:"Use S3 path-style addressing"`

	// Presigned URL TTL
	PresignTTL time.Duration `yaml:"presign_ttl" json:"presign_ttl" env:"MEDIA_S3_PRESIGN_TTL" envDefault:"168h" description:"Presigned URL TTL"`
}

// ResponseAPIConfig contains settings for the Response API service
type ResponseAPIConfig struct {
	// HTTP port
	HTTPPort int `yaml:"http_port" json:"http_port" env:"RESPONSE_API_PORT" envDefault:"8082" jsonschema:"minimum=1,maximum=65535" description:"Response API HTTP port"`

	// Log level
	LogLevel string `yaml:"log_level" json:"log_level" env:"LOG_LEVEL" envDefault:"info" jsonschema:"enum=debug,enum=info,enum=warn,enum=error" description:"Log level"`

	// LLM API URL
	LLMAPIURL string `yaml:"llm_api_url" json:"llm_api_url" env:"LLM_API_URL" envDefault:"http://llm-api:8080" jsonschema:"format=uri" description:"LLM API service URL"`

	// Maximum tool execution depth
	MaxToolDepth int `yaml:"max_tool_depth" json:"max_tool_depth" env:"MAX_TOOL_EXECUTION_DEPTH" envDefault:"8" jsonschema:"minimum=1,maximum=20" description:"Maximum tool execution depth"`

	// Tool execution timeout
	ToolTimeout time.Duration `yaml:"tool_timeout" json:"tool_timeout" env:"TOOL_EXECUTION_TIMEOUT" envDefault:"45s" description:"Tool execution timeout"`
}

// InferenceConfig contains settings for inference services
type InferenceConfig struct{}

// MonitoringConfig contains observability and monitoring settings
type MonitoringConfig struct {
	OTEL       OTELConfig       `yaml:"otel" json:"otel"`
	Prometheus PrometheusConfig `yaml:"prometheus" json:"prometheus"`
	Grafana    GrafanaConfig    `yaml:"grafana" json:"grafana"`
	Jaeger     JaegerConfig     `yaml:"jaeger" json:"jaeger"`
}

// OTELConfig contains OpenTelemetry settings
type OTELConfig struct {
	// Enable OpenTelemetry
	Enabled bool `yaml:"enabled" json:"enabled" env:"OTEL_ENABLED" envDefault:"true" description:"Enable OpenTelemetry tracing"`

	// Enable tracing
	TracingEnabled bool `yaml:"tracing_enabled" json:"tracing_enabled" env:"ENABLE_TRACING" envDefault:"true" description:"Enable distributed tracing"`

	// Service name
	ServiceName string `yaml:"service_name" json:"service_name" env:"OTEL_SERVICE_NAME" envDefault:"llm-api" description:"OpenTelemetry service name"`

	// Service version
	ServiceVersion string `yaml:"service_version" json:"service_version" env:"OTEL_SERVICE_VERSION" envDefault:"unknown" description:"Service version for telemetry"`

	// OTLP exporter endpoint
	Endpoint string `yaml:"endpoint" json:"endpoint" env:"OTEL_EXPORTER_OTLP_ENDPOINT" envDefault:"http://otel-collector:4318" jsonschema:"format=uri" description:"OTLP exporter endpoint"`

	// OTLP headers
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty" description:"OTLP exporter headers"`

	// Sampling rate (0.0 - 1.0)
	SamplingRate float64 `yaml:"sampling_rate" json:"sampling_rate" env:"OTEL_TRACES_SAMPLER_ARG" envDefault:"1.0" jsonschema:"minimum=0,maximum=1" description:"Trace sampling rate (0.0 to 1.0)"`

	// PII sanitization level
	PIILevel string `yaml:"pii_level" json:"pii_level" env:"TELEMETRY_PII_LEVEL" envDefault:"hashed" jsonschema:"enum=none,enum=hashed,enum=full" description:"PII sanitization level: none (redact all), hashed (hash PII), full (no sanitization)"`

	// Metric interval
	MetricInterval string `yaml:"metric_interval" json:"metric_interval" env:"OTEL_METRIC_EXPORT_INTERVAL" envDefault:"15s" description:"Metric export interval (e.g., 15s, 1m)"`

	// HTTP port
	HTTPPort int `yaml:"http_port" json:"http_port" env:"OTEL_HTTP_PORT" envDefault:"4318" jsonschema:"minimum=1,maximum=65535" description:"OTLP HTTP port"`

	// gRPC port
	GRPCPort int `yaml:"grpc_port" json:"grpc_port" env:"OTEL_GRPC_PORT" envDefault:"4317" jsonschema:"minimum=1,maximum=65535" description:"OTLP gRPC port"`
}

// PrometheusConfig contains Prometheus settings
type PrometheusConfig struct {
	// Prometheus port
	Port int `yaml:"port" json:"port" env:"PROMETHEUS_PORT" envDefault:"9090" jsonschema:"minimum=1,maximum=65535" description:"Prometheus HTTP port"`
}

// GrafanaConfig contains Grafana settings
type GrafanaConfig struct {
	// Grafana port
	Port int `yaml:"port" json:"port" env:"GRAFANA_PORT" envDefault:"3001" jsonschema:"minimum=1,maximum=65535" description:"Grafana HTTP port"`

	// Grafana admin user
	AdminUser string `yaml:"admin_user" json:"admin_user" env:"GRAFANA_ADMIN_USER" envDefault:"admin" description:"Grafana admin username"`

	// Grafana admin password (from secrets)
	AdminPassword string `yaml:"admin_password,omitempty" json:"admin_password,omitempty" env:"GRAFANA_ADMIN_PASSWORD" description:"Grafana admin password (from secret provider)"`
}

// JaegerConfig contains Jaeger settings
type JaegerConfig struct {
	// Jaeger UI port
	UIPort int `yaml:"ui_port" json:"ui_port" env:"JAEGER_UI_PORT" envDefault:"16686" jsonschema:"minimum=1,maximum=65535" description:"Jaeger UI port"`
}

// MemoryToolsConfig contains settings for the Memory Tools service
type MemoryToolsConfig struct {
	// Enable memory tools
	Enabled bool `yaml:"enabled" json:"enabled" env:"MEMORY_TOOLS_ENABLED" envDefault:"false" description:"Enable memory tools service"`

	// HTTP port
	HTTPPort int `yaml:"http_port" json:"http_port" env:"MEMORY_TOOLS_PORT" envDefault:"8090" jsonschema:"minimum=1,maximum=65535" description:"Memory Tools HTTP port"`

	// Embedding service configuration
	Embedding EmbeddingConfig `yaml:"embedding" json:"embedding"`
}

// EmbeddingConfig contains settings for the embedding service
type EmbeddingConfig struct {
	// Base URL for the embedding service
	BaseURL string `yaml:"base_url" json:"base_url" env:"EMBEDDING_SERVICE_URL" jsonschema:"format=uri" description:"Embedding service base URL"`

	// API key for the embedding service
	APIKey string `yaml:"api_key,omitempty" json:"api_key,omitempty" env:"EMBEDDING_SERVICE_API_KEY" description:"Embedding service API key"`

	// Timeout for embedding requests
	Timeout time.Duration `yaml:"timeout" json:"timeout" env:"EMBEDDING_SERVICE_TIMEOUT" envDefault:"30s" description:"Embedding service timeout"`

	// Validate server on startup
	ValidateOnStartup bool `yaml:"validate_on_startup" json:"validate_on_startup" env:"EMBEDDING_VALIDATE_ON_STARTUP" envDefault:"true" description:"Validate embedding server on startup"`

	// Expected model ID
	ExpectedModel string `yaml:"expected_model" json:"expected_model" env:"EMBEDDING_EXPECTED_MODEL" envDefault:"BAAI/bge-m3" description:"Expected embedding model ID"`

	// Expected embedding dimension
	ExpectedDimension int `yaml:"expected_dimension" json:"expected_dimension" env:"EMBEDDING_EXPECTED_DIMENSION" envDefault:"1024" jsonschema:"minimum=1" description:"Expected embedding dimension"`

	// Retry configuration
	Retry RetryConfig `yaml:"retry" json:"retry"`

	// Cache configuration
	Cache CacheConfig `yaml:"cache" json:"cache"`

	// Batch configuration
	Batch BatchConfig `yaml:"batch" json:"batch"`

	// Circuit breaker configuration
	CircuitBreaker CircuitBreakerConfig `yaml:"circuit_breaker" json:"circuit_breaker"`
}

// RetryConfig contains retry settings
type RetryConfig struct {
	Enabled        bool          `yaml:"enabled" json:"enabled" env:"EMBEDDING_RETRY_ENABLED" envDefault:"true" description:"Enable retries"`
	MaxAttempts    int           `yaml:"max_attempts" json:"max_attempts" env:"EMBEDDING_RETRY_MAX_ATTEMPTS" envDefault:"3" jsonschema:"minimum=1" description:"Maximum retry attempts"`
	InitialBackoff time.Duration `yaml:"initial_backoff" json:"initial_backoff" env:"EMBEDDING_RETRY_INITIAL_BACKOFF" envDefault:"1s" description:"Initial retry backoff"`
	MaxBackoff     time.Duration `yaml:"max_backoff" json:"max_backoff" env:"EMBEDDING_RETRY_MAX_BACKOFF" envDefault:"10s" description:"Maximum retry backoff"`
}

// CacheConfig contains cache settings
type CacheConfig struct {
	Enabled bool              `yaml:"enabled" json:"enabled" env:"EMBEDDING_CACHE_ENABLED" envDefault:"true" description:"Enable embedding cache"`
	Type    string            `yaml:"type" json:"type" env:"EMBEDDING_CACHE_TYPE" envDefault:"redis" jsonschema:"enum=redis,enum=memory,enum=noop" description:"Cache type (redis, memory, noop)"`
	Redis   RedisCacheConfig  `yaml:"redis" json:"redis"`
	Memory  MemoryCacheConfig `yaml:"memory" json:"memory"`
}

// RedisCacheConfig contains Redis cache settings
type RedisCacheConfig struct {
	URL       string        `yaml:"url" json:"url" env:"EMBEDDING_CACHE_REDIS_URL" envDefault:"redis://redis:6379/3" jsonschema:"format=uri" description:"Redis connection URL"`
	KeyPrefix string        `yaml:"key_prefix" json:"key_prefix" env:"EMBEDDING_CACHE_REDIS_PREFIX" envDefault:"emb:" description:"Redis key prefix"`
	TTL       time.Duration `yaml:"ttl" json:"ttl" env:"EMBEDDING_CACHE_TTL" envDefault:"1h" description:"Cache TTL"`
}

// MemoryCacheConfig contains in-memory cache settings
type MemoryCacheConfig struct {
	MaxSize int           `yaml:"max_size" json:"max_size" env:"EMBEDDING_CACHE_MAX_SIZE" envDefault:"10000" jsonschema:"minimum=1" description:"Maximum cache size"`
	TTL     time.Duration `yaml:"ttl" json:"ttl" env:"EMBEDDING_CACHE_TTL" envDefault:"1h" description:"Cache TTL"`
}

// BatchConfig contains batch processing settings
type BatchConfig struct {
	Enabled bool          `yaml:"enabled" json:"enabled" env:"EMBEDDING_BATCH_ENABLED" envDefault:"true" description:"Enable batch processing"`
	MaxSize int           `yaml:"max_size" json:"max_size" env:"EMBEDDING_BATCH_MAX_SIZE" envDefault:"32" jsonschema:"minimum=1" description:"Maximum batch size"`
	Timeout time.Duration `yaml:"timeout" json:"timeout" env:"EMBEDDING_BATCH_TIMEOUT" envDefault:"5s" description:"Batch timeout"`
}

// CircuitBreakerConfig contains circuit breaker settings
type CircuitBreakerConfig struct {
	Enabled       bool          `yaml:"enabled" json:"enabled" env:"EMBEDDING_CB_ENABLED" envDefault:"true" description:"Enable circuit breaker"`
	Threshold     int           `yaml:"threshold" json:"threshold" env:"EMBEDDING_CB_THRESHOLD" envDefault:"5" jsonschema:"minimum=1" description:"Failure threshold"`
	Timeout       time.Duration `yaml:"timeout" json:"timeout" env:"EMBEDDING_CB_TIMEOUT" envDefault:"30s" description:"Circuit breaker timeout"`
	MaxConcurrent int           `yaml:"max_concurrent" json:"max_concurrent" env:"EMBEDDING_CB_MAX_CONCURRENT" envDefault:"100" jsonschema:"minimum=1" description:"Maximum concurrent requests"`
}
