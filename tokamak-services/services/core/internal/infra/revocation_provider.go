package infrastructure

import (
	"context"
	"os"
	"time"

	"github.com/rs/zerolog/log"
	"gorm.io/gorm"

	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/contract/serviceauth"
)

// revocationLoadSQL reads the still-live revocation set.
//
// Unqualified on purpose: every core connection carries a `search_path` bound
// to the configured schema (see contract/dbutil), which is the one mechanism
// this codebase uses to scope SQL to a schema.
//
// The `expires_at > now()` filter is what keeps the result small enough to hold
// in memory: a jti stops mattering once no token carrying it could still
// verify, and pkgdelegation.MaxTTLSeconds caps that at 300 seconds. Rows past
// that are dead weight whether or not anything sweeps them.
const revocationLoadSQL = `SELECT jti FROM delegation_revocations WHERE expires_at > now()`

// ProvideRevocationChecker builds the delegation revocation checker core
// verifies inbound gateway JWTs against.
//
// WHY IT LIVES HERE AND NOT NEXT TO THE REST OF THE DELEGATION WIRING.
// internal/gateway/ is fenced against database imports — `make lint` runs
// verify-no-db-from-gateway over it — because the gateway half of the split
// gets no DSN at all. This provider needs one, so it belongs on core's side of
// that line even though its output is consumed by the same verifier. The fence
// is the contract; the convenience of co-locating it was not.
//
// It replaces the MemoryRevocation binding delegation.ProviderSet used to
// carry. That type is documented "NEVER use in production — the set disappears
// on restart", and since nothing ever wrote to it, it was a checker that
// structurally could not refuse anything. configenv.validateProduction blocked
// core's production startup outright rather than let a production label imply a
// kill switch that did not exist.
//
// Two shapes:
//
//   - TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION=1 — the explicit dev/CI opt-in.
//     Returns PermissiveRevocation. Production configuration rejects this value,
//     so it cannot be reached there by accident.
//   - Otherwise — a serviceauth.SnapshotRevocation over core's own database.
//     The first load is synchronous and a failure is fatal: a process that has
//     never read the set cannot tell an empty one from an unreachable one.
//
// HONEST SCOPE. No code path publishes a delegation revocation yet, so the set
// is empty in every environment today. What this buys is that the checker is
// real, that it fails closed when the set cannot be read, and that a publisher
// has somewhere to write. It is not, on its own, a kill switch anyone can pull.
// The blast radius meanwhile stays bounded by the mint TTL: 60s by default,
// pkgdelegation.MaxTTLSeconds (300s) at the hard cap.
func ProvideRevocationChecker(db *gorm.DB) (pkgdelegation.RevocationChecker, error) {
	if os.Getenv("TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION") == "1" {
		log.Warn().Msg("[delegation] permissive revocation checker selected (TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION=1); dev/CI only")
		return serviceauth.PermissiveRevocation{}, nil
	}

	load := func(ctx context.Context) ([]string, error) {
		var jtis []string
		if err := db.WithContext(ctx).Raw(revocationLoadSQL).Scan(&jtis).Error; err != nil {
			return nil, err
		}
		return jtis, nil
	}

	checker, err := serviceauth.NewSnapshotRevocation(context.Background(), serviceauth.SnapshotRevocationConfig{
		Load:       load,
		Refresh:    2 * time.Second,
		StaleAfter: 30 * time.Second,
		Timeout:    3 * time.Second,
	})
	if err != nil {
		return nil, err
	}
	// Started and never closed: this is a process-lifetime singleton, so the
	// refresher's lifetime is the process's. Wiring a Close here would mean
	// threading a shutdown hook through the whole provider graph to stop one
	// ticker a few milliseconds before exit.
	checker.Start()
	log.Info().Msg("[delegation] strict revocation checker active (snapshot over delegation_revocations)")
	return checker, nil
}
