package application

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/serviceaccount"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

// ServiceAccountRepository is what the agent service needs from the store.
type ServiceAccountRepository interface {
	ListServiceAccounts(ctx context.Context, orgID int64) ([]serviceaccount.Account, error)
	GetServiceAccount(ctx context.Context, orgID int64, publicID string) (serviceaccount.Account, error)
	TeamInOrganization(ctx context.Context, orgID, teamID int64) (bool, error)
	TeamsInOrganization(ctx context.Context, orgID int64, teamIDs []int64) ([]int64, error)
	OrganizationBillingSubject(ctx context.Context, orgID int64) (string, error)
	CreateServiceAccount(ctx context.Context, p authpostgres.CreateServiceAccountParams) (serviceaccount.Account, apikey.Key, error)
	UpdateServiceAccount(ctx context.Context, orgID int64, publicID string, upd authpostgres.ServiceAccountUpdate, actorID int64) (serviceaccount.Account, error)
	SetServiceAccountDisabled(ctx context.Context, orgID int64, publicID string, disabled bool, actorID int64) (serviceaccount.Account, error)
	DeleteServiceAccount(ctx context.Context, orgID int64, publicID string, actorID int64) error
	ListServiceAccountKeys(ctx context.Context, accountID int64) ([]apikey.Key, error)
	CreateServiceAccountKey(ctx context.Context, key apikey.Key) (apikey.Key, error)
	RevokeServiceAccountKey(ctx context.Context, accountID int64, keyID string, actorID int64) error
	ListServiceAccountActivity(ctx context.Context, accountID int64) ([]authpostgres.ServiceAccountEvent, error)
}

// ServiceAccountService runs the agent lifecycle. Key material
// comes from the API key service so an agent key has exactly the shape,
// prefix and TTL ceiling of every other key.
//
// Every write, and the manager-only reads (keys, activity), takes the
// caller's serviceaccount.Authority and refuses an agent whose owner it does
// not reach: organization agents need org owner/admin, a team's agents need
// that team's owner/admin or org owner/admin. Listing and reading one agent
// stay open to every member; the HTTP layer gates those on org.members.view.
type ServiceAccountService struct {
	repo ServiceAccountRepository
	keys *APIKeyService
	now  func() time.Time
}

func NewServiceAccountService(repo ServiceAccountRepository, keys *APIKeyService) *ServiceAccountService {
	return &ServiceAccountService{repo: repo, keys: keys, now: time.Now}
}

// CreateServiceAccountInput is the create request after HTTP decoding.
type CreateServiceAccountInput struct {
	OrganizationID int64
	ActorID        int64
	// Authority is the actor's standing in OrganizationID; it must reach
	// TeamID (0 = an organization-owned agent).
	Authority   serviceaccount.Authority
	Name        string
	Description string
	TeamID      int64
	// CaptureMode is the agent's data-capture ceiling; empty is inherit.
	CaptureMode string
	// FirstKeyName empty means no first key.
	FirstKeyName string
	KeyTTL       time.Duration
}

// UpdateServiceAccountInput is a partial edit. Nil fields stay as they are.
type UpdateServiceAccountInput struct {
	ExpectedRevision int64
	Name             *string
	Description      *string
	CaptureMode      *string
}

// CreatedServiceAccount carries the one-time secret of the first key.
type CreatedServiceAccount struct {
	Account serviceaccount.Account
	Key     *apikey.Key
	Secret  string
}

func (s *ServiceAccountService) ready() error {
	if s == nil || s.repo == nil || s.keys == nil {
		return ErrAuthDisabled
	}
	return nil
}

// Authority resolves what a caller may do with orgID's agents from their
// permission standing: orgManage is org.agents.manage at orgID, teamAdminIDs
// the teams where they hold team.admin (any organization; ids outside orgID
// are dropped here).
func (s *ServiceAccountService) Authority(ctx context.Context, orgID int64, orgManage bool, teamAdminIDs []int64) (serviceaccount.Authority, error) {
	if err := s.ready(); err != nil {
		return serviceaccount.Authority{}, err
	}
	out := serviceaccount.Authority{Organization: orgManage, Teams: map[int64]bool{}}
	if orgManage || len(teamAdminIDs) == 0 {
		return out, nil
	}
	ids, err := s.repo.TeamsInOrganization(ctx, orgID, teamAdminIDs)
	if err != nil {
		return serviceaccount.Authority{}, err
	}
	for _, id := range ids {
		out.Teams[id] = true
	}
	return out, nil
}

