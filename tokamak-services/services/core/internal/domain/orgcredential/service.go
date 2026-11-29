package orgcredential

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/core/internal/domain/organization"
)

// ProbeResult is what one side-effect-free call against a provider showed.
type ProbeResult struct {
	OK           bool
	Status       int
	LatencyMS    int64
	Reason       string
	AccountLabel string
	Listed       []string
}

// Prober talks to a provider with a key without generating anything
// (infra/orgcredential). ListModels is GET {base}/models; CheckModel is a probe
// that proves the key may use one model (Anthropic count_tokens, OpenAI
// GET /models/{id}) and returns the access verdict.
type Prober interface {
	ListModels(ctx context.Context, ep Endpoint, secret string) ProbeResult
	CheckModel(ctx context.Context, ep Endpoint, secret, upstream string) (access, detail string)
}

// Config is the service's deployment configuration.
type Config struct {
	Endpoints EndpointConfig
	// DefaultFeeBPS is the platform fee on key-served list value for an org
	// that has no explicit fee (TOKAMAK_BYOK_FEE_BPS). Recorded, never charged
	// while it is zero.
	DefaultFeeBPS int
}

// Service is the BYOK domain service.
type Service struct {
	repo     Repository
	cipher   Cipher
	prober   Prober
	features FeatureChecker
	cfg      Config

	secrets       sync.Map // cacheKey → cachedSecret
	hasKeys       sync.Map // orgID → hasKeysEntry
	strict        strictSet
	background    func(func()) // runs upkeep off the request; tests run it inline
	touched       sync.Map     // credentialID → time.Time (last TouchUsed write)
	undecryptable sync.Map     // "publicID@updatedAt" → time.Time until which decrypt is not retried

	refusalsMu sync.Mutex
	refusals   map[string][]time.Time // "credID:model" → recent 403s (refusedRepeatedly)
	now        func() time.Time
}

type cachedSecret struct {
	secret  string
	expires time.Time
}

type hasKeysEntry struct {
	has     bool
	expires time.Time
}

// NewService wires the service. A nil cipher leaves reads and routing working
// for nothing (there can be no stored key without one) and refuses writes with
// ErrEncryptionUnconfigured.
func NewService(repo Repository, cipher Cipher, prober Prober, features FeatureChecker, cfg Config) *Service {
	return &Service{repo: repo, cipher: cipher, prober: prober, features: features, cfg: cfg, now: time.Now,
		background: func(f func()) { go f() }}
}

// aad binds a ciphertext to its organization and row, so a row copied to
// another org, or a ciphertext pasted onto another row, does not decrypt.
func aad(orgID uint, publicID string) string {
	return fmt.Sprintf("org_credential:org:%d:cred:%s", orgID, publicID)
}

func newPublicID() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return "opc_" + hex.EncodeToString(b)
}

// SecretHint is the only form of a secret the API returns: the provider's
// prefix ("sk-ant", "sk-proj") and the last four characters.
func SecretHint(secret string) string {
	s := strings.TrimSpace(secret)
	if len(s) <= 8 {
		return "…"
	}
	prefix := s[:4]
	if first := strings.Index(s, "-"); first > 0 && first <= 5 {
		prefix = s[:first]
		if second := strings.Index(s[first+1:], "-"); second > 0 && first+1+second <= 10 {
			prefix = s[:first+1+second]
		}
	}
	return prefix + "-…" + s[len(s)-4:]
}

func fingerprint(kind, secret string) string {
	sum := sha256.Sum256([]byte(kind + ":" + secret))
	return hex.EncodeToString(sum[:16])
}

// requireEnabled refuses every customer operation while the feature is off.
func (s *Service) requireEnabled(ctx context.Context, orgID uint) error {
	if orgID == 0 {
		return ErrFeatureDisabled
	}
	on, err := s.features.FeatureEnabled(ctx, orgID, organization.FeatureBYOK)
	if err != nil {
		return err
	}
	if !on {
		return ErrFeatureDisabled
	}
	return nil
}

// Enabled reports whether the organization has BYOK on.
func (s *Service) Enabled(ctx context.Context, orgID uint) bool {
	return s.requireEnabled(ctx, orgID) == nil
}

func (s *Service) settings(ctx context.Context, orgID uint) (Settings, error) {
	st, err := s.repo.GetSettings(ctx, orgID)
	if err != nil {
		return Settings{}, err
	}
	return st, nil
}

