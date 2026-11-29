package main

import (
	"context"
	"database/sql"
	"fmt"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database/repository/modelrepo"
	"tokamak/core/internal/infra/database/transaction"
)

// priceWriter writes the backfill's cost and sell versions through the price
// repository (modelrepo.OfferingPriceRepository), in the backfill's own
// transaction, so they follow the one set of rules every other writer of the
// version tables follows: the parent rows FOR KEY SHARE and the key's
// advisory lock, a start never before any version of the key starts or ends
// (closed versions included), and the open version closed by id. The
// repository times a version when it is written, which is after the
// backfill holds the key's model and offering rows FOR UPDATE: a writer that
// committed while the backfill waited for them is behind it.
type priceWriter struct {
	t    tables
	tx   *sql.Tx
	ctx  context.Context // carries tx as the repository's caller transaction
	repo *modelrepo.OfferingPriceRepository
}

// newPriceWriter wraps tx for the repository. The repository names its
// tables without a schema, so the transaction's search_path is set to the
// backfill's schema (validated by main; SET LOCAL ends with the transaction).
func newPriceWriter(ctx context.Context, tx *sql.Tx, t tables) (*priceWriter, error) {
	if _, err := tx.ExecContext(ctx, "SET LOCAL search_path TO "+t.schema); err != nil {
		return nil, fmt.Errorf("set search_path: %w", err)
	}
	gdb, err := gorm.Open(postgres.New(postgres.Config{Conn: tx}),
		&gorm.Config{SkipDefaultTransaction: true, Logger: logger.Discard})
	if err != nil {
		return nil, err
	}
	return &priceWriter{
		t:    t,
		tx:   tx,
		ctx:  transaction.WithTx(ctx, gdb),
		repo: modelrepo.NewOfferingPriceRepository(transaction.NewDatabase(gdb)),
	}, nil
}

// catalogID resolves ref; a model this transaction created is read by its
// public id.
func (w *priceWriter) catalogID(ref catalogRef) (uint, error) {
	if ref.id != 0 {
		return ref.id, nil
	}
	var id uint
	err := w.tx.QueryRowContext(w.ctx, fmt.Sprintf(`SELECT id FROM %s WHERE public_id = $1`, w.t.mc()), ref.publicID).Scan(&id)
	return id, err
}

// versionPrice is the price as the backfill writes it: an empty price has an
// empty list of lines, never null.
func versionPrice(p domainmodel.Pricing) domainmodel.Pricing {
	if p.Lines == nil {
		p.Lines = []domainmodel.PriceLine{}
	}
	return p
}

// costOp appends a cost version: the repository closes the open version of
// the same offering and source, then inserts.
func costOp(r row, source domainmodel.CostSource, reason string) op {
	p := versionPrice(r.pricing)
	return op{
		desc: fmt.Sprintf("cost %s for offering %d: %s", source, r.id, priceJSON(p)),
		price: func(w *priceWriter) error {
			_, err := w.repo.AppendCost(w.ctx, domainmodel.CostVersion{
				ProviderModelID: r.id, Price: p, Source: source, Reason: reason,
			})
			return err
		},
	}
}

// sellOps appends a sell-price version, the model default when offering is
// nil: the repository closes the open version for the same key, then
// inserts.
func sellOps(ref catalogRef, offering *uint, p domainmodel.Pricing, reason string) []op {
	target := "default"
	if offering != nil {
		target = fmt.Sprintf("override for offering %d", *offering)
	}
	p = versionPrice(p)
	return []op{{
		desc: fmt.Sprintf("sell %s of %s: %s", target, ref, priceJSON(p)),
		price: func(w *priceWriter) error {
			id, err := w.catalogID(ref)
			if err != nil {
				return err
			}
			_, err = w.repo.AppendSell(w.ctx, domainmodel.SellPriceVersion{
				ModelCatalogID: id, ProviderModelID: offering, Price: p, Reason: reason,
			})
			return err
		},
	}}
}

// closeSellOp closes an offering's open sell override, so it inherits the
// default again.
func closeSellOp(ref catalogRef, offering uint, reason string) op {
	return op{
		desc: fmt.Sprintf("close sell override for offering %d of %s (%s)", offering, ref, reason),
		price: func(w *priceWriter) error {
			id, err := w.catalogID(ref)
			if err != nil {
				return err
			}
			return w.repo.CloseSell(w.ctx, id, &offering, nil, reason)
		},
	}
}
