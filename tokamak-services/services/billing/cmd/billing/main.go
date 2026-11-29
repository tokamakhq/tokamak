// Package main is the entrypoint for tokamak-billing.
//
// The fourth Tokamak service binary (plan §4.1). It owns the
// `tokamak_billing` schema, prepaid credit grants, credit authorizations
// and Stripe effects. Cluster-private: it never listens publicly.
//
// Callers: the gateway is the only PUBLIC/user-facing one, forwarding
// /v1/billing/* under a delegation JWT with audience tokamak-billing /
// purpose billing-access. Core will additionally call the scoped
// /internal/v1/* surface directly on the inference admission path
// (plan §4.3/§4.4) — that surface does not exist yet.
package main

import (
	"fmt"
	"os"
	"tokamak/contract/configenv"
)
import httpapi "tokamak/billing/internal/http"

func main() {
	if err := configenv.Configure("billing"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	httpapi.Run()
}