// invalidate drops the org's routing caches after a local write, so this
// replica sees an added or removed key immediately.
func (s *Service) invalidate(orgID uint, publicID string) {
	s.hasKeys.Delete(orgID)
	// A local write may make the org strict or lift it: re-read the set now
	// rather than wait for the next periodic refresh.
	s.refreshStrictAsync()
	if publicID != "" {
		s.secrets.Range(func(k, _ any) bool {
			if strings.HasPrefix(k.(string), publicID+"@") {
				s.secrets.Delete(k)
			}
			return true
		})
	}
}

func (s *Service) event(ctx context.Context, c *Credential, kind, detail string, actor *uint) {
	if err := s.repo.AppendEvent(ctx, Event{CredentialID: c.ID, OrganizationID: c.OrganizationID, Kind: kind, Detail: detail, ActorUserID: actor, CreatedAt: s.now()}); err != nil {
		log.Warn().Err(err).Str("credential", c.PublicID).Str("kind", kind).Msg("[byok] could not record credential event")
	}
}

// ── Keys ────────────────────────────────────────────────────────────────────

// Discovery is the Test + template result for a pasted key.
type Discovery struct {
	Probe           ProbeResult
	TemplateVersion string
	Models          []ProposedModel
	ClientDefaults  ClientDefaults
}

// ProposedModel is one template entry and what the key can do with it.
type ProposedModel struct {
	ModelPublicID   string
	UpstreamModelID string
	Access          string
	AccessDetail    string
	Recommended     bool
	ClaudeTier      string
	ListPrice       *Price
}

// Discover probes a pasted key and proposes the template mapping for it.
// Nothing is stored and nothing is metered.
func (s *Service) Discover(ctx context.Context, orgID uint, kind, apiKey string) (Discovery, error) {
	if err := s.requireEnabled(ctx, orgID); err != nil {
		return Discovery{}, err
	}
	st, err := s.settings(ctx, orgID)
	if err != nil {
		return Discovery{}, err
	}
	t, ok := TemplateFor(kind)
	if !ok {
		return Discovery{}, invalid("unknown provider kind " + kind)
	}
	if !st.KindAllowed(kind) {
		return Discovery{}, ErrKindNotAllowed
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return Discovery{}, invalid("api_key is required")
	}
	return s.discover(ctx, t, apiKey)
}

func (s *Service) discover(ctx context.Context, t Template, secret string) (Discovery, error) {
	ep, _ := s.cfg.Endpoints.EndpointFor(t.Kind)
	probe := s.prober.ListModels(ctx, ep, secret)
	out := Discovery{Probe: probe, TemplateVersion: t.Version}
	ids := make([]string, 0, len(t.Models))
	for _, m := range t.Models {
		ids = append(ids, m.CatalogID)
	}
	exists, err := s.repo.CatalogIDs(ctx, ids)
	if err != nil {
		return Discovery{}, err
	}
	prices, err := s.repo.ListPrices(ctx, ids)
	if err != nil {
		return Discovery{}, err
	}
	listed := map[string]bool{}
	for _, id := range probe.Listed {
		listed[strings.TrimPrefix(id, "models/")] = true
	}
	served := map[string]bool{}
	for _, m := range t.Models {
		if !exists[m.CatalogID] {
			continue
		}
		pm := ProposedModel{ModelPublicID: m.CatalogID, UpstreamModelID: m.Upstream, ClaudeTier: m.ClaudeTier, Access: AccessUnknown}
		if lp, ok := prices[m.CatalogID]; ok {
			pm.ListPrice = PriceOf(&lp.Pricing)
		}
		switch {
		case !probe.OK:
			pm.Access, pm.AccessDetail = AccessUnknown, "the key could not be tested"
		case !listed[m.Upstream]:
			pm.Access, pm.AccessDetail = AccessUnlisted, "not in this key's model listing"
		default:
			pm.Access, pm.AccessDetail = s.prober.CheckModel(ctx, ep, secret, m.Upstream)
		}
		pm.Recommended = m.Recommended && pm.Access == AccessVerified
		if pm.Recommended {
			served[m.CatalogID] = true
		}
		out.Models = append(out.Models, pm)
	}
	out.ClientDefaults = ClientDefaultsFor(t, served)
	return out, nil
}

