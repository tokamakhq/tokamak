package orgcredential

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/core/internal/domain/credentialsource"
	domainmodel "tokamak/core/internal/domain/model"
)

// RouteRequest asks whether the organization's own key serves a model.
type RouteRequest struct {
	OrgID   uint
	Model   string // the catalog id after tokamak/auto and alias resolution
	Dialect Dialect
	// PlatformRoutable says Tokamak has its own route for the model; under
	// platform_first the org key is only used when it does not.
	PlatformRoutable bool
	// PreferCredentialID, when set, is tried first: a Responses request that
	// continues (previous_response_id) a response an org key minted must reach
	// the same upstream account, which holds the earlier response.
	PreferCredentialID int64
}

// Route is a resolved org-key route for one request. It carries the plaintext
// secret, so it is request-scoped and must never be logged or stored.
type Route struct {
	CredentialID       int64
	CredentialPublicID string
	Alias              string
	Kind               string
	OrganizationID     uint
	Endpoint           Endpoint
	UpstreamModel      string
	ModelPublicID      string
	// InternalPricing is what the row is metered at (the owner's price, else
	// the list price); ListPricing is Tokamak's list price, nil when the model
	// has none.
	InternalPricing domainmodel.Pricing
	ListPricing     *domainmodel.Pricing
	PricingVersion  string
	TokenLimits     *domainmodel.TokenLimits
	// Fallback says the organization's settings let a failure be served by
	// Tokamak capacity instead of answering 503. MayFallBack is the request
	// path's decision for this request: Fallback, a platform route for the
	// model, and no pinned key of the kind (byokroute.Lookup sets it).
	Fallback    bool
	MayFallBack bool

	secret      string
	fingerprint string
}

// Credential is the credentialsource value the inference layer forwards with.
func (r *Route) Credential() *credentialsource.Credential {
	id := r.CredentialID
	return &credentialsource.Credential{
		Secret:             r.secret,
		Scheme:             credentialsource.SchemeAPIKey,
		Source:             credentialsource.SourceOrgKey,
		OrgCredentialID:    &id,
		AccountFingerprint: "byok:" + r.fingerprint,
	}
}

// Provider is the synthetic provider row the forward targets: the template's
// endpoint, the kind's auth header, and a public id no platform row has.
func (r *Route) Provider() *domainmodel.Provider {
	kind := domainmodel.ProviderOpenAI
	if r.Kind == KindAnthropic {
		kind = domainmodel.ProviderAnthropic
	}
	return &domainmodel.Provider{
		OrganizationID: r.OrganizationID,
		PublicID:       "byok:" + r.CredentialPublicID,
		DisplayName:    r.Alias,
		Kind:           kind,
		Category:       domainmodel.ProviderCategoryLLM,
		BaseURL:        r.Endpoint.BaseURL,
		Active:         true,
		// Capacity is scoped to the key: every BYOK org talks to the same
		// official endpoint, and one org's traffic must not count against
		// another's provider bucket.
		Metadata: map[string]string{"capacity_group": "byok-" + r.CredentialPublicID},
	}
}

// ProviderModel is the synthetic provider model the admission prices: the
// INTERNAL price (so the usage-limit reservation is taken at it) and the
// catalog's token limits (so the output bound is the model's own).
func (r *Route) ProviderModel() *domainmodel.ProviderModel {
	return &domainmodel.ProviderModel{
		ModelPublicID:           r.ModelPublicID,
		ProviderOriginalModelID: r.UpstreamModel,
		Pricing:                 r.InternalPricing,
		TokenLimits:             r.TokenLimits,
		Active:                  true,
	}
}

// strictRefresh is how often the set of organizations whose keys must not fall
// back is re-read from the database.
const strictRefresh = time.Minute

// strictSet is the organizations whose keys must not fall back, kept for the
// moment a request's own lookup fails. It does not come from traffic: it is
// read from the database at start (ProvideOrgCredentialService), re-read every
// strictRefresh by whichever request notices it is due, and at once after a
// local write; a write that makes the org strict also adds it synchronously
// (markStrict). A failed re-read keeps the last set, so a database outage does
// not empty it. Route also updates it from each successful lookup.
type strictSet struct {
	mu         sync.RWMutex
	orgs       map[uint]bool
	loadedAt   time.Time
	refreshing atomic.Bool
	// again asks for one more re-read: one was asked for while another ran,
	// and the running one may have read the database before a write committed.
	again atomic.Bool
	// noted is what lookups learned while a re-read was in flight; it is
	// applied over that re-read's result, which may predate it.
	noted map[uint]bool
	reads int
}

