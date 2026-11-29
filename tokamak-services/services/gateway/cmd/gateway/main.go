// Package main starts the tokamak-gateway binary. Gateway owns the public
// listener, publishes delegation JWKS, mints short-lived Core delegation
// tokens, and routes canonical /api/* plus legacy compatibility paths to the
// backing Tokamak services.
//
// @title Tokamak Gateway
// @version 2.0
// @description Public-facing API surface for Tokamak. Terminates auth, applies RBAC, proxies to tokamak-core.
package main

import (
	"fmt"
	"os"
	"tokamak/contract/configenv"
	"tokamak/gateway/internal/server"
)

func main() {
	if err := configenv.Configure("gateway"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	server.Run()
}
