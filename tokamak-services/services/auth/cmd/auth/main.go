// Package main is the entrypoint for tokamak-auth.
//
//	@title			Tokamak Auth API
//	@version		1.0
//	@description	Identity, sessions, tokens, API keys, service tokens, RBAC.
//	@termsOfService	https://example.com/terms
//	@contact.name	Tokamak
//	@contact.url	https://example.com
//	@host			localhost:8080
//	@BasePath		/
//	@schemes		http https
//	@securityDefinitions.apikey	BearerAuth
//	@in				header
//	@name			Authorization
//	@description	Caller credential (JWT, API key, or self-signed). Validation runs in this service.
package main

import (
	"fmt"
	"os"
	"tokamak/contract/configenv"
)
import httpapi "tokamak/auth/internal/http"

func main() {
	if err := configenv.Configure("auth"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	httpapi.Run()
}
