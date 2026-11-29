// Package modelgate resolves a generation request's model BEFORE traffic-guard.
//
// Traffic-guard is router middleware and used to run before anything knew the
// model, so a request for a model the catalog does not carry paid the whole
// capacity transaction (bucket build, advisory locks, lease rows, RPM windows)
// before its handler answered 404. In production that could be most inference traffic: a
// client asking again and again for a model Tokamak does not have.
//
// The gate reads `model` from the captured body without decoding the rest,
// resolves it once through the provider handler's cache, and then does one of
// two things:
//
//   - The model resolves, or might be served some other way: the request goes
//     on to traffic-guard exactly as before. Its resolution sits on a
//     per-request memo, so the dialect handler reads it instead of resolving
//     again (B15).
//   - Nothing can serve the model (not the platform catalog, not the
//     organization's own keys): the request is marked, traffic-guard lets it
//     through without the capacity transaction, and the dialect handler
//     answers its usual 404 from the memo. The 404 body is the handler's own,
//     so it is unchanged byte for byte.
//
// Anything the gate cannot decide cheaply is left to the old path: an
// unreadable or oversized body, no `model`, `tokamak/auto`, a failed lookup, a
// Claude id the Messages handler may still discover, an organization that
// holds provider keys, or no organization on the principal.
//
// A repeat is cheaper still: the 404 a handler wrote for
// a proven-unservable request is recorded per (route, organization, model)
// and replayed for the same organization's next request naming that model,
// before its body is validated or parsed and before the user load. See
// replay.go for the safety argument and its two documented differences.
//
// Deliberate consequences, for the PR and the runbook: an unknown-model 404
// no longer counts toward RPM windows or writes lease rows, and it now comes
// before traffic-guard's own 422, 429 and 503 (a request that is both unknown
// and over its limit gets 404). A body past 32 MiB still gets 413: its model
// is never read.
package modelgate

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/modelrouter"
	"tokamak/core/internal/domain/orgcredential"
	"tokamak/core/internal/handlers/messages"
	modelhandler "tokamak/core/internal/handlers/models"
	"tokamak/core/internal/handlers/passthrough"
	"tokamak/core/internal/handlers/systemone"
	"tokamak/core/internal/handlers/trafficguard"
	"tokamak/core/internal/handlers/unknownmodel"
	"tokamak/core/internal/handlers/usagelimitguard"
	middlewares "tokamak/core/internal/middleware"
)

// Resolver answers whether a public model id resolves to a servable
// candidate. *models.ProviderHandler implements it through its cache and the
// per-request memo the dialect handlers read.
type Resolver interface {
	ModelResolvable(ctx context.Context, modelPublicID string, includeInactive bool) (bool, error)
}

// OrgKeys answers whether an organization has no provider key of its own that
// could serve a model the platform does not carry. *orgcredential.Service
// implements it.
type OrgKeys interface {
	OrgHasNoKeys(ctx context.Context, orgID uint) bool
}

// Dialect is how one generation route names its model.
type Dialect struct {
	// Path is the route's full path (gin FullPath), e.g. "/v1/chat/completions".
	Path string
	// Lookups is every id the dialect handler resolves for the requested
	// model, in the order it tries them. Nil means the id as sent.
	Lookups func(model string) []string
	// UsesOrgKeys: the handler tries the organization's own key (BYOK) for a
	// model the platform does not carry, so a platform miss alone is not
	// proof the request is unservable.
	UsesOrgKeys bool
	// MayDiscover reports a model the handler keeps looking for after a miss
	// (the Messages handler refreshes native Claude models). The gate leaves
	// such a request to the handler.
	MayDiscover func(model string) bool
}

// DefaultDialects are the generation routes, with the lookups their handlers
// make. The Images API resolves its model the same way chat does and has no
// organization-key fallback; its multipart edits body is not JSON, so the
// gate leaves those to the handler.
func DefaultDialects() []Dialect {
	return []Dialect{
		{Path: "/v1/chat/completions", UsesOrgKeys: true},
		{Path: "/v1/messages", Lookups: messages.ModelLookups, UsesOrgKeys: true, MayDiscover: messages.MayDiscoverModel},
		{Path: "/v1/responses", UsesOrgKeys: true},
		{Path: "/v1/systemone", Lookups: systemone.ModelLookups},
		{Path: "/v1/images/generations"},
		{Path: "/v1/images/edits"},
	}
}