// ModelInput is one mapping the caller chose.
type ModelInput struct {
	ModelPublicID   string
	UpstreamModelID string
	Enabled         bool
}

// CreateInput is a new key.
type CreateInput struct {
	Kind      string
	Alias     string
	APIKey    string
	Pinned    bool
	SortOrder *int
	// Models, when nil, is the template's recommended set among the models the
	// key was verified to reach.
	Models []ModelInput
}

// Create stores a new key after proving it works.
func (s *Service) Create(ctx context.Context, orgID uint, actor *uint, in CreateInput) (*Detail, error) {
	if err := s.requireEnabled(ctx, orgID); err != nil {
		return nil, err
	}
	if s.cipher == nil {
		return nil, ErrEncryptionUnconfigured
	}
	st, err := s.settings(ctx, orgID)
	if err != nil {
		return nil, err
	}
	t, ok := TemplateFor(in.Kind)
	if !ok {
		return nil, invalid("unknown provider kind " + in.Kind)
	}
	if !st.KindAllowed(in.Kind) {
		return nil, ErrKindNotAllowed
	}
	secret := strings.TrimSpace(in.APIKey)
	alias := strings.TrimSpace(in.Alias)
	if secret == "" {
		return nil, invalid("api_key is required")
	}
	if alias == "" || len(alias) > 80 {
		return nil, invalid("alias is required and must be at most 80 characters")
	}
	disc, err := s.discover(ctx, t, secret)
	if err != nil {
		return nil, err
	}
	if !disc.Probe.OK {
		return nil, fmt.Errorf("%w: %s", ErrKeyRejected, disc.Probe.Reason)
	}
	models, err := s.modelsFor(ctx, t, orgID, in.Models, disc)
	if err != nil {
		return nil, err
	}
	c := &Credential{
		PublicID:           newPublicID(),
		OrganizationID:     orgID,
		Kind:               in.Kind,
		Alias:              alias,
		SecretHint:         SecretHint(secret),
		AccountFingerprint: fingerprint(in.Kind, secret),
		Status:             StatusActive,
		Pinned:             in.Pinned,
		SortOrder:          1,
		TemplateVersion:    &t.Version,
		CreatedBy:          actor,
		UpdatedBy:          actor,
	}
	if disc.Probe.AccountLabel != "" {
		label := disc.Probe.AccountLabel
		c.AccountLabel = &label
	}
	if in.SortOrder != nil {
		if *in.SortOrder < 0 || *in.SortOrder > 1000 {
			return nil, invalid("sort_order must be between 0 and 1000")
		}
		c.SortOrder = *in.SortOrder
	}
	c.Ciphertext, c.KeyID, err = s.cipher.Encrypt(secret, aad(orgID, c.PublicID))
	if err != nil {
		return nil, err
	}
	if err := s.repo.CreateCredential(ctx, c, models); err != nil {
		return nil, err
	}
	if c.Pinned {
		s.markStrict(orgID)
	}
	s.invalidate(orgID, c.PublicID)
	s.event(ctx, c, EventCreated, fmt.Sprintf("Added with template %s · %d models", t.Version, countEnabled(models)), actor)
	return s.Detail(ctx, orgID, c.PublicID)
}

func countEnabled(ms []Model) int {
	n := 0
	for _, m := range ms {
		if m.Enabled {
			n++
		}
	}
	return n
}

