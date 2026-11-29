package organization

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/contract/utils/platformerrors"
)

// slugRE strips characters that aren't allowed in a slug.
var slugRE = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = slugRE.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

// ListOrganizations returns all organizations (optionally including archived)
// for the platform-admin Organization Management surface.
func (s *Service) ListOrganizations(ctx context.Context, includeArchived bool) ([]Organization, error) {
	return s.store.ListOrganizations(ctx, includeArchived)
}

// GetOrganizationByID returns an organization by id, or a not-found error.
// Exposed for callers that need the org's own record — notably owner
// resolution for platform impersonation.
func (s *Service) GetOrganizationByID(ctx context.Context, id uint) (*Organization, error) {
	return s.requireOrg(ctx, id)
}

// GetOrganizationByPublicID resolves the `org_…` public id, or (nil, nil) when
// no organization carries it. Callers decide what "not found" means on their
// surface (the usage routes answer 404), so no error is minted here.
func (s *Service) GetOrganizationByPublicID(ctx context.Context, publicID string) (*Organization, error) {
	return s.store.GetOrganizationByPublicID(ctx, publicID)
}

// CreateOrganization creates a new organization with a generated public id and
// a unique slug derived from the name, then syncs it to the auth mirror so it
// is immediately switchable. template selects the built-in feature preset
// (features.go) — empty means full workspace.
//
// ownerEmail is optional but strongly preferred from the platform surface:
// under the hard-wall an org with no owner has no one who can administer it
// and no target for impersonation, so an org created without one is born
// orphaned. When supplied it must resolve to an existing user, who is enrolled
// as the org's owner in the same call.
func (s *Service) CreateOrganization(ctx context.Context, name, template, ownerEmail string) (*Organization, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"organization name is required", nil, "b1c2d3e4-f5a6-4b7c-8d9e-0a1b2c3d4e5f")
	}
	features, err := featuresForTemplate(ctx, strings.TrimSpace(template))
	if err != nil {
		return nil, err
	}
	base := slugify(name)
	if base == "" {
		base = "org"
	}
	org := &Organization{
		PublicID: NewPublicID(PublicIDPrefix),
		Name:     name,
		Slug:     base + "-" + NewPublicID("")[:8],
		// Start with NO auto-enrollment domains. The organizations table
		// defaults allowed_email_domains to the company domains (migration
		// the schema), which would silently auto-enroll every matching user into
		// each freshly created org. A new org must be isolated until an admin
		// deliberately adds domains. (The seeded default org keeps its domains.)
		AllowedEmailDomains: []string{},
		EnabledFeatures:     features,
	}
	// The org row and the billing lifecycle fact commit together (A0 BS-16): a
	// crash between them would lose the fact permanently, and billing would then
	// have no wallet for an org that exists.
	//
	// The AUTH sync stays outside the transaction, unchanged. It is a separate
	// channel with its own retrying outbox, and pulling it in would make an auth
	// enqueue failure roll back the org itself — a behaviour change this PR has no
	// business making.
	if err := s.withinTx(ctx, func(txCtx context.Context) error {
		if err := s.store.CreateOrganization(txCtx, org); err != nil {
			return err
		}
		return s.emitBillingLifecycle(txCtx, func(e BillingLifecycleEmitter) error {
			// isPersonal is false here: this is the admin/self-serve creation path.
			// D2's personal-org provisioning is a different entry point and will
			// pass true from there.
			return e.OrgCreated(txCtx, org.PublicID, time.Now().UTC(), actorFrom(txCtx), false)
		})
	}); err != nil {
		return nil, err
	}
	if err := s.syncOrganization(ctx, org); err != nil {
		return nil, err
	}
	if ownerEmail = strings.TrimSpace(ownerEmail); ownerEmail != "" {
		member, err := s.assignOwnerByEmail(ctx, org.ID, ownerEmail)
		if err != nil {
			// Leaving a live org with no owner is the failure mode the
			// hard-wall cannot recover from without platform surgery; archive
			// it the way CreateOrganizationForUser does.
			if _, archiveErr := s.setArchived(ctx, org.ID, true); archiveErr != nil {
				log.Error().Err(archiveErr).Uint("org_id", org.ID).
					Msg("[organization-service] failed to archive organization after owner-grant failure")
			}
			return nil, err
		}
		org.OwnerID = &member.UserID
	}
	return org, nil
}

