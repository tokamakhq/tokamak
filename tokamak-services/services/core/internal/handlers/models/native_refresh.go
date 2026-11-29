package models

import (
	"context"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	domainmodel "tokamak/core/internal/domain/model"
)

type nativeRefreshState struct {
	mu      sync.Mutex
	next    time.Time
	lastErr error
	group   singleflight.Group
}

// RefreshNativeModels repairs opted-in providers at most once per minute per
// process, including failures. Concurrent callers share the bounded operation.
func (h *ProviderHandler) RefreshNativeModels(ctx context.Context) error {
	return h.nativeRefresh.run(ctx, h.refreshNativeModels)
}

func (s *nativeRefreshState) run(ctx context.Context, refresh func(context.Context) error) error {
	ch := s.group.DoChan("native", func() (any, error) {
		s.mu.Lock()
		if time.Now().Before(s.next) {
			err := s.lastErr
			s.mu.Unlock()
			return nil, err
		}
		s.mu.Unlock()
		refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		err := refresh(refreshCtx)
		s.mu.Lock()
		s.next = time.Now().Add(time.Minute)
		s.lastErr = err
		s.mu.Unlock()
		return nil, err
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case result := <-ch:
		return result.Err
	}
}

func (h *ProviderHandler) refreshNativeModels(ctx context.Context) error {
	providers, err := h.providerService.FindAllActiveProviders(ctx)
	if err != nil {
		return fmt.Errorf("native model discovery could not read providers")
	}
	var lastErr error
	for _, provider := range providers {
		if !domainmodel.NativeModelsEnabled(provider) {
			continue
		}
		listedAt := h.providerService.ListingStart()
		models, err := h.inferenceProvider.ListModels(ctx, provider)
		if err != nil {
			lastErr = err
			continue
		}
		if _, err := h.providerService.SyncProviderModelsWithOptions(ctx, provider, listedAt, models, true); err != nil {
			lastErr = fmt.Errorf("native model routes could not be refreshed")
		}
	}
	return lastErr
}
