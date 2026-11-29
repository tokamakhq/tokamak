package runtime

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/adminconfig"
	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database/transaction"
	"tokamak/core/internal/infra/inference"
	"tokamak/core/internal/infra/logger"
)

type DataInitializer struct {
	Provider             *model.ProviderService
	ProviderModelService *model.ProviderModelService
	ModelCatalogService  *model.ModelCatalogService
	InferenceProvider    *inference.InferenceProvider
	AdminConfigService   *adminconfig.Service

	// Audit records what boot changes on its own, such as a provider model it
	// deactivated for having no price. Nil records nothing.
	Audit *audit.AdminAuditLogger

	// PricingSource is the process-wide DB-backed price catalog. It is shared with
	// the admission ceilings (billing PR C1) — see Install for why it must be one
	// instance rather than two.
	PricingSource *pricing.DBSource

	// PriceResolver is the offering price resolver. It has no
	// cache: every request reads the open versions.
	PriceResolver *offeringprice.Resolver

	// OfferingPrices reads the offering price versions uncached, for the
	// PRICE_SOURCE preflight and the admission catalog's overlay.
	OfferingPrices model.OfferingPriceRepository

	// DB runs the PRICE_SOURCE preflight in one snapshot (preflight). Nil
	// reads statement by statement.
	DB *transaction.Database
}

// installPriceSource reads PRICE_SOURCE and installs the process's price
// source. PRICE_SOURCE=offerings is refused, failing boot, unless
// every routable offering has a model, a sell and a cost version and a
// sell price that bills its dialect (pricesource.Preflight): the cutover
// never charges a routable offering from a price it does not have. Shadow
// runs the same preflight and only logs what it found. An unknown value
// runs as legacy and is logged.
func (d *DataInitializer) installPriceSource(ctx context.Context, cfg *config.Config) error {
	log := logger.GetLogger()
	mode, ok, err := d.validatePriceSource(ctx, cfg)
	if err != nil {
		return err
	}
	if !ok {
		log.Error().Str("value", cfg.PriceSource).Msg("unknown TOKAMAK_CORE_PRICE_SOURCE; prices stay on provider_models.pricing (legacy)")
	}
	if mode != pricesource.Legacy {
		report, err := d.preflight(ctx)
		switch {
		case err != nil && mode == pricesource.Offerings:
			return platformerrors.AsError(ctx, platformerrors.LayerInfrastructure, err,
				"failed to check that every routable offering has its price versions")
		case err != nil:
			log.Warn().Err(err).Msg("price source shadow: the preflight could not read the catalog")
		case !report.Ready() && mode == pricesource.Offerings:
			return platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeValidation,
				fmt.Sprintf("TOKAMAK_CORE_PRICE_SOURCE=offerings refused: %d of %d routable offering(s) cannot be "+
					"priced from their versions; run cmd/backfill_model_offerings (-reconcile) or price them in "+
					"the Models area, or keep PRICE_SOURCE=legacy or shadow: %s",
					len(report.Violations), report.Checked, report.Summary()),
				nil, "34aae065-757d-486e-a758-0a79f83bff75")
		case !report.Ready():
			log.Warn().Int("checked", report.Checked).Int("violations", len(report.Violations)).
				Str("offerings", report.Summary()).
				Msg("price source shadow: PRICE_SOURCE=offerings would be refused at boot until these offerings are priced")
		default:
			log.Info().Int("checked", report.Checked).Str("mode", string(mode)).
				Msg("price source preflight: every routable offering has its sell and cost versions")
		}
	}
	pricesource.Install(pricesource.New(mode, d.PriceResolver))
	if mode != pricesource.Legacy {
		// Decision D-6a2: realtime's cutover is a follow-up.
		log.Warn().Str("mode", string(mode)).
			Msg("price source: realtime (sessions, calls, their transcription, speech) stays on legacy pricing in this release: " +
				"it is routed by the legacy selection and charged provider_models.pricing, which the catalog admin mirror keeps " +
				"at each offering's current sell price; its provider_cost_usd is that same price, not the cost version")
	}
	if mode == pricesource.Offerings && d.PricingSource != nil {
		// The admission catalog (a request whose offering is not known yet)
		// and the analytics estimate read the sell prices too. Uncached here:
		// the DBSource has its own cache, cleared by the same hook.
		prices := d.OfferingPrices
		d.PricingSource.SetRowOverlay(func(ctx context.Context, rows []*model.ProviderModel) ([]*model.ProviderModel, error) {
			resolved, err := offeringprice.Load(ctx, prices, rows)
			if err != nil {
				return nil, err
			}
			return pricesource.Overlay(rows, resolved, true), nil
		})
	}
	log.Info().Str("price_source", string(mode)).Msg("price source installed")
	return nil
}

