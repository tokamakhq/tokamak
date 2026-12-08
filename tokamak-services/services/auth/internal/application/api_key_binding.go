package application

// Mandatory principal → org binding, personal-org provisioning and the
// legacy migration window. Billing plan §5 row A2b; contract
// docs/architecture/billing-subject-contract.md §2 (PP-*) and §3 (PB-*).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/orgprovisioning"
	"tokamak/contract/billingcontract"
)

// OrgBindingRepository is the org-side of the key store the binding rules
// need. Kept as its own interface (embedded into APIKeyRepository) so the
// binding logic can be unit-tested with a fake that implements four methods
// instead of the whole key store.
type OrgBindingRepository interface {
	// IsOrgMember reports an ACTIVE membership in a non-archived org.
	IsOrgMember(ctx context.Context, userID, orgID int64) (bool, error)
	// ListUserOrganizations returns the caller's active, non-archived orgs.
	ListUserOrganizations(ctx context.Context, userID int64) ([]identity.OrganizationMembership, error)
	// ResolveOrgBinding turns a numeric org id into its billing subject, or
	// errors when the mirror has no public_id for it yet.
	ResolveOrgBinding(ctx context.Context, orgID int64) (string, error)
	// EnsureLiveProvisioningIntent returns the caller's single live intent,
	// creating one when none exists (PP-4).
	EnsureLiveProvisioningIntent(ctx context.Context, userID int64, deadline time.Time) (orgprovisioning.Intent, error)
	// CreateAPIKeyVerifyingOwnerView mints a key bound to an
	// already-provisioned personal org, re-proving PP-3's four facts
	// (admissible mirror, matching public_id, active owner membership,
	// org/owner grant) in the SAME transaction as the INSERT, with those rows
	// locked until it commits.
	//
	// It is a separate method rather than a flag on CreateAPIKey because the
	// guarantee is a transactional one: verifying and inserting through two
	// calls — however close together — leaves a window in which the facts stop
	// being true while the INSERT is in flight, and the binding it writes is
	// immutable (PB-2), so such a key can never be repaired.
	CreateAPIKeyVerifyingOwnerView(ctx context.Context, key apikey.Key) (apikey.Key, error)
	// BindAPIKey writes the binding on a currently-unbound key; ok=false
	// means no unbound live key matched.
	BindAPIKey(ctx context.Context, keyID string, orgID int64, subjectID string) (apikey.Key, bool, error)
}

// binding is the resolved answer to "what does this new key bind to".
// Exactly one of Subject or IntentID is set: a key is either bound or waiting
// on provisioning, never both and never neither. That exclusivity is PB-12's
// bound / pending_org / legacy_unbound trichotomy minus the legacy case,
// which no new key can be in.
type binding struct {
	OrganizationID int64
	Subject        string
	IntentID       string
	Intent         *orgprovisioning.Intent

	// VerifyOwnerView marks a binding resolved from an ALREADY-ACTIVE
	// provisioning intent rather than from a membership check. Such a target
	// was proved usable at activation time and only then, so the INSERT that
	// writes it must re-prove PP-3's four facts in its own transaction — see
	// CreateAPIKeyVerifyingOwnerView.
	//
	// It is carried on the binding rather than acted on here because the
	// verification cannot be separated from the write: a check performed in
	// resolveBinding, however immediately, is a check that has already expired
	// by the time the row lands.
	VerifyOwnerView bool
}

// resolveBinding implements PB-1/PB-4 for a mint: every new inference-capable
// principal gets exactly one resolvable target org, or the mint is refused.
//
// Resolution order, and why it is this order:
//
//  1. An EXPLICIT org, validated against membership. Named first because a
//     caller who says which org they mean must never be silently overridden
//     by their active org — that would mint a key charging a different payer
//     than the one requested.
//  2. The caller's ACTIVE org, re-validated against membership. The
//     re-validation is not paranoia: active_organization_id survives the org
//     being archived and the caller being removed from it (the column is a
//     plain FK), so binding to it unchecked would pin a key to an org the
//     caller no longer belongs to.
//  3. Their SOLE org, when they have exactly one and no active one. This is
//     the "sole-org defaults" case, and it is safe precisely because there is
//     nothing to choose between.
//  4. AMBIGUOUS (several orgs, none active) → refuse with
//     ErrOrganizationRequired. Guessing a payer is the one thing this
//     function must not do; PB-5 rejects caller-selected payers, and picking
//     one on the caller's behalf is worse — it is a payer nobody selected.
//  5. ZERO orgs → a personal-org provisioning intent (§2). The key is created
//     but cannot serve inference until the intent reaches ACTIVE (PP-2).
//
// PB-5 is satisfied throughout: the explicit org in step 1 is not a
// caller-selected PAYER, it is a caller-selected SCOPE that must pass a
// server-side membership check. What the caller cannot do is point a key at
// an org they do not belong to, or move a key after the fact (PB-2).
func (s *APIKeyService) resolveBinding(ctx context.Context, in CreateAPIKeyInput) (binding, error) {
	repo, ok := s.repo.(OrgBindingRepository)
	if !ok {
		// A repository that cannot answer org questions cannot mint a bound
		// key, and minting an unbound one would silently create a new member
		// of the grandfathered population that PB-1a declares closed. Refuse.
		return binding{}, ErrOrgBindingUnsupported
	}
	if in.OrganizationID > 0 {
		member, err := repo.IsOrgMember(ctx, in.User.ID, in.OrganizationID)
		if err != nil {
			return binding{}, err
		}
		if !member {
			return binding{}, apikey.ErrNotOrgMember
		}
		return s.bindTo(ctx, repo, in.OrganizationID)
	}
	if active := in.User.ActiveOrganizationID; active > 0 {
		member, err := repo.IsOrgMember(ctx, in.User.ID, active)
		if err != nil {
			return binding{}, err
		}
		if member {
			return s.bindTo(ctx, repo, active)
		}
		// Stale active org: fall through to the membership list rather than
		// failing, so a user whose active org was archived can still mint.
	}
	orgs, err := repo.ListUserOrganizations(ctx, in.User.ID)
	if err != nil {
		return binding{}, err
	}
	switch len(orgs) {
	case 1:
		return s.bindTo(ctx, repo, orgs[0].ID)
	case 0:
		if workspaceRestricted(repo) {
			return binding{}, apikey.ErrNotOrgMember
		}
		return s.requestPersonalOrg(ctx, repo, in.User.ID)
	default:
		return binding{}, apikey.ErrOrganizationRequired
	}
}

