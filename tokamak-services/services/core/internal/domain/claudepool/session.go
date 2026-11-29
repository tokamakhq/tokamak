package claudepool

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/core/internal/domain/credentialsource"
	"tokamak/core/internal/domain/sessionrouting"
)

// BeginRequest is what the request path knows before it contacts a provider.
type BeginRequest struct {
	// OrgID is the request's AUTHORITATIVE organization (from the gin context,
	// never a header). Nil means the pool cannot apply.
	OrgID        *uint
	UserID       uint
	ProviderKind string
	// ProviderEndpoints are EVERY URL the provider row could send the request to:
	// the endpoints list AND base_url (the client falls back to base_url when the
	// endpoint list is unhealthy). A pooled secret is released only when all of
	// them are HTTPS hosts on the configured allowlist — "kind == anthropic" is a
	// label an admin can put on any URL.
	ProviderEndpoints []string
	Shape             RequestShape
	// AffinityKey is the request's credential-affinity key,
	// sessionrouting.Keyer.Affinity: HMAC over the org, user, model and the
	// request's routing session key. Zero (a caller with no request session,
	// such as the Insights summarizer) keeps the per-(user, model) key.
	AffinityKey sessionrouting.Key
}

// Session is one request's walk through the credential order. A nil *Session
// is valid everywhere and means "provider key, no pool involvement", so the
// handler never branches on whether the pool is on.
//
// The sequence is a list of steps; a nil step is the provider key. pool_first
// is [pool…, provider]; provider_first is [provider, pool…]. Next advances on
// a credential rejection only — an outcome that produced no generation — so a
// retry can never bill one generation twice, and at most MaxRetries times per
// request so one request cannot walk an entire large pool.
type Session struct {
	svc    *Service
	orgID  uint
	userID uint
	model  string
	// affinityKey is where a success records the credential (AffinityStore).
	affinityKey string
	steps       []*Credential // nil entry = provider key
	idx         int
	current     *credentialsource.Credential
	poolStep    *Credential
	retries     int
	// blockedFingerprints are accounts a real 429 has just quarantined; sibling
	// credentials of that account in the (stale) candidate snapshot are skipped.
	blockedFingerprints map[string]struct{}
	// prev is the state before the last Next, so a retry whose client could not
	// even be built can be undone and attribution stays with the credential
	// that was actually contacted.
	prev *sessionCursor
	// servedSource is what the response the client received was produced with.
	servedSource credentialsource.Source
	servedID     *int64
	observed     bool
}

type sessionCursor struct {
	idx      int
	current  *credentialsource.Credential
	poolStep *Credential
	retries  int
	observed bool
}