// RefreshStrict re-reads the set of strict organizations. A failure keeps the
// previous set.
func (s *Service) RefreshStrict(ctx context.Context) error {
	s.strict.mu.Lock()
	if s.strict.reads == 0 {
		s.strict.noted = map[uint]bool{}
	}
	s.strict.reads++
	s.strict.mu.Unlock()
	ids, err := s.repo.StrictOrganizations(ctx)
	s.strict.mu.Lock()
	defer s.strict.mu.Unlock()
	s.strict.reads--
	noted := s.strict.noted
	if s.strict.reads == 0 {
		s.strict.noted = nil
	}
	if err != nil {
		return err
	}
	orgs := make(map[uint]bool, len(ids))
	for _, id := range ids {
		orgs[id] = true
	}
	for id, strict := range noted {
		if strict {
			orgs[id] = true
		} else {
			delete(orgs, id)
		}
	}
	s.strict.orgs, s.strict.loadedAt = orgs, s.now()
	return nil
}

// refreshStrictAsync re-reads the set in the background, once at a time. A
// call while a re-read runs is not dropped: that re-read runs once more.
func (s *Service) refreshStrictAsync() {
	s.strict.again.Store(true)
	if !s.strict.refreshing.CompareAndSwap(false, true) {
		return
	}
	s.background(s.runStrictRefresh)
}

func (s *Service) runStrictRefresh() {
	for {
		for s.strict.again.Swap(false) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := s.RefreshStrict(ctx)
			cancel()
			if err != nil {
				log.Warn().Err(err).Msg("[byok] cannot re-read the organizations whose keys must not fall back; keeping the last set")
			}
		}
		s.strict.refreshing.Store(false)
		// A call between the last read and the release above found a re-read
		// running and left its turn to it.
		if !s.strict.again.Load() || !s.strict.refreshing.CompareAndSwap(false, true) {
			return
		}
	}
}

func (s *Service) maybeRefreshStrict() {
	s.strict.mu.RLock()
	due := s.now().Sub(s.strict.loadedAt) >= strictRefresh
	s.strict.mu.RUnlock()
	if due {
		s.refreshStrictAsync()
	}
}

// OrgHasNoKeys reports that Route answers nil for this organization whatever
// the model: BYOK is off for it, or it has no stored key. The model gate asks
// it before traffic-guard, to know that an id the platform catalog does not
// carry cannot be served by the organization's own key either. False means
// "might route", and is also the answer to a failed lookup.
//
// It reads and fills the same short-lived per-organization cache Route does,
// so for an organization without keys (almost all of them) it is one map read.
func (s *Service) OrgHasNoKeys(ctx context.Context, orgID uint) bool {
	if orgID == 0 || s.cipher == nil {
		return true
	}
	absent, err := s.keysAbsent(ctx, orgID)
	return err == nil && absent
}

// keysAbsent is the cheap first half of Route: true when the organization has
// no key Route could use. A failed feature lookup or count is returned, and
// nothing is cached, so the next request asks again.
func (s *Service) keysAbsent(ctx context.Context, orgID uint) (bool, error) {
	// The cheap negative first: an org with no stored key (almost all of
	// them) costs one cached map read per request.
	if v, ok := s.hasKeys.Load(orgID); ok {
		e := v.(hasKeysEntry)
		if s.now().Before(e.expires) && !e.has {
			return true, nil
		}
	}
	// A failed feature lookup is not "BYOK off".
	if err := s.requireEnabled(ctx, orgID); err != nil {
		if !errors.Is(err, ErrFeatureDisabled) {
			return false, err
		}
		s.hasKeys.Store(orgID, hasKeysEntry{has: false, expires: s.now().Add(15 * time.Second)})
		s.noteStrict(orgID, false)
		return true, nil
	}
	n, err := s.repo.CountCredentials(ctx, orgID)
	if err != nil {
		return false, err
	}
	s.hasKeys.Store(orgID, hasKeysEntry{has: n > 0, expires: s.now().Add(15 * time.Second)})
	if n == 0 {
		s.noteStrict(orgID, false)
		return true, nil
	}
	return false, nil
}

