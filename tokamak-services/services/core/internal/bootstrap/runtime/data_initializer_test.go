package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/query"
)

type fakeProviderRepo struct {
	model.ProviderRepository
	active []*model.Provider
}

func (f *fakeProviderRepo) FindByFilter(context.Context, model.ProviderFilter, *query.Pagination) ([]*model.Provider, error) {
	return f.active, nil
}

type fakeProviderModelRepo struct {
	model.ProviderModelRepository
	rows     []*model.ProviderModel
	writes   []model.ProviderModelFilter
	writeErr error
	// affect, when set, overrides the rows-affected count, to play a replica
	// that booted alongside and flipped the rows first.
	affect *int64
}

// FindByFilter honours the filters readiness sends: Active (the eligible
// rows) and ModelPublicID (FindByModelKey, the rows a key's model-wide rate
// is taken from). Ignoring the key gave every unpriced row another key's
// rate, so no row was ever deactivated.
func (f *fakeProviderModelRepo) FindByFilter(_ context.Context, filter model.ProviderModelFilter, _ *query.Pagination) ([]*model.ProviderModel, error) {
	out := []*model.ProviderModel{}
	for _, row := range f.rows {
		if filter.Active != nil && row.Active != *filter.Active {
			continue
		}
		if filter.ModelPublicID != nil && row.ModelPublicID != *filter.ModelPublicID {
			continue
		}
		out = append(out, row)
	}
	return out, nil
}

func (f *fakeProviderModelRepo) BatchUpdateActive(_ context.Context, filter model.ProviderModelFilter, active bool) (int64, error) {
	f.writes = append(f.writes, filter)
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	var n int64
	for _, row := range f.rows {
		if filter.IDs == nil {
			continue
		}
		for _, id := range *filter.IDs {
			if row.ID == id && row.Active {
				row.Active = active
				n++
			}
		}
	}
	if f.affect != nil {
		return *f.affect, nil
	}
	return n, nil
}

func pricedRow(id uint, name string) *model.ProviderModel {
	return &model.ProviderModel{
		ID: id, PublicID: "pm-" + name, ProviderID: 1, ModelPublicID: name, Active: true,
		Pricing: model.Pricing{Lines: []model.PriceLine{
			{Unit: model.Per1KPromptTokens, Amount: 3, Currency: "USD"},
			{Unit: model.Per1KCompletionTokens, Amount: 15, Currency: "USD"},
		}},
	}
}

func unpricedRow(id uint, name string, active bool) *model.ProviderModel {
	return &model.ProviderModel{ID: id, PublicID: "pm-" + name, ProviderID: 1, ModelPublicID: name, Active: active}
}

func initializerOver(rows *fakeProviderModelRepo) *DataInitializer {
	pms := model.NewProviderModelService(rows, nil)
	providers := model.NewProviderService(&fakeProviderRepo{active: []*model.Provider{{ID: 1, Active: true}}}, pms, nil, nil)
	return &DataInitializer{Provider: providers, ProviderModelService: pms}
}

var authority = &config.Config{BillingMode: config.BillingModeAuthority}

// An unpriced ACTIVE model is deactivated and boot continues.
func TestCheckPricingReadiness_DeactivatesAnUnpricedActiveModel(t *testing.T) {
	repo := &fakeProviderModelRepo{rows: []*model.ProviderModel{
		pricedRow(1, "claude-opus-5-5"),
		unpricedRow(2, "claude-sonnet-5-5", true),
	}}
	if err := initializerOver(repo).checkPricingReadiness(context.Background(), authority); err != nil {
		t.Fatalf("one unpriced model must not stop boot: %v", err)
	}
	if repo.rows[1].Active {
		t.Error("the unpriced model must be deactivated")
	}
	if !repo.rows[0].Active {
		t.Error("the priced model must stay active")
	}
	if len(repo.writes) != 1 || repo.writes[0].IDs == nil || len(*repo.writes[0].IDs) != 1 || (*repo.writes[0].IDs)[0] != 2 {
		t.Errorf("writes = %+v, want one write limited to row 2", repo.writes)
	}
}