// assignOwnerByEmail resolves an existing user by email and makes them the
// org's owner: membership + RBAC owner grant + core's owner_id column.
func (s *Service) assignOwnerByEmail(ctx context.Context, orgID uint, email string) (*Member, error) {
	userID, found, err := s.store.GetUserIDByEmail(ctx, strings.TrimSpace(email))
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound,
			"no user found with that email", nil, "c81f4a26-3d95-4b07-9e2c-6a4f10d8b573")
	}
	member, err := s.upsertMemberForOrg(ctx, orgID, userID, RoleAdmin, "owner")
	if err != nil {
		return nil, err
	}
	if err := s.store.SetOrganizationOwner(ctx, orgID, userID); err != nil {
		return nil, err
	}
	return member, nil
}

// ListOrganizationsForUser returns the non-archived organizations the given
// user is a member of, with their role in each, for the self-serve GET
// /v1/organizations switcher list.
func (s *Service) ListOrganizationsForUser(ctx context.Context, userID uint) ([]OrganizationMembershipView, error) {
	if userID == 0 {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"user_id is required", nil, "3c4d5e6f-7081-4a2b-9c0d-1e2f3a4b5c6d")
	}
	return s.store.ListOrganizationsForUser(ctx, userID)
}

// CreateOrganizationForUser is the self-serve counterpart to CreateOrganization:
// any authenticated user may call it, and the caller is immediately granted the
// new org's RBAC owner role so they aren't left holding an org they can't
// manage. If granting ownership fails, the org is archived rather than left
// live with zero members (the owner-floor invariant requires every scope to
// have an owner, so an unreachable, member-less org would already violate it).
func (s *Service) CreateOrganizationForUser(ctx context.Context, name, template string, userID uint) (*Organization, error) {
	if userID == 0 {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"user_id is required", nil, "0f1e2d3c-4b5a-4968-8778-6655443322f1")
	}
	// The self-serve path KNOWS its actor, so it stamps it rather than relying on
	// the handler to remember. Everything downstream — the create and the
	// compensating archive below — inherits the attribution.
	ctx = WithActor(ctx, strconv.FormatUint(uint64(userID), 10))

	// The caller is resolved from their session, not an email, so ownership is
	// granted below rather than through CreateOrganization's ownerEmail path.
	org, err := s.CreateOrganization(ctx, name, template, "")
	if err != nil {
		return nil, err
	}
	if _, err := s.upsertMemberForOrg(ctx, org.ID, userID, RoleAdmin, "owner"); err != nil {
		if _, archiveErr := s.setArchived(ctx, org.ID, true); archiveErr != nil {
			log.Error().Err(archiveErr).Uint("org_id", org.ID).
				Msg("[organization-service] failed to archive orphaned organization after owner-grant failure")
		}
		return nil, err
	}
	if err := s.store.SetOrganizationOwner(ctx, org.ID, userID); err != nil {
		return nil, err
	}
	org.OwnerID = &userID
	return org, nil
}

// UpdateOrganization renames an organization and syncs the change to auth.
func (s *Service) UpdateOrganization(ctx context.Context, id uint, name string) (*Organization, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"organization name is required", nil, "c2d3e4f5-a6b7-4c8d-9e0f-1a2b3c4d5e6f")
	}
	org, err := s.requireOrg(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.withinTx(ctx, func(txCtx context.Context) error {
		if err := s.store.UpdateOrganizationName(txCtx, id, name); err != nil {
			return err
		}
		return s.emitBillingLifecycle(txCtx, func(e BillingLifecycleEmitter) error {
			// BS-16: display metadata only. BS-11d makes a rename legal from every
			// subject state, including the terminal ones (a name can be corrected
			// after deletion for audit legibility), and it still advances the
			// version — one that did not would be indistinguishable from a replay
			// and would be dropped.
			return e.OrgRenamed(txCtx, org.PublicID, name, org.Slug)
		})
	}); err != nil {
		return nil, err
	}
	// RE-READ before syncing, exactly as setArchived does below.
	//
	// `org` is the snapshot requireOrg took BEFORE the write, and mutating only
	// `Name` on it leaves every other column at its pre-write value — ArchivedAt
	// included. A rename racing a concurrent ArchiveOrganization then enqueues an
	// `org.upsert` carrying `ArchivedAt == nil`; landing after the `org.archived`
	// fact, it silently un-archives the auth mirror, and nothing re-emits because
	// the row IS archived in core.
	//
	// The read is outside the transaction on purpose: the rename and its lifecycle
	// fact commit together above, and this is the SNAPSHOT that follows them.
	updated, err := s.store.GetOrganizationByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.syncOrganization(ctx, updated); err != nil {
		return nil, err
	}
	org = updated
	return org, nil
}