// modelsFor validates the caller's chosen mapping against the catalog and the
// discovery verdicts, or derives the recommended set.
func (s *Service) modelsFor(ctx context.Context, t Template, orgID uint, chosen []ModelInput, disc Discovery) ([]Model, error) {
	verdict := map[string]ProposedModel{}
	for _, m := range disc.Models {
		verdict[m.ModelPublicID] = m
	}
	now := s.now()
	var out []Model
	if chosen == nil {
		for _, m := range disc.Models {
			if m.Access == AccessDenied {
				continue
			}
			out = append(out, Model{OrganizationID: orgID, ModelPublicID: m.ModelPublicID, UpstreamModelID: m.UpstreamModelID,
				Enabled: m.Recommended, Access: m.Access, AccessDetail: strPtr(m.AccessDetail), VerifiedAt: verifiedAt(m.Access, now)})
		}
		return out, nil
	}
	ids := make([]string, 0, len(chosen))
	for _, m := range chosen {
		ids = append(ids, strings.TrimSpace(m.ModelPublicID))
	}
	exists, err := s.repo.CatalogIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, m := range chosen {
		id := strings.TrimSpace(m.ModelPublicID)
		up := strings.TrimSpace(m.UpstreamModelID)
		if id == "" || seen[id] {
			return nil, invalid("each model_public_id must be set once")
		}
		seen[id] = true
		if !strings.HasPrefix(id, t.Kind+"/") {
			return nil, invalid(id + " is not a " + t.DisplayName + " model")
		}
		if !exists[id] {
			return nil, invalid(id + " is not in the Tokamak catalog")
		}
		if up == "" || len(up) > 255 {
			return nil, invalid("upstream_model_id is required for " + id)
		}
		if strings.IndexFunc(up, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 {
			return nil, invalid("upstream_model_id for " + id + " must not contain spaces or control characters")
		}
		v, known := verdict[id]
		access, detail := AccessUnknown, ""
		if known && v.UpstreamModelID == up {
			access, detail = v.Access, v.AccessDetail
		}
		out = append(out, Model{OrganizationID: orgID, ModelPublicID: id, UpstreamModelID: up, Enabled: m.Enabled,
			Access: access, AccessDetail: strPtr(detail), VerifiedAt: verifiedAt(access, now)})
	}
	return out, nil
}

func verifiedAt(access string, now time.Time) *time.Time {
	if access != AccessVerified {
		return nil
	}
	return &now
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Detail is a credential with its mappings and feed.
type Detail struct {
	Credential Credential
	Models     []DetailModel
	Events     []EventView
	Requests7d int64
	CreatedBy  string
	// NewTemplateModels are the kind's template models the catalog has and this
	// key does not map yet (a newer template, or models left out at setup).
	// They are offered, never applied without the owner.
	NewTemplateModels []TemplateModel
	// RotatedAt is the key's last rotation; nil when it never was.
	RotatedAt *time.Time
}

// DetailModel is a mapping with its traffic and list price.
type DetailModel struct {
	Model
	Requests7d int64
	ListPrice  *Price
}

// EventView is an event with its actor's email.
type EventView struct {
	Event
	ActorEmail string
}

func (s *Service) load(ctx context.Context, orgID uint, publicID string) (*Credential, error) {
	c, err := s.repo.GetCredential(ctx, orgID, publicID)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, ErrNotFound
	}
	return c, nil
}

// Detail reads one credential.
func (s *Service) Detail(ctx context.Context, orgID uint, publicID string) (*Detail, error) {
	if err := s.requireEnabled(ctx, orgID); err != nil {
		return nil, err
	}
	c, err := s.load(ctx, orgID, publicID)
	if err != nil {
		return nil, err
	}
	since := s.now().Add(-7 * 24 * time.Hour)
	models, err := s.repo.ListModels(ctx, []int64{c.ID})
	if err != nil {
		return nil, err
	}
	perModel, err := s.repo.ModelRequests(ctx, c.OrganizationID, c.ID, since)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(models))
	for _, m := range models {
		ids = append(ids, m.ModelPublicID)
	}
	prices, err := s.repo.ListPrices(ctx, ids)
	if err != nil {
		return nil, err
	}
	events, err := s.repo.ListEvents(ctx, c.ID, 50)
	if err != nil {
		return nil, err
	}
	actorIDs := []uint{}
	if c.CreatedBy != nil {
		actorIDs = append(actorIDs, *c.CreatedBy)
	}
	for _, e := range events {
		if e.ActorUserID != nil {
			actorIDs = append(actorIDs, *e.ActorUserID)
		}
	}
	emails, err := s.repo.UserEmails(ctx, actorIDs)
	if err != nil {
		return nil, err
	}
	d := &Detail{Credential: *c}
	for _, m := range models {
		dm := DetailModel{Model: m, Requests7d: perModel[m.ModelPublicID]}
		if lp, ok := prices[m.ModelPublicID]; ok {
			dm.ListPrice = PriceOf(&lp.Pricing)
		}
		d.Requests7d += dm.Requests7d
		d.Models = append(d.Models, dm)
	}
	for _, e := range events {
		ev := EventView{Event: e}
		if e.ActorUserID != nil {
			ev.ActorEmail = emails[*e.ActorUserID]
		}
		d.Events = append(d.Events, ev)
	}
	if c.CreatedBy != nil {
		d.CreatedBy = emails[*c.CreatedBy]
	}
	for _, e := range events { // newest first
		if e.Kind == EventRotated {
			at := e.CreatedAt
			d.RotatedAt = &at
			break
		}
	}
	if t, ok := TemplateFor(c.Kind); ok {
		mapped := map[string]bool{}
		for _, m := range models {
			mapped[m.ModelPublicID] = true
		}
		var offer []string
		for _, e := range t.Models {
			if !mapped[e.CatalogID] {
				offer = append(offer, e.CatalogID)
			}
		}
		if len(offer) > 0 {
			exists, err := s.repo.CatalogIDs(ctx, offer)
			if err != nil {
				return nil, err
			}
			for _, e := range t.Models {
				if !mapped[e.CatalogID] && exists[e.CatalogID] {
					d.NewTemplateModels = append(d.NewTemplateModels, e)
				}
			}
		}
	}
	return d, nil
}

