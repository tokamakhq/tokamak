package organizationrepo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/infra/database/dbschema"
	"tokamak/core/internal/infra/database/transaction"
)

type PostgresRepository struct {
	db *transaction.Database
}

var _ organization.Store = (*PostgresRepository)(nil)

// NewPostgresRepository binds the store to the TRANSACTION-AWARE handle.
//
// It used to hold a raw *gorm.DB. That made the org lifecycle outbox of A0 BS-16
// impossible to do correctly: the outbox row has to commit with the org write
// that caused it, or a crash between the two loses the fact permanently — core
// keeps no other journal of org changes, so billing would never learn that an org
// was archived and would keep admitting its requests.
//
// Behaviour outside a transaction is unchanged: Database.GetTx returns the base
// handle when the context carries no transaction.
func NewPostgresRepository(db *transaction.Database) *PostgresRepository {
	return &PostgresRepository{db: db}
}

// conn returns the ambient transaction when there is one, and the base handle
// otherwise.
func (r *PostgresRepository) conn(ctx context.Context) *gorm.DB {
	return r.db.GetTx(ctx)
}

func (r *PostgresRepository) GetDefaultOrganization(ctx context.Context) (*organization.Organization, error) {
	var schema dbschema.Organization
	err := r.conn(ctx).WithContext(ctx).
		Where("is_default = ?", true).
		Order("id ASC").
		First(&schema).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeNotFound,
			"default organization not found",
			err,
			"a8be8a41-62c1-49e8-a9b4-e2ab65684815")
	}
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to get default organization", "f45a27a3-51a2-4b79-bb83-2e9cf4d53e19")
	}
	return schema.EtoD(), nil
}

func (r *PostgresRepository) SetOrganizationInternalModel(ctx context.Context, organizationID uint, model string) error {
	if err := r.conn(ctx).WithContext(ctx).
		Model(&dbschema.Organization{}).
		Where("id = ?", organizationID).
		Updates(map[string]any{
			"internal_model": model,
			"updated_at":     gorm.Expr("NOW()"),
		}).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to update organization internal model", "b7e1c3a2-4d59-4f60-8a71-3c2e6f90d514")
	}
	return nil
}

func (r *PostgresRepository) MergeOrganizationFeatures(ctx context.Context, organizationID uint, partial map[string]bool) error {
	// JSONB concat merges atomically in one statement — no read-merge-write
	// window for concurrent partial updates to clobber each other.
	if err := r.conn(ctx).WithContext(ctx).
		Model(&dbschema.Organization{}).
		Where("id = ?", organizationID).
		Updates(map[string]any{
			"enabled_features": gorm.Expr("enabled_features || ?", dbschema.FeatureMapJSON(partial)),
			"updated_at":       gorm.Expr("NOW()"),
		}).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to update organization features", "8f2c1b4d-6a73-4e58-9c0a-2d7e5b9f1a04")
	}
	return nil
}

func (r *PostgresRepository) ListUsersByEmailDomains(ctx context.Context, domains []string) ([]organization.UserEmail, error) {
	if len(domains) == 0 {
		return nil, nil
	}
	suffixes := make([]string, 0, len(domains))
	for _, d := range domains {
		if d == "" {
			continue
		}
		suffixes = append(suffixes, "%@"+d)
	}
	if len(suffixes) == 0 {
		return nil, nil
	}
	var rows []struct {
		ID    uint
		Email string
	}
	if err := r.conn(ctx).WithContext(ctx).
		Table("users").
		Select("id, email").
		Where("deleted_at IS NULL AND email ILIKE ANY (?)", suffixes).
		Find(&rows).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to list users by email domain", "4bd8c32b-2ee1-4ae5-8d3c-2d1cf0a3a1af")
	}
	out := make([]organization.UserEmail, len(rows))
	for i, r := range rows {
		out[i] = organization.UserEmail{UserID: r.ID, Email: r.Email}
	}
	return out, nil
}