// ArchiveOrganization soft-archives an org (reversible). The default org cannot
// be archived. Archived orgs are hidden from the switcher.
func (s *Service) ArchiveOrganization(ctx context.Context, id uint) (*Organization, error) {
	return s.setArchived(ctx, id, true)
}

// UnarchiveOrganization restores an archived org.
func (s *Service) UnarchiveOrganization(ctx context.Context, id uint) (*Organization, error) {
	return s.setArchived(ctx, id, false)
}

func (s *Service) setArchived(ctx context.Context, id uint, archived bool) (*Organization, error) {
	org, err := s.requireOrg(ctx, id)
	if err != nil {
		return nil, err
	}
	if archived && org.IsDefault {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"the default organization cannot be archived", nil, "d3e4f5a6-b7c8-4d9e-0f1a-2b3c4d5e6f70")
	}
	wasArchived := org.IsArchived()
	var updated *Organization
	if err := s.withinTx(ctx, func(txCtx context.Context) error {
		if err := s.store.SetOrganizationArchived(txCtx, id, archived); err != nil {
			return err
		}
		// Re-read so ArchivedAt reflects the new state before syncing.
		reread, err := s.store.GetOrganizationByID(txCtx, id)
		if err != nil {
			return err
		}
		updated = reread
		// ONLY A TRANSITION IS A FACT. Re-archiving an archived org (an operator
		// repeating a verb, a driver re-running a converged cycle) used to emit a
		// second org.archived, which billing refuses and records as a lifecycle
		// refusal — a false alarm about a state that is exactly right. Auth's
		// mirror already guarded on wasArchived; this is the same guard.
		//
		// IT IS A GUARD AGAINST THE SEQUENTIAL REPEAT, NOT THE CONCURRENT ONE.
		// wasArchived is read before this transaction opens, so two replicas
		// archiving the same row at the same instant both read false, both commit,
		// and both emit. That interleaving is narrowed to the width of one
		// transaction rather than closed; closing it means a compare-and-set in the
		// store's UPDATE (`... WHERE archived_at IS NULL RETURNING`) so the second
		// writer learns it changed nothing, which is a port change for every store
		// implementation and is left for its own change. Until then billing's
		// refusal of a second org.archived for an ARCHIVED subject is the backstop,
		// and it is recorded, not silent.
		if archived == wasArchived {
			return nil
		}
		return s.emitBillingLifecycle(txCtx, func(e BillingLifecycleEmitter) error {
			if archived {
				archivedAt := time.Now().UTC()
				if reread != nil && reread.ArchivedAt != nil {
					archivedAt = reread.ArchivedAt.UTC()
				}
				return e.OrgArchived(txCtx, reread.PublicID, archivedAt, actorFrom(txCtx))
			}
			return e.OrgUnarchived(txCtx, reread.PublicID, actorFrom(txCtx))
		})
	}); err != nil {
		return nil, err
	}
	if err := s.syncOrganization(ctx, updated); err != nil {
		return nil, err
	}
	// The explicit lifecycle fact follows the state snapshot so a consumer
	// reading both sees the row before the transition that produced it.
	//
	// WHAT IS ATOMIC HERE, AND WHAT IS NOT — the shapes changed when C0 added the
	// unit of work, so the honest split is:
	//
	//   ATOMIC: the UPDATE, the re-read, and the BILLING lifecycle fact. They
	//   commit together (A0 BS-16) when a unit of work is installed, so a crash
	//   between them cannot lose the financial transition. With no unit of work
	//   installed they degrade to three separate writes, as before.
	//
	//   NOT ATOMIC: the org.upsert snapshot and the AUTH lifecycle fact below.
	//   Both are enqueues on auth's own retrying channel, deliberately outside
	//   the transaction — pulling them in would make an auth enqueue failure roll
	//   back the archive itself. A lifecycle enqueue that fails returns an error
	//   while the row is already archived, so the auth-side transition can be
	//   missing; both are writes to the same database as the UPDATE, so in
	//   practice they fail with it, which is a mitigation rather than a guarantee.
	//
	// Two concurrent archive/unarchive requests can still interleave between the
	// UPDATE and the re-read; the interleaving is narrowed rather than closed,
	// because the emitted fact is derived from the RE-READ state and never from
	// the `archived` argument, so a request that loses the race reports what is
	// actually true instead of what it intended. Closing it properly needs
	// `SELECT … FOR UPDATE` on the org, alongside the per-org
	// version counter.
	if err := s.emitArchivalLifecycle(ctx, updated, wasArchived); err != nil {
		return nil, err
	}
	return updated, nil
}