// validatePriceSource checks the PRICE_SOURCE configuration, with no read
// and no write: the mode (ok false for an unknown value, which runs as
// legacy), the offering price wiring it needs, and PRICE_SOURCE=offerings
// with CATALOG_SYNC_MODE=inbox. Install runs it BEFORE any boot-time writer,
// so a refused combination changes nothing; the
// catalog preflight still runs after the writers (installPriceSource).
func (d *DataInitializer) validatePriceSource(ctx context.Context, cfg *config.Config) (pricesource.Mode, bool, error) {
	mode, ok, err := validatePriceSourceConfig(ctx, cfg)
	if err != nil {
		return mode, ok, err
	}
	if mode != pricesource.Legacy && (d.PriceResolver == nil || d.OfferingPrices == nil || d.Provider == nil || d.ProviderModelService == nil) {
		return mode, ok, platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeInternal,
			fmt.Sprintf("TOKAMAK_CORE_PRICE_SOURCE=%s needs the offering price resolver and repositories, which are not wired", mode),
			nil, "d4f83c48-5197-454c-b05d-c588e04cb54d")
	}
	return mode, ok, nil
}

// validatePriceSourceConfig is the configuration half of validatePriceSource:
// the mode and PRICE_SOURCE × CATALOG_SYNC_MODE, from the configuration
// alone. Run calls it before the data initializer is built, so a refused
// combination neither opens the database nor runs AUTO_MIGRATE (newDataInitializer).
func validatePriceSourceConfig(ctx context.Context, cfg *config.Config) (pricesource.Mode, bool, error) {
	raw, syncMode := "", ""
	if cfg != nil {
		raw, syncMode = cfg.PriceSource, cfg.CatalogSyncMode
	}
	mode, ok := pricesource.ParseMode(raw)
	if mode == pricesource.Offerings && model.ParseCatalogSyncMode(syncMode) != model.CatalogSyncInbox {
		// Legacy sync creates and prices offerings in provider_models
		// directly, so it could publish a routable offering with no price
		// versions after the preflight passed.
		return mode, ok, platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeValidation,
			fmt.Sprintf("TOKAMAK_CORE_PRICE_SOURCE=offerings refused: it needs TOKAMAK_CORE_CATALOG_SYNC_MODE=inbox "+
				"(it is %q), so provider sync cannot publish a routable offering without price versions", syncMode),
			nil, "c7e2a915-4b3d-4f80-9d16-25e8b0f4a7c3")
	}
	return mode, ok, nil
}

