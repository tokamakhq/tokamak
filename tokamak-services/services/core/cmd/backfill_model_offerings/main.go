// Package main is a one-shot backfill that turns today's catalog into models,
// ordered offerings and versioned prices without changing what any request is
// routed to or charged.
//
// Usage:
//
//	go run ./cmd/backfill_model_offerings \
//	    -dsn "postgres://..."   (or BACKFILL_DSN) \
//	    -schema llm_api [-dry-run] [-reconcile]
//
// It works per model key (provider_models.model_public_id), one transaction
// per key, with the key's rows locked:
//
//  1. Rows with no catalog are linked to the catalog with the key's public id,
//     which is created (live) when there is none.
//  2. route_position ranks the rows by applying routingcost.LegacySelect
//     repeatedly to the rows sorted by id, inactive rows included. That is the
//     order the runtime picks today: the model-key lookup also returns rows in
//     id order. A row that already has a position (the catalog admin's
//     reorder or map) keeps it, and the ranked rows follow the key's maximum.
//  3. Every priced row gets a cost version from its pricing: manual when its
//     pricing_source is manual, legacy otherwise.
//  4. A model with no open default sell price gets the price of its
//     first-ranked row that is priced and routable (active, not paused, on an
//     active provider: catalogadmin.EligibleOfferings). A model already given
//     a default under another key keeps it. A model with priced rows but no
//     routable one gets none and is counted in the summary.
//  5. A row whose price differs from what it resolves to (its override, else
//     the default) gets an override: its own price if priced; otherwise the
//     per-unit maximum over the key's active priced rows, which is what
//     admission charges it today.
//  6. Lifecycle follows active: an active model is live, an inactive live one
//     retired, and an inactive draft (never live) stays draft.
//
// Cost and sell versions are written through the price repository
// (prices.go), by the rules every writer of those tables follows; a version
// that would start before any version of its key starts or ends is refused,
// and the key's transaction commits nothing.
//
// Every row of a processed key is then marked pricing_source = 'manual', so
// native sync no longer rewrites a price the new tables now mirror, and
// stamped offerings_backfilled_at.
//
// That stamp, written by this command alone, is completion: never
// route_position, which the catalog admin writes too. A key whose rows are
// all stamped was processed already and is skipped, so a rerun writes
// nothing. A key where only some are gained rows after the first run; only
// -reconcile handles it.
//
// -reconcile, run after sync stops creating offerings, also:
//
//   - positions and links the rows added since, as in steps 1 and 2;
//   - brings every priced row's cost version and sell price to its current
//     pricing (a cost is legacy, or manual where the row's price was manual;
//     an open manual cost is never replaced, since this command cannot prove
//     it wrote one: that offering's cost is refused with a message and the
//     other offerings go on),
//     gives unpriced rows the current borrowed maximum, and gives a model with
//     no default one, by the rule above;
//   - sets every model's lifecycle from active (see lifecycleFor).
//
// -dry-run plans every write, prints it and rolls back. It runs every key in
// one transaction, applying each key's plan before the next key plans, so a
// later key sees what an earlier one would write (a default sell price set
// under another key of the same model) and the printed plan is the real
// run's; the transaction is rolled back at the end. Because that
// transaction keeps every key's locks, it first locks every model in id
// order (lockAllCatalogs), and a model created since is locked NOWAIT: the
// dry run never waits on a model lock while holding offering rows, which
// deadlocked with an admin edit locking models in id order. Model edits wait
// for the dry run to finish.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"sort"

	_ "github.com/lib/pq"

	"tokamak/contract/dbutil"
)

type options struct {
	schema    string
	dryRun    bool
	reconcile bool
}

type stats struct {
	keys      int
	processed int
	skipped   int
	partial   int
	writes    int
	// noRoutablePriced counts models left without a default sell price
	// because none of their priced offerings is routable.
	noRoutablePriced int
}

func main() {
	dsn := flag.String("dsn", "", "Postgres DSN (or set BACKFILL_DSN)")
	schema := flag.String("schema", "llm_api", "core database schema")
	dryRun := flag.Bool("dry-run", false, "print the planned writes and roll back")
	reconcile := flag.Bool("reconcile", false, "also pick up rows created or repriced since the first run")
	flag.Parse()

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

	st, err := run(ctx, db, options{schema: *schema, dryRun: *dryRun, reconcile: *reconcile}, os.Stdout)
	if err != nil {
		log.Fatalf("backfill: %v", err)
	}
	mode := "applied"
	if *dryRun {
		mode = "DRY RUN (rolled back)"
	}
	log.Printf("backfill %s: keys=%d processed=%d skipped=%d needs_reconcile=%d writes=%d no_routable_priced_models=%d",
		mode, st.keys, st.processed, st.skipped, st.partial, st.writes, st.noRoutablePriced)
}

