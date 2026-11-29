package database

import (
	"os"
	"strings"
	"time"

	"tokamak/core/internal/infra/logger"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
	"gorm.io/plugin/opentelemetry/tracing"
)

var SchemaRegistry []interface{}

func RegisterSchemaForAutoMigrate(models ...interface{}) {
	SchemaRegistry = append(SchemaRegistry, models...)
}

var DB *gorm.DB

// Config holds database configuration
type Config struct {
	DatabaseURL string
	MaxIdle     int
	MaxOpen     int
	MaxLifetime time.Duration
	LogLevel    gormlogger.LogLevel
}

// Connect creates a new database connection with the given configuration.
// Callers must have already injected the target schema into the DSN's
// `search_path` runtime option (see infrastructure_provider.WithSearchPath).
// All TableName() implementations return unqualified names and rely on the
// connection-level search_path to resolve to the configured schema.
func Connect(cfg Config) (*gorm.DB, error) {
	db, err := gorm.Open(postgres.Open(cfg.DatabaseURL), &gorm.Config{
		Logger: gormlogger.Default.LogMode(cfg.LogLevel),
	})
	if err != nil {
		log := logger.GetLogger()
		log.Error().
			Str("error_code", "5c16fb53-d98c-4fc6-8bb4-9abd3c0b9e88").
			Err(err).
			Msg("unable to connect to database")
		return nil, err
	}

	// Configure connection pool
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxIdleConns(cfg.MaxIdle)
	sqlDB.SetMaxOpenConns(cfg.MaxOpen)
	sqlDB.SetConnMaxLifetime(cfg.MaxLifetime)

	log := logger.GetLogger()

	// DB query spans via the gorm OTel plugin. Gated on OTEL_ENABLED so it
	// is only wired when runtime.startTracerProvider has installed a real
	// TracerProvider. WithoutMetrics: we export traces only (no meter
	// provider is configured), so skip the plugin's metric instrumentation.
	if otelTracingEnabled() {
		if err := db.Use(tracing.NewPlugin(tracing.WithoutMetrics())); err != nil {
			log.Warn().Err(err).Msg("gorm otel plugin disabled")
		}
	}

	log.Info().Msg("Successfully connected to database")
	DB = db
	return DB, nil
}

// otelTracingEnabled mirrors serviceruntime.BoolEnv for the database
// package (which takes no cross-service dependency). Kept local and tiny.
func otelTracingEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_ENABLED"))) {
	case "1", "t", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

// NewDB creates a new database connection using DSN
func NewDB(dsn string) (*gorm.DB, error) {
	return Connect(Config{
		DatabaseURL: dsn,
		MaxIdle:     10,
		MaxOpen:     25,
		MaxLifetime: 1 * time.Hour,
		LogLevel:    gormlogger.Silent,
	})
}