// ListResult is the Keys tab.
type ListResult struct {
	Settings    Settings
	Credentials []ListItem
	KPIs        KPIs
}

// ListItem is a credential with its roll-ups.
type ListItem struct {
	Credential    Credential
	ModelsEnabled int
	ModelsTotal   int
	Requests7d    int64
	CreatedBy     string
}

// KPIs are the Keys tab's tiles.
type KPIs struct {
	WindowDays         int
	RequestsTotal      int64
	RequestsViaKeys    int64
	InternalCostUSD    string
	ListValueUSD       string
	ChargedUSD         string
	FallbackRequests   int64
	FallbackChargedUSD string
}

// List reads every key of the organization.
func (s *Service) List(ctx context.Context, orgID uint) (ListResult, error) {
	if err := s.requireEnabled(ctx, orgID); err != nil {
		return ListResult{}, err
	}
	st, err := s.settings(ctx, orgID)
	if err != nil {
		return ListResult{}, err
	}
	creds, err := s.repo.ListCredentials(ctx, orgID)
	if err != nil {
		return ListResult{}, err
	}
	ids := make([]int64, 0, len(creds))
	userIDs := []uint{}
	for _, c := range creds {
		ids = append(ids, c.ID)
		if c.CreatedBy != nil {
			userIDs = append(userIDs, *c.CreatedBy)
		}
	}
	models, err := s.repo.ListModels(ctx, ids)
	if err != nil {
		return ListResult{}, err
	}
	since := s.now().Add(-7 * 24 * time.Hour)
	reqs, err := s.repo.CredentialRequests(ctx, orgID, since)
	if err != nil {
		return ListResult{}, err
	}
	emails, err := s.repo.UserEmails(ctx, userIDs)
	if err != nil {
		return ListResult{}, err
	}
	out := ListResult{Settings: st}
	for _, c := range creds {
		it := ListItem{Credential: c, Requests7d: reqs[c.ID]}
		for _, m := range models {
			if m.CredentialID == c.ID {
				it.ModelsTotal++
				if m.Enabled {
					it.ModelsEnabled++
				}
			}
		}
		if c.CreatedBy != nil {
			it.CreatedBy = emails[*c.CreatedBy]
		}
		out.Credentials = append(out.Credentials, it)
	}
	usage, err := s.Usage(ctx, orgID, 7)
	if err != nil {
		return ListResult{}, err
	}
	out.KPIs = KPIs{
		WindowDays:         7,
		RequestsTotal:      usage.Totals.RequestsTotal,
		RequestsViaKeys:    usage.Totals.RequestsViaKeys,
		InternalCostUSD:    usage.Totals.ViaKeysCostUSD,
		ListValueUSD:       usage.Totals.ViaKeysListValueUSD,
		ChargedUSD:         "0",
		FallbackRequests:   usage.Totals.FallbackRequests,
		FallbackChargedUSD: usage.Totals.FallbackUSD,
	}
	return out, nil
}

// UpdateInput changes a key's metadata or status.
type UpdateInput struct {
	Alias     *string
	Status    *string
	Pinned    *bool
	SortOrder *int
}

