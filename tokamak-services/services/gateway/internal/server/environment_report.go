package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/contract/configenv"
	"tokamak/gateway/internal/delegation"
)

var environmentOverrides struct {
	sync.RWMutex
	values map[string]string
}

func setEnvironmentOverrides(values map[string]string) {
	environmentOverrides.Lock()
	defer environmentOverrides.Unlock()
	environmentOverrides.values = make(map[string]string, len(values))
	for key, value := range values {
		environmentOverrides.values[key] = value
	}
}

func startEnvironmentReporter(ctx context.Context, cfg Config, minter *delegation.Minter) {
	if minter == nil || strings.TrimSpace(cfg.CoreURL) == "" {
		return
	}
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			pushEnvironmentReport(ctx, client, strings.TrimRight(cfg.CoreURL, "/")+"/v1/internal/environment-report", minter)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func pushEnvironmentReport(ctx context.Context, client *http.Client, endpoint string, minter *delegation.Minter) {
	report := configenv.CurrentReport()
	if report == nil {
		return
	}
	environmentOverrides.RLock()
	report.WithOverrides(environmentOverrides.values)
	environmentOverrides.RUnlock()
	raw, err := json.Marshal(report)
	if err != nil {
		return
	}
	requestID := uuid.NewString()
	token, err := minter.Mint(delegation.MintRequest{
		Subject: "0", Type: pkgdelegation.PrincipalService, Email: "tokamak-gateway@corp.test",
		Audience: contract.AudienceCore, Purpose: contract.PurposeCoreAccess,
		Permissions: []string{contract.PurposeCoreAccess}, RequestID: requestID, TTL: time.Minute,
	})
	if err != nil {
		return
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Request-ID", requestID)
	response, err := client.Do(request)
	if err == nil {
		_ = response.Body.Close()
	}
}