func (r *PostgresRepository) GetMembership(ctx context.Context, organizationID, userID uint) (*organization.Member, error) {
	var schema dbschema.OrganizationMember
	err := r.conn(ctx).WithContext(ctx).
		Where("organization_id = ? AND user_id = ?", organizationID, userID).
		First(&schema).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to get organization membership", "9a6752d1-56ef-471d-8938-6ef64ee58977")
	}
	return schema.EtoD(), nil
}

// ListOrganizationMembers returns the organization's roster restricted to LIVE
// users. A soft-deleted user (users.deleted_at set — the legacy-account merge
// does this after moving a duplicate's data) keeps no seat: nothing can act as
// that account any more, and a row for it renders as a nameless "User <id>"
// placeholder in every directory that reads the roster. The schema prunes
// the rows themselves; the join keeps any that appear afterwards (a user
// soft-deleted while still a member) out of the read path the same way
// teamrepo.ListTeamMembers already does.
func (r *PostgresRepository) ListOrganizationMembers(ctx context.Context, organizationID uint) ([]organization.Member, error) {
	var schemas []dbschema.OrganizationMember
	if err := r.conn(ctx).WithContext(ctx).
		Model(&dbschema.OrganizationMember{}).
		Select("organization_members.*").
		Joins("JOIN users ON users.id = organization_members.user_id AND users.deleted_at IS NULL").
		Where("organization_members.organization_id = ?", organizationID).
		Order("organization_members.created_at DESC").
		Find(&schemas).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to list organization members", "3199174f-9204-42b6-89e3-4b47a459ec8a")
	}
	members := make([]organization.Member, len(schemas))
	for i := range schemas {
		members[i] = *schemas[i].EtoD()
	}
	return members, nil
}

func (r *PostgresRepository) ListOrganizationsForUser(ctx context.Context, userID uint) ([]organization.OrganizationMembershipView, error) {
	var memberships []dbschema.OrganizationMember
	// A membership disabled in that org is no membership for the
	// switcher, the same rule auth applies.
	if err := r.conn(ctx).WithContext(ctx).
		Where("user_id = ? AND disabled_at IS NULL", userID).
		Find(&memberships).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to list organization memberships for user", "5c6d7e8f-9081-4a2b-8c9d-0e1f2a3b4c5d")
	}
	if len(memberships) == 0 {
		return nil, nil
	}
	roleByOrgID := make(map[uint]string, len(memberships))
	orgIDs := make([]uint, 0, len(memberships))
	for _, m := range memberships {
		roleByOrgID[m.OrganizationID] = m.Role
		orgIDs = append(orgIDs, m.OrganizationID)
	}

	var schemas []dbschema.Organization
	if err := r.conn(ctx).WithContext(ctx).
		Where("id IN ? AND archived_at IS NULL", orgIDs).
		Order("name ASC").
		Find(&schemas).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to list organizations for user", "6d7e8f90-a1b2-4c3d-9e0f-1a2b3c4d5e6f")
	}
	out := make([]organization.OrganizationMembershipView, len(schemas))
	for i := range schemas {
		out[i] = organization.OrganizationMembershipView{
			Organization: *schemas[i].EtoD(),
			Role:         organization.Role(roleByOrgID[schemas[i].ID]),
		}
	}
	return out, nil
}

func (r *PostgresRepository) UpsertOrganizationMember(ctx context.Context, member *organization.Member) error {
	schema := dbschema.OrganizationMemberDtoE(member)
	if err := r.conn(ctx).WithContext(ctx).
		Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "organization_id"}, {Name: "user_id"}},
			DoUpdates: clause.Assignments(map[string]any{
				"role":       schema.Role,
				"updated_at": gorm.Expr("NOW()"),
			}),
		}).
		Create(schema).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to upsert organization member", "e233b664-6783-4399-8cb3-6493b8cb5140")
	}
	member.ID = schema.ID
	member.CreatedAt = schema.CreatedAt
	member.UpdatedAt = schema.UpdatedAt
	return nil
}