// Update changes alias, status (active | disabled), pin or order.
func (s *Service) Update(ctx context.Context, orgID uint, actor *uint, publicID string, in UpdateInput) (*Detail, error) {
	if err := s.requireEnabled(ctx, orgID); err != nil {
		return nil, err
	}
	c, err := s.load(ctx, orgID, publicID)
	if err != nil {
		return nil, err
	}
	var changes []string
	if in.Alias != nil {
		a := strings.TrimSpace(*in.Alias)
		if a == "" || len(a) > 80 {
			return nil, invalid("alias is required and must be at most 80 characters")
		}
		c.Alias = a
		changes = append(changes, "renamed")
	}
	if in.Pinned != nil {
		c.Pinned = *in.Pinned
		changes = append(changes, fmt.Sprintf("always use this key: %t", *in.Pinned))
	}
	if in.SortOrder != nil {
		if *in.SortOrder < 0 || *in.SortOrder > 1000 {
			return nil, invalid("sort_order must be between 0 and 1000")
		}
		c.SortOrder = *in.SortOrder
		changes = append(changes, fmt.Sprintf("priority %d", *in.SortOrder))
	}
	statusEvent := ""
	if in.Status != nil {
		switch *in.Status {
		case StatusDisabled:
			c.Status = StatusDisabled
			statusEvent = EventDisabled
		case StatusActive:
			if c.Status == StatusInvalid {
				// An invalid key is re-enabled by a rotation, which proves the new
				// secret; re-enabling the rejected one would just fail again.
				return nil, invalid("an invalid key is re-enabled by rotating it")
			}
			c.Status = StatusActive
			statusEvent = EventEnabled
		default:
			return nil, invalid("status must be active or disabled")
		}
	}
	c.UpdatedBy = actor
	if err := s.repo.UpdateCredential(ctx, c); err != nil {
		return nil, err
	}
	if c.Pinned {
		s.markStrict(orgID)
	}
	s.invalidate(orgID, c.PublicID)
	if statusEvent != "" {
		s.event(ctx, c, statusEvent, "", actor)
	}
	if len(changes) > 0 {
		s.event(ctx, c, EventUpdated, strings.Join(changes, " · "), actor)
	}
	return s.Detail(ctx, orgID, publicID)
}

// Rotate replaces the secret in place after proving the new one, and
// re-enables a key the request path had disabled.
func (s *Service) Rotate(ctx context.Context, orgID uint, actor *uint, publicID, apiKey string) (*Detail, error) {
	if err := s.requireEnabled(ctx, orgID); err != nil {
		return nil, err
	}
	if s.cipher == nil {
		return nil, ErrEncryptionUnconfigured
	}
	c, err := s.load(ctx, orgID, publicID)
	if err != nil {
		return nil, err
	}
	secret := strings.TrimSpace(apiKey)
	if secret == "" {
		return nil, invalid("api_key is required")
	}
	ep, _ := s.cfg.Endpoints.EndpointFor(c.Kind)
	probe := s.prober.ListModels(ctx, ep, secret)
	if !probe.OK {
		return nil, fmt.Errorf("%w: %s", ErrKeyRejected, probe.Reason)
	}
	c.Ciphertext, c.KeyID, err = s.cipher.Encrypt(secret, aad(orgID, c.PublicID))
	if err != nil {
		return nil, err
	}
	c.SecretHint = SecretHint(secret)
	c.AccountFingerprint = fingerprint(c.Kind, secret)
	if probe.AccountLabel != "" {
		label := probe.AccountLabel
		c.AccountLabel = &label
	}
	wasInvalid := c.Status == StatusInvalid
	if c.Status == StatusInvalid {
		c.Status = StatusActive
	}
	c.InvalidReason, c.LastErrorCode, c.LastErrorAt = nil, nil, nil
	c.UpdatedBy = actor
	if err := s.repo.UpdateCredential(ctx, c); err != nil {
		return nil, err
	}
	s.invalidate(orgID, c.PublicID)
	detail := "New secret " + c.SecretHint
	if wasInvalid {
		detail += " · re-enabled"
	}
	s.event(ctx, c, EventRotated, detail, actor)
	return s.Detail(ctx, orgID, publicID)
}

