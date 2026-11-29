package teamrepo

import (
	"context"
	"errors"

	"github.com/lib/pq"
	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/team"
	"tokamak/core/internal/infra/database/dbschema"
)

// SetTeamParent re-parents a team and rewrites the ancestor chain of its whole
// subtree in one transaction. The rows are locked FOR UPDATE first so
// two concurrent moves of overlapping subtrees serialize instead of
// interleaving their ancestor rewrites.
func (r *PostgresRepository) SetTeamParent(ctx context.Context, teamID uint, parentID *uint, ancestorsByTeam map[uint][]uint) error {
	ids := make([]uint, 0, len(ancestorsByTeam)+1)
	ids = append(ids, teamID)
	for id := range ancestorsByTeam {
		if id != teamID {
			ids = append(ids, id)
		}
	}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locked []dbschema.Team
		if err := tx.Raw("SELECT id FROM teams WHERE id IN ? FOR UPDATE", ids).Scan(&locked).Error; err != nil {
			return err
		}
		if err := tx.Model(&dbschema.Team{}).Where("id = ?", teamID).
			Updates(map[string]any{"parent_team_id": parentID, "updated_at": gorm.Expr("NOW()")}).Error; err != nil {
			return err
		}
		for id, ancestors := range ancestorsByTeam {
			if err := tx.Model(&dbschema.Team{}).Where("id = ?", id).
				Updates(map[string]any{"ancestor_ids": ancestorsToRow(ancestors), "updated_at": gorm.Expr("NOW()")}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to move team", "4f0c2a6e-9b1d-4e8a-a7c3-2d5b6e7f8091")
	}
	return nil
}

// ancestorsToRow encodes the chain as a bigint[]; pq.Int64Array is a
// driver.Valuer, which a plain []int64 is not.
func ancestorsToRow(a []uint) pq.Int64Array {
	out := make(pq.Int64Array, 0, len(a))
	for _, v := range a {
		out = append(out, int64(v)) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	}
	return out
}

func (r *PostgresRepository) SetTeamKind(ctx context.Context, teamID, kindID uint) error {
	if err := r.db.WithContext(ctx).Model(&dbschema.Team{}).Where("id = ?", teamID).
		Updates(map[string]any{"kind_id": kindID, "updated_at": gorm.Expr("NOW()")}).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to set team kind", "6a7b8c9d-0e1f-4a2b-9c3d-4e5f6a7b8c02")
	}
	return nil
}

// CountDistinctMembers counts distinct live users across the teams.
func (r *PostgresRepository) CountDistinctMembers(ctx context.Context, teamIDs []uint) (int, error) {
	if len(teamIDs) == 0 {
		return 0, nil
	}
	var n int64
	if err := r.db.WithContext(ctx).
		Model(&dbschema.TeamMember{}).
		Joins("JOIN users ON users.id = team_members.user_id AND users.deleted_at IS NULL").
		Where("team_members.team_id IN ?", teamIDs).
		Distinct("team_members.user_id").
		Count(&n).Error; err != nil {
		return 0, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to count members", "8d9e0f1a-2b3c-4d4e-8f5a-6b7c8d9e0f13")
	}
	return int(n), nil
}

// ListTeamMembersMany is ListTeamMembers over several teams at once.
func (r *PostgresRepository) ListTeamMembersMany(ctx context.Context, teamIDs []uint) ([]team.MemberView, error) {
	if len(teamIDs) == 0 {
		return []team.MemberView{}, nil
	}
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
		Where("team_members.team_id IN ?", teamIDs).
		Order("team_members.team_id ASC, team_members.joined_at ASC").
		Scan(&rows).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to list team members", "0f1a2b3c-4d5e-4f6a-8b7c-8d9e0f1a2b24")
	}
	out := make([]team.MemberView, 0, len(rows))
	for i := range rows {
		out = append(out, team.MemberView{Member: *rows[i].EtoD(), Email: rows[i].Email, Name: rows[i].Name})
	}
	return out, nil
}

