package main

import (
	"fmt"
	"os"

	"tokamak/core/internal/domain/pricesource"
)

// priceSourceFromEnv is the deployment's PRICE_SOURCE as core reads it.
func priceSourceFromEnv() string {
	if v := os.Getenv("PRICE_SOURCE"); v != "" {
		return v
	}
	return os.Getenv("TOKAMAK_CORE_PRICE_SOURCE")
}

// refuseUnlessLegacy keeps this tool legacy-only: it prices
// rows from provider_models.pricing, which under PRICE_SOURCE=shadow is
// still what admission charges but under PRICE_SOURCE=offerings is only a
// compatibility projection of the sell prices, not the versions a row was
// charged at. Recomputing after the cutover would overwrite estimates with
// a price nobody charged, so it refuses; an unknown value runs as legacy,
// as core does.
func refuseUnlessLegacy(value string) error {
	mode, _ := pricesource.ParseMode(value)
	if mode == pricesource.Offerings {
		return fmt.Errorf("backfill_token_usage_cost is legacy-only: PRICE_SOURCE=offerings prices from the offering " +
			"versions, which this tool does not read; it would overwrite estimates with provider_models.pricing")
	}
	return nil
}