// Test runs the probe against the stored secret.
func (s *Service) Test(ctx context.Context, orgID uint, actor *uint, publicID string) (ProbeResult, error) {
	if err := s.requireEnabled(ctx, orgID); err != nil {
		return ProbeResult{}, err
	}
	c, err := s.load(ctx, orgID, publicID)
	if err != nil {
		return ProbeResult{}, err
	}
	secret, err := s.decrypt(c)
	if err != nil {
		return ProbeResult{OK: false, Reason: "the stored secret can no longer be decrypted; rotate the key"}, nil
	}
	ep, _ := s.cfg.Endpoints.EndpointFor(c.Kind)
	res := s.prober.ListModels(ctx, ep, secret)
	detail := fmt.Sprintf("Probe ok · %d ms · %d models listed", res.LatencyMS, len(res.Listed))
	if !res.OK {
		detail = "Probe failed · " + res.Reason
	}
	s.event(ctx, c, EventTested, detail, actor)
	return res, nil
}

// ReplaceModels sets the key's mapping.
func (s *Service) ReplaceModels(ctx context.Context, orgID uint, actor *uint, publicID string, in []ModelInput) (*Detail, error) {
	if err := s.requireEnabled(ctx, orgID); err != nil {
		return nil, err
	}
	c, err := s.load(ctx, orgID, publicID)
	if err != nil {
		return nil, err
	}
	t, _ := TemplateFor(c.Kind)
	current, err := s.repo.ListModels(ctx, []int64{c.ID})
	if err != nil {
		return nil, err
	}
	// Existing verdicts carry over for an unchanged mapping.
	disc := Discovery{}
	for _, m := range current {
		detail := ""
		if m.AccessDetail != nil {
			detail = *m.AccessDetail
		}
		disc.Models = append(disc.Models, ProposedModel{ModelPublicID: m.ModelPublicID, UpstreamModelID: m.UpstreamModelID, Access: m.Access, AccessDetail: detail})
	}
	if in == nil {
		in = []ModelInput{}
	}
	models, err := s.modelsFor(ctx, t, orgID, in, disc)
	if err != nil {
		return nil, err
	}
	if err := s.repo.ReplaceModels(ctx, c.ID, orgID, models); err != nil {
		return nil, err
	}
	s.invalidate(orgID, c.PublicID)
	s.event(ctx, c, EventModelsUpdated, fmt.Sprintf("%d of %d models enabled", countEnabled(models), len(models)), actor)
	return s.Detail(ctx, orgID, publicID)
}

// Delete removes a key. Its use stops with the next request on every replica:
// the route reads active keys per request.
//
// It works while the feature is off, too: switching BYOK off stops a key
// serving, and must not leave an organization's third-party secret stored with
// no way to remove it. The console deletes through the same method.
func (s *Service) Delete(ctx context.Context, orgID uint, actor *uint, publicID string) error {
	c, err := s.load(ctx, orgID, publicID)
	if err != nil {
		return err
	}
	if err := s.repo.SoftDeleteCredential(ctx, orgID, c.ID); err != nil {
		return err
	}
	s.event(ctx, c, EventDeleted, "", actor)
	s.invalidate(orgID, c.PublicID)
	return nil
}

// Settings reads the organization's settings.
func (s *Service) Settings(ctx context.Context, orgID uint) (Settings, error) {
	if err := s.requireEnabled(ctx, orgID); err != nil {
		return Settings{}, err
	}
	return s.settings(ctx, orgID)
}

// UpdatePrecedence changes the organization's routing precedence.
func (s *Service) UpdatePrecedence(ctx context.Context, orgID uint, actor *uint, precedence string) (Settings, error) {
	if err := s.requireEnabled(ctx, orgID); err != nil {
		return Settings{}, err
	}
	switch precedence {
	case PrecedenceOrgFirst, PrecedenceOrgOnly, PrecedencePlatformFirst:
	default:
		return Settings{}, invalid("precedence must be org_first, org_only or platform_first")
	}
	st, err := s.settings(ctx, orgID)
	if err != nil {
		return Settings{}, err
	}
	st.Precedence = precedence
	st.UpdatedBy = actor
	if err := s.repo.UpsertSettings(ctx, st); err != nil {
		return Settings{}, err
	}
	// Switching to or from org_only changes whether the org is strict.
	if st.ForbidsFallback() {
		s.markStrict(orgID)
	}
	s.invalidate(orgID, "")
	return s.settings(ctx, orgID)
}

