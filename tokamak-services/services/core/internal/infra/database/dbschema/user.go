package dbschema

import (
	"time"

	"tokamak/core/internal/domain/user"
	"tokamak/core/internal/infra/database"
)

func init() {
	database.RegisterSchemaForAutoMigrate(User{})
}

// User represents the persisted user schema tied to an external identity provider.
type User struct {
	BaseModel
	AuthProvider   string     `gorm:"type:varchar(50);not null;default:'github'"`
	Issuer         string     `gorm:"type:varchar(255);not null;uniqueIndex:ux_users_issuer_subject"`
	Subject        string     `gorm:"type:varchar(255);not null;uniqueIndex:ux_users_issuer_subject"`
	Username       *string    `gorm:"type:varchar(150)"`
	Email          *string    `gorm:"type:varchar(320)"`
	Name           *string    `gorm:"type:varchar(255)"`
	Picture        *string    `gorm:"type:varchar(512)"`
	LastLoginAt    *time.Time `gorm:"column:last_login_at"`
}

// NewSchemaUser converts a domain user into a schema instance.
func NewSchemaUser(u *user.User) *User {
	if u == nil {
		return nil
	}

	return &User{
		BaseModel: BaseModel{
			ID:        u.ID,
			CreatedAt: u.CreatedAt,
			UpdatedAt: u.UpdatedAt,
		},
		AuthProvider:   u.AuthProvider,
		Issuer:         u.Issuer,
		Subject:        u.Subject,
		Username:       u.Username,
		Email:          u.Email,
		Name:           u.Name,
		Picture:        u.Picture,
		LastLoginAt:    u.LastLoginAt,
	}
}

// EtoD converts a schema user back to the domain representation.
func (u *User) EtoD() *user.User {
	if u == nil {
		return nil
	}

	return &user.User{
		ID:             u.ID,
		AuthProvider:   u.AuthProvider,
		Issuer:         u.Issuer,
		Subject:        u.Subject,
		Username:       u.Username,
		Email:          u.Email,
		Name:           u.Name,
		Picture:        u.Picture,
		LastLoginAt:    u.LastLoginAt,
		CreatedAt:      u.CreatedAt,
		UpdatedAt:      u.UpdatedAt,
	}
}
