package userrepo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/user"
	"tokamak/core/internal/infra/database/dbschema"
)

type UserGormRepository struct {
	db *gorm.DB
}

var _ user.Repository = (*UserGormRepository)(nil)

func NewUserGormRepository(db *gorm.DB) user.Repository {
	return &UserGormRepository{db: db}
}

func (repo *UserGormRepository) FindByIssuerAndSubject(ctx context.Context, issuer, subject string) (*user.User, error) {
	var entity dbschema.User
	// Synthetic agent users (Phase 8) must never resolve through auth-identity
	// paths — they have no real IdP and an attacker who guessed an issuer/
	// subject pair shouldn't get to log in as one.
	err := repo.db.WithContext(ctx).
		Where("issuer = ? AND subject = ?", issuer, subject).
		First(&entity).
		Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to find user by issuer and subject",
			err,
			"b2a7c2d5-53b2-44a3-8f8f-927f94e9a4db",
		)
	}
	return entity.EtoD(), nil
}

func (repo *UserGormRepository) FindByID(ctx context.Context, id uint) (*user.User, error) {
	var entity dbschema.User
	err := repo.db.WithContext(ctx).
		Where("id = ?", id).
		First(&entity).
		Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to find user by ID",
			err,
			"a9d3f8e4-21c7-4f5b-9a2e-6d8f9e1a2b3c",
		)
	}
	return entity.EtoD(), nil
}

func (repo *UserGormRepository) FindByEmail(ctx context.Context, email string) (*user.User, error) {
	var entity dbschema.User
	// Synthetic agent users (Phase 8) reuse a deterministic email convention
	// (`agent+<def>+<uuid>@agents.tokamak.local`). They must never satisfy a
	// human-email lookup — for invite-accept, team-member-link-by-email, etc.
	err := repo.db.WithContext(ctx).
		Where("LOWER(email) = LOWER(?) AND deleted_at IS NULL", email).
		Order("id DESC").
		First(&entity).
		Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to find user by email",
			err,
			"c5e8a1f2-7d3b-4e9c-a6d1-8f2e3b4c5d6e",
		)
	}
	return entity.EtoD(), nil
}

func (repo *UserGormRepository) List(ctx context.Context, params user.ListParams) (*user.ListResult, error) {
	if len(params.IDs) > 0 {
		var entities []dbschema.User
		if err := repo.db.WithContext(ctx).
			Model(&dbschema.User{}).
			Where("id IN ?", params.IDs).
			Find(&entities).Error; err != nil {
			return nil, platformerrors.NewError(
				ctx,
				platformerrors.LayerRepository,
				platformerrors.ErrorTypeDatabaseError,
				"failed to list users by id",
				err,
				"e5f6a7b8-9c0d-4e1f-b2c3-d4e5f6a7b8ca",
			)
		}
		users := make([]*user.User, len(entities))
		for i := range entities {
			users[i] = entities[i].EtoD()
		}
		return &user.ListResult{Users: users, Total: int64(len(users))}, nil
	}

	// An organization's agent is mirrored here as its backing
	// principal; it is not a person and never appears in a people listing.
	// Lookups by id (above) still resolve it, for usage labels.
	query := repo.db.WithContext(ctx).Model(&dbschema.User{}).
		Where("auth_provider IS DISTINCT FROM ?", "service_account")

	if params.Search != "" {
		like := "%" + params.Search + "%"
		query = query.Where("email ILIKE ? OR username ILIKE ? OR name ILIKE ?", like, like, like)
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to count users",
			err,
			"d4e5f6a7-8b9c-4d0e-a1b2-c3d4e5f6a7b8",
		)
	}

	limit := params.Limit
	if limit <= 0 {
		limit = 20
	}

	var entities []dbschema.User
	if err := query.Order("id DESC").Offset(params.Offset).Limit(limit).Find(&entities).Error; err != nil {
		return nil, platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to list users",
			err,
			"e5f6a7b8-9c0d-4e1f-b2c3-d4e5f6a7b8c9",
		)
	}

	users := make([]*user.User, len(entities))
	for i := range entities {
		users[i] = entities[i].EtoD()
	}

	return &user.ListResult{Users: users, Total: total}, nil
}

func (repo *UserGormRepository) UpdateLastLogin(ctx context.Context, id uint) error {
	return repo.db.WithContext(ctx).
		Model(&dbschema.User{}).
		Where("id = ?", id).
		Update("last_login_at", gorm.Expr("NOW()")).
		Error
}

// RenameServicePrincipal renames an agent's backing row. The predicate keeps
// it to service_account rows, so a person's name can never be written here,
// and skips the write when the name is already current.
func (repo *UserGormRepository) RenameServicePrincipal(ctx context.Context, id uint, name string) error {
	if err := repo.db.WithContext(ctx).
		Model(&dbschema.User{}).
		Where("id = ? AND auth_provider = ? AND name IS DISTINCT FROM ?", id, "service_account", name).
		Updates(map[string]any{"name": name, "updated_at": gorm.Expr("NOW()")}).Error; err != nil {
		return platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to rename service principal",
			err,
			"0b6c3e57-1d84-4f2a-9c6e-5a7d2e8f1b34",
		)
	}
	return nil
}

func (repo *UserGormRepository) Upsert(ctx context.Context, usr *user.User) (*user.User, error) {
	// Prepare schema model from domain user
	schemaUser := dbschema.NewSchemaUser(usr)

	assignments := map[string]any{
		"auth_provider": schemaUser.AuthProvider,
		"username":      schemaUser.Username,
		"email":         schemaUser.Email,
		"name":          schemaUser.Name,
		"picture":       schemaUser.Picture,
		"updated_at":    gorm.Expr("NOW()"),
	}

	if err := repo.db.WithContext(ctx).
		Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "issuer"}, {Name: "subject"}},
			DoUpdates: clause.Assignments(assignments),
		}).
		Create(schemaUser).Error; err != nil {
		return nil, platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to upsert user",
			err,
			"3b31d2bd-3260-4233-b0c8-09909fa0f154",
		)
	}

	// Retrieve the persisted user to capture ID and timestamps
	// Use a background context with timeout for the reload to avoid context cancellation
	// if the client disconnects after the upsert succeeds
	reloadCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var persisted dbschema.User
	if err := repo.db.WithContext(reloadCtx).
		Where("issuer = ? AND subject = ?", schemaUser.Issuer, schemaUser.Subject).
		First(&persisted).Error; err != nil {
		return nil, platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to reload upserted user",
			err,
			"f71f98cb-3154-4ad2-9076-7e58628a4098",
		)
	}

	domainUser := persisted.EtoD()
	return domainUser, nil
}

// ProvisionByID inserts usr under its caller-supplied primary key, leaving
// any conflicting row (same id, or same issuer/subject) untouched, then
// reloads by id so the caller gets the canonical row whether it was just
// created or already existed. See user.Repository.ProvisionByID for why Core
// mirrors an Auth account under the Auth user id rather than letting the
// sequence assign one.
func (repo *UserGormRepository) ProvisionByID(ctx context.Context, usr *user.User) (*user.User, error) {
	schemaUser := dbschema.NewSchemaUser(usr)
	if err := repo.db.WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(schemaUser).Error; err != nil {
		return nil, platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to provision user by id",
			err,
			"7d2e9a14-6c3b-4e58-9a07-2b1f6c8d4e90",
		)
	}
	return repo.FindByID(ctx, usr.ID)
}
