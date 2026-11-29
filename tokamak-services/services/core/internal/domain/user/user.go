// Package user provides user domain models and behaviors.
package user

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog/log"
)

// User models an application user resolved from an external identity provider.
type User struct {
	ID             uint
	AuthProvider   string
	Issuer         string
	Subject        string
	Username       *string
	Email          *string
	Name           *string
	Picture        *string
	LastLoginAt    *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// Identity encapsulates the externally provided identity attributes.
type Identity struct {
	Provider string
	Issuer   string
	Subject  string
	Username *string
	Email    *string
	Name     *string
	Picture  *string
}

// ListParams holds parameters for listing users.
//
// IDs constrains the result to the given user ids. When IDs is non-empty
// Limit/Offset/Search are ignored and the repository returns only those
// rows that exist (missing ids are silently dropped). Total reflects the
// returned slice length, not a paged total.
type ListParams struct {
	Limit  int
	Offset int
	Search string
	IDs    []uint
}

// ListResult holds a page of users and the total count.
type ListResult struct {
	Users []*User
	Total int64
}

// Repository defines storage operations for users.
type Repository interface {
	FindByIssuerAndSubject(ctx context.Context, issuer, subject string) (*User, error)
	FindByID(ctx context.Context, id uint) (*User, error)
	FindByEmail(ctx context.Context, email string) (*User, error)
	List(ctx context.Context, params ListParams) (*ListResult, error)
	Upsert(ctx context.Context, user *User) (*User, error)
	// ProvisionByID inserts a user row under a caller-supplied primary key
	// (the auth-service user id a gateway delegation carries as `sub`),
	// idempotently. Unlike Upsert (which keys on issuer/subject and lets the
	// DB assign the id), this mirrors an already-provisioned auth account
	// into Core under the SAME id so delegated tokens resolve via FindByID.
	// No-op when the id already exists; returns the persisted row either way.
	ProvisionByID(ctx context.Context, user *User) (*User, error)
	UpdateLastLogin(ctx context.Context, id uint) error
	// RenameServicePrincipal sets an agent's backing row's display name. It
	// touches only service_account rows and writes only when the name
	// differs, so calling it on every agent request is cheap.
	RenameServicePrincipal(ctx context.Context, id uint, name string) error
}

// ErrInvalidIdentity indicates missing issuer or subject on the identity payload.
var ErrInvalidIdentity = errors.New("invalid identity: issuer and subject are required")

// PostUpsertHook is a best-effort callback fired after EnsureUser persists a
// user. Used to keep denormalized snapshots elsewhere (e.g. pm_team_members
// display_name/email) in step with the canonical row in `users`. Errors are
// logged but do not fail the upsert — the canonical write has already
// landed.
type PostUpsertHook func(ctx context.Context, u *User) error

// Service persists and resolves users from external identities.
type Service struct {
	repo               Repository
	postUpsertHooks    []PostUpsertHook
	principalRegistrar PrincipalRegistrar // optional; nil mints core-local agent ids (tests)
}

// NewService constructs a Service with required dependencies.
func NewService(repo Repository) *Service {
	return &Service{repo: repo}
}

// AddPostUpsertHook registers a best-effort callback fired after every
// successful EnsureUser. Wire registers the team-member denormalization
// syncer this way so the user package doesn't depend on team internals.
func (s *Service) AddPostUpsertHook(hook PostUpsertHook) {
	if hook == nil {
		return
	}
	s.postUpsertHooks = append(s.postUpsertHooks, hook)
}

// EnsureUser persists the given identity and returns the internal user record.
func (s *Service) EnsureUser(ctx context.Context, identity Identity) (*User, error) {
	if identity.Issuer == "" || identity.Subject == "" {
		return nil, ErrInvalidIdentity
	}

	authProvider := identity.Provider
	if authProvider == "" {
		authProvider = "github"
	}

	user := &User{
		AuthProvider: authProvider,
		Issuer:       identity.Issuer,
		Subject:      identity.Subject,
		Username:     identity.Username,
		Email:        identity.Email,
		Name:         identity.Name,
		Picture:      identity.Picture,
	}

	persisted, err := s.repo.Upsert(ctx, user)
	if err != nil || persisted == nil {
		return persisted, err
	}

	s.firePostUpsertHooks(ctx, persisted)
	return persisted, nil
}

// firePostUpsertHooks runs the registered hooks best-effort: the canonical
// users row has already landed, so a hook failure (denorm sync, RBAC mirror,
// team-link, org enroll) is logged but never fails the caller's login/
// provision path.
func (s *Service) firePostUpsertHooks(ctx context.Context, u *User) {
	for _, hook := range s.postUpsertHooks {
		if hookErr := hook(ctx, u); hookErr != nil {
			log.Warn().Err(hookErr).Uint("user_id", u.ID).Msg("[user-service] post-upsert hook failed")
		}
	}
}

// ProvisionByID mirrors an already-authenticated account into Core under the
// supplied id — the auth-service user id that gateway delegations carry as
// their `sub`. Core's users table is a separate id space from Auth's, so a
// freshly-provisioned Auth account has no Core row and a delegated token's
// FindByID(sub) misses; creating the row under that id makes this and
// subsequent delegated calls resolve. issuer/subject are provisioning
// placeholders the caller supplies (the delegation does not carry the
// upstream IdP identity) — email is the meaningful field. No-op when the id
// already exists; returns the persisted row.
func (s *Service) ProvisionByID(ctx context.Context, u *User) (*User, error) {
	if u == nil || u.ID == 0 || u.Issuer == "" || u.Subject == "" {
		return nil, ErrInvalidIdentity
	}
	if u.AuthProvider == "" {
		u.AuthProvider = "keycloak"
	}
	persisted, err := s.repo.ProvisionByID(ctx, u)
	if err != nil || persisted == nil {
		return persisted, err
	}
	// Self-healed accounts must run the same post-upsert hooks as EnsureUser
	// (team-link by email, org enroll, RBAC platform-member). This is the only
	// reachable materialization point for new SSO users — /auth/post-login is
	// gateway-shadowed and never runs.
	s.firePostUpsertHooks(ctx, persisted)
	return persisted, nil
}

// ProvisionServicePrincipalByID mirrors an agent's backing principal (from auth) into Core under its auth id. Unlike ProvisionByID it
// fires NO post-upsert hooks: those bootstrap a person (personal org, team
// links by email, platform membership), and an agent is none of that.
func (s *Service) ProvisionServicePrincipalByID(ctx context.Context, u *User) (*User, error) {
	if u == nil || u.ID == 0 || u.Issuer == "" || u.Subject == "" {
		return nil, ErrInvalidIdentity
	}
	u.AuthProvider = "service_account"
	return s.repo.ProvisionByID(ctx, u)
}

// SyncServicePrincipalName keeps an agent's backing row named after the agent
// (auth's service_accounts.name, carried on the agent key's delegation). Core
// labels the agent's usage with users.name, so a row first mirrored under its
// sa_… id, or an agent renamed since, is corrected here. Only service rows
// are touched and only when the name differs; an empty name is a no-op.
func (s *Service) SyncServicePrincipalName(ctx context.Context, u *User, name string) error {
	if u == nil || u.AuthProvider != "service_account" || name == "" {
		return nil
	}
	if u.Name != nil && *u.Name == name {
		return nil
	}
	if err := s.repo.RenameServicePrincipal(ctx, u.ID, name); err != nil {
		return err
	}
	u.Name = &name
	return nil
}

// GetByID retrieves a user by internal ID.
func (s *Service) GetByID(ctx context.Context, id uint) (*User, error) {
	return s.repo.FindByID(ctx, id)
}

// GetByIssuerAndSubject retrieves a user by issuer and subject (e.g., Keycloak UUID).
func (s *Service) GetByIssuerAndSubject(ctx context.Context, issuer, subject string) (*User, error) {
	return s.repo.FindByIssuerAndSubject(ctx, issuer, subject)
}

// List retrieves a paginated list of users with optional search.
func (s *Service) List(ctx context.Context, params ListParams) (*ListResult, error) {
	return s.repo.List(ctx, params)
}

// FindByEmail retrieves a user by email address.
func (s *Service) FindByEmail(ctx context.Context, email string) (*User, error) {
	return s.repo.FindByEmail(ctx, email)
}

// UpdateLastLogin records the current time as the user's last login.
func (s *Service) UpdateLastLogin(ctx context.Context, id uint) error {
	return s.repo.UpdateLastLogin(ctx, id)
}

// PrincipalRegistrar mints principal identities in the auth service — the
// owner of ALL principal ids. Implemented by the auth HTTP client; tests
// pass nil (agents then mint a core-local id, matching the legacy
// behavior, which keeps unit tests infrastructure-free).
type PrincipalRegistrar interface {
	RegisterPrincipal(ctx context.Context, identity Identity) (uint, error)
}

// SetPrincipalRegistrar wires the auth registrar onto an existing service
// (setter to keep the Wire DI graph acyclic).
func (s *Service) SetPrincipalRegistrar(r PrincipalRegistrar) {
	if s != nil {
		s.principalRegistrar = r
	}
}