// Gate is the pre-traffic-guard model resolution step. A nil *Gate lets every
// request through untouched.
type Gate struct {
	resolver Resolver
	keys     OrgKeys
	dialects map[string]Dialect
	// rejects is the unknown-model replay (replay.go); nil turns it off.
	rejects *rejectCache
}

// New builds a gate. A nil resolver disables it. A nil keys means no
// organization has keys of its own (BYOK not wired). The unknown-model replay
// starts on with DefaultRejectTTL; WithRejectTTL changes it.
func New(resolver Resolver, keys OrgKeys, dialects ...Dialect) *Gate {
	if resolver == nil {
		return nil
	}
	g := &Gate{resolver: resolver, keys: keys, dialects: make(map[string]Dialect, len(dialects)),
		rejects: newRejectCache(DefaultRejectTTL, nil)}
	for _, d := range dialects {
		g.dialects[d.Path] = d
	}
	return g
}

// WithRejectTTL sets the unknown-model replay's record lifetime
// (UNKNOWN_MODEL_REJECT_TTL); zero or negative turns the replay off. Call it
// before the gate serves traffic.
func (g *Gate) WithRejectTTL(ttl time.Duration) *Gate {
	if g == nil {
		return nil
	}
	g.rejects = newRejectCache(ttl, nil)
	return g
}

// NewGate is the DI constructor: the provider handler resolves, the org
// credential service answers for BYOK, over DefaultDialects.
func NewGate(providerHandler *modelhandler.ProviderHandler, byok *orgcredential.Service) *Gate {
	if providerHandler == nil {
		return nil
	}
	var keys OrgKeys
	if byok != nil {
		keys = byok
	}
	return New(providerHandler, keys, DefaultDialects()...)
}

// Middleware must run before trafficguard.Middleware on the same routes.
func (g *Gate) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if g == nil || c.Request.Method != http.MethodPost {
			c.Next()
			return
		}
		d, ok := g.dialects[c.FullPath()]
		if !ok {
			c.Next()
			return
		}
		start := time.Now()
		if model, replayed := g.replay(c, d); replayed {
			middlewares.ObserveAdmissionStage(c, inferencemetrics.AdmissionModelGate, inferencemetrics.OutcomeRejected, start)
			unknownmodel.NoteReplayed(c, model)
			c.Abort()
			return
		}
		// Read before the resolution: a catalog write that lands while this
		// request resolves moves the version on, and its record is then
		// never replayed.
		version := domainmodel.CatalogVersion()
		model := g.check(c, d)
		// model_gate admission stage: a request proved unservable is
		// answered 404 by its handler, so it counts as rejected here.
		outcome := inferencemetrics.OutcomeOK
		if trafficguard.ExemptedAsUnknownModel(c) {
			outcome = inferencemetrics.OutcomeRejected
		}
		middlewares.ObserveAdmissionStage(c, inferencemetrics.AdmissionModelGate, outcome, start)
		if outcome == inferencemetrics.OutcomeRejected && g.rejects != nil {
			g.nextAndRecord(c, d, model, version)
			return
		}
		c.Next()
	}
}

// replay answers a request from a recorded unknown-model 404 when one applies
// (replay.go). It reports the model it answered for; false leaves the request
// untouched apart from capturing its body, which every route here does anyway.
func (g *Gate) replay(c *gin.Context, d Dialect) (string, bool) {
	if g.rejects == nil {
		return "", false
	}
	// Authenticated callers only: an anonymous request must never learn
	// anything about the catalog from how fast or how it is refused.
	if _, ok := contract.AuthorizedRequestFromContext(c); !ok {
		return "", false
	}
	orgID := usagelimitguard.PrincipalOrgID(c)
	if orgID == nil || !g.rejects.hasScope(d.Path, *orgID) {
		return "", false
	}
	middlewares.CaptureRawBody(c)
	raw, ok := middlewares.RawBody(c)
	if !ok {
		return "", false
	}
	peeked, ok := peekModel(raw)
	if !ok {
		return "", false
	}
	model := strings.TrimSpace(peeked)
	entry, ok := g.rejects.get(d.Path, *orgID, model)
	if !ok {
		return "", false
	}
	// The gate's own decision, again, from the caches it reads: a record is
	// only ever a rendering of a decision that still holds.
	ctx := c.Request.Context()
	lookups := []string{model}
	if d.Lookups != nil {
		lookups = d.Lookups(model)
	}
	for _, lookup := range lookups {
		found, err := g.resolver.ModelResolvable(ctx, lookup, false)
		if err != nil {
			return "", false
		}
		if found {
			g.rejects.drop(d.Path, *orgID, model)
			return "", false
		}
	}
	if d.UsesOrgKeys && g.keys != nil && !g.keys.OrgHasNoKeys(ctx, *orgID) {
		g.rejects.drop(d.Path, *orgID, model)
		return "", false
	}
	trafficguard.ExemptUnknownModel(c)
	if entry.contentType != "" {
		c.Writer.Header().Set("Content-Type", entry.contentType)
	}
	c.Writer.WriteHeader(entry.status)
	_, _ = c.Writer.Write(entry.body)
	return model, true
}