// The case from the crash loop: the model is unpriced only on an INACTIVE row.
// Boot continues and nothing is written.
func TestCheckPricingReadiness_AnUnpricedInactiveModelDoesNotStopBoot(t *testing.T) {
	repo := &fakeProviderModelRepo{rows: []*model.ProviderModel{
		pricedRow(1, "claude-opus-5-5"),
		unpricedRow(2, "claude-sonnet-5-5", false),
	}}
	if err := initializerOver(repo).checkPricingReadiness(context.Background(), authority); err != nil {
		t.Fatalf("an unpriced inactive model must not stop boot: %v", err)
	}
	if len(repo.writes) != 0 {
		t.Errorf("writes = %+v, want none: the row is already inactive", repo.writes)
	}
}

// No priced row at all is a missing catalog. Boot fails and nothing is written.
func TestCheckPricingReadiness_AMissingCatalogStillStopsBoot(t *testing.T) {
	repo := &fakeProviderModelRepo{rows: []*model.ProviderModel{
		unpricedRow(1, "a", true),
		unpricedRow(2, "b", true),
	}}
	if err := initializerOver(repo).checkPricingReadiness(context.Background(), authority); err == nil {
		t.Fatal("a catalog with no price at all must stop boot")
	}
	if len(repo.writes) != 0 {
		t.Errorf("writes = %+v, want none: never deactivate every model", repo.writes)
	}
}

// A failed deactivation is logged, not fatal. Admission still refuses the model
// per request.
func TestCheckPricingReadiness_AFailedDeactivationDoesNotStopBoot(t *testing.T) {
	repo := &fakeProviderModelRepo{
		rows:     []*model.ProviderModel{pricedRow(1, "a"), unpricedRow(2, "b", true)},
		writeErr: errors.New("db down"),
	}
	if err := initializerOver(repo).checkPricingReadiness(context.Background(), authority); err != nil {
		t.Fatalf("a failed deactivation must not stop boot: %v", err)
	}
}

func TestCheckPricingReadiness_DisabledBillingChecksNothing(t *testing.T) {
	repo := &fakeProviderModelRepo{rows: []*model.ProviderModel{unpricedRow(1, "a", true)}}
	cfg := &config.Config{BillingMode: config.BillingModeDisabled}
	if err := initializerOver(repo).checkPricingReadiness(context.Background(), cfg); err != nil {
		t.Fatalf("DISABLED: %v", err)
	}
	if len(repo.writes) != 0 || !repo.rows[0].Active {
		t.Error("DISABLED must not deactivate anything")
	}
}

// capturedAudit is an audit logger over a dry-run database: the INSERT is built
// but not sent, and its bound values are captured.
func capturedAudit(t *testing.T) (*audit.AdminAuditLogger, *[][]any) {
	t.Helper()
	db, err := gorm.Open(postgres.New(postgres.Config{DSN: "host=127.0.0.1 user=dry dbname=dry sslmode=disable"}),
		&gorm.Config{DryRun: true, DisableAutomaticPing: true, Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("open dry-run db: %v", err)
	}
	var inserts [][]any
	if err := db.Callback().Raw().After("gorm:raw").Register("test:capture_audit", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "INSERT INTO audit_logs") {
			inserts = append(inserts, append([]any(nil), tx.Statement.Vars...))
		}
	}); err != nil {
		t.Fatalf("register capture: %v", err)
	}
	return audit.NewAdminAuditLogger(db, zerolog.Nop()), &inserts
}

// SHADOW observes and charges nothing, so an unpriced model costs nobody
// anything: boot reports it and leaves it in service.
func TestCheckPricingReadiness_ShadowReportsAndLeavesModelsInService(t *testing.T) {
	repo := &fakeProviderModelRepo{rows: []*model.ProviderModel{
		pricedRow(1, "claude-opus-5-5"),
		unpricedRow(2, "claude-sonnet-5-5", true),
	}}
	d := initializerOver(repo)
	logger, inserts := capturedAudit(t)
	d.Audit = logger
	shadow := &config.Config{BillingMode: config.BillingModeShadow}
	if err := d.checkPricingReadiness(context.Background(), shadow); err != nil {
		t.Fatalf("SHADOW must not stop boot: %v", err)
	}
	if len(repo.writes) != 0 || !repo.rows[1].Active {
		t.Errorf("SHADOW must not deactivate anything: writes=%+v active=%v", repo.writes, repo.rows[1].Active)
	}
	if len(*inserts) != 0 {
		t.Errorf("nothing changed, so nothing is audited: %v", *inserts)
	}

	// A missing catalog still stops a SHADOW boot, as it always did.
	missing := &fakeProviderModelRepo{rows: []*model.ProviderModel{unpricedRow(1, "a", true)}}
	if err := initializerOver(missing).checkPricingReadiness(context.Background(), shadow); err == nil {
		t.Error("SHADOW with no price at all must still stop boot")
	}
}

