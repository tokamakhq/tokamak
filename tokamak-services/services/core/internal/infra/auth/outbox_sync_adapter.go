package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"tokamak/core/internal/domain/authsync"
	"tokamak/core/internal/domain/organization"
)

// OutboxSyncAdapter satisfies the membership-sync ports the business
// services expose (organization.RBACMirror/OrgSync, pm/team.RBACMirror,
// pm/group.TeamOwnerMirror, pm/group.ScopePurger) by enqueueing authsync
// outbox events. The auth service is the single writer of RBAC state; core
// records facts, the dispatcher delivers them.
//
// Enqueue joins the caller's ambient DB transaction, so "business write +
// event emitted" is atomic wherever the business write is transactional.
type OutboxSyncAdapter struct {
	recorder *authsync.Recorder
}

// Compile-time proof that the adapter still satisfies the org ports it is
// wired into. Without these, dropping a method would only fail at the
// ProvideRBACMirrorWiring call site, which is easy to mis-read as a DI
// problem.
var (
	_ organization.RBACMirror   = (*OutboxSyncAdapter)(nil)
	_ organization.OrgSync      = (*OutboxSyncAdapter)(nil)
	_ organization.OrgLifecycle = (*OutboxSyncAdapter)(nil)
)

// TeamOrgResolver resolves a team's parent organization id. Wired from the
// team repository so team events carry their real org (auth denormalizes
// organization_id onto the assignment); the backfill migration resolves the
// same join, and runtime events should match it.
type TeamOrgResolver func(ctx context.Context, teamID uint) (uint, error)

func NewOutboxSyncAdapter(recorder *authsync.Recorder) *OutboxSyncAdapter {
	return &OutboxSyncAdapter{recorder: recorder}
}

// --- organization.RBACMirror -------------------------------------------------

// MirrorOrgRole records an org membership upsert. Auth derives the org-scope
// RBAC assignment (replace-at-scope) from the role name.
func (a *OutboxSyncAdapter) MirrorOrgRole(ctx context.Context, orgID, userID uint, roleName string) error {
	if a == nil || a.recorder == nil || orgID == 0 || userID == 0 || roleName == "" {
		return nil
	}
	return a.recorder.OrgMemberUpserted(ctx, orgID, userID, roleName)
}

// MirrorOrgRoleRemoval records an org membership removal. Auth drops the
// membership mirror row and org-scope grants (owner-floor guarded).
func (a *OutboxSyncAdapter) MirrorOrgRoleRemoval(ctx context.Context, orgID, userID uint) error {
	if a == nil || a.recorder == nil || orgID == 0 || userID == 0 {
		return nil
	}
	return a.recorder.OrgMemberRemoved(ctx, orgID, userID)
}

// MirrorOrgMemberState records a per-organization disable / re-enable as a
// STATE fact (no role). The People actions use MemberFactSync, which
// also returns the fact's id; this is the port for setups without it.
func (a *OutboxSyncAdapter) MirrorOrgMemberState(ctx context.Context, orgID, userID uint, disabled bool) error {
	if a == nil || a.recorder == nil || orgID == 0 || userID == 0 {
		return nil
	}
	return a.recorder.OrgMemberStateUpserted(ctx, orgID, userID, disabled)
}

// RequestDispatch asks the dispatcher to deliver pending facts now. Called
// after a business write committed.
func (a *OutboxSyncAdapter) RequestDispatch() {
	if a != nil {
		a.recorder.RequestDispatch()
	}
}

// --- organization.OrgSync ----------------------------------------------------

// SyncOrganization records an org create/rename/archive so the tenancy
// mirror auth serves the org switcher from stays current.
func (a *OutboxSyncAdapter) SyncOrganization(ctx context.Context, org *organization.Organization) error {
	if a == nil || a.recorder == nil || org == nil || org.ID == 0 {
		return nil
	}
	return a.recorder.OrgUpserted(ctx, authsync.OrgUpsertPayload{
		ID:         org.ID,
		PublicID:   org.PublicID,
		Slug:       org.Slug,
		Name:       org.Name,
		ArchivedAt: org.ArchivedAt,
		IsPersonal: organization.IsPersonalOrg(org),
	})
}

