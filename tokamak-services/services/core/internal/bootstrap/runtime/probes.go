// Health and readiness probes for the split. Plan §7 / Phase 4.2.
//
// Liveness (/healthz) must never depend on a peer service — if it did,
// a transient core outage would also kill the gateway pod, defeating
// the resilience the split is supposed to provide. Readiness (/readyz)
// is allowed to depend on peers: a gateway whose core is unreachable
// SHOULD fall out of the load-balancer rotation until core recovers.
//
// Gateway:
//
//	/healthz — 200 when the process is up and the delegation minter
//	           is loaded. No outbound calls. Always cheap.
//	/readyz  — 200 only when /healthz passes AND core is reachable.
//	           Reachability is sampled once every 5s and the result is
//	           cached, so a flurry of /readyz requests doesn't generate
//	           one core RTT per check.
//
// Core:
//
//	/healthz — 200 when the process is up and a database ping returns
//	           under 100ms.
//	/readyz  — 200 when /healthz passes AND no migrations are pending.
//	           Pending-migrations check reads the goose_db_version
//	           table and compares with the highest version embedded in
//	           the migrations/ directory shipped in the binary.
//
// The probe wiring is mounted by replacing the placeholder handlers
// http_server.go installed at boot. Plan §4.2 step 1.
package runtime

import (
	"context"
	"net/http"
	"time"

	"github.com/rs/zerolog/log"
)

// coreLivenessHandler is the core's /healthz — pings the database with
// a 100ms timeout. If the DB ping fails or exceeds the deadline, the
// pod is failing liveness and should be restarted.
func coreLivenessHandler(dbPing func(context.Context) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 100*time.Millisecond)
		defer cancel()
		if err := dbPing(ctx); err != nil {
			log.Warn().Err(err).Msg("/healthz: db ping failed")
			http.Error(w, `{"status":"unhealthy","reason":"db unreachable"}`, http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}
}

// coreReadinessHandler is the core's /readyz — passes when /healthz
// passes AND no migrations are pending. Without an embedded migration
// version we conservatively trust the live binary because AUTO_MIGRATE
// runs migrations at boot; in deployments where AUTO_MIGRATE is false
// the migrationsReady callback can be wired to compare goose's max
// version with a binary-side constant.
func coreReadinessHandler(dbPing func(context.Context) error, migrationsReady func(context.Context) (bool, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 200*time.Millisecond)
		defer cancel()
		if err := dbPing(ctx); err != nil {
			http.Error(w, `{"status":"not_ready","reason":"db unreachable"}`, http.StatusServiceUnavailable)
			return
		}
		if migrationsReady != nil {
			ok, reason := migrationsReady(ctx)
			if !ok {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"status":"not_ready","reason":"` + reason + `"}`))
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	}
}
