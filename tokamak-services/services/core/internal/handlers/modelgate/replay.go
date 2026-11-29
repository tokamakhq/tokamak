package modelgate

import (
	"bytes"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	domainmodel "tokamak/core/internal/domain/model"
)

// The unknown-model replay.
//
// The gate already spares an unknown model the traffic-guard transaction, but
// a client looping on one still paid, per request, the core user load, the
// body read, json.Valid, the shape parse and the dialect handler: in production one
// such client could be nearly all inference requests and json.Valid alone a
// noticeable share of core CPU.
//
// So when the gate proves a request unservable and its handler answers 404,
// the gate records that answer (status, Content-Type and body; nothing else)
// under (route, organization, model). A later request from the same
// organization naming the same model on the same route is answered from the
// record, in the gate, without validating or parsing its body and before the
// route's user load:
//
//   - Only after authentication: the gate runs behind the gateway's identity
//     check and core's delegation chain, and replays only for a request that
//     carries an authorized principal with an organization. An anonymous
//     caller can never reach it, so it reveals nothing about the catalog.
//   - Per organization: bring-your-own-key makes availability org-specific,
//     so one organization's record never answers another's request.
//   - Never stale: every replay re-runs the gate's own decision first, the
//     catalog resolution (the process-wide resolution cache, a map read) and
//     the organization's key check, and drops the record when either now says
//     the model might be served. A record is also dropped when the catalog
//     version moves (any provider, model, alias or catalog write in this
//     process) and when its TTL (UNKNOWN_MODEL_REJECT_TTL, default 30 s)
//     ends. A model becomes servable on the replay path exactly when it does
//     on the full path.
//   - Byte-identical: the replayed status, Content-Type and body are the
//     handler's own, captured from its response. A handler response that set
//     any other header is not recorded at all.
//   - Bounded: at most rejectMaxEntries records of at most rejectMaxBodyBytes
//     each, for models of at most rejectMaxModelBytes.
//
// Deliberate differences from the full path, for the PR and the runbook: a
// replayed request skips the user load, so a principal whose core user row is
// missing or disabled but whom the gateway still authenticated gets the 404
// instead of the route's 401; and a body that is malformed somewhere other
// than its top-level structure and `model` gets the 404 instead of a 400 (see
// peekModel). Both are refusals; neither forwards anything.

// DefaultRejectTTL is the replay's default record lifetime.
const DefaultRejectTTL = domainmodel.ResolutionCacheTTL

const (
	rejectMaxEntries    = 2048
	rejectMaxBodyBytes  = 2048
	rejectMaxModelBytes = 256
)

type rejectScope struct {
	path string
	org  uint
}

type rejectEntry struct {
	status      int
	contentType string
	body        []byte
	version     uint64
	expires     time.Time
}

type rejectCache struct {
	ttl time.Duration
	now func() time.Time

	mu     sync.RWMutex
	scopes map[rejectScope]map[string]*rejectEntry
	size   int
}

func newRejectCache(ttl time.Duration, now func() time.Time) *rejectCache {
	if ttl <= 0 {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	return &rejectCache{ttl: ttl, now: now, scopes: map[rejectScope]map[string]*rejectEntry{}}
}

// hasScope is the cheap pre-check every gated request pays: one read-locked
// map lookup. Only a scope with a record goes on to read the body.
func (rc *rejectCache) hasScope(path string, org uint) bool {
	if rc == nil {
		return false
	}
	rc.mu.RLock()
	defer rc.mu.RUnlock()
	return len(rc.scopes[rejectScope{path, org}]) > 0
}

// get returns a live record for model in scope.
func (rc *rejectCache) get(path string, org uint, model string) (*rejectEntry, bool) {
	rc.mu.RLock()
	e, ok := rc.scopes[rejectScope{path, org}][model]
	rc.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if e.version != domainmodel.CatalogVersion() || !rc.now().Before(e.expires) {
		rc.drop(path, org, model)
		return nil, false
	}
	return e, true
}

func (rc *rejectCache) put(path string, org uint, model string, e *rejectEntry) {
	if rc == nil || model == "" || len(model) > rejectMaxModelBytes || len(e.body) > rejectMaxBodyBytes {
		return
	}
	if e.version != domainmodel.CatalogVersion() {
		return
	}
	e.expires = rc.now().Add(rc.ttl)
	scope := rejectScope{path, org}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	models := rc.scopes[scope]
	if _, exists := models[model]; !exists {
		if rc.size >= rejectMaxEntries {
			rc.evictLocked()
			models = rc.scopes[scope]
		}
		if models == nil {
			models = map[string]*rejectEntry{}
			rc.scopes[scope] = models
		}
		rc.size++
	}
	models[model] = e
}

func (rc *rejectCache) drop(path string, org uint, model string) {
	scope := rejectScope{path, org}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	models := rc.scopes[scope]
	if _, ok := models[model]; !ok {
		return
	}
	delete(models, model)
	rc.size--
	if len(models) == 0 {
		delete(rc.scopes, scope)
	}
}

// evictLocked drops stale and expired records, and everything when none is.
// Losing a record only sends that organization's next repeat down the full
// path, which records it again.
func (rc *rejectCache) evictLocked() {
	now, version := rc.now(), domainmodel.CatalogVersion()
	for scope, models := range rc.scopes {
		for model, e := range models {
			if e.version != version || !now.Before(e.expires) {
				delete(models, model)
				rc.size--
			}
		}
		if len(models) == 0 {
			delete(rc.scopes, scope)
		}
	}
	if rc.size >= rejectMaxEntries {
		rc.scopes = map[rejectScope]map[string]*rejectEntry{}
		rc.size = 0
	}
}

func (rc *rejectCache) len() int {
	if rc == nil {
		return 0
	}
	rc.mu.RLock()
	defer rc.mu.RUnlock()
	return rc.size
}

// recordingWriter tees what the handler writes, up to rejectMaxBodyBytes, so
// the gate can record an unknown-model 404 exactly as it was sent.
type recordingWriter struct {
	gin.ResponseWriter
	body     bytes.Buffer
	overflow bool
}

// keep reports whether n more bytes still fit the record.
func (w *recordingWriter) keep(n int) bool {
	if w.overflow {
		return false
	}
	if w.body.Len()+n > rejectMaxBodyBytes {
		w.overflow = true
		w.body.Reset()
		return false
	}
	return true
}

func (w *recordingWriter) Write(b []byte) (int, error) {
	if w.keep(len(b)) {
		w.body.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

func (w *recordingWriter) WriteString(s string) (int, error) {
	if w.keep(len(s)) {
		w.body.WriteString(s)
	}
	return w.ResponseWriter.WriteString(s)
}

// recordableContentType reports the Content-Type the handler set, and false
// when it set (or changed) any other header: such a response is not replayed,
// because a header the handler derived from the request could not be
// reproduced byte for byte.
func recordableContentType(before, after http.Header) (string, bool) {
	for k, v := range after {
		if k == "Content-Type" {
			continue
		}
		if old, ok := before[k]; !ok || !equalValues(old, v) {
			return "", false
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			return "", false
		}
	}
	return after.Get("Content-Type"), true
}

func equalValues(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