// PlatformUpdate is the platform console's edit of an org's BYOK policy.
type PlatformUpdate struct {
	FeeBPS        *int
	AllowFallback *bool
	AllowedKinds  []string
}

// PlatformSettings reads an org's settings and key metadata for the console,
// whether or not the feature is on.
func (s *Service) PlatformSettings(ctx context.Context, orgID uint) (Settings, bool, []ListItem, error) {
	st, err := s.settings(ctx, orgID)
	if err != nil {
		return Settings{}, false, nil, err
	}
	on := s.Enabled(ctx, orgID)
	creds, err := s.repo.ListCredentials(ctx, orgID)
	if err != nil {
		return Settings{}, false, nil, err
	}
	ids := make([]int64, 0, len(creds))
	for _, c := range creds {
		ids = append(ids, c.ID)
	}
	models, err := s.repo.ListModels(ctx, ids)
	if err != nil {
		return Settings{}, false, nil, err
	}
	reqs, err := s.repo.CredentialRequests(ctx, orgID, s.now().Add(-7*24*time.Hour))
	if err != nil {
		return Settings{}, false, nil, err
	}
	var items []ListItem
	for _, c := range creds {
		it := ListItem{Credential: c, Requests7d: reqs[c.ID]}
		for _, m := range models {
			if m.CredentialID == c.ID {
				it.ModelsTotal++
				if m.Enabled {
					it.ModelsEnabled++
				}
			}
		}
		items = append(items, it)
	}
	return st, on, items, nil
}

// UpdatePlatform applies the console's edit.
func (s *Service) UpdatePlatform(ctx context.Context, orgID uint, actor *uint, in PlatformUpdate) (Settings, error) {
	st, err := s.settings(ctx, orgID)
	if err != nil {
		return Settings{}, err
	}
	if in.FeeBPS != nil {
		// The column is ready for a fee, but nothing charges one yet: a stored
		// fee that no request pays would tell the console something untrue.
		if *in.FeeBPS != 0 {
			return Settings{}, invalid("a platform fee on key-served requests is not charged yet; fee_bps must be 0")
		}
		st.FeeBPS = *in.FeeBPS
	}
	if in.AllowFallback != nil {
		st.AllowFallback = *in.AllowFallback
	}
	if in.AllowedKinds != nil {
		// An empty list would refuse every kind while both UIs read it as "no
		// restriction"; switching BYOK off is the way to allow none.
		if len(in.AllowedKinds) == 0 {
			return Settings{}, invalid("allowed_kinds must name at least one provider kind; switch the byok feature off to allow none")
		}
		kinds := []string{}
		for _, k := range in.AllowedKinds {
			if _, ok := TemplateFor(k); !ok && k != KindGoogle {
				return Settings{}, invalid("unknown provider kind " + k)
			}
			kinds = append(kinds, k)
		}
		st.AllowedKinds = kinds
	}
	st.UpdatedBy = actor
	if err := s.repo.UpsertSettings(ctx, st); err != nil {
		return Settings{}, err
	}
	if st.ForbidsFallback() {
		s.markStrict(orgID)
	}
	s.invalidate(orgID, "")
	return s.settings(ctx, orgID)
}

// PlatformOrganizations is the console's fleet view.
func (s *Service) PlatformOrganizations(ctx context.Context) ([]OrgSummary, error) {
	return s.repo.OrgSummaries(ctx, s.now().Add(-7*24*time.Hour))
}

// decrypt opens a credential's secret, cached per (row, updated_at) so a
// rotation or delete misses the cache immediately.
func (s *Service) decrypt(c *Credential) (string, error) {
	if s.cipher == nil {
		return "", ErrEncryptionUnconfigured
	}
	key := fmt.Sprintf("%s@%d", c.PublicID, c.UpdatedAt.UnixNano())
	if v, ok := s.secrets.Load(key); ok {
		cs := v.(cachedSecret)
		if s.now().Before(cs.expires) {
			return cs.secret, nil
		}
		s.secrets.Delete(key)
	}
	secret, err := s.cipher.Decrypt(c.KeyID, c.Ciphertext, aad(c.OrganizationID, c.PublicID))
	if err != nil {
		return "", err
	}
	s.secrets.Store(key, cachedSecret{secret: secret, expires: s.now().Add(5 * time.Minute)})
	return secret, nil
}
