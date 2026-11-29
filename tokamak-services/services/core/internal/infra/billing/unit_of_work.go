package billing

import (
	"context"
	"time"

	"github.com/google/uuid"

	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/infra/database/transaction"
)

// UnitOfWork adapts transaction.Database to the domain's transaction port.
//
// It exists so the admission coordinator can require atomicity — AT-6's "one
// core tx: attempt CREATED + limit reservation" — without importing a database
// package, which depguard's domain-purity fence forbids and R1 forbids for
// better reasons than the lint.
type UnitOfWork struct {
	db *transaction.Database
}

var _ billingattempt.UnitOfWork = (*UnitOfWork)(nil)

// NewUnitOfWork wraps the transaction-aware database handle.
func NewUnitOfWork(db *transaction.Database) *UnitOfWork {
	return &UnitOfWork{db: db}
}

// Within runs fn in one transaction, reusing an outer one when present.
//
// AT-31 is the caller's obligation, not this adapter's: no unit of work may be
// held open across the HTTP call to billing, because a transaction whose commit
// depends on a peer's latency turns a billing slowdown into core
// connection-pool exhaustion. The coordinator is structured so the Authorize
// happens strictly between two units of work, and the coordinator's tests assert
// the resulting commit ordering.
func (u *UnitOfWork) Within(ctx context.Context, fn func(context.Context) error) error {
	return u.db.WithinTransaction(ctx, fn)
}

// InTransaction reports whether ctx already carries an open transaction.
//
// GetTx returns the ambient handle when the context has one and the BASE handle
// otherwise, so comparing the two is what distinguishes them. There is no public
// predicate on transaction.Database, and adding one there would widen a shared
// type for one caller; this comparison is exact and local.
func (u *UnitOfWork) InTransaction(ctx context.Context) bool {
	if u == nil || u.db == nil {
		return false
	}
	return u.db.GetTx(ctx) != u.db.GetTx(context.Background())
}

// SystemClock is the production Clock.
type SystemClock struct{}

// Now returns the current time.
func (SystemClock) Now() time.Time { return time.Now() }

// UUIDSource is the production IDSource.
//
// It uses uuid.New, which panics on a read failure from crypto/rand rather than
// returning a zero value. That is the behaviour wanted here: a zero execution_id
// would collide with every other zero one on the unique index, and a zero
// charge_event_id would make two unrelated requests share a money key.
type UUIDSource struct{}

// NewUUID mints a v4 uuid.
func (UUIDSource) NewUUID() uuid.UUID { return uuid.New() }