// --- kinds ------------------------------------------------------------------

func (r *PostgresRepository) ListKinds(ctx context.Context, organizationID uint, includeArchived bool) ([]team.Kind, error) {
	var rows []dbschema.TeamKind
	q := r.db.WithContext(ctx).Where("organization_id IS NULL OR organization_id = ?", organizationID)
	if !includeArchived {
		q = q.Where("archived_at IS NULL")
	}
	if err := q.Order("sort_order ASC, label ASC, id ASC").Find(&rows).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to list team kinds", "2b3c4d5e-6f7a-4b8c-9d0e-1f2a3b4c5d35")
	}
	out := make([]team.Kind, 0, len(rows))
	for i := range rows {
		out = append(out, *rows[i].EtoD())
	}
	return out, nil
}

func (r *PostgresRepository) GetKindByID(ctx context.Context, id uint) (*team.Kind, error) {
	var row dbschema.TeamKind
	err := r.db.WithContext(ctx).Where("id = ?", id).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to get team kind", "4d5e6f7a-8b9c-4d0e-8f1a-2b3c4d5e6f46")
	}
	return row.EtoD(), nil
}

// GetKindByKey resolves a key against the organization's own kinds first,
// then the system ones, so an organization may shadow a system label.
func (r *PostgresRepository) GetKindByKey(ctx context.Context, organizationID uint, key string) (*team.Kind, error) {
	var row dbschema.TeamKind
	err := r.db.WithContext(ctx).
		Where("key = ? AND (organization_id = ? OR organization_id IS NULL)", key, organizationID).
		Order("organization_id NULLS LAST").
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to get team kind", "6f7a8b9c-0d1e-4f2a-8b3c-4d5e6f7a8b57")
	}
	return row.EtoD(), nil
}

func (r *PostgresRepository) CreateKind(ctx context.Context, k *team.Kind) error {
	row := dbschema.TeamKindDtoE(k)
	if err := r.db.WithContext(ctx).Create(row).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to create team kind", "8b9c0d1e-2f3a-4b4c-8d5e-6f7a8b9c0d68")
	}
	k.ID = row.ID
	k.CreatedAt = row.CreatedAt
	k.UpdatedAt = row.UpdatedAt
	return nil
}

func (r *PostgresRepository) UpdateKind(ctx context.Context, k *team.Kind) error {
	if err := r.db.WithContext(ctx).Model(&dbschema.TeamKind{}).Where("id = ?", k.ID).
		Updates(map[string]any{"label": k.Label, "description": k.Description, "sort_order": k.SortOrder, "updated_at": gorm.Expr("NOW()")}).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to update team kind", "0d1e2f3a-4b5c-4d6e-8f7a-8b9c0d1e2f79")
	}
	return nil
}

func (r *PostgresRepository) SetKindArchived(ctx context.Context, id uint, archived bool) error {
	value := map[string]any{"archived_at": nil, "updated_at": gorm.Expr("NOW()")}
	if archived {
		value["archived_at"] = gorm.Expr("NOW()")
	}
	if err := r.db.WithContext(ctx).Model(&dbschema.TeamKind{}).Where("id = ?", id).Updates(value).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to archive team kind", "2f3a4b5c-6d7e-4f8a-8b9c-0d1e2f3a4b80")
	}
	return nil
}

func (r *PostgresRepository) CountTeamsWithKind(ctx context.Context, kindID uint) (int64, error) {
	var n int64
	if err := r.db.WithContext(ctx).Model(&dbschema.Team{}).
		Where("kind_id = ? AND archived_at IS NULL", kindID).Count(&n).Error; err != nil {
		return 0, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to count teams by kind", "4b5c6d7e-8f9a-4b0c-8d1e-2f3a4b5c6d91")
	}
	return n, nil
}
