package application

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/orgprovisioning"
	"tokamak/contract/billingcontract"
)

type APIKeyRepository interface {
	CreateAPIKey(ctx context.Context, key apikey.Key) (apikey.Key, error)
	ListAPIKeys(ctx context.Context, userID int64, includeSystem bool) ([]apikey.Key, error)
	// ListAPIKeysByIDs returns the subset of the user's keys named by ids,
	// system keys included. Ids the user does not own are absent, never an
	// error: the predicate is user_id AND id.
	ListAPIKeysByIDs(ctx context.Context, userID int64, ids []string) ([]apikey.Key, error)
	FindAPIKeyByID(ctx context.Context, id string) (apikey.Key, bool, error)
	FindActiveSystemAPIKey(ctx context.Context, userID int64) (apikey.Key, bool, error)
	RevokeAPIKey(ctx context.Context, id string, revokedAt time.Time) error
	// SetAPIKeyDisabled flips the reversible disabled state. ok=false means
	// no LIVE key matched — missing id, or the key is revoked (terminal).
	SetAPIKeyDisabled(ctx context.Context, id string, disabled bool) (apikey.Key, bool, error)
	HardDeleteAPIKey(ctx context.Context, id string) error
}

type APIKeyService struct {
	issuanceLimits       apikey.IssuanceLimits
	repo                 APIKeyRepository
	defaultTTL           time.Duration
	maxTTL               time.Duration
	keyPrefix            string
	provisioningDeadline time.Duration
	provisioningEnabled  bool
	bindingDeadline      *time.Time
}

type APIKeyConfig struct {
	IssuanceLimits apikey.IssuanceLimits
	DefaultTTL     time.Duration
	MaxTTL         time.Duration
	KeyPrefix      string

	// ProvisioningDeadline bounds a personal-org provisioning intent
	// (contract PP-5, default 15 minutes). Past it the reaper fails the
	// intent and revokes its keys, so a stuck first-key creation degrades to
	// a revoked key rather than a permanently-503 one.
	ProvisioningDeadline time.Duration

	// ProvisioningEnabled gates the personal-org path
	// (ORG_PROVISIONING_ENABLED). Default FALSE, because auth can create a
	// provisioning intent but only core can advance one, and core's driver is
	// not implemented yet — so with it on and core absent, a zero-org user's
	// first key is minted, answers 503 on every request, and is revoked by the
	// reaper 15 minutes later. Off, the mint is refused up front instead.
	ProvisioningEnabled bool

	// BindingDeadline is the optional API_KEY_BINDING_DEADLINE: the instant
	// after which grandfathered unbound keys are expected to have been bound.
	// nil means no deadline is advertised and nothing is enforced on one —
	// deliberately, so no cutoff date is baked into the binary.
	BindingDeadline *time.Time
}

type CreatedAPIKey struct {
	Key    apikey.Key
	Secret string

	// Intent is the personal-org provisioning intent this key is waiting on,
	// or nil. Non-nil means the key EXISTS but cannot serve inference yet
	// (PP-2), and the caller must say so — returning a secret with no such
	// signal would hand a user a credential that answers 503 with no
	// explanation.
	Intent *orgprovisioning.Intent
}

func NewAPIKeyService(repo APIKeyRepository, cfg APIKeyConfig) *APIKeyService {
	defaultTTL := cfg.DefaultTTL
	if defaultTTL <= 0 {
		defaultTTL = 90 * 24 * time.Hour
	}
	maxTTL := cfg.MaxTTL
	if maxTTL <= 0 {
		maxTTL = defaultTTL
	}
	prefix := strings.TrimSpace(cfg.KeyPrefix)
	if prefix == "" {
		prefix = "sk_live"
	}
	provisioningDeadline := cfg.ProvisioningDeadline
	if provisioningDeadline <= 0 {
		provisioningDeadline = billingcontract.DefaultProvisioningDeadlineSeconds * time.Second
	}
	return &APIKeyService{
		repo:                 repo,
		issuanceLimits:       cfg.IssuanceLimits.Defaults(),
		defaultTTL:           defaultTTL,
		maxTTL:               maxTTL,
		keyPrefix:            prefix,
		provisioningDeadline: provisioningDeadline,
		provisioningEnabled:  cfg.ProvisioningEnabled,
		bindingDeadline:      cfg.BindingDeadline,
	}
}

