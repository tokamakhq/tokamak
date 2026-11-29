package crontab

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/inference"
	"tokamak/core/internal/infra/logger"

	"github.com/mileusna/crontab"
)

const (
	MetadataAutoEnableNewModels = "auto_enable_new_models" // "true" or "false"
	DefaultModelSyncInterval    = 1                        // in minutes
	CronJobTimeout              = 10 * time.Minute         // Timeout for each cron job execution
)

type Crontab struct {
	ctab              *crontab.Crontab
	providerService   *model.ProviderService
	inferenceProvider *inference.InferenceProvider
}

func NewCrontab(
	providerService *model.ProviderService,
	inferenceProvider *inference.InferenceProvider,
) *Crontab {
	return &Crontab{
		ctab:              crontab.New(),
		providerService:   providerService,
		inferenceProvider: inferenceProvider,
	}
}

func (c *Crontab) Run(ctx context.Context) error {
	log := logger.GetLogger()

	// Model sync discovers provider_models from each provider's own model
	// list. It is load-bearing: provider_models IS the catalog /v1/models and
	// every inference endpoint resolves against. Ordinary provider sync honors
	// MODEL_SYNC_ENABLED for startup and recurring work. Native Claude sync
	// requires its separate explicit provider-metadata opt-in.
	cfg := config.GetGlobal()
	if cfg == nil {
		<-ctx.Done()
		return nil
	}

	// execute once on server start
	c.syncAllProviderModels(ctx)

	syncInterval := cfg.ModelSyncIntervalMinutes
	if syncInterval <= 0 {
		syncInterval = DefaultModelSyncInterval
	}

	cronExpr := fmt.Sprintf("*/%d * * * *", syncInterval)
	if err := c.ctab.AddJob(cronExpr, func() {
		jobCtx, cancel := context.WithTimeout(context.Background(), CronJobTimeout)
		defer cancel()
		c.syncAllProviderModels(jobCtx)
	}); err != nil {
		return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to add model sync job")
	}
	log.Warn().Msgf("Model sync scheduled: every %d minute(s)", syncInterval)

	// No env-reload job: a process's environment cannot change after exec,
	// so the old once-a-minute config.Load() could never observe new values —
	// it only re-pointed the GetGlobal singleton at a fresh env-only instance,
	// silently discarding admin config overrides applied to the shared config.

	<-ctx.Done()
	c.ctab.Shutdown()
	return nil
}

func (c *Crontab) syncAllProviderModels(ctx context.Context) {
	log := logger.GetLogger()
	providers, err := c.providerService.FindAllActiveProviders(ctx)

	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return // shutting down: not a sync failure; a job timeout still logs
		}
		log.Error().Err(err).Msg("Failed to list providers for sync")
		return
	}

	if len(providers) == 0 {
		return
	}

	const maxConcurrentSyncs = 10
	sem := make(chan struct{}, maxConcurrentSyncs)
	var wg sync.WaitGroup

	for _, provider := range providers {
		wg.Add(1)
		go func(p *model.Provider) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			c.syncProviderModels(ctx, p)
		}(provider)
	}
	wg.Wait()
}

func (c *Crontab) syncProviderModels(ctx context.Context, provider *model.Provider) {
	log := logger.GetLogger()

	if provider == nil || provider.Category != model.ProviderCategoryLLM {
		return
	}
	// Native discovery has its own explicit per-provider opt-in, independent
	// of the general catalog-sync switch.
	// MODEL_SYNC_ENABLED is hot-reloadable: read the runtime snapshot each
	// iteration so an admin toggle takes effect without a restart.
	cfg := config.Runtime()
	if !model.NativeModelsEnabled(provider) && (cfg == nil || !cfg.ModelSyncEnabled) {
		return
	}

	listedAt := c.providerService.ListingStart()
	models, err := c.inferenceProvider.ListModels(ctx, provider)
	if err != nil {
		log.Error().Err(err).Msg("Failed to fetch models from provider")
		return
	}

	if len(models) == 0 {
		return
	}

	autoEnable := provider.Metadata != nil && provider.Metadata[MetadataAutoEnableNewModels] == "true"
	// Inbox-mode sync ignores auto-enable; only legacy native sync forces it.
	if model.NativeModelsEnabled(provider) && c.providerService.CatalogSyncMode() != model.CatalogSyncInbox {
		autoEnable = true
	}

	if _, err := c.providerService.SyncProviderModelsWithOptions(ctx, provider, listedAt, models, autoEnable); err != nil {
		log.Error().Err(err).Msg("Failed to sync provider models")
		return
	}

	log.Info().Msgf("Synced %d models", len(models))
}
