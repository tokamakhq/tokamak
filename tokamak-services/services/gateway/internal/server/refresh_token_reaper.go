package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/contract/serviceruntime"
	"tokamak/gateway/internal/delegation"
)

func startRefreshTokenReaper(ctx context.Context, coreURL string, minter *delegation.Minter) {
	interval := 5 * time.Minute
	if raw := serviceruntime.Env("TOKAMAK_REFRESH_REAPER_INTERVAL", ""); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
			interval = parsed
		}
	}
	coreURL = strings.TrimRight(strings.TrimSpace(coreURL), "/")
	if coreURL == "" {
		log.Warn().Msg("refresh-token-reaper: TOKAMAK_CORE_URL not set; skipping loop")
		return
	}
	if minter == nil {
		log.Warn().Msg("refresh-token-reaper: minter unavailable; skipping loop")
		return
	}
	client := &http.Client{Timeout: 10 * time.Second}
	go func() {
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			sweepRefreshTokens(ctx, client, coreURL, minter)
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
}

func sweepRefreshTokens(ctx context.Context, client *http.Client, coreURL string, minter *delegation.Minter) {
	requestID := uuid.NewString()
	token, err := minter.Mint(delegation.MintRequest{
		Subject:     "0",
		Type:        pkgdelegation.PrincipalService,
		Email:       "tokamak-gateway@corp.test",
		Audience:    contract.AudienceCore,
		Purpose:     contract.PurposeCoreAccess,
		Permissions: []string{contract.PurposeCoreAccess},
		RequestID:   requestID,
		TTL:         60 * time.Second,
	})
	if err != nil {
		log.Warn().Err(err).Msg("refresh-token-reaper: mint token failed")
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, coreURL+"/v1/internal/sessions/sweep", nil)
	if err != nil {
		log.Warn().Err(err).Msg("refresh-token-reaper: build request failed")
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Request-ID", requestID)
	resp, err := client.Do(req)
	if err != nil {
		log.Warn().Err(err).Msg("refresh-token-reaper: POST sweep failed")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		log.Warn().
			Int("status", resp.StatusCode).
			Str("url", coreURL+"/v1/internal/sessions/sweep").
			Str("body", strings.TrimSpace(string(body))).
			Msg("refresh-token-reaper: non-200 from core")
		return
	}
	log.Debug().Msg("refresh-token-reaper: sweep completed")
}