// managed loads one live agent of orgID and refuses it when authority does
// not reach its owner.
func (s *ServiceAccountService) managed(ctx context.Context, orgID int64, publicID string, authority serviceaccount.Authority) (serviceaccount.Account, error) {
	acct, err := s.Get(ctx, orgID, publicID)
	if err != nil {
		return serviceaccount.Account{}, err
	}
	if err := authority.Refusal(acct.TeamID); err != nil {
		return serviceaccount.Account{}, err
	}
	return acct, nil
}

func (s *ServiceAccountService) List(ctx context.Context, orgID int64) ([]serviceaccount.Account, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	return s.repo.ListServiceAccounts(ctx, orgID)
}

func (s *ServiceAccountService) Get(ctx context.Context, orgID int64, publicID string) (serviceaccount.Account, error) {
	if err := s.ready(); err != nil {
		return serviceaccount.Account{}, err
	}
	if !serviceaccount.ValidPublicID(publicID) {
		return serviceaccount.Account{}, serviceaccount.ErrNotFound
	}
	return s.repo.GetServiceAccount(ctx, orgID, publicID)
}

func (s *ServiceAccountService) Create(ctx context.Context, in CreateServiceAccountInput) (CreatedServiceAccount, error) {
	if err := s.ready(); err != nil {
		return CreatedServiceAccount{}, err
	}
	if in.OrganizationID <= 0 || in.ActorID <= 0 {
		return CreatedServiceAccount{}, fmt.Errorf("%w: organization and actor are required", apikey.ErrInvalidRequest)
	}
	name, err := serviceaccount.NormalizeName(in.Name)
	if err != nil {
		return CreatedServiceAccount{}, err
	}
	desc, err := serviceaccount.NormalizeDescription(in.Description)
	if err != nil {
		return CreatedServiceAccount{}, err
	}
	captureMode, err := serviceaccount.NormalizeCaptureMode(in.CaptureMode)
	if err != nil {
		return CreatedServiceAccount{}, err
	}
	if in.TeamID < 0 {
		return CreatedServiceAccount{}, serviceaccount.ErrTeamNotInOrg
	}
	if err := in.Authority.Refusal(in.TeamID); err != nil {
		return CreatedServiceAccount{}, err
	}
	if in.TeamID > 0 {
		ok, err := s.repo.TeamInOrganization(ctx, in.OrganizationID, in.TeamID)
		if err != nil {
			return CreatedServiceAccount{}, err
		}
		if !ok {
			return CreatedServiceAccount{}, serviceaccount.ErrTeamNotInOrg
		}
	}
	subject, err := s.repo.OrganizationBillingSubject(ctx, in.OrganizationID)
	if err != nil {
		return CreatedServiceAccount{}, err
	}
	publicID, err := serviceaccount.NewPublicID()
	if err != nil {
		return CreatedServiceAccount{}, err
	}
	params := authpostgres.CreateServiceAccountParams{Account: serviceaccount.Account{
		PublicID: publicID, Name: name, Description: desc,
		OrganizationID: in.OrganizationID, TeamID: in.TeamID, CreatedBy: in.ActorID,
		CaptureMode: captureMode,
	}}
	var secret string
	keyName := strings.TrimSpace(in.FirstKeyName)
	if keyName != "" {
		key, sec, err := s.newKey(keyName, in.ActorID, subject, in.KeyTTL)
		if err != nil {
			return CreatedServiceAccount{}, err
		}
		params.FirstKey, secret = &key, sec
	}
	acct, key, err := s.repo.CreateServiceAccount(ctx, params)
	if err != nil {
		return CreatedServiceAccount{}, err
	}
	out := CreatedServiceAccount{Account: acct}
	if params.FirstKey != nil {
		out.Key, out.Secret = &key, secret
	}
	return out, nil
}

func (s *ServiceAccountService) Update(ctx context.Context, orgID int64, publicID string, actorID int64, authority serviceaccount.Authority, in UpdateServiceAccountInput) (serviceaccount.Account, error) {
	if _, err := s.managed(ctx, orgID, publicID, authority); err != nil {
		return serviceaccount.Account{}, err
	}
	upd := authpostgres.ServiceAccountUpdate{ExpectedRevision: in.ExpectedRevision}
	if in.Name != nil {
		name, err := serviceaccount.NormalizeName(*in.Name)
		if err != nil {
			return serviceaccount.Account{}, err
		}
		upd.Name = &name
	}
	if in.Description != nil {
		desc, err := serviceaccount.NormalizeDescription(*in.Description)
		if err != nil {
			return serviceaccount.Account{}, err
		}
		upd.Description = &desc
	}
	if in.CaptureMode != nil {
		mode, err := serviceaccount.NormalizeCaptureMode(*in.CaptureMode)
		if err != nil {
			return serviceaccount.Account{}, err
		}
		upd.CaptureMode = &mode
	}
	return s.repo.UpdateServiceAccount(ctx, orgID, publicID, upd, actorID)
}

