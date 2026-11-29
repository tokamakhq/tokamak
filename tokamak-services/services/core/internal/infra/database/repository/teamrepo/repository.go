// Package teamrepo persists organization teams.
package teamrepo

import (
	"context"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/team"
	"tokamak/core/internal/infra/database/dbschema"
)

type PostgresRepository struct {
	db *gorm.DB
}

var _ team.Store = (*PostgresRepository)(nil)

func NewPostgresRepository(db *gorm.DB) *PostgresRepository {
	return &PostgresRepository{db: db}
}

func (r *PostgresRepository) ListTeams(ctx context.Context, organizationID uint, includeArchived bool) ([]team.Team, error) {
	var rows []dbschema.Team
	q := r.db.WithContext(ctx).Where("organization_id = ?", organizationID)
	if !includeArchived {
		q = q.Where("archived_at IS NULL")
	}
	if err := q.Order("name ASC").Find(&rows).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to list teams", "c84a51fc-5094-4b64-98aa-b2db6e108cb5")
	}
	out := make([]team.Team, 0, len(rows))
	for i := range rows {
		out = append(out, *rows[i].EtoD())
	}
	return out, nil
}

// GetTeamByID returns (nil, nil) when no such row exists. "Not found" is a
// domain decision here — the service turns it into a 404 only after checking
// the team's organization, so that a team in another org is indistinguishable
// from one that does not exist.
func (r *PostgresRepository) GetTeamByID(ctx context.Context, id uint) (*team.Team, error) {
	var row dbschema.Team
	err := r.db.WithContext(ctx).Where("id = ?", id).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to get team", "34a7d48d-2450-4716-83d0-786fba0c900d")
	}
	return row.EtoD(), nil
}

func (r *PostgresRepository) GetTeamByPublicID(ctx context.Context, publicID string) (*team.Team, error) {
	var row dbschema.Team
	err := r.db.WithContext(ctx).Where("public_id = ?", publicID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to get team", "4bdf92b1-87a5-48d3-ac8f-0945d8b85aed")
	}
	return row.EtoD(), nil
}

// CreateTeam inserts the row and copies the assigned id back onto the domain
// value — the service needs it immediately to seed the RBAC owner grant.
func (r *PostgresRepository) CreateTeam(ctx context.Context, t *team.Team) error {
	row := dbschema.TeamDtoE(t)
	if err := r.db.WithContext(ctx).Create(row).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to create team", "86c03367-8198-44bc-97ac-a7aa7c0ab2cf")
	}
	t.ID = row.ID
	t.CreatedAt = row.CreatedAt
	t.UpdatedAt = row.UpdatedAt
	return nil
}

func (r *PostgresRepository) UpdateTeam(ctx context.Context, t *team.Team) error {
	if err := r.db.WithContext(ctx).
		Model(&dbschema.Team{}).
		Where("id = ?", t.ID).
		Updates(map[string]any{
			"name":        t.Name,
			"slug":        t.Slug,
			"description": t.Description,
			"updated_at":  gorm.Expr("NOW()"),
		}).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to update team", "57b25c08-71db-44a8-b5b7-31013e18e02e")
	}
	return nil
}

func (r *PostgresRepository) SetTeamArchived(ctx context.Context, id uint, archived bool) error {
	value := map[string]any{"archived_at": nil, "updated_at": gorm.Expr("NOW()")}
	if archived {
		value["archived_at"] = gorm.Expr("NOW()")
	}
	if err := r.db.WithContext(ctx).
		Model(&dbschema.Team{}).
		Where("id = ?", id).
		Updates(value).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to archive team", "993d0549-d361-4de5-930a-9b831b4964ba")
	}
	return nil
}

// DeleteTeam removes the team. team_members rows go with it through the FK's
// ON DELETE CASCADE; the RBAC assignments are purged separately by the service
// before this runs.
func (r *PostgresRepository) DeleteTeam(ctx context.Context, id uint) error {
	if err := r.db.WithContext(ctx).
		Where("id = ?", id).
		Delete(&dbschema.Team{}).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to delete team", "1de868a4-80ad-4480-b0e8-8cfac999195d")
	}
	return nil
}

func (r *PostgresRepository) SetTeamOwner(ctx context.Context, teamID, ownerUserID uint) error {
	if err := r.db.WithContext(ctx).
		Model(&dbschema.Team{}).
		Where("id = ?", teamID).
		Updates(map[string]any{
			"owner_id":   ownerUserID,
			"updated_at": gorm.Expr("NOW()"),
		}).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to set team owner", "cc505ab1-272b-478e-b39c-536923550343")
	}
	return nil
}