// A deactivation is recorded in audit_logs, not only in the boot log, so an
// admin can find out why a model went away.
func TestCheckPricingReadiness_AuditsTheDeactivation(t *testing.T) {
	repo := &fakeProviderModelRepo{rows: []*model.ProviderModel{
		pricedRow(1, "claude-opus-5-5"),
		unpricedRow(2, "claude-sonnet-5-5", true),
	}}
	d := initializerOver(repo)
	logger, inserts := capturedAudit(t)
	d.Audit = logger
	if err := d.checkPricingReadiness(context.Background(), authority); err != nil {
		t.Fatalf("checkPricingReadiness: %v", err)
	}
	if len(*inserts) != 1 {
		t.Fatalf("audit inserts = %d, want 1", len(*inserts))
	}
	vars := (*inserts)[0]
	// (admin_user_id, admin_email, action, resource_type, resource_id, payload, …)
	if vars[0] != pricingReadinessActor || vars[2] != "provider_model.deactivate_unpriced" || vars[3] != "provider_model" {
		t.Errorf("audit row = %v", vars[:4])
	}
	payload, _ := vars[5].([]byte)
	if !strings.Contains(string(payload), "pm-claude-sonnet-5-5 (claude-sonnet-5-5)") {
		t.Errorf("payload %s must name the provider model to re-activate", payload)
	}
}

// A replica booting alongside finds the rows already flipped. It changed
// nothing, so it records nothing.
func TestCheckPricingReadiness_AReplicaThatChangedNothingAuditsNothing(t *testing.T) {
	none := int64(0)
	repo := &fakeProviderModelRepo{
		rows:   []*model.ProviderModel{pricedRow(1, "a"), unpricedRow(2, "b", true)},
		affect: &none,
	}
	d := initializerOver(repo)
	logger, inserts := capturedAudit(t)
	d.Audit = logger
	if err := d.checkPricingReadiness(context.Background(), authority); err != nil {
		t.Fatalf("checkPricingReadiness: %v", err)
	}
	if len(*inserts) != 0 {
		t.Errorf("audit inserts = %d, want 0", len(*inserts))
	}
}

// fakeCatalogRepo serves FindByIDs, the catalog read of the inference
// eligibility predicate.
type fakeCatalogRepo struct {
	model.ModelCatalogRepository
	rows map[uint]*model.ModelCatalog
}