// preflight runs pricesource.Preflight in ONE consistent read: a READ ONLY, REPEATABLE READ transaction over DB, so the providers,
// the routable offerings and their price versions it judges are one
// snapshot, and a write committed while it reads cannot make it judge a
// mix. It takes no lock and writes nothing. Without DB (tests) it reads
// statement by statement.
func (d *DataInitializer) preflight(ctx context.Context) (pricesource.Report, error) {
	if d.DB == nil {
		return pricesource.Preflight(ctx, d.Provider, d.ProviderModelService, d.OfferingPrices)
	}
	var report pricesource.Report
	err := d.DB.GetTx(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		report, err = pricesource.Preflight(transaction.WithTx(ctx, tx), d.Provider, d.ProviderModelService, d.OfferingPrices)
		return err
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return report, err
}

func (d *DataInitializer) Install(ctx context.Context) error {
	log := logger.GetLogger()
	cfg := config.GetGlobal()

	// THE PRICE SOURCE CONFIGURATION IS VALIDATED FIRST, before any write
	// below: a refused PRICE_SOURCE × CATALOG_SYNC_MODE combination leaves the
	// catalog as it found it.
	if _, _, err := d.validatePriceSource(ctx, cfg); err != nil {
		return err
	}

	if err := d.AdminConfigService.SyncFromConfig(ctx); err != nil {
		log.Warn().Err(err).Msg("failed to sync admin config from env, continuing")
	}

	// Wire the DB-backed price lookup so cost calculations read admin-edited
	// provider_model.pricing rows. It is the only price source: before this
	// line every model is unpriced and costs the $3/$6 fallback. Safe to
	// install before any RecordUsage call reaches the hot path.
	// The DBSource is INJECTED rather than constructed here (billing PR C1).
	//
	// It used to be built inline, which was fine while the analytics cost figure
	// was its only consumer. Admission ceilings are now a second consumer of the
	// same rows, and the two must not disagree: an admin price edit that took
	// effect for the dashboard but not for the ceiling would leave core authorizing
	// at a rate it no longer charges, and the difference would be platform loss on
	// every request until the cache TTL expired. One injected instance means one
	// cache, and SetCacheInvalidator below clears both views at once.
	if d.PricingSource != nil {
		tokenusage.SetDefaultPriceLookup(pricing.AsPriceLookup(d.PricingSource))
		source := d.PricingSource
		pricing.SetCacheInvalidator(func() { source.Invalidate() })
		log.Info().Msg("pricing.DBSource registered as default price lookup and admission catalog")
	}

	// Calculator readiness (billing plan C0). The $3/$6 silent fallback is
	// forbidden once any org can be billed.
	if err := d.checkPricingReadiness(ctx, cfg); err != nil {
		return err
	}

	if err := d.bootstrapProviders(ctx, cfg); err != nil {
		return err
	}

	// THE PRICE SOURCE IS INSTALLED LAST: its preflight judges
	// the catalog every boot-time writer above (readiness deactivations,
	// provider bootstrap and its sync) has left, not one they change after it.
	return d.installPriceSource(ctx, cfg)
}

// bootstrapProviders registers the configured providers when none is active.
func (d *DataInitializer) bootstrapProviders(ctx context.Context, cfg *config.Config) error {
	log := logger.GetLogger()
	entries := cfg.ProviderBootstrapEntries()
	if len(entries) == 0 {
		return nil
	}
	activeProviders, err := d.Provider.FindAllActiveProviders(ctx)
	if err != nil {
		return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to check existing providers before bootstrap")
	}
	if len(activeProviders) > 0 {
		log.Info().
			Int("active_providers", len(activeProviders)).
			Msg("skipping provider bootstrap because active providers already exist")
		return nil
	}
	return d.setupConfiguredProviders(ctx, entries)
}

// checkPricingReadiness makes sure a billing-enabled deployment never charges at
// the hardcoded $3/$6 per 1M fallback.
//
// tokenusage.CostCalculator logs `fallback_pricing_used` and carries on. That is
// right for an analytics figure and wrong for a charge, because the fallback is a
// price nobody agreed to.
//
// ONE UNPRICED MODEL DOES NOT STOP THE PROCESS. This used to be a boot failure,
// so a single model synced without a price (a new provider model, an alias
// target) crash-looped core and took every other model down with it. Now:
//
//   - AUTHORITY deactivates the unpriced rows and records that in audit_logs.
//     An inactive model is neither listed in /v1/models nor resolved by any
//     inference route, for any principal, so this takes it out of service.
//   - SHADOW only reports them. It observes and charges nothing, so an
//     unpriced model costs nobody anything, and taking models out of service
//     would change what a soak is meant to observe.
//
// Admission stays the backstop for a model that loses its price under a
// running process: a credit-authorized request for a model with no rate is
// refused 422 not_safely_billable before any hold.
//
// Boot still fails when NO servable row is priced. That is a catalog that was
// never seeded, and deactivating every model would hide the whole router and
// lose the record of which models were enabled. It also fails when the check
// cannot read the catalog.
//
// The check is scoped to billing-enabled deployments. With billing DISABLED the
// cost is only ever a dashboard number.
func (d *DataInitializer) checkPricingReadiness(ctx context.Context, cfg *config.Config) error {
	log := logger.GetLogger()

	if cfg == nil || cfg.BillingMode == "" || cfg.BillingMode == config.BillingModeDisabled {
		return nil
	}
	if mode, _ := pricesource.ParseMode(cfg.PriceSource); mode == pricesource.Offerings {
		// PRICE_SOURCE=offerings: prices come from the offering versions, and
		// installPriceSource's preflight already refused boot unless every
		// routable offering is priced from them. This check judges
		// provider_models.pricing, which no longer prices anything.
		return nil
	}
	if d.ProviderModelService == nil || d.Provider == nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerInfrastructure,
			platformerrors.ErrorTypeInternal,
			fmt.Sprintf("TOKAMAK_BILLING_MODE=%s requires the DB price catalog, but the "+
				"provider/provider-model services are not wired; every cost would be computed at "+
				"the hardcoded $3/$6 per 1M fallback", cfg.BillingMode),
			nil,
			"1e7a4c93-58d2-4b06-9f31-c85d0b62a74e")
	}

	report, err := pricing.CheckReadiness(ctx, d.Provider, d.ProviderModelService)
	if err != nil {
		return platformerrors.AsError(ctx, platformerrors.LayerInfrastructure, err,
			"failed to verify that the DB price catalog is installed")
	}
	if report.Ready() {
		log.Info().
			Str("billing_mode", cfg.BillingMode).
			Int("models_checked", report.Checked).
			Msg("DB price catalog is installed for every servable model")
		return nil
	}

	// Rows and model ids are counted separately on purpose: one model id can be
	// unpriced under two providers, and reporting "1 of N" for two broken rows
	// would understate the repair.
	if report.CatalogMissing() {
		return platformerrors.NewError(ctx,
			platformerrors.LayerInfrastructure,
			platformerrors.ErrorTypeValidation,
			fmt.Sprintf("TOKAMAK_BILLING_MODE=%s but none of the %d servable provider-model row(s) "+
				"has catalog pricing (%d distinct model id(s): %s). The price catalog is not "+
				"installed; seed provider_models.pricing before enabling billing. Under AUTHORITY core "+
				"deactivates individual unpriced models (SHADOW only reports them), never all of them.",
				cfg.BillingMode, report.Checked, len(report.Unpriced), strings.Join(report.Unpriced, ", ")),
			nil,
			"7c30b95e-4a18-42df-86b7-2e5019cad463")
	}

	// The provider-model public ids are what the admin console and
	// PATCH /v1/admin/models/provider-models/:providerModelPublicId take.
	rows := make([]string, 0, len(report.ToDeactivate))
	for _, row := range report.ToDeactivate {
		rows = append(rows, row.PublicID+" ("+row.Model+")")
	}

	if cfg.BillingMode != config.BillingModeAuthority {
		log.Warn().
			Str("billing_mode", cfg.BillingMode).
			Int("models_checked", report.Checked).
			Strs("unpriced_models", report.Unpriced).
			Strs("provider_models", rows).
			Msg("provider models have no catalog pricing; SHADOW charges nothing, so they stay in " +
				"service. Price them before switching to AUTHORITY, which deactivates them at boot")
		return nil
	}

	deactivated, err := pricing.DeactivateUnpriced(ctx, d.ProviderModelService, report)
	if err != nil {
		// Not fatal: admission still refuses the model for enforced orgs. Until
		// someone prices or disables it, it stays listed and servable to orgs that
		// are not charged.
		log.Error().Err(err).
			Str("billing_mode", cfg.BillingMode).
			Strs("unpriced_models", report.Unpriced).
			Msg("could not deactivate unpriced provider models; admission refuses them for " +
				"enforced orgs until provider_models.pricing is set")
	} else {
		if deactivated > 0 {
			// Only the replica whose UPDATE flipped rows records it: the write is
			// limited to rows still active, so a replica booting alongside finds
			// nothing left to change.
			d.Audit.Log(ctx, audit.AdminAuditEntry{
				AdminUserID: pricingReadinessActor,
				AdminEmail:  pricingReadinessActor,
				Action:      "provider_model.deactivate_unpriced",
				Resource:    "provider_model",
				Payload: map[string]any{
					"billing_mode":     cfg.BillingMode,
					"rows_deactivated": deactivated,
					"provider_models":  rows,
					"reason":           "no catalog pricing; set provider_models.pricing and re-activate",
				},
			})
		}
		log.Warn().
			Str("billing_mode", cfg.BillingMode).
			Int("models_checked", report.Checked).
			Int64("deactivated_rows", deactivated).
			Strs("unpriced_models", report.Unpriced).
			Strs("provider_models", rows).
			Msg("deactivated provider models with no catalog pricing; set their pricing and " +
				"re-activate them to serve them again")
	}
	if d.PricingSource != nil {
		d.PricingSource.Invalidate()
	}
	return nil
}