// Begin decides whether the pool applies to this request and, if so, builds the
// credential order. It never errors: any failure resolves to the provider key
// and is logged, because a pool outage must not become an inference outage.
func (s *Service) Begin(ctx context.Context, req BeginRequest) *Session {
	if s == nil || !s.PlatformEnabled() || req.OrgID == nil || *req.OrgID == 0 {
		return nil
	}
	if !strings.EqualFold(req.ProviderKind, "anthropic") {
		return nil
	}
	if !s.endpointsAllowed(req.ProviderEndpoints) {
		log.Warn().Uint("org_id", *req.OrgID).Strs("endpoints", req.ProviderEndpoints).
			Msg("[claudepool] provider endpoint is not on the pool allowlist; using provider key")
		return nil
	}
	st, err := s.repo.GetOrgSettings(ctx, *req.OrgID)
	if err != nil {
		log.Warn().Err(err).Uint("org_id", *req.OrgID).Msg("[claudepool] settings read failed; using provider key")
		return nil
	}
	if st == nil || !st.Enabled {
		return nil
	}

	if !req.Shape.HasIdentityBlock() && !IsHaikuModel(req.Shape.haikuModel()) {
		// This request would be shape-rejected on a pooled subscription token, and
		// Tokamak does not rewrite bodies to fit one. Hand it to the provider key
		// without burning a pooled call.
		return nil
	}

	rows, err := s.repo.ListSelectable(ctx, *req.OrgID, req.UserID)
	if err != nil {
		log.Warn().Err(err).Uint("org_id", *req.OrgID).Msg("[claudepool] credential list failed; using provider key")
		return nil
	}
	now := s.now()
	candidates := make([]*Credential, 0, len(rows))
	for i := range rows {
		c := &rows[i]
		if c.Selectable(now, s.cfg.UtilizationCeiling) {
			candidates = append(candidates, c)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	// Affinity: keep a session on the credential it last used so the
	// account's prompt cache keeps hitting. Owner-hinted rows already lead
	// the repository's order and win ties. Only the Selectable candidates
	// above can be reordered: affinity never admits a credential (affinity.go).
	key := legacyAffinityKey(req.UserID, req.Shape.Model)
	if !req.AffinityKey.IsZero() {
		key = req.AffinityKey.Hex()
	}
	if id, ok := s.affinity.Get(ctx, key); ok {
		candidates = reorderByAffinity(candidates, id)
	}

	var steps []*Credential
	if st.CredentialOrder == OrderProviderFirst {
		steps = append(steps, nil)
		steps = append(steps, candidates...)
	} else {
		steps = append(steps, candidates...)
		steps = append(steps, nil)
	}
	sess := &Session{
		svc:                 s,
		orgID:               *req.OrgID,
		userID:              req.UserID,
		model:               req.Shape.Model,
		affinityKey:         key,
		steps:               steps,
		idx:                 -1,
		blockedFingerprints: map[string]struct{}{},
	}
	sess.advance(ctx)
	return sess
}

// endpointsAllowed is the release gate for a pooled secret: every endpoint the
// provider row could route to must be HTTPS and on the allowlist. An empty
// endpoint list is refused — the token would go somewhere unknown.
func (s *Service) endpointsAllowed(endpoints []string) bool {
	if len(endpoints) == 0 {
		return false
	}
	for _, raw := range endpoints {
		if !HostAllowed(raw, s.cfg.AllowedHosts) {
			return false
		}
	}
	return true
}

// HostAllowed reports whether rawURL is an HTTPS URL whose host is on the
// allowlist. Shared with the token validator, whose target is a URL too.
func HostAllowed(rawURL string, allowed []string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, a := range allowed {
		if host == strings.ToLower(strings.TrimSpace(a)) {
			return true
		}
	}
	return false
}

// advance moves to the next usable step, decrypting pool credentials lazily.
// It skips: siblings of an account a real 429 just quarantined, and rows that
// fail to decrypt — those are marked invalid, because a row
// under a key this process CAN open that still does not open is corrupt, and
// leaving it active would reselect it on every request. Returns false when
// the order is exhausted.
func (s *Session) advance(ctx context.Context) bool {
	for {
		s.idx++
		if s.idx >= len(s.steps) {
			s.current = nil
			s.poolStep = nil
			return false
		}
		step := s.steps[s.idx]
		if step == nil {
			s.current = nil // provider key
			s.poolStep = nil
			return true
		}
		if step.AccountFingerprint != "" {
			if _, blocked := s.blockedFingerprints[step.AccountFingerprint]; blocked {
				continue
			}
		}
		scheme := schemeFor(step.TokenType)
		if !s.svc.canOpen(step.KeyID) {
			// A key id this process has no key for is a ROTATION artefact, not a
			// broken row: during a rolling deploy an older pod meets rows the newer
			// pods' rekey job already rewrote. Skip it; never invalidate it.
			log.Warn().Int64("credential_id", step.ID).Str("key_id", step.KeyID).
				Msg("[claudepool] skipping credential under a key id this process cannot open")
			continue
		}
		plain, err := s.svc.cipher.Decrypt(step.KeyID, step.Ciphertext, AAD(s.orgID))
		if err != nil {
			// Under a key we DO hold, a failure is corruption (or a row moved between
			// organizations): retire it so it is not reselected on every request.
			log.Warn().Err(err).Int64("credential_id", step.ID).Str("key_id", step.KeyID).
				Msg("[claudepool] cannot decrypt credential; marking invalid and skipping")
			if merr := s.svc.repo.MarkInvalid(ctx, step.ID); merr != nil {
				log.Debug().Err(merr).Int64("credential_id", step.ID).Msg("[claudepool] mark invalid failed")
			}
			continue
		}
		id := step.ID
		s.poolStep = step
		s.current = &credentialsource.Credential{
			Secret:             plain,
			Scheme:             scheme,
			Source:             credentialsource.SourcePool,
			PoolCredentialID:   &id,
			AccountFingerprint: step.AccountFingerprint,
		}
		return true
	}
}

func schemeFor(tokenType string) credentialsource.Scheme {
	if tokenType == TokenTypeAPIKey {
		return credentialsource.SchemeAPIKey
	}
	return credentialsource.SchemeBearer
}

// Credential is the secret to put on the NEXT upstream call. nil means the
// provider's own key. Safe on a nil session.
func (s *Session) Credential() *credentialsource.Credential {
	if s == nil {
		return nil
	}
	return s.current
}

// Observe records what the upstream said about the credential in use and
// updates the affinity. It is called on every outcome, success or failure.
func (s *Session) Observe(ctx context.Context, obs Observation) {
	if s == nil {
		return
	}
	s.observed = true
	s.servedSource = credentialsource.SourceOf(s.current)
	if s.current != nil {
		s.servedID = s.current.PoolCredentialID
	} else {
		s.servedID = nil
	}
	if s.poolStep == nil {
		return
	}
	id := s.poolStep.ID
	now := s.svc.now()
	switch {
	case obs.Status >= 200 && obs.Status < 300:
		if err := s.svc.repo.RecordUse(ctx, id, obs, now); err != nil {
			log.Debug().Err(err).Int64("credential_id", id).Msg("[claudepool] record use failed")
		}
		s.svc.affinity.Set(ctx, s.affinityKey, id, s.svc.cfg.AffinityTTL)
	case obs.Status == 401 || obs.Status == 403:
		log.Warn().Int64("credential_id", id).Int("status", obs.Status).
			Msg("[claudepool] upstream rejected the credential; marking invalid")
		if err := s.svc.repo.MarkInvalid(ctx, id); err != nil {
			log.Debug().Err(err).Int64("credential_id", id).Msg("[claudepool] mark invalid failed")
		}
	case obs.Status == 429 && obs.IsShapeRejection():
		// The account is fine; the request lacked the identity block. Detection
		// should have caught this — count it loudly, touch nothing.
		log.Warn().Int64("credential_id", id).Uint("org_id", s.orgID).Str("model", s.model).
			Msg("[claudepool] shape rejection on a pooled call (identity block missing) — policy detection missed a case")
	case obs.Status == 429:
		backoff := s.svc.cfg.DefaultRateLimitBackoff
		if obs.HasRetryAfter && obs.RetryAfter > 0 {
			backoff = obs.RetryAfter
		}
		if err := s.svc.repo.MarkRateLimited(ctx, id, now.Add(backoff)); err != nil {
			log.Debug().Err(err).Int64("credential_id", id).Msg("[claudepool] mark rate-limited failed")
		}
		// The repository quarantines every sibling of the account; mirror that in
		// this session's snapshot so Next does not immediately retry one.
		if s.poolStep.AccountFingerprint != "" {
			s.blockedFingerprints[s.poolStep.AccountFingerprint] = struct{}{}
		}
	}
}

// Next is called after a credential rejection. It reports whether another
// credential (possibly the provider key, returned as nil) is available for a
// retry. It returns false when the rejection was not a credential fault, the
// per-request retry cap is reached, or the order is exhausted; the handler then
// surfaces the error as it always did. A Next that the caller could not act on
// (the replacement client failed to build) is reverted with Undo.
func (s *Session) Next(ctx context.Context, obs Observation) (*credentialsource.Credential, bool) {
	if s == nil || !obs.IsCredentialRejection() {
		return nil, false
	}
	if s.retries >= s.svc.cfg.MaxRetries {
		log.Info().Uint("org_id", s.orgID).Int("retries", s.retries).
			Msg("[claudepool] retry cap reached; surfacing the upstream answer")
		return nil, false
	}
	saved := &sessionCursor{idx: s.idx, current: s.current, poolStep: s.poolStep, retries: s.retries, observed: s.observed}
	if !s.advance(ctx) {
		s.idx, s.current, s.poolStep = saved.idx, saved.current, saved.poolStep
		return nil, false
	}
	s.prev = saved
	s.retries++
	s.observed = false
	return s.current, true
}

// Undo reverts the last Next: the caller could not contact the next credential
// (its client failed to build), so the error the client sees, the header and
// the usage attribution must all name the credential that WAS contacted.
func (s *Session) Undo() {
	if s == nil || s.prev == nil {
		return
	}
	s.idx, s.current, s.poolStep = s.prev.idx, s.prev.current, s.prev.poolStep
	s.retries, s.observed = s.prev.retries, s.prev.observed
	s.prev = nil
}

// Served reports the source and pool credential id of the response the client
// received. Safe on a nil session: provider key, no id.
func (s *Session) Served() (credentialsource.Source, *int64) {
	if s == nil {
		return credentialsource.SourceProviderKey, nil
	}
	if !s.observed {
		return credentialsource.SourceOf(s.current), poolID(s.current)
	}
	return s.servedSource, s.servedID
}

func poolID(c *credentialsource.Credential) *int64 {
	if c == nil {
		return nil
	}
	return c.PoolCredentialID
}

// ObservationFromResponse builds an Observation from an upstream status, its
// headers (may be nil) and its body text.
func ObservationFromResponse(status int, header map[string][]string, body string) Observation {
	obs := Observation{Status: status, Body: body}
	get := func(k string) string {
		if header == nil {
			return ""
		}
		for hk, v := range header {
			if strings.EqualFold(hk, k) && len(v) > 0 {
				return strings.TrimSpace(v[0])
			}
		}
		return ""
	}
	if ra := get("Retry-After"); ra != "" {
		obs.HasRetryAfter = true
		if secs, err := strconv.ParseInt(ra, 10, 64); err == nil {
			obs.RetryAfter = time.Duration(secs) * time.Second
		} else if t, err := time.Parse(time.RFC1123, ra); err == nil {
			obs.RetryAfter = time.Until(t)
		}
	}
	if v := get("anthropic-ratelimit-unified-5h-utilization"); v != "" {
		if f, ok := parseFloat(v); ok {
			obs.Util5h = &f
		}
	}
	if v := get("anthropic-ratelimit-unified-7d-utilization"); v != "" {
		if f, ok := parseFloat(v); ok {
			obs.Util7d = &f
		}
	}
	if v := get("anthropic-ratelimit-unified-reset"); v != "" {
		if secs, ok := parseInt(v); ok {
			t := time.Unix(secs, 0).UTC()
			obs.UtilResetAt = &t
		}
	}
	return obs
}

func parseFloat(s string) (float64, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return f, err == nil
}

func parseInt(s string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n, err == nil
}