// CreateAPIKeyInput carries everything Create needs. A struct rather than a
// positional argument list because the mint now also takes the key CLASS
// (Kind) — seven positional parameters is where a silent argument swap
// becomes a security bug (source vs kind are both strings).
type CreateAPIKeyInput struct {
	InstallationID string
	ClientName     string
	ReplaceKeyID   string
	DefaultTeamID  int64
	User           identity.User
	Name           string
	TTL            time.Duration
	Source         string
	IsSystem       bool
	// Kind is the key class. The zero value means "inference" — the class of
	// every key minted before the schema, so an omitted Kind can
	// never accidentally produce a management key.
	Kind apikey.Kind

	// OrganizationID, when > 0, is the org the caller explicitly asked to
	// bind to. Membership is verified here, in the service, not by the
	// caller: the check IS the authorization for the binding, and leaving it
	// to each call site is how one of them eventually forgets.
	//
	// When 0, the binding is resolved from the caller's active org, their
	// sole org, or a personal-org provisioning intent — see resolveBinding.
	OrganizationID int64

	// AgentType / AgentLabel are the optional manual agent classification
	// (contract/agentattr). Empty means unassigned — the behaviour every
	// client that predates the field gets. Validated here, never by the
	// caller, so the mint and the edit endpoint apply one rule.
	AgentType  string
	AgentLabel string
}

// Create mints a key. Every new key is BOUND to exactly one billing subject
// or parked on a personal-org provisioning intent (contract PB-1/PB-4); there
// is no code path here that produces a new unbound key, because the
// grandfathered unbound population is closed (PB-1a) and may only shrink.
// IsDefaultTeamMember reports whether userID may attribute a key in orgID to
// teamID: an active same-organization membership carrying team.view, which is
// the same predicate ValidateAPIKey re-applies on every authentication.
//
// It is a method rather than the inline assertion it replaces because two
// callers now need the answer and they must not drift: Create checks it at
// mint time, and the CLI device-code approval checks it while the approver is
// still on the page — the mint happens later, in Claim, when nobody is left to
// be told that the team was refused.
//
// A repository that cannot answer is NOT a pass. The capability is optional
// only because the interface is, and a store without it cannot establish the
// membership a team attribution rests on.
func (s *APIKeyService) IsDefaultTeamMember(ctx context.Context, userID, orgID, teamID int64) (bool, error) {
	if s == nil || teamID <= 0 || orgID <= 0 {
		return false, nil
	}
	membership, ok := s.repo.(interface {
		IsDefaultTeamMember(context.Context, int64, int64, int64) (bool, error)
	})
	if !ok {
		return false, nil
	}
	return membership.IsDefaultTeamMember(ctx, userID, orgID, teamID)
}