func (f *fakeCatalogRepo) FindByIDs(_ context.Context, ids []uint) ([]*model.ModelCatalog, error) {
	out := []*model.ModelCatalog{}
	for _, id := range ids {
		if m, ok := f.rows[id]; ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// initializerWithCatalogs is initializerOver whose provider-model service
// reads catalogs, as the wired one does.
func initializerWithCatalogs(rows *fakeProviderModelRepo, catalogs map[uint]*model.ModelCatalog) *DataInitializer {
	pms := model.NewProviderModelService(rows, &fakeCatalogRepo{rows: catalogs})
	providers := model.NewProviderService(&fakeProviderRepo{active: []*model.Provider{{ID: 1, Active: true}}}, pms, nil, nil)
	return &DataInitializer{Provider: providers, ProviderModelService: pms}
}

// draftCatalogs holds a draft (inactive) model 7 and a live model 8.
func draftCatalogs() map[uint]*model.ModelCatalog {
	off, on := false, true
	return map[uint]*model.ModelCatalog{
		7: {ID: 7, PublicID: "acme/draft", Active: &off, Lifecycle: model.LifecycleDraft},
		8: {ID: 8, PublicID: "acme/live", Active: &on, Lifecycle: model.LifecycleLive},
	}
}

func ofModel(pm *model.ProviderModel, catalogID uint) *model.ProviderModel {
	pm.ModelCatalogID = &catalogID
	return pm
}

// A billing-enabled installation with no published model and a draft whose
// discovery was mapped as active before it has a price: inference hides the
// draft, so the readiness check does not count its offering and boot is
// not refused as a missing catalog.
func TestCheckPricingReadiness_ADraftsActiveOfferingDoesNotStopBoot(t *testing.T) {
	repo := &fakeProviderModelRepo{rows: []*model.ProviderModel{
		ofModel(unpricedRow(1, "acme/draft", true), 7),
	}}
	if err := initializerWithCatalogs(repo, draftCatalogs()).checkPricingReadiness(context.Background(), authority); err != nil {
		t.Fatalf("a draft's active offering must not stop boot: %v", err)
	}
	if len(repo.writes) != 0 {
		t.Errorf("writes = %+v, want none", repo.writes)
	}
}

// With other priced rows present, AUTHORITY deactivates unpriced rows
// inference serves, but never a draft's staged activation.
func TestCheckPricingReadiness_AuthorityKeepsADraftsStagedActivation(t *testing.T) {
	repo := &fakeProviderModelRepo{rows: []*model.ProviderModel{
		ofModel(pricedRow(1, "acme/live"), 8),
		ofModel(unpricedRow(2, "acme/draft", true), 7),
		ofModel(unpricedRow(3, "acme/live-unpriced", true), 8),
	}}
	if err := initializerWithCatalogs(repo, draftCatalogs()).checkPricingReadiness(context.Background(), authority); err != nil {
		t.Fatalf("checkPricingReadiness: %v", err)
	}
	if !repo.rows[1].Active {
		t.Error("the draft's offering must keep its staged activation")
	}
	if repo.rows[2].Active {
		t.Error("the live model's unpriced offering must be deactivated")
	}
	if len(repo.writes) != 1 || repo.writes[0].IDs == nil || len(*repo.writes[0].IDs) != 1 || (*repo.writes[0].IDs)[0] != 3 {
		t.Errorf("writes = %+v, want one write limited to row 3", repo.writes)
	}
}

// imageOnlyRow is a gpt-image offering priced per image only, the tariff the
// go-live guard and Images admission accept (domainmodel.AdmissionBillable).
func imageOnlyRow(id uint) *model.ProviderModel {
	return &model.ProviderModel{
		ID: id, PublicID: "pm-gpt-image-1", ProviderID: 1, ProviderOriginalModelID: "gpt-image-1",
		ModelPublicID: "gpt-image-1", Active: true,
		Pricing: model.Pricing{Lines: []model.PriceLine{{Unit: model.PerImage, Amount: 40000, Currency: "USD"}}},
	}
}

// An AUTHORITY boot judges an offering in the dialect admission charges it:
// an image-only tariff is priced, so the offering stays live next to another
// priced one, and a deployment whose only priced offering it is boots
// instead of refusing to start as a missing catalog.
func TestCheckPricingReadiness_AnImageOnlyTariffStaysLive(t *testing.T) {
	t.Run("beside another priced offering", func(t *testing.T) {
		repo := &fakeProviderModelRepo{rows: []*model.ProviderModel{pricedRow(1, "claude-opus-5-5"), imageOnlyRow(2)}}
		if err := initializerOver(repo).checkPricingReadiness(context.Background(), authority); err != nil {
			t.Fatalf("checkPricingReadiness: %v", err)
		}
		if !repo.rows[1].Active || len(repo.writes) != 0 {
			t.Errorf("image offering active = %v, writes = %+v; want it kept and nothing written", repo.rows[1].Active, repo.writes)
		}
	})
	t.Run("as the only offering", func(t *testing.T) {
		repo := &fakeProviderModelRepo{rows: []*model.ProviderModel{imageOnlyRow(1)}}
		if err := initializerOver(repo).checkPricingReadiness(context.Background(), authority); err != nil {
			t.Fatalf("an image-only tariff is a priced catalog, boot must not refuse: %v", err)
		}
		if !repo.rows[0].Active || len(repo.writes) != 0 {
			t.Errorf("image offering active = %v, writes = %+v; want it kept and nothing written", repo.rows[0].Active, repo.writes)
		}
	})
}