// ListTeamMembers joins users so the roster carries identity in one query
// rather than N lookups from the handler.
//
// An INNER JOIN is correct here: team_members.user_id is ON DELETE CASCADE, so
// a row without a live user cannot persist, and excluding soft-deleted users
// matches every other roster in the product (a deactivated account is not a
// member anyone can act on).
func (r *PostgresRepository) ListTeamMembers(ctx context.Context, teamID uint) ([]team.MemberView, error) {
	type row struct {
		dbschema.TeamMember
		Email string
		Name  string
	}
	var rows []row
	if err := r.db.WithContext(ctx).
		Model(&dbschema.TeamMember{}).
		Select("team_members.*, users.email AS email, users.name AS name").
		Joins("JOIN users ON users.id = team_members.user_id AND users.deleted_at IS NULL").
		Where("team_members.team_id = ?", teamID).
		Order("team_members.joined_at ASC").
		Scan(&rows).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to list team members", "c4fe38d5-3f6f-474f-a05d-47eee59c0876")
	}
	out := make([]team.MemberView, 0, len(rows))
	for i := range rows {
		out = append(out, team.MemberView{
			Member: *rows[i].EtoD(),
			Email:  rows[i].Email,
			Name:   rows[i].Name,
		})
	}
	return out, nil
}

// ListTeamsForUser joins the roster to the team rows once, so the member-facing
// picker is one round trip rather than a roster read per team.
func (r *PostgresRepository) ListTeamsForUser(ctx context.Context, organizationID, userID uint) ([]team.UserTeam, error) {
	type row struct {
		dbschema.Team
		MemberRole string
	}
	var rows []row
	err := r.db.WithContext(ctx).
		Table("teams").
		Select("teams.*, team_members.role AS member_role").
		Joins("JOIN team_members ON team_members.team_id = teams.id").
		Where("teams.organization_id = ? AND team_members.user_id = ? AND teams.archived_at IS NULL", organizationID, userID).
		Order("teams.name ASC").
		Scan(&rows).Error
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to list teams for user", "6f1d3a2e-8c4b-4a7e-9d21-0b5c7e8f9a10")
	}
	out := make([]team.UserTeam, 0, len(rows))
	for i := range rows {
		out = append(out, team.UserTeam{Team: *rows[i].EtoD(), Role: team.Role(rows[i].MemberRole)})
	}
	return out, nil
}

// GetTeamMembership returns (nil, nil) when the user is not on the team.
func (r *PostgresRepository) GetTeamMembership(ctx context.Context, teamID, userID uint) (*team.Member, error) {
	var row dbschema.TeamMember
	err := r.db.WithContext(ctx).
		Where("team_id = ? AND user_id = ?", teamID, userID).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to get team membership", "b498c451-4952-421f-8356-aee45c0edd10")
	}
	return row.EtoD(), nil
}

// UpsertTeamMember inserts or re-roles a membership, keyed on the
// (team_id, user_id) unique index so a concurrent add cannot duplicate a row.
//
// The re-role path carries the existing primary key, and that is safe rather
// than an oversight. A pkey conflict would only escape the ON CONFLICT arbiter
// if it named a DIFFERENT row than the arbiter match — but the service reads
// the existing member by (team_id, user_id) and copies that row's id, so the
// two always identify the same row and DO UPDATE resolves it. Carrying the id
// also avoids burning a sequence value on every re-role, which dropping it
// would do: nextval is evaluated before the conflict is detected.
func (r *PostgresRepository) UpsertTeamMember(ctx context.Context, m *team.Member) error {
	row := dbschema.TeamMemberDtoE(m)
	if err := r.db.WithContext(ctx).
		Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "team_id"}, {Name: "user_id"}},
			DoUpdates: clause.Assignments(map[string]any{"role": row.Role, "updated_at": gorm.Expr("NOW()")}),
		}).
		Create(row).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to upsert team member", "d6e413c5-7824-4799-866d-db57537addc2")
	}
	m.ID = row.ID
	return nil
}

func (r *PostgresRepository) RemoveTeamMember(ctx context.Context, teamID, userID uint) error {
	if err := r.db.WithContext(ctx).
		Where("team_id = ? AND user_id = ?", teamID, userID).
		Delete(&dbschema.TeamMember{}).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to remove team member", "bb403d42-a6c3-4fd1-89dc-a48d021a5428")
	}
	return nil
}

// CountMembersByTeam counts members for many teams at once. One grouped query
// replaces the per-team roster reads the list view used to issue.
func (r *PostgresRepository) CountMembersByTeam(ctx context.Context, teamIDs []uint) (map[uint]int, error) {
	out := make(map[uint]int, len(teamIDs))
	if len(teamIDs) == 0 {
		return out, nil
	}
	type row struct {
		TeamID uint
		Total  int
	}
	var rows []row
	if err := r.db.WithContext(ctx).
		Model(&dbschema.TeamMember{}).
		Select("team_members.team_id AS team_id, count(*) AS total").
		Joins("JOIN users ON users.id = team_members.user_id AND users.deleted_at IS NULL").
		Where("team_members.team_id IN ?", teamIDs).
		Group("team_members.team_id").
		Scan(&rows).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to count team members", "920925dc-ad54-4321-b423-9911d4fdba0e")
	}
	for _, x := range rows {
		out[x.TeamID] = x.Total
	}
	return out, nil
}

func (r *PostgresRepository) CountTeamMembersWithRole(ctx context.Context, teamID uint, role team.Role) (int64, error) {
	var count int64
	if err := r.db.WithContext(ctx).
		Model(&dbschema.TeamMember{}).
		Where("team_id = ? AND role = ?", teamID, string(role)).
		Count(&count).Error; err != nil {
		return 0, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to count team members", "fb87369c-9782-4679-b2a1-0ab7d67f133c")
	}
	return count, nil
}
