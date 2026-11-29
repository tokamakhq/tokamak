package modelrepo

import (
	"context"
	"testing"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database/transaction"
)

// Whether a catalog is active or deleted decides whether its models resolve,
// so every catalog write must bump the version the resolution cache keys on.
// Without it a catalog PATCHed off kept serving for the cache TTL.
func TestModelCatalogWritesInvalidateResolutions(t *testing.T) {
	repo := NewModelCatalogGormRepository(transaction.NewDatabase(dryRun(t)))
	ctx := context.Background()
	on := true
	ids := []uint{1}
	for name, write := range map[string]func() error{
		"Create": func() error {
			return repo.Create(ctx, &domainmodel.ModelCatalog{PublicID: "vendor/model", Active: &on})
		},
		"Update": func() error {
			return repo.Update(ctx, &domainmodel.ModelCatalog{ID: 1, PublicID: "vendor/model", Active: &on})
		},
		"DeleteByID": func() error { return repo.DeleteByID(ctx, 1) },
		"BatchUpdateActive": func() error {
			_, err := repo.BatchUpdateActive(ctx, domainmodel.ModelCatalogFilter{IDs: &ids}, false)
			return err
		},
	} {
		before := domainmodel.CatalogVersion()
		_ = write() // a dry run reaches no database; only the version bump is under test
		if domainmodel.CatalogVersion() == before {
			t.Errorf("%s did not bump the catalog version", name)
		}
	}
}