// emitArchivalLifecycle emits the transition the row ACTUALLY underwent.
//
// It compares the state before the write with the state after it and emits
// nothing when they match. A no-op archive (archiving an already-archived org)
// would otherwise emit a fresh fact with a new version and a new occurred_at,
// which a consumer would record as a second, later transition that never
// happened.
func (s *Service) emitArchivalLifecycle(ctx context.Context, org *Organization, wasArchived bool) error {
	if s == nil || s.orgLifecycle == nil || org == nil {
		return nil
	}
	isArchived := org.IsArchived()
	if isArchived == wasArchived {
		return nil
	}
	// Actor is unattributed: neither ArchiveOrganization nor the admin handler
	// behind it threads the acting principal into the domain service, and
	// inventing one here would be worse than an explicit empty string. See the
	// Actor field comment on authsync.OrgLifecyclePayload.
	if isArchived {
		return s.orgLifecycle.OrgArchived(ctx, org, "")
	}
	return s.orgLifecycle.OrgUnarchived(ctx, org, "")
}

// RecordOrganizationDeleted is THE SEAM a core org-deletion flow must call.
//
// Core has no org deletion today: `org.delete` exists as an RBAC permission
// with no route behind it, organization.Store has no delete method, and
// nothing in core removes or tombstones an organizations row. Rather than
// pretend otherwise, this emits the terminal `org.deleted` fact and does
// nothing else — it does NOT delete the row, because there is no row-deletion
// path to hook into yet.
//
// Whoever adds that path owns three things, in this order, and the order is
// the contract (billing subject contract §2.3, Q8):
//
//  1. archive the org, so it stops admitting requests and no new credential
//     can bind to it;
//  2. call auth's POST /internal/organizations/{id}/revoke-keys until it
//     reports remaining_live == 0 (auth's api_keys.organization_id FK is
//     fail-closed once A2b lands, so skipping this makes the delete fail
//     rather than silently un-bind a paying org's keys);
//  3. TOMBSTONE core's row — do NOT hard-delete it — and call THIS method in
//     the same transaction, so the fact and the tombstone are atomic.
//
// Step 3 says tombstone and means it. `organizations.public_id UNIQUE` is
// currently the ONLY thing preventing a public_id from being issued twice, and
// core has no issued-subject registry. Deleting the row releases that
// constraint and makes BS-5's "never reused" unenforceable — a later
// `NewPublicID` collision would be accepted by the database. Note also that
// this method calls requireOrg, so it CANNOT be called after a hard delete;
// that is intentional friction, not an oversight.
//
// Calling it twice is safe in EFFECT but is not a redelivery: each call
// enqueues a distinct outbox row with its own (greater) version, so a consumer
// sees two `DELETED -> DELETED` edges. BS-11's same-state column permits that
// and BS-17 makes applying it a no-op, but a consumer that logs illegal edges
// will log the second one. Prefer calling it exactly once, inside the
// transaction that writes the tombstone.
func (s *Service) RecordOrganizationDeleted(ctx context.Context, id uint, actor string) error {
	if s == nil || s.orgLifecycle == nil {
		return nil
	}
	org, err := s.requireOrg(ctx, id)
	if err != nil {
		return err
	}
	return s.orgLifecycle.OrgDeleted(ctx, org, actor)
}