// pricingReadinessActor names boot as the actor in audit_logs, which has no
// user for a change nothing requested.
const pricingReadinessActor = "system:pricing-readiness"

func (d *DataInitializer) ApplyOverrides(ctx context.Context, cfg *config.Config) error {
	return d.AdminConfigService.ApplyOverrides(ctx, cfg)
}

func (d *DataInitializer) setupConfiguredProviders(ctx context.Context, entries []config.ProviderBootstrapEntry) error {
	for i := range entries {
		entry := entries[i]
		if err := d.bootstrapProvider(ctx, entry); err != nil {
			return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, fmt.Sprintf("failed to bootstrap provider %q", entry.Name))
		}
	}
	return nil
}

func (d *DataInitializer) bootstrapProvider(ctx context.Context, entry config.ProviderBootstrapEntry) error {
	provider, err := d.ensureProvider(ctx, entry)
	if err != nil {
		return err
	}

	if !entry.SyncModels {
		return nil
	}
	if provider == nil || provider.Category != model.ProviderCategoryLLM {
		return nil
	}

	listedAt := d.Provider.ListingStart()
	models, err := d.InferenceProvider.ListModels(ctx, provider)
	if err != nil {
		return err
	}

	_, err = d.Provider.SyncProviderModelsWithOptions(ctx, provider, listedAt, models, entry.AutoEnableNewModels)
	return err
}

