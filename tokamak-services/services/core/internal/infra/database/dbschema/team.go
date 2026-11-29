package dbschema

import (
	"time"

	"github.com/lib/pq"

	"tokamak/core/internal/domain/team"
)

// Team mirrors {{SCHEMA}}.teams.
//
// Not the dropped pm_teams: this is an organization's grouping of its own
// members. See the team domain package for why the distinction matters.
//
// uq_teams_org_slug is deliberately NOT declared as a GORM uniqueIndex tag.
// The schema creates it PARTIAL (`WHERE archived_at IS NULL`) so an
// archived team releases its name; a GORM tag would describe a full unique
// index and auto-migrate could add a second, stricter one alongside it.
// Migrations own the DDL here (R6).
type Team struct {
	ID             uint   `gorm:"primarykey"`
	PublicID       string `gorm:"size:32;not null;uniqueIndex"`
	OrganizationID uint   `gorm:"not null;index"`
	Name           string `gorm:"size:255;not null"`
	Slug           string `gorm:"size:100;not null"`
	Description    string `gorm:"type:text;not null;default:''"`
	// OwnerID / CreatedBy are nullable: both FKs are ON DELETE SET NULL, so
	// deleting the user orphans the team rather than cascading it away.
	//
	// No index tag on owner_id: the schema creates none, and nothing
	// queries teams BY owner (the org-leave cascade lists an org's teams and
	// compares in Go). Migrations are the schema source of truth here, so a
	// tag describing an index that does not exist is just misleading.
	OwnerID    *uint      `gorm:"column:owner_id"`
	CreatedBy  *uint      `gorm:"column:created_by"`
	ArchivedAt *time.Time `gorm:"column:archived_at;type:timestamptz;index"`
	CreatedAt  time.Time  `gorm:"not null;autoCreateTime"`
	UpdatedAt  time.Time  `gorm:"not null;autoUpdateTime"`

	// Hierarchy. No uniqueIndex tag for uq_teams_parent_slug either:
	// it is partial and uses COALESCE, which GORM cannot describe.
	ParentTeamID *uint         `gorm:"column:parent_team_id"`
	KindID       uint          `gorm:"column:kind_id;not null"`
	AncestorIDs  pq.Int64Array `gorm:"column:ancestor_ids;type:bigint[];not null;default:'{}'"`
}

func (Team) TableName() string { return "teams" }

func ancestorsToDomain(a pq.Int64Array) []uint {
	out := make([]uint, 0, len(a))
	for _, v := range a {
		out = append(out, uint(v)) //nolint:gosec // G115: database IDs are non-negative identity values
	}
	return out
}

func ancestorsToRow(a []uint) pq.Int64Array {
	out := make(pq.Int64Array, 0, len(a))
	for _, v := range a {
		out = append(out, int64(v)) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	}
	return out
}

func (t *Team) EtoD() *team.Team {
	return &team.Team{
		ID:             t.ID,
		PublicID:       t.PublicID,
		OrganizationID: t.OrganizationID,
		Name:           t.Name,
		Slug:           t.Slug,
		Description:    t.Description,
		OwnerID:        t.OwnerID,
		CreatedBy:      t.CreatedBy,
		ArchivedAt:     t.ArchivedAt,
		CreatedAt:      t.CreatedAt,
		UpdatedAt:      t.UpdatedAt,
		ParentID:       t.ParentTeamID,
		KindID:         t.KindID,
		AncestorIDs:    ancestorsToDomain(t.AncestorIDs),
	}
}

// DtoE converts a domain team to its row. CreatedAt/UpdatedAt are left to
// GORM's autoCreateTime/autoUpdateTime.
func TeamDtoE(t *team.Team) *Team {
	if t == nil {
		return nil
	}
	return &Team{
		ID:             t.ID,
		PublicID:       t.PublicID,
		OrganizationID: t.OrganizationID,
		Name:           t.Name,
		Slug:           t.Slug,
		Description:    t.Description,
		OwnerID:        t.OwnerID,
		CreatedBy:      t.CreatedBy,
		ArchivedAt:     t.ArchivedAt,
		ParentTeamID:   t.ParentID,
		KindID:         t.KindID,
		AncestorIDs:    ancestorsToRow(t.AncestorIDs),
	}
}

// TeamKind mirrors {{SCHEMA}}.team_kinds: the
// table-driven label a team carries. organization_id NULL is a system kind.
type TeamKind struct {
	ID             uint       `gorm:"primarykey"`
	OrganizationID *uint      `gorm:"column:organization_id;index"`
	Key            string     `gorm:"size:40;not null"`
	Label          string     `gorm:"size:80;not null"`
	Description    string     `gorm:"type:text;not null;default:''"`
	SortOrder      int        `gorm:"not null;default:100"`
	ArchivedAt     *time.Time `gorm:"column:archived_at;type:timestamptz"`
	CreatedAt      time.Time  `gorm:"not null;autoCreateTime"`
	UpdatedAt      time.Time  `gorm:"not null;autoUpdateTime"`
}

func (TeamKind) TableName() string { return "team_kinds" }

func (k *TeamKind) EtoD() *team.Kind {
	return &team.Kind{
		ID: k.ID, OrganizationID: k.OrganizationID, Key: k.Key, Label: k.Label,
		Description: k.Description, SortOrder: k.SortOrder, ArchivedAt: k.ArchivedAt,
		CreatedAt: k.CreatedAt, UpdatedAt: k.UpdatedAt,
	}
}

func TeamKindDtoE(k *team.Kind) *TeamKind {
	if k == nil {
		return nil
	}
	return &TeamKind{
		ID: k.ID, OrganizationID: k.OrganizationID, Key: k.Key, Label: k.Label,
		Description: k.Description, SortOrder: k.SortOrder, ArchivedAt: k.ArchivedAt,
	}
}

// TeamMember mirrors {{SCHEMA}}.team_members.
type TeamMember struct {
	ID        uint      `gorm:"primarykey"`
	PublicID  string    `gorm:"size:32;not null;uniqueIndex"`
	TeamID    uint      `gorm:"not null;uniqueIndex:uq_team_member"`
	UserID    uint      `gorm:"not null;uniqueIndex:uq_team_member;index"`
	Role      string    `gorm:"size:20;not null;default:'member'"`
	JoinedAt  time.Time `gorm:"not null;default:now()"`
	CreatedAt time.Time `gorm:"not null;autoCreateTime"`
	UpdatedAt time.Time `gorm:"not null;autoUpdateTime"`
}

func (TeamMember) TableName() string { return "team_members" }

func (m *TeamMember) EtoD() *team.Member {
	return &team.Member{
		ID:        m.ID,
		PublicID:  m.PublicID,
		TeamID:    m.TeamID,
		UserID:    m.UserID,
		Role:      team.Role(m.Role),
		JoinedAt:  m.JoinedAt,
		CreatedAt: m.CreatedAt,
		UpdatedAt: m.UpdatedAt,
	}
}

func TeamMemberDtoE(m *team.Member) *TeamMember {
	if m == nil {
		return nil
	}
	return &TeamMember{
		ID:       m.ID,
		PublicID: m.PublicID,
		TeamID:   m.TeamID,
		UserID:   m.UserID,
		Role:     string(m.Role),
		JoinedAt: m.JoinedAt,
	}
}