// --- organization.OrgLifecycle -----------------------------------------------

// OrgArchived records the explicit org.archived fact. Emitted alongside (not
// instead of) the org.upsert snapshot: the snapshot keeps auth's switcher
// current, the fact is what a financial consumer orders its projection by.
//
// occurred_at is the row's archived_at when the caller re-read it — the
// moment the fact became durable, which is what BS-11a asks the version to
// order. It falls back to now() only if the re-read lost the column.
func (a *OutboxSyncAdapter) OrgArchived(ctx context.Context, org *organization.Organization, actor string) error {
	p, ok, err := lifecyclePayload(a, org, actor)
	if err != nil || !ok {
		return err
	}
	if org.ArchivedAt != nil {
		p.OccurredAt = org.ArchivedAt.UTC()
	}
	return a.recorder.OrgArchived(ctx, p)
}

// OrgUnarchived records the explicit org.unarchived fact. There is no column
// recording when an org was un-archived (archived_at is simply cleared), so
// occurred_at is emission time.
func (a *OutboxSyncAdapter) OrgUnarchived(ctx context.Context, org *organization.Organization, actor string) error {
	p, ok, err := lifecyclePayload(a, org, actor)
	if err != nil || !ok {
		return err
	}
	return a.recorder.OrgUnarchived(ctx, p)
}

// OrgDeleted records the terminal org.deleted fact. occurred_at is emission
// time: core has no organizations.deleted_at column, which is precisely why
// the fact has to be an event rather than a column a consumer could poll.
func (a *OutboxSyncAdapter) OrgDeleted(ctx context.Context, org *organization.Organization, actor string) error {
	p, ok, err := lifecyclePayload(a, org, actor)
	if err != nil || !ok {
		return err
	}
	return a.recorder.OrgDeleted(ctx, p)
}

// OrgMerged records the terminal org.merged fact for the absorbed org.
func (a *OutboxSyncAdapter) OrgMerged(ctx context.Context, from, into *organization.Organization, actor string) error {
	if a == nil || a.recorder == nil {
		return nil
	}
	if from == nil || into == nil || from.ID == 0 || into.ID == 0 ||
		from.PublicID == "" || into.PublicID == "" {
		// FAIL, do not skip. A merge with a missing side is not emittable —
		// the consumer cannot tell which subject survived, and guessing is
		// how a merged-away org keeps a spendable wallet. Returning nil here
		// would report success to a caller that may already have mutated
		// state, turning an unemittable financial fact into a silent
		// omission. The caller must abort instead.
		return fmt.Errorf("%w: merge from=(%s) into=(%s)",
			ErrLifecycleFactUnemittable, describeOrg(from), describeOrg(into))
	}
	return a.recorder.OrgMerged(ctx, authsync.OrgMergedPayload{
		FromOrgID:            from.ID,
		FromBillingSubjectID: from.PublicID,
		IntoOrgID:            into.ID,
		IntoBillingSubjectID: into.PublicID,
		OccurredAt:           time.Now().UTC(),
		Actor:                actor,
	})
}

// ErrLifecycleFactUnemittable is returned when a lifecycle fact cannot be
// built because the organization has no billing subject (BS-1 makes
// organizations.public_id the only org identifier a financial row may carry,
// so a fact without one can never be attributed or replayed).
//
// It is an ERROR rather than a skip on purpose. The previous shape returned nil
// — reporting success for a fact that was never enqueued — which is precisely
// the "silently-dropped lifecycle event" BS-11 forbids: indistinguishable from
// one that never arrived.
var ErrLifecycleFactUnemittable = errors.New("organization has no billing subject; lifecycle fact not emittable")