func (s *APIKeyService) Create(ctx context.Context, in CreateAPIKeyInput) (CreatedAPIKey, error) {
	if s == nil || s.repo == nil {
		return CreatedAPIKey{}, ErrAuthDisabled
	}
	if in.User.ID == 0 {
		return CreatedAPIKey{}, fmt.Errorf("%w: user is required", apikey.ErrInvalidRequest)
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return CreatedAPIKey{}, fmt.Errorf("%w: name is required", apikey.ErrInvalidRequest)
	}
	source := in.Source
	if source == "" {
		source = apikey.SourceManual
	}
	if in.IsSystem {
		source = apikey.SourceSystem
	}
	if source != apikey.SourceCLI && source != apikey.SourceManual && source != apikey.SourceSystem && source != apikey.SourceKeycloak {
		return CreatedAPIKey{}, apikey.ErrInvalidRequest
	}
	if err := apikey.ValidateInstallation(source, in.InstallationID, in.ClientName, in.ReplaceKeyID); err != nil {
		return CreatedAPIKey{}, err
	}
	kind, err := apikey.NormalizeKind(string(in.Kind))
	if err != nil {
		return CreatedAPIKey{}, err
	}
	// The agent classification is optional and validated by the same rule the
	// edit endpoint applies. A management key can never produce inference, so
	// a label on one is refused rather than stored as a permanently empty
	// agent group.
	agentType, agentLabel, agentKey, err := normalizeAgent(in.AgentType, in.AgentLabel)
	if err != nil {
		return CreatedAPIKey{}, err
	}
	if agentType != "" && kind == apikey.KindManagement {
		return CreatedAPIKey{}, apikey.ErrAgentNotApplicable
	}
	if in.DefaultTeamID < 0 || (in.DefaultTeamID > 0 && (in.OrganizationID <= 0 || kind != apikey.KindInference)) {
		return CreatedAPIKey{}, fmt.Errorf("%w: default_team_id requires an explicit organization and an inference key", apikey.ErrInvalidRequest)
	}
	if in.DefaultTeamID > 0 {
		allowed, err := s.IsDefaultTeamMember(ctx, in.User.ID, in.OrganizationID, in.DefaultTeamID)
		if err != nil {
			return CreatedAPIKey{}, err
		}
		if !allowed {
			return CreatedAPIKey{}, apikey.ErrDefaultTeamUnavailable
		}
	}
	// The binding is resolved BEFORE the secret is generated so a refusal
	// (ambiguous org, non-member, unresolvable subject) leaves no key row and
	// no wasted credential behind.
	bound, err := s.resolveBinding(ctx, in)
	if err != nil {
		return CreatedAPIKey{}, err
	}
	ttl := s.defaultTTL
	if in.TTL > 0 && in.TTL < s.maxTTL {
		ttl = in.TTL
	} else if in.TTL > s.maxTTL {
		ttl = s.maxTTL
	}
	secret, err := s.generateSecret()
	if err != nil {
		return CreatedAPIKey{}, err
	}
	suffix := ""
	if len(secret) >= 4 {
		suffix = secret[len(secret)-4:]
	}
	now := time.Now().UTC()
	key, err := s.insertKey(ctx, bound, apikey.Key{
		InstallationID:       strings.ToLower(in.InstallationID),
		ClientName:           in.ClientName,
		ReplaceKeyID:         in.ReplaceKeyID,
		IssuanceLimits:       s.issuanceLimits,
		UserID:               in.User.ID,
		OrganizationID:       bound.OrganizationID,
		DefaultTeamID:        in.DefaultTeamID,
		Name:                 name,
		Prefix:               s.keyPrefix,
		Suffix:               suffix,
		Hash:                 apikey.Hash(secret),
		Source:               source,
		Kind:                 kind,
		IsSystem:             in.IsSystem,
		ExpiresAt:            now.Add(ttl),
		CreatedAt:            now,
		UpdatedAt:            now,
		BillingSubjectID:     bound.Subject,
		ProvisioningIntentID: bound.IntentID,
		AgentType:            agentType,
		AgentLabel:           agentLabel,
		AgentID:              agentKey,
	})
	if err != nil {
		return CreatedAPIKey{}, err
	}
	return CreatedAPIKey{Key: key, Secret: secret, Intent: bound.Intent}, nil
}

// insertKey writes the resolved key row through the path its binding requires.
//
// A binding resolved from an ALREADY-ACTIVE provisioning intent (PP-4b) is the
// one case where the INSERT itself carries an obligation: the four facts that
// make its org a legal payer were proved at activation and must be re-proved,
// under lock, in the transaction that writes the row. Every other binding was
// resolved from a membership check the caller performed in this same request,
// and takes the ordinary INSERT.
//
// Splitting on the binding rather than on the repository type keeps the choice
// where the reason for it is: `bound` is the only value that knows which
// resolution produced it.
func (s *APIKeyService) insertKey(ctx context.Context, bound binding, key apikey.Key) (apikey.Key, error) {
	if !bound.VerifyOwnerView {
		return s.repo.CreateAPIKey(ctx, key)
	}
	repo, ok := s.repo.(OrgBindingRepository)
	if !ok {
		// Unreachable: resolveBinding already refused a repository that cannot
		// answer org questions. Stated anyway, because falling back to the plain
		// INSERT here would silently drop the revalidation.
		return apikey.Key{}, ErrOrgBindingUnsupported
	}
	return repo.CreateAPIKeyVerifyingOwnerView(ctx, key)
}