// Route answers the request path: nil when the org key does not serve this
// request (feature off, no key, precedence, dialect), a route when it does.
// Errors are returned only for infrastructure failures, and the request path
// treats them as "no route" after logging — BYOK must never take a working
// platform route down with it. The exception is an organization whose keys
// must not fall back ("Your key only", fallback switched off, or a pinned
// key; see strictSet): serving it on Tokamak would be the charged fallback
// those settings forbid, so a failed lookup answers ErrNoServableKey instead.
func (s *Service) Route(ctx context.Context, req RouteRequest) (route *Route, err error) {
	defer func() {
		if err != nil && !errors.Is(err, ErrNoServableKey) && s.rememberedStrict(req.OrgID) {
			log.Warn().Err(err).Uint("org_id", req.OrgID).Str("model", req.Model).
				Msg("[byok] org route lookup failed for an organization that does not fall back; refusing rather than serving on Tokamak")
			route, err = nil, ErrNoServableKey
		}
	}()
	if req.OrgID == 0 || req.Model == "" || s.cipher == nil {
		return nil, nil
	}
	s.maybeRefreshStrict()
	absent, err := s.keysAbsent(ctx, req.OrgID)
	if err != nil {
		return nil, err
	}
	if absent {
		return nil, nil
	}
	st, err := s.settings(ctx, req.OrgID)
	if err != nil {
		return nil, err
	}
	// Only added here: a pin of another kind can make the org strict too, so a
	// permissive answer for this model is left to the database re-read.
	if st.ForbidsFallback() {
		s.noteStrict(req.OrgID, true)
	}
	if st.Precedence == PrecedencePlatformFirst && req.PlatformRoutable {
		return nil, nil
	}
	cands, err := s.repo.RouteCandidates(ctx, req.OrgID, req.Model)
	if err != nil {
		return nil, err
	}
	for _, cand := range cands {
		if cand.Credential.Pinned {
			s.noteStrict(req.OrgID, true)
		}
	}
	if req.PreferCredentialID != 0 {
		sort.SliceStable(cands, func(i, j int) bool {
			return cands[i].Credential.ID == req.PreferCredentialID && cands[j].Credential.ID != req.PreferCredentialID
		})
	}
	// held is the kind of a key that maps this model but cannot serve it now
	// (disabled, invalid, or unreadable here). If no other key serves, the
	// organization's settings decide whether Tokamak may.
	held := ""
	for _, cand := range cands {
		c := cand.Credential
		t, ok := TemplateFor(c.Kind)
		if !ok || !t.Speaks(req.Dialect) || !st.KindAllowed(c.Kind) {
			continue
		}
		ep, ok := s.cfg.Endpoints.EndpointFor(c.Kind)
		if !ok {
			continue
		}
		if c.Status != StatusActive {
			held = c.Kind
			continue
		}
		secret, err := s.decryptForRoute(ctx, &c)
		if err != nil {
			held = c.Kind
			continue
		}
		r := &Route{
			CredentialID:       c.ID,
			CredentialPublicID: c.PublicID,
			Alias:              c.Alias,
			Kind:               c.Kind,
			OrganizationID:     c.OrganizationID,
			Endpoint:           ep,
			UpstreamModel:      cand.Model.UpstreamModelID,
			ModelPublicID:      req.Model,
			Fallback:           st.AllowFallback && st.Precedence != PrecedenceOrgOnly && !c.Pinned,
			secret:             secret,
			fingerprint:        c.AccountFingerprint,
		}
		if err := s.priceRoute(ctx, r); err != nil {
			return nil, err
		}
		return r, nil
	}
	// "Your key only", a pin, or the platform's fallback switch mean the
	// organization's keys are the only way to serve a model they map — also
	// when every one of them is down. Serving it on Tokamak would be the
	// charged fallback those settings exist to prevent. A model only the
	// organization's keys serve has no Tokamak route at all: its answer is the
	// same 503, not a 404 that says the model does not exist.
	if held != "" && (!req.PlatformRoutable || !st.AllowFallback || st.Precedence == PrecedenceOrgOnly || s.PinnedForKind(ctx, req.OrgID, held)) {
		return nil, ErrNoServableKey
	}
	return nil, nil
}