// run processes every model key, one transaction each. Writes and notes are
// printed to out.
func run(ctx context.Context, db *sql.DB, opts options, out io.Writer) (stats, error) {
	var st stats
	t := tables{schema: opts.schema}
	ex := executor{db: db, t: t}
	if opts.dryRun {
		tx, err := beginTx(ctx, db)
		if err != nil {
			return st, err
		}
		defer func() { _ = tx.Rollback() }()
		if err := lockAllCatalogs(ctx, tx, t); err != nil {
			return st, fmt.Errorf("lock models: %w", err)
		}
		ex.dry = tx
	}
	keys, err := modelKeys(ctx, db, t)
	if err != nil {
		return st, err
	}
	models := map[catalogRef]modelPricing{}
	st.keys = len(keys)
	for _, key := range keys {
		res, err := processKey(ctx, ex, t, key, opts, out)
		if err != nil {
			return st, fmt.Errorf("model %q: %w", key, err)
		}
		switch res.outcome {
		case outcomeProcessed:
			st.processed++
		case outcomePartial:
			st.partial++
		default:
			st.skipped++
		}
		st.writes += res.writes
		for ref, m := range res.report.models {
			prior := models[ref]
			models[ref] = modelPricing{priced: prior.priced || m.priced, routablePriced: prior.routablePriced || m.routablePriced}
		}
	}
	// Judged once per model, after every key: a model shared by keys may
	// have its routable priced row under another key.
	var unpriced []string
	for ref, m := range models {
		if m.priced && !m.routablePriced {
			unpriced = append(unpriced, ref.String())
		}
	}
	sort.Strings(unpriced)
	st.noRoutablePriced = len(unpriced)
	for _, name := range unpriced {
		fmt.Fprintf(out, "note: %s has priced offerings but no routable one; no default sell price\n", name)
	}
	if opts.reconcile {
		n, err := ex.inTx(ctx, func(tx *sql.Tx) ([]op, error) {
			return planLifecycles(ctx, tx, t)
		}, out)
		if err != nil {
			return st, fmt.Errorf("lifecycles: %w", err)
		}
		st.writes += n
	}
	return st, nil
}

func modelKeys(ctx context.Context, db *sql.DB, t tables) ([]string, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf(
		`SELECT DISTINCT model_public_id FROM %s WHERE deleted_at IS NULL ORDER BY 1`, t.pm()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

type outcome int

const (
	outcomeSkipped outcome = iota
	outcomeProcessed
	outcomePartial
)

type keyResult struct {
	outcome outcome
	writes  int
	report  keyReport
}

// keyAttempts bounds the retries of a key whose rows changed model while it
// was being locked (errCatalogsMoved).
const keyAttempts = 5

// processKey plans and applies one key in its own transaction, retried from
// the start when a row changed model between the model and row locks
// (errCatalogsMoved). A dry run shares one transaction and is not retried.
func processKey(ctx context.Context, ex executor, t tables, key string, opts options, out io.Writer) (keyResult, error) {
	for attempt := 1; ; attempt++ {
		res, err := processKeyOnce(ctx, ex, t, key, opts, out)
		if !errors.Is(err, errCatalogsMoved) || ex.dry != nil || attempt == keyAttempts {
			return res, err
		}
		fmt.Fprintf(out, "note: %s: a row changed model while the key was being locked; retrying\n", key)
	}
}

func processKeyOnce(ctx context.Context, ex executor, t tables, key string, opts options, out io.Writer) (keyResult, error) {
	var res keyResult
	n, err := ex.inTx(ctx, func(tx *sql.Tx) ([]op, error) {
		k, err := loadKey(ctx, tx, t, key, ex.dry != nil)
		if err != nil {
			return nil, err
		}
		switch {
		case k.unprocessed():
			res.outcome = outcomeProcessed
			return planKey(ctx, tx, t, k, "backfill", &res.report, out)
		case k.processed() && !opts.reconcile:
			return nil, nil
		case !opts.reconcile:
			res.outcome = outcomePartial
			fmt.Fprintf(out, "note: %s has rows added after the backfill; run with -reconcile\n", key)
			return nil, nil
		default:
			res.outcome = outcomeProcessed
			return planKey(ctx, tx, t, k, "reconcile", &res.report, out)
		}
	}, out)
	res.writes = n
	return res, err
}

// op is one planned write: a statement, or a price version written through
// the price repository (price).
type op struct {
	desc  string
	sql   string
	args  []any
	price func(w *priceWriter) error
}

// beginTx starts a backfill transaction at READ COMMITTED, whatever the
// server's default. The backfill locks the price versions' parent rows FOR
// UPDATE (models, then the key's offerings), which waits out any price
// repository writer of those keys (it holds the same parents FOR KEY SHARE),
// and then writes its versions through that repository (priceWriter), which
// refuses any other level. Only at READ COMMITTED do the reads and writes
// after those locks see what such a writer committed.
func beginTx(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	return db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

// executor runs each plan: in its own committed transaction, or, on a dry
// run, in the one transaction run rolls back at the end (dry).
type executor struct {
	db  *sql.DB
	t   tables
	dry *sql.Tx
}

// inTx plans inside a transaction, prints the plan and applies it. A real
// run commits; a dry run leaves the writes in the shared transaction, where
// later plans see them, until run rolls it back. It returns the number of
// writes.
func (ex executor) inTx(ctx context.Context, plan func(*sql.Tx) ([]op, error), out io.Writer) (int, error) {
	tx := ex.dry
	if tx == nil {
		var err error
		if tx, err = beginTx(ctx, ex.db); err != nil {
			return 0, err
		}
		defer func() { _ = tx.Rollback() }()
	}
	ops, err := plan(tx)
	if err != nil {
		return 0, err
	}
	for _, o := range ops {
		fmt.Fprintln(out, o.desc)
	}
	var w *priceWriter
	for _, o := range ops {
		var err error
		switch {
		case o.price == nil:
			_, err = tx.ExecContext(ctx, o.sql, o.args...)
		case w == nil:
			if w, err = newPriceWriter(ctx, tx, ex.t); err == nil {
				err = o.price(w)
			}
		default:
			err = o.price(w)
		}
		if err != nil {
			return 0, fmt.Errorf("%s: %w", o.desc, err)
		}
	}
	if ex.dry != nil {
		return len(ops), nil
	}
	return len(ops), tx.Commit()
}
