// Package main is an offline backfill tool that recomputes
// estimated_cost_usd for proxy-source token_usage rows using the current
// (cache-aware) CostCalculator. OTLP-sourced rows are left alone because
// their cost is the upstream provider's billed amount, which the
// in-process calculator can't reconstruct.
//
// Usage:
//
//	go run ./cmd/backfill_token_usage_cost \
//	    -dsn "postgres://..."             \
//	    -schema "tokamak_core"            \
//	    -batch 5000 [-dry-run] [-since 2025-01-01]
//
// The tool prices exactly like the running service: from the DB-backed
// catalog (provider_models.pricing JSONB, admin-edited), the source
// data_initializer.go registers at boot. There is no other price table; a
// model the catalog does not price is recomputed at the $3/$6 per 1M
// fallback, so check the catalog before running against a stale dump.
//
// It is legacy-only: with PRICE_SOURCE=offerings it refuses to run
// (refuseUnlessLegacy), since provider_models.pricing is then only a
// projection of the sell prices, not the versions rows were charged at.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	_ "github.com/lib/pq"
	"github.com/shopspring/decimal"

	"tokamak/contract/dbutil"
	"tokamak/core/internal/domain/analytics/pricing"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/tokenusage"
)

func main() {
	dsn := flag.String("dsn", "", "Postgres DSN (or set BACKFILL_DSN env)")
	schema := flag.String("schema", "public", "DB schema holding token_usage")
	batchSize := flag.Int("batch", 5000, "rows per batch")
	dryRun := flag.Bool("dry-run", false, "compute new costs but don't write")
	since := flag.String("since", "", "RFC3339 lower bound on created_at (default: all rows)")
	priceSource := flag.String("price-source", priceSourceFromEnv(), "the deployment's PRICE_SOURCE (default: PRICE_SOURCE or TOKAMAK_CORE_PRICE_SOURCE); this tool is legacy-only")
	flag.Parse()

	if err := refuseUnlessLegacy(*priceSource); err != nil {
		log.Fatal(err)
	}
	if *dsn == "" {
		*dsn = os.Getenv("BACKFILL_DSN")
	}
	if *dsn == "" {
		log.Fatal("either -dsn or BACKFILL_DSN required")
	}

	if !dbutil.PgIdentRE.MatchString(*schema) {
		log.Fatalf("invalid schema name %q (must match %s)", *schema, dbutil.PgIdentRE.String())
	}

	ctx := context.Background()
	db, err := sql.Open("postgres", *dsn)
	if err != nil {
		log.Fatalf("open: %v", err)
	}
	defer db.Close()
	if err := db.PingContext(ctx); err != nil {
		log.Fatalf("ping: %v", err)
	}

	var sinceTime time.Time
	if *since != "" {
		sinceTime, err = time.Parse(time.RFC3339, *since)
		if err != nil {
			log.Fatalf("parse -since: %v", err)
		}
	}

	// Price from the same catalog data_initializer.go registers at boot. The
	// 5-minute DBSource cache is irrelevant for a one-shot tool but harmless.
	src := pricing.NewDBSource(sqlProviderModelLookup{db: db, schema: *schema}, 0)
	calc := tokenusage.NewCostCalculatorWith(pricing.AsPriceLookup(src))
	log.Printf("pricing: provider_models.pricing (schema %s)", *schema)
	stats := runBackfill(ctx, db, *schema, *batchSize, sinceTime, *dryRun, calc)

	mode := "applied"
	if *dryRun {
		mode = "DRY RUN (no writes)"
	}
	log.Printf("backfill %s: scanned=%d updated=%d unchanged=%d delta_cost=%s",
		mode, stats.scanned, stats.updated, stats.unchanged, stats.deltaCost.StringFixed(2))
}

// sqlProviderModelLookup implements pricing.ProviderModelLookup over the raw
// *sql.DB handle this offline tool already holds, so the DB-backed price
// source runs without the GORM service stack. Semantics mirror
// ProviderModelService.FindByModelKey: exact match on the trimmed public id;
// DBSource itself filters inactive rows and empty pricing.
type sqlProviderModelLookup struct {
	db     *sql.DB
	schema string
}

func (l sqlProviderModelLookup) FindByModelKey(ctx context.Context, modelPublicID string) ([]*domainmodel.ProviderModel, error) {
	key := strings.TrimSpace(modelPublicID)
	if key == "" {
		return nil, nil
	}
	rows, err := l.db.QueryContext(ctx, fmt.Sprintf(
		`SELECT pricing, active FROM %s.provider_models WHERE model_public_id = $1`, l.schema), key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*domainmodel.ProviderModel
	for rows.Next() {
		var raw []byte
		pm := &domainmodel.ProviderModel{}
		if err := rows.Scan(&raw, &pm.Active); err != nil {
			return nil, err
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &pm.Pricing); err != nil {
				return nil, err
			}
		}
		out = append(out, pm)
	}
	return out, rows.Err()
}