// noteStrict records what a successful lookup learned about the organization.
func (s *Service) noteStrict(orgID uint, strict bool) {
	s.strict.mu.Lock()
	defer s.strict.mu.Unlock()
	if s.strict.orgs == nil {
		s.strict.orgs = map[uint]bool{}
	}
	if strict {
		s.strict.orgs[orgID] = true
	} else {
		delete(s.strict.orgs, orgID)
	}
	if s.strict.noted != nil {
		s.strict.noted[orgID] = strict
	}
}

// markStrict adds the organization to the strict set synchronously when a
// local write has made it strict. The re-read the write starts runs in the
// background, and until it lands a failed lookup would be served and charged
// on Tokamak, the fallback the write forbids; noteStrict also reaches a
// re-read already in flight, which may have read the database before the
// write. Lifting the org is left to the re-read: another pinned key or the
// other setting may still keep it strict. A successful re-read, or the org's
// next successful lookup, also drops an org the write did not make strict
// after all (BYOK off, no stored key).
func (s *Service) markStrict(orgID uint) {
	s.noteStrict(orgID, true)
}

func (s *Service) rememberedStrict(orgID uint) bool {
	s.strict.mu.RLock()
	defer s.strict.mu.RUnlock()
	return s.strict.orgs[orgID]
}

// decryptForRoute opens a key for the request path. A failure is usually this
// server's configuration (a missing or rotated encryption key), not the stored
// secret: the key is skipped here and the owner told, but it is never disabled
// in the shared database, or one misconfigured replica would switch off every
// key it touches. The failure is remembered for a minute per secret version,
// so a misconfigured server logs and writes once, not on every request.
func (s *Service) decryptForRoute(ctx context.Context, c *Credential) (string, error) {
	key := fmt.Sprintf("%s@%d", c.PublicID, c.UpdatedAt.UnixNano())
	if v, ok := s.undecryptable.Load(key); ok {
		if s.now().Before(v.(time.Time)) {
			return "", errUndecryptable
		}
		s.undecryptable.Delete(key)
	}
	secret, err := s.decrypt(c)
	if err != nil {
		s.undecryptable.Store(key, s.now().Add(time.Minute))
		log.Error().Err(err).Str("credential", c.PublicID).Str("key_id", c.KeyID).
			Msg("[byok] cannot decrypt an organization key on this server; check TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY")
		_ = s.repo.RecordError(ctx, c.ID, "decrypt_failed")
		return "", err
	}
	return secret, nil
}

var errUndecryptable = errors.New("orgcredential: this server cannot decrypt the key (cached)")

// priceRoute attaches the internal and list price to a route.
func (s *Service) priceRoute(ctx context.Context, r *Route) error {
	list, err := s.repo.ListPrices(ctx, []string{r.ModelPublicID})
	if err != nil {
		return err
	}
	if lp, ok := list[r.ModelPublicID]; ok {
		p := lp.Pricing
		r.ListPricing = &p
		r.InternalPricing = p
		r.PricingVersion = PricingVersion("list", p)
		r.TokenLimits = lp.TokenLimits
	}
	o, err := s.repo.CurrentPrice(ctx, r.OrganizationID, r.ModelPublicID)
	if err != nil {
		return err
	}
	if o != nil {
		r.InternalPricing = o.Lines
		r.PricingVersion = o.Version
	}
	return nil
}

// PinnedForKind reports whether any enabled key of the org for the model's
// kind is pinned — "always use this key" applies per provider, so a request a
// different, unpinned key was serving still may not fall back.
func (s *Service) PinnedForKind(ctx context.Context, orgID uint, kind string) bool {
	creds, err := s.repo.ListCredentials(ctx, orgID)
	if err != nil {
		// Fail closed: a pin exists to stop charged fallback, so an unreadable
		// pin must not allow it.
		log.Warn().Err(err).Uint("org_id", orgID).Msg("[byok] cannot read the pinned keys; not falling back")
		return true
	}
	// A pin holds whatever the pinned key's status: "always use this key"
	// does not lapse into charged fallback when that key goes down.
	for _, c := range creds {
		if c.Kind == kind && c.Pinned {
			return true
		}
	}
	return false
}