// lifecyclePayload builds the common part of a lifecycle payload, or an error
// when the org cannot produce an emittable fact.
//
// An unwired adapter (nil recorder) is NOT an error: the port is documented as
// optional so tests and single-store deployments can run without an outbox.
func lifecyclePayload(a *OutboxSyncAdapter, org *organization.Organization, actor string) (authsync.OrgLifecyclePayload, bool, error) {
	if a == nil || a.recorder == nil {
		return authsync.OrgLifecyclePayload{}, false, nil
	}
	if org == nil || org.ID == 0 || org.PublicID == "" {
		return authsync.OrgLifecyclePayload{}, false,
			fmt.Errorf("%w: org=(%s)", ErrLifecycleFactUnemittable, describeOrg(org))
	}
	return authsync.OrgLifecyclePayload{
		OrgID:            org.ID,
		BillingSubjectID: org.PublicID,
		OccurredAt:       time.Now().UTC(),
		Actor:            actor,
	}, true, nil
}

// describeOrg renders just enough of an org to make an unemittable-fact error
// actionable, without logging attributes an operator does not need.
func describeOrg(org *organization.Organization) string {
	if org == nil {
		return "<nil>"
	}
	return fmt.Sprintf("id=%d public_id=%q", org.ID, org.PublicID)
}

// --- team.RBACMirror ---------------------------------------------------------

// MirrorTeamOwner records the team's owner. Auth seeds the team-scope 'owner'
// assignment through SyncTeamOwner — the one write its owner floor (R8) admits
// into a scope that has none yet, which is why team creation emits this before
// any member event.
//
// orgID is the caller's, and there is no lookup fallback on purpose. Auth
// denormalizes organization_id onto the assignment, and at create time the
// team row may not be visible to a separate read yet — the caller already
// knows the org it just scoped the team to, so asking it is both cheaper and
// correct earlier.
func (a *OutboxSyncAdapter) MirrorTeamOwner(ctx context.Context, teamID, userID, orgID uint) error {
	if a == nil || a.recorder == nil || teamID == 0 || userID == 0 {
		return nil
	}
	return a.recorder.TeamOwnerUpserted(ctx, teamID, userID, orgID)
}

// MirrorTeamRole records a team membership upsert. Auth derives the
// team-scope assignment (replace-at-scope) from the role name and leaves a
// current owner untouched.
func (a *OutboxSyncAdapter) MirrorTeamRole(ctx context.Context, teamID, userID, orgID uint, roleName string) error {
	if a == nil || a.recorder == nil || teamID == 0 || userID == 0 || roleName == "" {
		return nil
	}
	return a.recorder.TeamMemberUpserted(ctx, teamID, userID, orgID, roleName)
}

// MirrorTeamMemberRemoval records a team membership removal. Auth drops the
// team-scope grants, owner-floor guarded (409 if this would strip the last
// healthy owner).
func (a *OutboxSyncAdapter) MirrorTeamMemberRemoval(ctx context.Context, teamID, userID uint) error {
	if a == nil || a.recorder == nil || teamID == 0 || userID == 0 {
		return nil
	}
	return a.recorder.TeamMemberRemoved(ctx, teamID, userID)
}

// PurgeScope is team.RBACMirror's scope-purge leg. It takes the kind as a
// string so the port stays free of infra vocabulary; PurgeTeamScope below is
// the same call with the kind fixed.
func (a *OutboxSyncAdapter) PurgeScope(ctx context.Context, scopeKind string, scopeID uint) error {
	if a == nil || a.recorder == nil || scopeKind == "" || scopeID == 0 {
		return nil
	}
	return a.recorder.ScopePurged(ctx, scopeKind, scopeID)
}

// --- pm/group.ScopePurger -----------------------------------------------------

// PurgeTeamScope records a team deletion; auth drops every grant at the
// scope (no floor check — the scope is gone).
func (a *OutboxSyncAdapter) PurgeTeamScope(ctx context.Context, teamID uint) error {
	if a == nil || a.recorder == nil || teamID == 0 {
		return nil
	}
	return a.recorder.ScopePurged(ctx, "team", teamID)
}
