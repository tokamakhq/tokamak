package contract

import "sync"

// Process-wide route-policy collector.
//
// During the URL-pattern migration each route file is converted in place:
// the existing gin.IRouter parameter stays, and the file body wraps it
// with a Registrar. Threading a slice through every constructor would be
// invasive; instead the Registrar writes into this package-level buffer
// when no explicit slice is supplied.
//
// The buffer is read once at boot for the manifest invariants (see
// cmd/routemanifest) and then exposed through GET /v1/me/route-policies
// for FE pre-flight (plan §9). It is not the steady-state collector — by
// plan Phase 2 the gateway and core engines each own their own slice
// passed explicitly through NewRegistrar.
var (
	processManifest   []RoutePolicy
	processManifestMu sync.Mutex
)

// recordPolicy appends to the process-wide buffer. It is intentionally
// unexported — call sites should always go through Registrar.Register.
func recordPolicy(p RoutePolicy) {
	processManifestMu.Lock()
	processManifest = append(processManifest, p)
	processManifestMu.Unlock()
}

// ProcessManifest returns a snapshot of every RoutePolicy that has been
// registered through any Registrar built without an explicit slice.
//
// Used by:
//   - cmd/routemanifest invariant checks at boot
//   - GET /v1/me/route-policies (post-migration)
//   - tests that inspect what an HTTP server registered
func ProcessManifest() []RoutePolicy {
	processManifestMu.Lock()
	defer processManifestMu.Unlock()
	out := make([]RoutePolicy, len(processManifest))
	copy(out, processManifest)
	return out
}

// ResetProcessManifest clears the buffer. Tests use it; production code
// must not.
func ResetProcessManifest() {
	processManifestMu.Lock()
	processManifest = nil
	processManifestMu.Unlock()
}