// RecordOrganizationMerged is the seam a core org-merge flow must call, with
// the same standing as RecordOrganizationDeleted: core has no merge path
// today, so this emits the fact and nothing else.
//
// fromID is the ABSORBED org (it becomes terminal MERGED_AWAY for the
// consumer) and intoID is the SURVIVOR. The direction is not inferable from
// anything else in the payload, which is why both are required and why a
// self-merge is refused rather than emitted as a no-op.
//
// Whoever adds the merge path owns moving residual value explicitly: BS-9
// forbids rewriting any financial row's subject from `from` to `into`, so a
// merge is an alias plus audited ledger effects, never a rekey.
func (s *Service) RecordOrganizationMerged(ctx context.Context, fromID, intoID uint, actor string) error {
	if s == nil || s.orgLifecycle == nil {
		return nil
	}
	if fromID == intoID {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"an organization cannot be merged into itself", nil, "5b8c1d2e-3f40-4a51-9b62-7c83d94e0f15")
	}
	from, err := s.requireOrg(ctx, fromID)
	if err != nil {
		return err
	}
	into, err := s.requireOrg(ctx, intoID)
	if err != nil {
		return err
	}
	return s.orgLifecycle.OrgMerged(ctx, from, into, actor)
}

// AddOrganizationAdmin resolves an existing user by email and assigns them the
// org admin role on the target org (membership + RBAC + auth sync).
// actingUserID is the platform operator making the call. They may appoint
// somebody else; they may not appoint THEMSELVES — see refuseSelfAppointment.
func (s *Service) AddOrganizationAdmin(ctx context.Context, orgID uint, email string, actingUserID uint) (*Member, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"email is required", nil, "e4f5a6b7-c8d9-4e0f-1a2b-3c4d5e6f7081")
	}
	org, err := s.requireOrg(ctx, orgID)
	if err != nil {
		return nil, err
	}
	userID, found, err := s.store.GetUserIDByEmail(ctx, email)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound,
			"no user found with that email", nil, "f5a6b7c8-d9e0-4f1a-2b3c-4d5e6f708192")
	}
	if err := refuseSelfAppointment(ctx, actingUserID, userID); err != nil {
		return nil, err
	}
	// Owner-floor: a scope must have an RBAC owner before non-owner roles can be
	// assigned. A freshly created org has none, so the first admin added becomes
	// its owner (owner ⊇ admin at org scope); subsequent admins get the admin
	// role. The membership row is always "admin" (organization_members.role is
	// constrained to admin/manager/member) — RBAC carries the owner distinction.
	//
	// "Has no owner" is decided on organizations.owner_id (the mirror of the
	// RBAC owner grant) AND an empty live roster — not on the
	// roster alone. The roster read lists live users only, so an organization
	// whose recorded owner is a soft-deleted account would otherwise look
	// ownerless here and hand a second owner grant to the next admin appointed;
	// that state belongs to SetOrganizationOwner's audited transfer path.
	members, err := s.store.ListOrganizationMembers(ctx, orgID)
	if err != nil {
		return nil, err
	}
	rbacRole := string(RoleAdmin)
	if org.OwnerID == nil && len(members) == 0 {
		rbacRole = "owner"
	}
	member, err := s.upsertMemberForOrg(ctx, orgID, userID, RoleAdmin, rbacRole)
	if err != nil {
		return nil, err
	}
	if rbacRole == "owner" {
		// Keep core's owner_id in step with the RBAC grant it just made.
		if err := s.store.SetOrganizationOwner(ctx, orgID, userID); err != nil {
			return nil, err
		}
	}
	return member, nil
}