// SetMemberDisabled is a conditional UPDATE: it changes the row only when it is
// in the other state (disabled_at IS NULL to disable, IS NOT NULL to enable),
// and reports whether it did. That write is the race guard — two concurrent
// disables serialize on the row lock the UPDATE takes, the second re-evaluates
// the predicate against the committed row (READ COMMITTED) and matches nothing.
// Under REPEATABLE READ / SERIALIZABLE the second fails with a serialization
// error instead, which is also a safe outcome (no duplicate fact).
func (r *PostgresRepository) SetMemberDisabled(ctx context.Context, organizationID, userID uint, disabled bool, by *uint, at time.Time) (bool, error) {
	var res *gorm.DB
	if disabled {
		res = r.conn(ctx).WithContext(ctx).Exec(`
UPDATE organization_members
   SET disabled_at = ?, disabled_by = (SELECT id FROM users WHERE id = ?), updated_at = NOW()
 WHERE organization_id = ? AND user_id = ? AND disabled_at IS NULL`, at, by, organizationID, userID)
	} else {
		res = r.conn(ctx).WithContext(ctx).Exec(`
UPDATE organization_members
   SET disabled_at = NULL, disabled_by = NULL, updated_at = NOW()
 WHERE organization_id = ? AND user_id = ? AND disabled_at IS NOT NULL`, organizationID, userID)
	}
	if res.Error != nil {
		return false, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, res.Error, "failed to change organization member state", "2f8b6c1d-7e49-4a05-b3d2-9c1e4f7a0b58")
	}
	return res.RowsAffected > 0, nil
}

// memberMutationLockTimeout / memberMutationStatementTimeout bound the People
// action's transaction: a blocked lock fails with 55P03 (lock_not_available),
// a slow statement with 57014, instead of holding a request open.
const (
	memberMutationLockTimeout      = "3s"
	memberMutationStatementTimeout = "5s"
)

// ErrMemberMutationNeedsTransaction refuses LockMemberMutation outside a
// transaction, where its locks would be released at statement end.
var ErrMemberMutationNeedsTransaction = errors.New("member mutation lock requires a transaction")

// LockMemberMutation is the People action's first statement set, inside the caller's transaction:
//
//  1. SET TRANSACTION ISOLATION LEVEL READ COMMITTED — after a lock wait,
//     FOR UPDATE / FOR SHARE then return the latest committed row (the
//     decision is made on it); fails if the transaction already ran a query;
//  2. SET LOCAL lock_timeout / statement_timeout;
//  3. organizations row FOR NO KEY UPDATE — owner_id cannot change
//     (ownership transfer) until this commits. NOT FOR SHARE: every roster
//     write fires trg_trust_plane_org_members_versions, which UPDATEs this
//     same row (permission_version), so two actions holding FOR SHARE and
//     then writing would each wait on the other's share lock (deadlock,
//     observed in TestMemberSyncPG*). Taking the trigger's own lock strength
//     first makes People actions in one organization queue here, in a fixed
//     order, before any roster row;
//  4. the caller's and target's organization_members rows FOR UPDATE, in
//     user_id order in ONE statement, so two actions on overlapping rows
//     lock them in the same order and cannot deadlock.
//
// Every lock is held until the transaction ends.
func (r *PostgresRepository) LockMemberMutation(ctx context.Context, organizationID, callerID, userID uint) (*organization.MemberMutationRows, error) {
	tx := r.conn(ctx)
	if tx == r.db.GetTx(context.Background()) {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, ErrMemberMutationNeedsTransaction,
			"member mutation outside a transaction", "8c1d4e7a-2f95-4b30-a6d8-1e7c9b5f3a20")
	}
	for _, stmt := range []string{
		`SET TRANSACTION ISOLATION LEVEL READ COMMITTED`,
		`SET LOCAL lock_timeout = '` + memberMutationLockTimeout + `'`,
		`SET LOCAL statement_timeout = '` + memberMutationStatementTimeout + `'`,
	} {
		if err := tx.WithContext(ctx).Exec(stmt).Error; err != nil {
			return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to prepare member mutation", "3f7a2c91-6d48-4e05-b1c3-9a8e2d4f6b17")
		}
	}
	var owner struct{ OwnerID *uint }
	res := tx.WithContext(ctx).Raw(`SELECT owner_id FROM organizations WHERE id = ? FOR NO KEY UPDATE`, organizationID).Scan(&owner)
	if res.Error != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, res.Error, "failed to lock organization", "5b9e1d36-7a02-4c84-9f1e-2d6c8a0b4e73")
	}
	if res.RowsAffected == 0 {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound,
			"organization not found", nil, "6e0f2a47-8b13-4d95-a02f-3e7d9b1c5f84")
	}
	var rows []dbschema.OrganizationMember
	if err := tx.WithContext(ctx).Raw(`
SELECT * FROM organization_members
WHERE organization_id = ? AND user_id IN (?, ?)
ORDER BY user_id
FOR UPDATE`, organizationID, callerID, userID).Scan(&rows).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to lock organization members", "7f1a3b58-9c24-4ea6-b13a-4f8e0c2d6a95")
	}
	out := &organization.MemberMutationRows{}
	if owner.OwnerID != nil {
		out.OwnerID = *owner.OwnerID
	}
	for i := range rows {
		m := rows[i].EtoD()
		if m.UserID == userID {
			out.Target = m
		}
		if m.UserID == callerID {
			out.Caller = m
		}
	}
	return out, nil
}

