package modelrepo

import (
	"context"
	"strings"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database/dbschema"
	"tokamak/core/internal/infra/database/gormgen"
)

// dryRun builds SQL against the Postgres dialect without a database.
func dryRun(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(postgres.New(postgres.Config{DSN: "host=127.0.0.1 user=dry dbname=dry sslmode=disable"}),
		&gorm.Config{DryRun: true, DisableAutomaticPing: true})
	if err != nil {
		t.Fatalf("open dry-run db: %v", err)
	}
	return db
}

func whereOf(t *testing.T, statement string) string {
	t.Helper()
	i := strings.Index(statement, "WHERE ")
	if i < 0 {
		t.Fatalf("no WHERE clause in %q", statement)
	}
	return statement[i:]
}

// A search must not escape the other filters. Chaining .Or() onto the query
// built `(provider AND active AND a OR b OR c OR d) AND deleted_at IS NULL`, so a
// row matching b, c or d came back inactive and under any provider. (GORM's
// soft-delete clause wraps the rest in parentheses, which is why deleted rows
// never leaked and a looser "is there a group" check passes the broken query.)
func TestProviderModelSearchStaysInsideTheOtherFilters(t *testing.T) {
	q := gormgen.Use(dryRun(t))
	active, providerID, search := true, uint(7), "sonnet"
	do := (&ProviderModelGormRepository{}).applyFilter(q, q.ProviderModel.WithContext(context.Background()),
		domainmodel.ProviderModelFilter{Active: &active, ProviderID: &providerID, SearchText: &search})

	var rows []*dbschema.ProviderModel
	got := whereOf(t, do.UnderlyingDB().Find(&rows).Statement.SQL.String())
	want := `WHERE "provider_models"."provider_id" = $1 AND "provider_models"."active" = $2 AND ` +
		`("provider_models"."model_public_id" LIKE $3 OR "provider_models"."model_display_name" LIKE $4 OR ` +
		`"provider_models"."provider_original_model_id" LIKE $5 OR "provider_models"."kind" LIKE $6) AND ` +
		`"provider_models"."deleted_at" IS NULL`
	if got != want {
		t.Fatalf("WHERE =\n  %s\nwant\n  %s", got, want)
	}
}

// The bare-id index reads each model id once, over every row state but never
// a soft-deleted row.
func TestProviderModelIDListingIsDistinctAndSkipsDeletedRows(t *testing.T) {
	q := gormgen.Use(dryRun(t))
	do := distinctModelPublicIDs(q, q.ProviderModel.WithContext(context.Background()))

	var ids []string
	got := do.UnderlyingDB().Pluck(q.ProviderModel.ModelPublicID.ColumnName().String(), &ids).Statement.SQL.String()
	want := `SELECT DISTINCT "provider_models"."model_public_id" FROM "provider_models" WHERE "provider_models"."deleted_at" IS NULL`
	if got != want {
		t.Fatalf("SQL =\n  %s\nwant\n  %s", got, want)
	}
}

func TestProviderSearchStaysInsideTheOtherFilters(t *testing.T) {
	q := gormgen.Use(dryRun(t))
	active, search := true, "anthropic"
	do := (&ProviderGormRepository{}).applyFilter(q, q.Provider.WithContext(context.Background()),
		domainmodel.ProviderFilter{Active: &active, SearchText: &search})

	var rows []*dbschema.Provider
	got := whereOf(t, do.UnderlyingDB().Find(&rows).Statement.SQL.String())
	if !strings.Contains(got, `"providers"."active" = $1 AND ("providers"."public_id" LIKE $2 OR `) ||
		!strings.HasSuffix(got, `) AND "providers"."deleted_at" IS NULL`) {
		t.Fatalf("the search terms must be one OR group ANDed with the other filters: %s", got)
	}
}