type backfillStats struct {
	scanned   int64
	updated   int64
	unchanged int64
	deltaCost decimal.Decimal
}

func runBackfill(
	ctx context.Context,
	db *sql.DB,
	schema string,
	batchSize int,
	since time.Time,
	dryRun bool,
	calc *tokenusage.CostCalculator,
) backfillStats {
	stats := backfillStats{}

	var lastID int64

	// Snapshot the highest id once so we don't chase rows inserted while we run.
	var maxID int64
	if err := db.QueryRowContext(ctx, fmt.Sprintf(
		`SELECT COALESCE(MAX(id), 0) FROM %s.token_usage WHERE source != 'otlp'`,
		schema,
	)).Scan(&maxID); err != nil {
		log.Fatalf("max(id) scan: %v", err)
	}
	log.Printf("scanning proxy-source token_usage rows up to id=%d", maxID)

	var afterID int64
	for {
		rows, err := db.QueryContext(ctx, fmt.Sprintf(`
			SELECT id, model, prompt_tokens, completion_tokens,
			       cache_creation_tokens, cache_read_tokens, estimated_cost_usd
			FROM %s.token_usage
			WHERE source != 'otlp'
			  AND id > $1
			  AND id <= $2
			  AND ($3::timestamptz IS NULL OR created_at >= $3)
			ORDER BY id
			LIMIT $4`,
			schema,
		), afterID, maxID, nullableTime(since), batchSize)
		if err != nil {
			log.Fatalf("select batch: %v", err)
		}

		type pending struct {
			id      int64
			newCost decimal.Decimal
			oldCost decimal.Decimal
		}
		var batch []pending

		for rows.Next() {
			var id int64
			var model string
			var promptTokens, completionTokens, cacheCreate, cacheRead int
			var oldCost decimal.Decimal
			if err := rows.Scan(&id, &model, &promptTokens, &completionTokens, &cacheCreate, &cacheRead, &oldCost); err != nil {
				_ = rows.Close() //nolint:sqlclosecheck // closed on each exit path of this loop; a defer would hold the cursor across batches
				log.Fatalf("scan: %v", err)
			}
			stats.scanned++
			lastID = id
			newCost := calc.Calculate(model, promptTokens, completionTokens, cacheCreate, cacheRead)
			if newCost.Equal(oldCost) {
				stats.unchanged++
				continue
			}
			batch = append(batch, pending{id: id, newCost: newCost, oldCost: oldCost})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			log.Fatalf("rows iter: %v", err)
		}
		_ = rows.Close()

		if len(batch) == 0 && afterID >= maxID {
			break
		}

		if !dryRun && len(batch) > 0 {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				log.Fatalf("begin: %v", err)
			}
			stmt, err := tx.PrepareContext(ctx, fmt.Sprintf(
				`UPDATE %s.token_usage SET estimated_cost_usd = $1 WHERE id = $2`, schema,
			))
			if err != nil {
				_ = tx.Rollback()
				log.Fatalf("prepare: %v", err)
			}
			for _, p := range batch {
				if _, err := stmt.ExecContext(ctx, p.newCost, p.id); err != nil {
					_ = stmt.Close() //nolint:sqlclosecheck // closed on each exit path of this loop; a defer would hold the statement across batches
					_ = tx.Rollback()
					log.Fatalf("update id=%d: %v", p.id, err)
				}
			}
			_ = stmt.Close()
			if err := tx.Commit(); err != nil {
				log.Fatalf("commit: %v", err)
			}
		}

		for _, p := range batch {
			stats.updated++
			stats.deltaCost = stats.deltaCost.Add(p.newCost.Sub(p.oldCost))
		}

		// Advance cursor using lastID (which tracks the highest scanned row, including unchanged ones)
		// rather than max over batch, to avoid re-scanning unchanged tail rows.
		if lastID > afterID {
			afterID = lastID
		}

		// Advance afterID even when the batch was all-unchanged so we don't loop.
		if len(batch) == 0 {
			afterID += int64(batchSize)
			if afterID > maxID {
				break
			}
		}

		log.Printf("…progress scanned=%d updated=%d cursor_id=%d", stats.scanned, stats.updated, afterID)
		if afterID >= maxID {
			break
		}
	}
	return stats
}

func nullableTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}