func (s *APIKeyService) bindTo(ctx context.Context, repo OrgBindingRepository, orgID int64) (binding, error) {
	subject, err := repo.ResolveOrgBinding(ctx, orgID)
	if err != nil {
		return binding{}, err
	}
	return binding{OrganizationID: orgID, Subject: subject}, nil
}

func (s *APIKeyService) requestPersonalOrg(ctx context.Context, repo OrgBindingRepository, userID int64) (binding, error) {
	// THE DEPLOY GATE. Auth can create an intent, but only core's driver
	// (core/internal/domain/orgprovisioning, gated by the same-named
	// ORG_PROVISIONING_ENABLED on core) can advance it. Without this gate,
	// shipping auth with the flag on and core with it off turns a zero-org
	// user's first key into a guaranteed failure: the mint succeeds, every
	// request answers 503, and 15 minutes later the reaper revokes the
	// credential. The user is handed something that was never going to work.
	//
	// Refusing BEFORE the mint is the honest alternative — one clear 503
	// instead of a doomed key plus a delayed revocation. It defaults to OFF so
	// the two halves are switched on together. The web-bootstrap entry point
	// (org_provisioning_bootstrap.go) sits behind the same flag.
	if !s.provisioningEnabled {
		return binding{}, ErrOrgProvisioningNotWired
	}
	eligibility, ok := repo.(interface {
		OnboardingEligible(context.Context, int64) (bool, error)
	})
	if !ok {
		return binding{}, ErrOrgBindingUnsupported
	}
	eligible, err := eligibility.OnboardingEligible(ctx, userID)
	if err != nil {
		return binding{}, err
	}
	if !eligible {
		return binding{}, ErrOnboardingIneligible
	}
	intent, err := repo.EnsureLiveProvisioningIntent(ctx, userID, time.Now().UTC().Add(s.provisioningDeadline))
	if err != nil {
		return binding{}, err
	}

	// An ALREADY-ACTIVE intent means the personal org exists and is usable, so
	// bind to it instead of parking a key behind a finished intent.
	//
	// Normally this branch is unreachable: PP-3 gates ACTIVE on the membership
	// existing, so resolveBinding's sole-org path catches such a user long
	// before here. It is reachable when the membership is briefly invisible —
	// outbox lag on the membership row, or a stale active-org fall-through —
	// and in exactly that window the old code parked a key on an intent nobody
	// would ever drive again. That key 503s until the reaper revokes it, for a
	// user whose org was provisioned successfully.
	//
	// Deliberately does NOT set IntentID: a key may not be inserted with both
	// an intent and a binding (the schema rejects the shape), and
	// this key is bound outright rather than awaiting activation.
	if billingcontract.ProvisioningUsableForInference(intent.State) {
		subject := strings.TrimSpace(intent.BillingSubjectID)
		if intent.OrganizationID == 0 || subject == "" {
			// Unreachable while ck_auth_org_prov_active_is_resolved holds.
			// Refuse rather than mint an unbillable key on a broken row.
			return binding{}, fmt.Errorf("%w: intent %s is ACTIVE with no resolved organization",
				ErrOrgProvisioningNotWired, intent.ID)
		}
		// The INSERT must REVALIDATE PP-3's four facts, in its own transaction,
		// with the rows it read locked until it commits. Activation proved them
		// once, but "once" is not "still": between activation and this mint the
		// org may have been archived, the owner's membership removed, or their
		// owner grant revoked. The binding this mint writes is IMMUTABLE
		// (PB-2), so a key created against a stale fact can never be repaired —
		// the user would own a permanently unusable credential bound to an org
		// they no longer belong to.
		//
		// Checking HERE and inserting later is what this flag replaces. It
		// looked equivalent and was not: the check passed, the invalidation
		// committed, and the INSERT still wrote the permanent binding. On
		// failure nothing is written — the transaction rolls back — so the
		// caller sees a retryable refusal rather than a broken key.
		return binding{OrganizationID: intent.OrganizationID, Subject: subject, VerifyOwnerView: true}, nil
	}

	// Otherwise the key is PARKED — even when the intent has already reached
	// PROVISIONED_CORE or PROVISIONED_BOTH and its org and subject are known.
	// Binding early would look like an optimisation and would defeat the point
	// of the state machine: PP-3 gates usability on a positive read-back of
	// BOTH views plus the billing projection, and until that read-back happens
	// the org may exist in core while the auth mirror, the membership or the
	// RBAC grant do not.
	return binding{IntentID: intent.ID, Intent: &intent}, nil
}

