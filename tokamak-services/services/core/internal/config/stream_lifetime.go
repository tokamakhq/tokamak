package config

import (
	"fmt"
	"time"
)

func (cfg *Config) ValidateStreamLifetime() error {
	ceiling := cfg.StreamTimeout
	if ceiling <= 0 {
		ceiling = time.Hour
	}
	if cfg.BillingMode != BillingModeDisabled && cfg.BillingMaxRequestDuration < ceiling {
		return fmt.Errorf("TOKAMAK_BILLING_MAX_REQUEST_DURATION (%s) must cover STREAM_TIMEOUT (%s)", cfg.BillingMaxRequestDuration, ceiling)
	}
	return nil
}