// nextAndRecord runs the rest of the chain for a request the gate proved
// unservable and records the handler's 404 for replay.
func (g *Gate) nextAndRecord(c *gin.Context, d Dialect, model string, version uint64) {
	orgID := usagelimitguard.PrincipalOrgID(c)
	if orgID == nil || model == "" {
		c.Next()
		return
	}
	original := c.Writer
	before := original.Header().Clone()
	recorder := &recordingWriter{ResponseWriter: original}
	c.Writer = recorder
	defer func() { c.Writer = original }()
	c.Next()

	if recorder.Status() != http.StatusNotFound || !recorder.Written() || recorder.overflow || !unknownmodel.Noted(c) {
		return
	}
	contentType, ok := recordableContentType(before, original.Header())
	if !ok {
		return
	}
	g.rejects.put(d.Path, *orgID, model, &rejectEntry{
		status:      http.StatusNotFound,
		contentType: contentType,
		body:        bytes.Clone(recorder.body.Bytes()),
		version:     version,
	})
}

// check marks the request as an unknown model when it can prove it, and
// otherwise leaves it for traffic-guard. It never writes a response. It
// returns the model it marked, and "" when it marked nothing.
func (g *Gate) check(c *gin.Context, d Dialect) string {
	// Traffic-guard answers 401 for a request without an authorized
	// principal; leave that to it.
	if _, ok := contract.AuthorizedRequestFromContext(c); !ok {
		return ""
	}
	// The dialect route captures the body anyway; capturing it here first
	// costs nothing extra, and CaptureRawBody keeps the first capture.
	middlewares.CaptureRawBody(c)
	raw, ok := middlewares.RawBody(c)
	if !ok || !passthrough.IsJSONObjectRequest(c, raw) {
		return "" // the handler answers 400 or 413
	}
	model := strings.TrimSpace(passthrough.ModelOfRequest(c, raw))
	if model == "" || modelrouter.IsVirtualModel(model) {
		return "" // 400, or tokamak/auto's own routing
	}
	// Checked BEFORE the memo is attached: the Messages handler refreshes the
	// native Claude models after a miss and resolves again, and a memoized
	// miss would hide the model the refresh just wrote. Such a request still
	// reads the process-wide cache, which the refresh's writes invalidate.
	if d.MayDiscover != nil && d.MayDiscover(model) {
		return ""
	}

	ctx := domainmodel.WithResolutionMemo(c.Request.Context())
	c.Request = c.Request.WithContext(ctx)

	// Active models only, for every principal; the dialect handlers apply the
	// same rule.
	lookups := []string{model}
	if d.Lookups != nil {
		lookups = d.Lookups(model)
	}
	for _, lookup := range lookups {
		found, err := g.resolver.ModelResolvable(ctx, lookup, false)
		if err != nil || found {
			return ""
		}
	}
	if d.UsesOrgKeys && g.keys != nil {
		// The organization the handlers look the org key up for. Without
		// one here, the handler may still find one from the user's
		// memberships; leave that request to the old path.
		orgID := usagelimitguard.PrincipalOrgID(c)
		if orgID == nil || !g.keys.OrgHasNoKeys(ctx, *orgID) {
			return ""
		}
	}
	trafficguard.ExemptUnknownModel(c)
	return model
}