// SetOrganizationOwner assigns or transfers the org's ownership to the user
// with the given email — the platform's owner-recovery path for an org whose
// owner left, and the only way to hand an org to a different owner.
//
// Authorization is the route's business (platform scope). The transfer itself
// goes through auth's atomic transfer-ownership endpoint whenever there is an
// incumbent to demote, so the owner floor (R8) is never momentarily violated;
// with no incumbent the grant is a plain promotion.
// actingUserID is the platform operator performing the change. It is recorded
// as `granted_by` on the RBAC grant, so the audit trail names who acted rather
// than showing the new owner promoting themselves. Zero when unknown.
func (s *Service) SetOrganizationOwner(ctx context.Context, orgID uint, email string, actingUserID uint) (*Member, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"email is required", nil, "7d2e1b93-0c48-4a56-b71f-9e3a5c84d260")
	}
	org, err := s.requireOrg(ctx, orgID)
	if err != nil {
		return nil, err
	}
	userID, found, err := s.store.GetUserIDByEmail(ctx, email)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound,
			"no user found with that email", nil, "9a5c3f18-6b27-4d09-8e14-2f7b0a6c9d35")
	}
	if err := refuseSelfAppointment(ctx, actingUserID, userID); err != nil {
		return nil, err
	}
	if org.OwnerID != nil && *org.OwnerID == userID {
		// Already the owner: re-assert the roster row (an owner whose
		// membership was removed is exactly the state worth repairing) and
		// return without touching RBAC.
		return s.upsertMemberForOrg(ctx, orgID, userID, RoleAdmin, "owner")
	}
	// A member disabled in this organization cannot be made its owner: the
	// promotion would leave the org with an owner who has no membership, and
	// the roster upsert / auth membership write would quietly re-enable them.
	// Re-enable first. Auth refuses the same in its
	// transfer transaction; this is the answer core gives up front.
	if existing, err := s.store.GetMembership(ctx, orgID, userID); err != nil {
		return nil, err
	} else if existing != nil && existing.DisabledAt != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeConflict,
			"this member is disabled in the organization; re-enable them before making them the owner",
			nil, "c4a1e7d2-5b39-4f08-9e63-1d7b2a8c0f45")
	}

	// With no incumbent — a new org, or one ORPHANED by its owner's account
	// being deleted — this is a plain promotion: grant the owner role
	// directly, since there is nothing to transfer from.
	if org.OwnerID == nil || s.ownership == nil {
		member, err := s.upsertMemberForOrg(ctx, orgID, userID, RoleAdmin, "owner")
		if err != nil {
			return nil, err
		}
		if err := s.store.SetOrganizationOwner(ctx, orgID, userID); err != nil {
			return nil, err
		}
		if org.OwnerID != nil {
			// No transfer port wired (single-store/test environments): demote
			// the incumbent so the org does not end up with two owners. They
			// keep their membership.
			//
			// Demote LAST. Demoting before the owner_id write meant a failed
			// write left the organization with no live owner in either store —
			// the incumbent already stepped down and the successor was never
			// recorded. In this order a failure leaves two owners, which is
			// recoverable by re-running the endpoint; no owner is not.
			if err := s.mirrorRole(ctx, orgID, *org.OwnerID, string(RoleAdmin)); err != nil {
				log.Error().Err(err).Uint("org_id", orgID).Uint("previous_owner", *org.OwnerID).Uint("new_owner", userID).
					Msg("[organization-service] owner_id was updated but demoting the previous owner failed; the organization has two owners until this is re-run")
				return nil, err
			}
		}
		return member, nil
	}

	// A real hand-over. Auth's transfer owns the ENTIRE RBAC half — it
	// promotes the target to owner and demotes the incumbent to admin inside
	// one transaction, and needs no prior assignment for the target. So core
	// writes the roster row and mirrors NOTHING.
	//
	// Mirroring a role here is not merely redundant, it corrupts the result:
	// the membership mirror is an asynchronous outbox event and
	// replace-at-scope per principal, so it lands AFTER the synchronous
	// transfer and overwrites the owner grant the transfer just made. Observed
	// against a live stack — the hand-over reported success and left the
	// organization with two admins and no owner.
	//
	// An EXISTING member's roster role is written only after auth accepts:
	// auth can refuse (a pending re-enable it has not
	// applied, the owner floor), and the refusal must leave their role as it
	// was. A new member's row is written first, as before, and removed on a
	// refusal.
	existing, err := s.store.GetMembership(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	var member *Member
	if existing == nil {
		if member, err = s.upsertMemberRoster(ctx, orgID, userID, RoleAdmin); err != nil {
			return nil, err
		}
	}
	previousOwner := *org.OwnerID
	if err := s.ownership.TransferOrgOwnership(ctx, orgID, previousOwner, userID, actingUserID); err != nil {
		// Undo a roster row we just created, so core is never ahead of auth
		// with a member who holds no grant. An existing membership is left
		// exactly as it was.
		if existing == nil {
			if rbErr := s.store.RemoveOrganizationMember(ctx, orgID, userID); rbErr != nil {
				log.Error().Err(rbErr).Uint("org_id", orgID).Uint("user_id", userID).
					Msg("[organization-service] failed to roll back roster row after a failed ownership transfer")
			}
		}
		return nil, err
	}
	err = nil
	if existing != nil {
		member, err = s.upsertMemberRoster(ctx, orgID, userID, RoleAdmin)
	}
	if err == nil {
		err = s.store.SetOrganizationOwner(ctx, orgID, userID)
	}
	if err != nil {
		// Auth has already moved the owner role. Leaving it there while core's
		// owner_id still names the incumbent is the same "two stores disagree"
		// failure the pre-enrollment ordering caused: impersonate-owner and the
		// platform UI both read owner_id, so they would enter as someone auth
		// no longer considers the owner. Put auth back.
		log.Error().Err(err).Uint("org_id", orgID).Uint("new_owner", userID).Uint("previous_owner", previousOwner).
			Msg("[organization-service] owner_id write failed after the auth-side transfer; rolling the transfer back")
		if rbErr := s.ownership.TransferOrgOwnership(ctx, orgID, userID, previousOwner, actingUserID); rbErr != nil {
			// Both halves failed. Nothing here can reconcile it, so say so as
			// loudly as possible with everything an operator needs: auth now
			// has the NEW owner, core still records the previous one.
			log.Error().Err(rbErr).Uint("org_id", orgID).Uint("auth_owner", userID).Uint("core_owner_id", previousOwner).
				Msg("[organization-service] OWNERSHIP SPLIT: the auth-side rollback also failed — auth and core disagree on this organization's owner; re-run POST /v1/admin/organizations/:id/owner to converge them")
		}
		return nil, err
	}
	return member, nil
}