func (s *APIKeyService) GetOrCreateSystem(ctx context.Context, user identity.User, ttl time.Duration) (CreatedAPIKey, error) {
	if s == nil || s.repo == nil {
		return CreatedAPIKey{}, ErrAuthDisabled
	}
	if existing, ok, err := s.repo.FindActiveSystemAPIKey(ctx, user.ID); err != nil {
		return CreatedAPIKey{}, err
	} else if ok {
		return CreatedAPIKey{Key: existing}, nil
	}
	name := fmt.Sprintf("system-key-%d", time.Now().UnixNano())
	// System keys are inference-class: they are the credential core/CLI
	// tooling calls the LLM dialects with. Being inference-capable, PB-1
	// applies to them exactly as it does to any other key — they bind. This
	// is a deliberate change from A2a, where the handlers zeroed the active
	// org to keep system keys "floating" (following the owner's live active
	// org at request time). A floating payer is precisely what PB-2 forbids,
	// and PB-6's exemption covers service_tokens, which are not
	// inference-capable — not system API keys, which are.
	return s.Create(ctx, CreateAPIKeyInput{
		User:     user,
		Name:     name,
		TTL:      ttl,
		Source:   apikey.SourceSystem,
		IsSystem: true,
		Kind:     apikey.KindInference,
	})
}

func (s *APIKeyService) List(ctx context.Context, userID int64, includeSystem bool) ([]apikey.Key, error) {
	if s == nil || s.repo == nil {
		return nil, ErrAuthDisabled
	}
	return s.repo.ListAPIKeys(ctx, userID, includeSystem)
}

// ListByIDs returns the caller's keys named by ids, system keys included. The
// caller names the keys, so nothing is enumerated; it exists so a page that
// needs a handful of key NAMES (the analytics API-key dimension) does not
// download the caller's whole inventory to find them — a production account
// can hold thousands of expired CLI keys.
func (s *APIKeyService) ListByIDs(ctx context.Context, userID int64, ids []string) ([]apikey.Key, error) {
	if s == nil || s.repo == nil {
		return nil, ErrAuthDisabled
	}
	if len(ids) == 0 {
		return []apikey.Key{}, nil
	}
	return s.repo.ListAPIKeysByIDs(ctx, userID, ids)
}

func (s *APIKeyService) Revoke(ctx context.Context, user identity.User, keyID string) error {
	key, err := s.findOwnedKey(ctx, user, keyID)
	if err != nil {
		return err
	}
	return s.repo.RevokeAPIKey(ctx, key.ID, time.Now().UTC())
}

// Get returns one of the caller's own keys. Ownership is enforced with the
// same shape Revoke/Delete use — a key belonging to somebody else is
// reported as ErrNotFound so the endpoint cannot be used to probe for the
// existence of other principals' key ids.
func (s *APIKeyService) Get(ctx context.Context, user identity.User, keyID string) (apikey.Key, error) {
	if s == nil || s.repo == nil {
		return apikey.Key{}, ErrAuthDisabled
	}
	return s.findOwnedKey(ctx, user, keyID)
}