// ErrOrgBindingUnsupported is returned when the wired repository cannot
// resolve orgs. It is an availability condition (503), not a client error:
// the alternative — minting an unbound key — would quietly add a row to the
// closed grandfathered population.
var ErrOrgBindingUnsupported = errors.New("api key org binding is unavailable on this instance")

// ErrOrgProvisioningNotWired is returned when a zero-org user tries to mint a
// key while personal-org provisioning is disabled (the default). It is an
// availability condition (503), not a client error: the caller did nothing
// wrong, the platform simply cannot give them an organization yet.
var ErrOrgProvisioningNotWired = errors.New("personal-organization provisioning is not enabled on this deployment; join or create an organization first")

// Bind attaches an unbound key to an organization. It is the ONLY way a key's
// binding is written after creation, and therefore the single seam the
// migration window turns on: an unbound legacy key must pass through here
// before any of its other properties can be changed
// (apikey.RequireBoundForMutation).
//
// It is NOT a "move" operation. An already-bound key is refused with
// ErrBindingImmutable (PB-2) — including when the requested org is the one it
// is already bound to, because succeeding there would make Bind look
// idempotent and invite callers to use it as a setter.
func (s *APIKeyService) Bind(ctx context.Context, user identity.User, keyID string, orgID int64) (apikey.Key, error) {
	if s == nil || s.repo == nil {
		return apikey.Key{}, ErrAuthDisabled
	}
	repo, ok := s.repo.(OrgBindingRepository)
	if !ok {
		return apikey.Key{}, ErrOrgBindingUnsupported
	}
	key, err := s.findOwnedKey(ctx, user, keyID)
	if err != nil {
		return apikey.Key{}, err
	}
	if key.RevokedAt != nil {
		return apikey.Key{}, apikey.ErrRevoked
	}
	if !key.Unbound() {
		return apikey.Key{}, apikey.ErrBindingImmutable
	}
	// A pending_org key's binding belongs to the provisioning path, which
	// writes it under the intent's transaction. Letting the owner bind it by
	// hand would race that write and could attach the key to a different org
	// than the one being provisioned for them.
	if key.BindingState() == billingcontract.BindingPendingOrg {
		return apikey.Key{}, apikey.ErrOrgProvisioningPending
	}
	if orgID <= 0 {
		return apikey.Key{}, apikey.ErrOrganizationRequired
	}
	member, err := repo.IsOrgMember(ctx, user.ID, orgID)
	if err != nil {
		return apikey.Key{}, err
	}
	if !member {
		return apikey.Key{}, apikey.ErrNotOrgMember
	}
	subject, err := repo.ResolveOrgBinding(ctx, orgID)
	if err != nil {
		return apikey.Key{}, err
	}
	bound, ok, err := repo.BindAPIKey(ctx, key.ID, orgID, subject)
	if err != nil {
		return apikey.Key{}, err
	}
	if !ok {
		// The conditional write requires the key to still be unbound. Re-read
		// to say WHY it no longer is, rather than guessing: a concurrent bind
		// (immutable), a revoke, or a delete are all possible and answer with
		// different status codes.
		current, ferr := s.findOwnedKey(ctx, user, key.ID)
		if ferr != nil {
			return apikey.Key{}, ferr
		}
		switch {
		case current.RevokedAt != nil:
			return apikey.Key{}, apikey.ErrRevoked
		case !current.Unbound():
			return apikey.Key{}, apikey.ErrBindingImmutable
		default:
			return apikey.Key{}, apikey.ErrConflict
		}
	}
	return bound, nil
}

// BindingDeadline returns the configured API_KEY_BINDING_DEADLINE, or nil when
// none is set.
//
// Absent means "no deadline is advertised and nothing is enforced on one",
// which is the shipped default: the deadline is an operational decision, and
// hard-coding a date would make it unchangeable without a release. Note what
// the deadline does NOT do — it does not refuse unbound keys at validation
// time. That gate is the billing admission path's (plan C1). Here it is
// surfaced on the key so a UI or a client can warn, and referenced in the
// refusal message when an unbound key's properties are edited.
func (s *APIKeyService) BindingDeadline() *time.Time {
	if s == nil || s.bindingDeadline == nil {
		return nil
	}
	deadline := *s.bindingDeadline
	return &deadline
}