func (d *DataInitializer) ensureProvider(ctx context.Context, entry config.ProviderBootstrapEntry) (*model.Provider, error) {
	kind := model.ProviderKindFromVendor(entry.Vendor)
	metadata := cloneMetadata(entry.Metadata)
	endpoints := toDomainEndpoints(entry.Endpoints)
	category := model.ProviderCategory(entry.Category)
	if category == "" {
		switch kind {
		case model.ProviderOCR:
			category = model.ProviderCategoryOCR
		default:
			category = model.ProviderCategoryLLM
		}
	}

	if kind == model.ProviderCustom {
		return d.Provider.UpsertProvider(ctx, model.UpsertProviderInput{
			Name:      entry.Name,
			Vendor:    entry.Vendor,
			Category:  category,
			BaseURL:   entry.BaseURL,
			Endpoints: endpoints,
			APIKey:    entry.APIKey,
			Metadata:  metadata,
			Active:    entry.Active,
		})
	}

	existing, err := d.Provider.FindProviderByVendor(ctx, entry.Vendor)
	if err != nil {
		return nil, err
	}

	if existing == nil {
		return d.Provider.RegisterProvider(ctx, model.RegisterProviderInput{
			Name:      entry.Name,
			Vendor:    entry.Vendor,
			Category:  category,
			BaseURL:   entry.BaseURL,
			Endpoints: endpoints,
			APIKey:    entry.APIKey,
			Metadata:  metadata,
			Active:    entry.Active,
		})
	}

	updateMetadata := metadata
	updateInput := model.UpdateProviderInput{
		BaseURL:   &entry.BaseURL,
		Endpoints: &endpoints,
		APIKey:    &entry.APIKey,
		Metadata:  &updateMetadata,
		Active:    &entry.Active,
	}
	if entry.Name != "" && entry.Name != existing.DisplayName {
		updateInput.Name = &entry.Name
	}

	updated, err := d.Provider.UpdateProvider(ctx, existing, updateInput)
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func cloneMetadata(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func toDomainEndpoints(cfgs []config.EndpointConfig) model.EndpointList {
	if len(cfgs) == 0 {
		return nil
	}
	endpoints := make(model.EndpointList, 0, len(cfgs))
	for _, ep := range cfgs {
		urlStr := strings.TrimSpace(ep.URL)
		if urlStr == "" {
			continue
		}
		weight := ep.Weight
		if weight <= 0 {
			weight = 1
		}
		endpoints = append(endpoints, model.Endpoint{
			URL:      urlStr,
			Weight:   weight,
			Priority: ep.Priority,
			Healthy:  true,
		})
	}
	return endpoints
}