// SetDisabled flips a key's reversible disabled state and returns the
// updated key.
//
// Semantics (billing plan A2a):
//   - disabling is idempotent — disabling an already-disabled key succeeds
//     and preserves the original disabled_at instant;
//   - enabling clears disabled_at, and enabling an enabled key is a no-op
//     success;
//   - a REVOKED key can never be re-enabled (nor disabled): revocation is
//     terminal, so both directions return ErrRevoked.
//
// Authorization mirrors Revoke/Delete: the key owner only. Org-admin-initiated
// disable is still not wired here. A2b gives every NEW key a stable org, so
// "admin of the key's org" is now a well-defined subject for those — but the
// grandfathered unbound population (PB-1a) has no org at all, so an org-admin
// surface would silently cover part of the key estate and not the rest. It
// lands once that population reaches zero, or with an explicit
// unbound-keys-excluded contract.
//
// An UNBOUND key may always be DISABLED, and must be bound before it can be
// RE-ENABLED. The asymmetry is deliberate: turning a credential off reduces
// what it can do and must never require first attaching it to a payer (the
// invariant apikey.RequireBoundForMutation states), while turning it back on
// restores capability and is therefore a fair place to ask for the binding the
// migration window wants. See apikey.RequireBoundForEnable.
func (s *APIKeyService) SetDisabled(ctx context.Context, user identity.User, keyID string, disabled bool) (apikey.Key, error) {
	if s == nil || s.repo == nil {
		return apikey.Key{}, ErrAuthDisabled
	}
	key, err := s.findOwnedKey(ctx, user, keyID)
	if err != nil {
		return apikey.Key{}, err
	}
	if key.RevokedAt != nil {
		return apikey.Key{}, apikey.ErrRevoked
	}
	// Only the re-enable direction is gated. Disabling an unbound key is always
	// allowed — see the doc comment above and apikey.RequireBoundForEnable.
	if !disabled {
		if key.DisabledByOrganization() {
			return apikey.Key{}, apikey.ErrDisabledByOrganization
		}
		if err := apikey.RequireBoundForEnable(key); err != nil {
			return apikey.Key{}, err
		}
	}
	updated, ok, err := s.repo.SetAPIKeyDisabled(ctx, key.ID, disabled)
	if err != nil {
		return apikey.Key{}, err
	}
	if !ok {
		// The row stopped matching "live" between the read and the write.
		// The store cannot tell us WHY — its WHERE covers both "revoked" and
		// "no such row" — and the row can genuinely vanish (a concurrent
		// permanent delete, or the owner being deleted and the FK cascading).
		// Re-read rather than asserting revocation, so a deleted key reports
		// 404 instead of a misleading 409.
		return apikey.Key{}, s.classifyLostKey(ctx, user, key.ID)
	}
	return updated, nil
}

// classifyLostKey resolves why a key that was live a moment ago no longer
// matches. It always returns a non-nil error: this is only reached after a
// conditional write found no row.
func (s *APIKeyService) classifyLostKey(ctx context.Context, user identity.User, keyID string) error {
	current, err := s.findOwnedKey(ctx, user, keyID)
	if err != nil {
		// Includes ErrNotFound for a concurrently deleted key.
		return err
	}
	if current.RevokedAt != nil {
		return apikey.ErrRevoked
	}
	// Live, owned, not revoked — so the write should have matched. Report a
	// retryable conflict rather than inventing a terminal state.
	return apikey.ErrConflict
}

// findOwnedKey resolves a key id to a key the caller owns, collapsing
// "missing" and "someone else's" into ErrNotFound.
func (s *APIKeyService) findOwnedKey(ctx context.Context, user identity.User, keyID string) (apikey.Key, error) {
	keyID = strings.TrimSpace(keyID)
	if keyID == "" {
		return apikey.Key{}, apikey.ErrNotFound
	}
	key, ok, err := s.repo.FindAPIKeyByID(ctx, keyID)
	if err != nil {
		return apikey.Key{}, err
	}
	if !ok || key.UserID != user.ID {
		return apikey.Key{}, apikey.ErrNotFound
	}
	return key, nil
}

func (s *APIKeyService) Delete(ctx context.Context, user identity.User, keyID string) error {
	key, err := s.findOwnedKey(ctx, user, keyID)
	if err != nil {
		return err
	}
	if key.RevokedAt == nil {
		return apikey.ErrNotRevoked
	}
	return s.repo.HardDeleteAPIKey(ctx, key.ID)
}

func (s *APIKeyService) generateSecret() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate api key: %w", err)
	}
	return s.keyPrefix + "_" + hex.EncodeToString(buf), nil
}