func (s *ServiceAccountService) SetDisabled(ctx context.Context, orgID int64, publicID string, disabled bool, actorID int64, authority serviceaccount.Authority) (serviceaccount.Account, error) {
	if _, err := s.managed(ctx, orgID, publicID, authority); err != nil {
		return serviceaccount.Account{}, err
	}
	return s.repo.SetServiceAccountDisabled(ctx, orgID, publicID, disabled, actorID)
}

func (s *ServiceAccountService) Delete(ctx context.Context, orgID int64, publicID string, actorID int64, authority serviceaccount.Authority) error {
	if _, err := s.managed(ctx, orgID, publicID, authority); err != nil {
		return err
	}
	return s.repo.DeleteServiceAccount(ctx, orgID, publicID, actorID)
}

func (s *ServiceAccountService) ListKeys(ctx context.Context, orgID int64, publicID string, authority serviceaccount.Authority) ([]apikey.Key, error) {
	acct, err := s.managed(ctx, orgID, publicID, authority)
	if err != nil {
		return nil, err
	}
	return s.repo.ListServiceAccountKeys(ctx, acct.ID)
}

// CreateKey mints one more key for a live agent and returns its secret once.
func (s *ServiceAccountService) CreateKey(ctx context.Context, orgID int64, publicID string, actorID int64, authority serviceaccount.Authority, name string, ttl time.Duration) (apikey.Key, string, error) {
	acct, err := s.managed(ctx, orgID, publicID, authority)
	if err != nil {
		return apikey.Key{}, "", err
	}
	if acct.Status() != "active" {
		return apikey.Key{}, "", serviceaccount.ErrUnavailable
	}
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 64 {
		return apikey.Key{}, "", fmt.Errorf("%w: key name must be 1 to 64 characters", apikey.ErrInvalidRequest)
	}
	subject, err := s.repo.OrganizationBillingSubject(ctx, orgID)
	if err != nil {
		return apikey.Key{}, "", err
	}
	key, secret, err := s.newKey(name, actorID, subject, ttl)
	if err != nil {
		return apikey.Key{}, "", err
	}
	key.ServiceAccountID, key.PrincipalUserID = acct.ID, acct.PrincipalUserID
	key.OrganizationID, key.TeamID = acct.OrganizationID, acct.TeamID
	created, err := s.repo.CreateServiceAccountKey(ctx, key)
	if err != nil {
		return apikey.Key{}, "", err
	}
	return created, secret, nil
}

func (s *ServiceAccountService) RevokeKey(ctx context.Context, orgID int64, publicID, keyID string, actorID int64, authority serviceaccount.Authority) error {
	acct, err := s.managed(ctx, orgID, publicID, authority)
	if err != nil {
		return err
	}
	return s.repo.RevokeServiceAccountKey(ctx, acct.ID, keyID, actorID)
}

func (s *ServiceAccountService) Activity(ctx context.Context, orgID int64, publicID string, authority serviceaccount.Authority) ([]authpostgres.ServiceAccountEvent, error) {
	acct, err := s.managed(ctx, orgID, publicID, authority)
	if err != nil {
		return nil, err
	}
	return s.repo.ListServiceAccountActivity(ctx, acct.ID)
}

// KeyTTL clamps a requested lifetime to the key service's ceiling; zero asks
// for the default.
func (s *ServiceAccountService) KeyTTL(requested time.Duration) time.Duration {
	ttl := s.keys.defaultTTL
	if requested > 0 {
		ttl = requested
	}
	if ttl > s.keys.maxTTL {
		ttl = s.keys.maxTTL
	}
	return ttl
}

// newKey builds an unsaved inference key. It carries no the schema agent
// classification: the agent is the identity, and the client that calls with
// the key is observed per request, never declared.
func (s *ServiceAccountService) newKey(name string, actorID int64, subject string, ttl time.Duration) (apikey.Key, string, error) {
	secret, err := s.keys.generateSecret()
	if err != nil {
		return apikey.Key{}, "", err
	}
	if subject == "" {
		return apikey.Key{}, "", errors.New("agent key requires a billing subject")
	}
	suffix := ""
	if len(secret) >= 4 {
		suffix = secret[len(secret)-4:]
	}
	now := s.now().UTC()
	return apikey.Key{
		IssuanceLimits:   s.keys.issuanceLimits,
		Name:             name,
		Prefix:           s.keys.keyPrefix,
		Suffix:           suffix,
		Hash:             apikey.Hash(secret),
		Source:           apikey.SourceManual,
		Kind:             apikey.KindInference,
		ExpiresAt:        now.Add(s.KeyTTL(ttl)),
		CreatedAt:        now,
		UpdatedAt:        now,
		BillingSubjectID: subject,
		ActorUserID:      actorID,
	}, secret, nil
}