// IsRejection is the set of org-key answers the request path abandons rather
// than relays: the key or the account cannot serve, and nothing has been
// written to the client yet.
func IsRejection(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden ||
		status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

// Observe records what the upstream said about a route's key.
func (s *Service) Observe(ctx context.Context, r *Route, status int, errorBody string) {
	if r == nil || status == 0 {
		return
	}
	switch {
	case status >= 200 && status < 300:
		s.touch(ctx, r.CredentialID)
	case status == http.StatusUnauthorized:
		c := &Credential{ID: r.CredentialID, PublicID: r.CredentialPublicID, OrganizationID: r.OrganizationID}
		s.autoDisable(ctx, c, "401 "+upstreamErrorType(errorBody, "authentication_error"),
			fmt.Sprintf("%s answered 401 %s on %s", providerName(r.Kind), upstreamErrorType(errorBody, "authentication_error"), r.UpstreamModel))
	case status == http.StatusForbidden:
		// A 403 is about this model (a plan or allow-list), not the key. One
		// can also be about one request (a beta header or tool the account
		// lacks), so the mapping is denied only once the model keeps refusing.
		detail := "403 " + upstreamErrorType(errorBody, "permission_error")
		_ = s.repo.RecordError(ctx, r.CredentialID, detail)
		if !s.refusedRepeatedly(r.CredentialID, r.ModelPublicID) {
			return
		}
		if err := s.repo.SetModelAccess(ctx, r.CredentialID, r.ModelPublicID, AccessDenied, detail); err != nil {
			log.Warn().Err(err).Msg("[byok] could not record model access")
		}
		c := &Credential{ID: r.CredentialID, PublicID: r.CredentialPublicID, OrganizationID: r.OrganizationID}
		s.event(ctx, c, EventModelDenied, fmt.Sprintf("%s: %s, %d times in %s", r.ModelPublicID, detail, deniedAfter, deniedWindow), nil)
		s.invalidate(r.OrganizationID, r.CredentialPublicID)
	case status == http.StatusNotFound && modelMissing(errorBody):
		// The account no longer has the model (retired, or never there): only
		// that mapping stops, the key keeps serving its other models, and
		// Tokamak serves this one from now on.
		detail := "404 " + upstreamErrorType(errorBody, "not_found")
		_ = s.repo.RecordError(ctx, r.CredentialID, detail)
		if err := s.repo.SetModelAccess(ctx, r.CredentialID, r.ModelPublicID, AccessUnlisted, detail); err != nil {
			log.Warn().Err(err).Msg("[byok] could not record model access")
		}
		c := &Credential{ID: r.CredentialID, PublicID: r.CredentialPublicID, OrganizationID: r.OrganizationID}
		s.event(ctx, c, EventModelDenied, fmt.Sprintf("%s: the provider no longer has %s (%s)", r.ModelPublicID, r.UpstreamModel, detail), nil)
		s.invalidate(r.OrganizationID, r.CredentialPublicID)
	case status == http.StatusTooManyRequests, status >= 500:
		// Never disables: a rate limit or an upstream outage says nothing about
		// the key. The capacity layer parks the account bucket on a 429.
		_ = s.repo.RecordError(ctx, r.CredentialID, fmt.Sprintf("%d %s", status, upstreamErrorType(errorBody, "upstream_error")))
	}
}

// A model mapping is denied after deniedAfter 403s within deniedWindow on one
// server; fewer only fail (or fall back) the requests that got them.
const (
	deniedAfter  = 3
	deniedWindow = 10 * time.Minute
)

// refusedRepeatedly counts a 403 for the key's model and reports whether it is
// the one that reaches deniedAfter within deniedWindow.
func (s *Service) refusedRepeatedly(credentialID int64, modelPublicID string) bool {
	key := fmt.Sprintf("%d:%s", credentialID, modelPublicID)
	now := s.now()
	s.refusalsMu.Lock()
	defer s.refusalsMu.Unlock()
	if s.refusals == nil {
		s.refusals = map[string][]time.Time{}
	}
	recent := s.refusals[key][:0]
	for _, at := range s.refusals[key] {
		if now.Sub(at) < deniedWindow {
			recent = append(recent, at)
		}
	}
	recent = append(recent, now)
	if len(recent) >= deniedAfter {
		delete(s.refusals, key)
		return true
	}
	s.refusals[key] = recent
	return false
}

// providerName is the kind as a person writes it ("Anthropic", not "anthropic").
func providerName(kind string) string {
	if t, ok := TemplateFor(kind); ok && t.DisplayName != "" {
		return t.DisplayName
	}
	return kind
}

func (s *Service) touch(ctx context.Context, id int64) {
	now := s.now()
	if v, ok := s.touched.Load(id); ok && now.Sub(v.(time.Time)) < 30*time.Second {
		return
	}
	s.touched.Store(id, now)
	if err := s.repo.TouchUsed(ctx, id, now); err != nil {
		log.Warn().Err(err).Msg("[byok] could not record last use")
	}
}

func (s *Service) autoDisable(ctx context.Context, c *Credential, code, reason string) {
	changed, err := s.repo.MarkInvalid(ctx, c.ID, code, reason)
	if err != nil {
		log.Warn().Err(err).Msg("[byok] could not disable an org credential")
		return
	}
	s.invalidate(c.OrganizationID, c.PublicID)
	if changed {
		log.Warn().Str("credential", c.PublicID).Uint("org_id", c.OrganizationID).Str("code", code).
			Msg("[byok] org credential auto-disabled")
		s.event(ctx, c, EventAutoDisabled, reason, nil)
	}
}

// modelMissing says a 404 is the provider not having the model (OpenAI's
// model_not_found, Anthropic's not_found_error), not some other missing thing.
func modelMissing(body string) bool {
	return strings.Contains(body, `"model_not_found"`) || strings.Contains(body, `"not_found_error"`)
}

// upstreamErrorType reads `error.type` (Anthropic) or `error.code` (OpenAI)
// out of the head of an error body, without decoding more than it needs.
func upstreamErrorType(body, fallback string) string {
	for _, key := range []string{`"type":"`, `"code":"`} {
		rest := body
		for {
			i := strings.Index(rest, key)
			if i < 0 {
				break
			}
			rest = rest[i+len(key):]
			if j := strings.Index(rest, `"`); j > 0 && j < 64 && rest[:j] != "error" {
				return rest[:j]
			}
		}
	}
	return fallback
}

// RouteForResponse is the org key a stored Responses object lives behind, for
// retrieve, delete, cancel and input_items. The object exists only in that
// upstream account, so there is no fallback: a key that cannot serve now
// (disabled, invalid, unreadable, or BYOK switched off) answers
// ErrNoServableKey, a failed lookup is returned as an error, and a deleted key
// reads as not found (nil).
func (s *Service) RouteForResponse(ctx context.Context, orgID uint, credentialID int64) (*Route, error) {
	if orgID == 0 || credentialID == 0 || s.cipher == nil {
		return nil, nil
	}
	// The object lives in the organization's account whatever the feature
	// says: with BYOK off its key cannot be used (503), and a failed feature
	// read is an error, never a missing response (404).
	if err := s.requireEnabled(ctx, orgID); err != nil {
		if errors.Is(err, ErrFeatureDisabled) {
			return nil, ErrNoServableKey
		}
		return nil, err
	}
	creds, err := s.repo.ListCredentials(ctx, orgID)
	if err != nil {
		return nil, err
	}
	for i := range creds {
		c := creds[i]
		if c.ID != credentialID {
			continue
		}
		st, err := s.settings(ctx, orgID)
		if err != nil {
			return nil, err
		}
		ep, ok := s.cfg.Endpoints.EndpointFor(c.Kind)
		if !ok || !st.KindAllowed(c.Kind) || c.Status != StatusActive {
			return nil, ErrNoServableKey
		}
		secret, err := s.decryptForRoute(ctx, &c)
		if err != nil {
			return nil, ErrNoServableKey
		}
		return &Route{CredentialID: c.ID, CredentialPublicID: c.PublicID, Alias: c.Alias, Kind: c.Kind,
			OrganizationID: c.OrganizationID, Endpoint: ep, secret: secret, fingerprint: c.AccountFingerprint}, nil
	}
	return nil, nil
}