// refuseSelfAppointment blocks a platform operator from making THEMSELVES an
// organization's admin or owner.
//
// These two endpoints are platform-scoped by design — an organization with no
// admin has nobody who could appoint one, so the platform seeds the first. But
// appointing yourself converts platform standing into org standing directly,
// which is the wall's most obvious bypass: no impersonation, no owner in the
// audit row, just a self-issued grant. Appointing somebody ELSE is a different
// act — it hands the organization to a person who can then be impersonated on
// the record, and it is what these endpoints are for.
//
// A platform operator who genuinely needs to act inside an organization uses
// POST /v1/admin/organizations/:id/impersonate-owner.
func refuseSelfAppointment(ctx context.Context, actingUserID, targetUserID uint) error {
	if actingUserID == 0 || actingUserID != targetUserID {
		return nil
	}
	return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
		"you cannot appoint yourself to an organization; appoint another user, or use impersonate-owner to act inside it",
		nil, "2e9f6c04-7b38-4a51-9d26-8c1f5b3a7e40")
}

// requireOrg loads an org by id or returns a not-found error.
func (s *Service) requireOrg(ctx context.Context, id uint) (*Organization, error) {
	org, err := s.store.GetOrganizationByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if org == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound,
			"organization not found", nil, "a6b7c8d9-e0f1-4a2b-3c4d-5e6f70819203")
	}
	return org, nil
}