// UndoMemberDisable re-enables a membership only while it is still disabled
// at exactly `at` — the instant a disable auth then refused wrote. One
// conditional UPDATE: a later enable (disabled_at NULL) or a newer disable (a
// different instant) by anyone else does not match and is left alone.
func (r *PostgresRepository) UndoMemberDisable(ctx context.Context, organizationID, userID uint, at time.Time) (bool, error) {
	res := r.conn(ctx).WithContext(ctx).Exec(`
UPDATE organization_members
   SET disabled_at = NULL, disabled_by = NULL, updated_at = NOW()
 WHERE organization_id = ? AND user_id = ? AND disabled_at = ?`, organizationID, userID, at)
	if res.Error != nil {
		return false, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, res.Error, "failed to undo member disable", "8a2b4c69-0d35-4fb7-924b-5a9f1d3e7b06")
	}
	return res.RowsAffected > 0, nil
}

// ListMemberTeams reads every team place in the org in ONE team_members ⋈
// teams query. Archived teams are left out. The path is the ancestors' names
// root-first plus the team's own name, resolved in the same statement from
// teams.ancestor_ids (root-first).
func (r *PostgresRepository) ListMemberTeams(ctx context.Context, organizationID uint) (map[uint][]organization.MemberTeam, error) {
	type row struct {
		UserID   uint
		TeamID   uint
		PublicID string
		Name     string
		Path     string
	}
	var rows []row
	if err := r.conn(ctx).WithContext(ctx).Raw(`
SELECT tm.user_id, t.id AS team_id, t.public_id, t.name,
       COALESCE((
         SELECT string_agg(a.name, ' / ' ORDER BY array_position(t.ancestor_ids, a.id::bigint))
         FROM teams a WHERE a.id = ANY(t.ancestor_ids)
       ) || ' / ', '') || t.name AS path
FROM team_members tm
JOIN teams t ON t.id = tm.team_id
WHERE t.organization_id = ? AND t.archived_at IS NULL
ORDER BY tm.user_id, path`, organizationID).Scan(&rows).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to list member teams", "6c3a9e27-1d84-4f50-8b6e-2a7d0f5c9e13")
	}
	out := make(map[uint][]organization.MemberTeam)
	for _, r := range rows {
		out[r.UserID] = append(out[r.UserID], organization.MemberTeam{ID: r.TeamID, PublicID: r.PublicID, Name: r.Name, Path: r.Path})
	}
	return out, nil
}

func (r *PostgresRepository) RemoveOrganizationMember(ctx context.Context, organizationID, userID uint) error {
	if err := r.conn(ctx).WithContext(ctx).
		Where("organization_id = ? AND user_id = ?", organizationID, userID).
		Delete(&dbschema.OrganizationMember{}).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to remove organization member", "3482c920-8f72-43fb-aa4a-2b3cb04006ce")
	}
	return nil
}
