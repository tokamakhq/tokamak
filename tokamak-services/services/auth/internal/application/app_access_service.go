package application

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"tokamak/auth/internal/domain/appaccess"
	"tokamak/auth/internal/domain/rbac"
	"tokamak/auth/internal/infrastructure/oidc"
	authpostgres "tokamak/auth/internal/repository/postgres"
	"tokamak/contract"
)

// AppAccessStore is the persistence AppAccessService needs (repository
// postgres).
type AppAccessStore interface {
	IdentityFromOIDCClaims(ctx context.Context, claims oidc.Claims) (authpostgres.Identity, error)
	UserAccountState(ctx context.Context, issuer, subject string) (int64, string, string, bool, error)
	EligibilityFacts(ctx context.Context, userID int64, applicationID, orgPublicID string) ([]appaccess.OrganizationFacts, error)
	OrganizationApplications(ctx context.Context, organizationID int64) (map[string]time.Time, error)
	SetApplicationEnabled(ctx context.Context, organizationID int64, applicationID string, enabled bool, actorID int64) error
	CreateDirectoryToken(ctx context.Context, token appaccess.DirectoryToken) (appaccess.DirectoryToken, error)
	ListDirectoryTokens(ctx context.Context, organizationID int64) ([]appaccess.DirectoryToken, error)
	RevokeDirectoryToken(ctx context.Context, organizationID int64, tokenID string, actorID int64) error
	ResolveDirectoryToken(ctx context.Context, hash string, now time.Time) (appaccess.DirectoryToken, string, error)
	CreateDelegation(ctx context.Context, d appaccess.Delegation) (appaccess.Delegation, error)
	ListDelegations(ctx context.Context, userID int64) ([]appaccess.Delegation, error)
	RevokeDelegation(ctx context.Context, userID int64, delegationID string) error
	ListMembers(ctx context.Context, organizationID, afterMembershipID int64, limit int) ([]appaccess.Member, error)
	FeedPosition(ctx context.Context) (appaccess.Cursor, error)
	ListEvents(ctx context.Context, organizationID int64, orgPublicID string, after appaccess.Cursor, limit int) ([]appaccess.Event, appaccess.Cursor, error)
	PruneEvents(ctx context.Context, cutoff time.Time) (int64, error)
	OrganizationByPublicID(ctx context.Context, publicID string) (int64, bool, error)
	IsOrgMember(ctx context.Context, userID, orgID int64) (bool, error)
}

// TokenValidator validates a realm token without an audience rule; the
// service applies the strict application audience itself.
type TokenValidator interface {
	Validate(ctx context.Context, rawToken string) (oidc.Claims, error)
}

type AppAccessConfig struct {
	Registry appaccess.Registry
	// EligibilityTTL bounds an allow (TOKAMAK_AUTH_APP_ELIGIBILITY_TTL).
	EligibilityTTL time.Duration
	// EventRetention is how long the change feed keeps events
	// (TOKAMAK_AUTH_IDENTITY_EVENT_RETENTION).
	EventRetention time.Duration
}

// AppAccessService serves connected applications (domain/appaccess).
type AppAccessService struct {
	store     AppAccessStore
	validator TokenValidator
	cfg       AppAccessConfig
	now       func() time.Time
}

var (
	// ErrAppToken is a credential the eligibility endpoint cannot accept:
	// invalid, expired, or not issued to exactly one registered application.
	ErrAppToken = errors.New("invalid application token")
	// ErrAppUnavailable is a dependency failure: the answer is unknown.
	ErrAppUnavailable = errors.New("application access unavailable")
)

func NewAppAccessService(store AppAccessStore, validator TokenValidator, cfg AppAccessConfig) *AppAccessService {
	if cfg.EligibilityTTL <= 0 {
		cfg.EligibilityTTL = 5 * time.Minute
	}
	if cfg.EventRetention <= 0 {
		cfg.EventRetention = 30 * 24 * time.Hour
	}
	return &AppAccessService{store: store, validator: validator, cfg: cfg, now: func() time.Time { return time.Now().UTC() }}
}

func (s *AppAccessService) Configured() bool {
	return s != nil && s.store != nil && len(s.cfg.Registry.All()) > 0
}

func (s *AppAccessService) Applications() []appaccess.Application { return s.cfg.Registry.All() }

// Registry is the registered applications.
func (s *AppAccessService) Registry() appaccess.Registry {
	if s == nil {
		return appaccess.Registry{}
	}
	return s.cfg.Registry
}

// EligibilityAccount is the person an eligibility answer is about.
type EligibilityAccount struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Email  string `json:"email,omitempty"`
	Name   string `json:"name,omitempty"`
}

// EligibilityOrganization is one organization's answer.
type EligibilityOrganization struct {
	Organization struct {
		ID       string `json:"id"`
		Name     string `json:"name,omitempty"`
		Personal bool   `json:"personal"`
		Status   string `json:"status"`
	} `json:"organization"`
	Membership *struct {
		ID     int64    `json:"id"`
		Status string   `json:"status"`
		Role   string   `json:"role"`
		Roles  []string `json:"roles"`
	} `json:"membership,omitempty"`
	Decision appaccess.Decision `json:"decision"`
}

// Eligibility is the whole answer.
type Eligibility struct {
	SchemaVersion string                    `json:"schema_version"`
	Application   appaccess.Application     `json:"application"`
	Account       EligibilityAccount        `json:"account"`
	Organizations []EligibilityOrganization `json:"organizations"`
	// Decision is the account-wide answer: deny when the account itself is
	// not usable, otherwise allow (each organization has its own).
	Decision appaccess.Decision `json:"decision"`
}

// Eligibility answers whether the person a realm token names may enter the
// application the token was issued to: in orgPublicID, or in each of their
// organizations when it is empty. The token must carry the application's
// client as its audience AND authorized party; one does not stand in for
// the other. The account goes through the same resolution as a Tokamak
// session (suspension, re-keying, sign-in rules).
func (s *AppAccessService) Eligibility(ctx context.Context, rawToken, orgPublicID string) (Eligibility, error) {
	if !s.Configured() || s.validator == nil {
		return Eligibility{}, ErrAppUnavailable
	}
	claims, err := s.validator.Validate(ctx, rawToken)
	if err != nil {
		return Eligibility{}, fmt.Errorf("%w: %w", ErrAppToken, err)
	}
	app, ok := s.cfg.Registry.ByAudience(claims.Audience)
	if !ok || claims.AuthorizedParty != app.ClientID {
		return Eligibility{}, fmt.Errorf("%w: the token was not issued to a registered application", ErrAppToken)
	}
	now := s.now()
	revision, err := s.store.FeedPosition(ctx)
	if err != nil {
		return Eligibility{}, fmt.Errorf("%w: %w", ErrAppUnavailable, err)
	}
	out := Eligibility{SchemaVersion: "1", Application: app, Organizations: []EligibilityOrganization{}}
	deny := func(reason string) appaccess.Decision {
		return appaccess.Decision{Result: appaccess.ResultDeny, Reason: reason, Revision: revision.String(), EvaluatedAt: now, ValidUntil: now}
	}
	identity, err := s.store.IdentityFromOIDCClaims(ctx, claims)
	switch {
	case errors.Is(err, authpostgres.ErrAccountSuspended):
		_, publicID, state, _, lookupErr := s.store.UserAccountState(ctx, claims.Issuer, claims.Subject)
		if lookupErr != nil {
			return Eligibility{}, fmt.Errorf("%w: %w", ErrAppUnavailable, lookupErr)
		}
		out.Account = EligibilityAccount{ID: publicID, Status: state}
		// Keep the existing unusable-account denial reason; Status distinguishes
		// suspension from deletion. Neither may expose organization grants.
		out.Decision = deny(appaccess.ReasonAccountSuspended)
		return out, nil
	case errors.Is(err, authpostgres.ErrInvalidCredential):
		return Eligibility{}, fmt.Errorf("%w: %w", ErrAppToken, err)
	case err != nil:
		return Eligibility{}, fmt.Errorf("%w: %w", ErrAppUnavailable, err)
	}
	userID, perr := parseUserID(identity.ID)
	if perr != nil {
		return Eligibility{}, fmt.Errorf("%w: %w", ErrAppUnavailable, perr)
	}
	out.Account = EligibilityAccount{ID: identity.PublicID, Status: "active", Email: identity.Email, Name: identity.Name}
	validUntil := appaccess.ValidUntil(now, s.cfg.EligibilityTTL, claims.ExpiresAt)
	out.Decision = appaccess.Decision{Result: appaccess.ResultAllow, Revision: revision.String(), EvaluatedAt: now, ValidUntil: validUntil}
	facts, err := s.store.EligibilityFacts(ctx, userID, app.ID, strings.TrimSpace(orgPublicID))
	if err != nil {
		return Eligibility{}, fmt.Errorf("%w: %w", ErrAppUnavailable, err)
	}
	if orgPublicID != "" && len(facts) == 0 {
		// Not a member, or no such organization: the same answer either way.
		entry := EligibilityOrganization{Decision: deny(appaccess.ReasonNotMember)}
		entry.Organization.ID = orgPublicID
		entry.Organization.Status = "unknown"
		out.Organizations = append(out.Organizations, entry)
		return out, nil
	}
	for _, f := range facts {
		entry := EligibilityOrganization{}
		entry.Organization.ID = f.OrganizationPub
		entry.Organization.Name = f.OrganizationName
		entry.Organization.Personal = f.Personal
		entry.Organization.Status = "active"
		if f.Archived {
			entry.Organization.Status = "archived"
		}
		entry.Membership = &struct {
			ID     int64    `json:"id"`
			Status string   `json:"status"`
			Role   string   `json:"role"`
			Roles  []string `json:"roles"`
		}{ID: f.MembershipID, Status: "active", Role: f.Role, Roles: nonNil(f.Roles)}
		result, reason := appaccess.Decide(f)
		if result == appaccess.ResultAllow {
			entry.Decision = appaccess.Decision{Result: result, Revision: revision.String(), EvaluatedAt: now, ValidUntil: validUntil}
		} else {
			entry.Decision = deny(reason)
		}
		out.Organizations = append(out.Organizations, entry)
	}
	return out, nil
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func parseUserID(raw string) (int64, error) {
	var id int64
	if _, err := fmt.Sscan(raw, &id); err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid user id %q", raw)
	}
	return id, nil
}

// requireOrgAdmin checks org.admin at the organization.
func requireOrgAdmin(userID, orgID int64, snapshot rbac.Snapshot) error {
	if userID <= 0 || orgID <= 0 || snapshot.UserID != uint(userID) {
		return appaccess.ErrForbidden
	}
	request := contract.AuthorizationCheckRequest{Scope: contract.ScopeRef{Kind: contract.ScopeOrg, ID: orgID}, OrganizationID: orgID}
	if allowed, _ := rbac.Allows(snapshot, request, []string{"org.admin"}); !allowed {
		return appaccess.ErrForbidden
	}
	return nil
}

func (s *AppAccessService) application(id string) (appaccess.Application, error) {
	app, ok := s.cfg.Registry.Get(strings.TrimSpace(id))
	if !ok {
		return appaccess.Application{}, appaccess.ErrUnknownApplication
	}
	return app, nil
}

// OrganizationApplication is one registered application as an organization
// admin sees it.
type OrganizationApplication struct {
	appaccess.Application
	Enabled   bool       `json:"enabled"`
	EnabledAt *time.Time `json:"enabled_at,omitempty"`
}

// OrganizationApplications lists the registered applications with the
// organization's enablement and its directory tokens.
func (s *AppAccessService) OrganizationApplications(ctx context.Context, userID, orgID int64, snapshot rbac.Snapshot) ([]OrganizationApplication, []appaccess.DirectoryToken, error) {
	if err := requireOrgAdmin(userID, orgID, snapshot); err != nil {
		return nil, nil, err
	}
	enabled, err := s.store.OrganizationApplications(ctx, orgID)
	if err != nil {
		return nil, nil, err
	}
	apps := []OrganizationApplication{}
	for _, app := range s.cfg.Registry.All() {
		entry := OrganizationApplication{Application: app}
		if at, ok := enabled[app.ID]; ok {
			entry.Enabled, entry.EnabledAt = true, &at
		}
		apps = append(apps, entry)
	}
	tokens, err := s.store.ListDirectoryTokens(ctx, orgID)
	if err != nil {
		return nil, nil, err
	}
	return apps, tokens, nil
}

func (s *AppAccessService) SetApplicationEnabled(ctx context.Context, userID, orgID int64, applicationID string, enabled bool, snapshot rbac.Snapshot) error {
	if err := requireOrgAdmin(userID, orgID, snapshot); err != nil {
		return err
	}
	app, err := s.application(applicationID)
	if err != nil {
		return err
	}
	return s.store.SetApplicationEnabled(ctx, orgID, app.ID, enabled, userID)
}

// CreateDirectoryToken issues a directory token and returns its secret once.
func (s *AppAccessService) CreateDirectoryToken(ctx context.Context, userID, orgID int64, applicationID, name string, days int, snapshot rbac.Snapshot) (appaccess.DirectoryToken, string, error) {
	if err := requireOrgAdmin(userID, orgID, snapshot); err != nil {
		return appaccess.DirectoryToken{}, "", err
	}
	app, err := s.application(applicationID)
	if err != nil {
		return appaccess.DirectoryToken{}, "", err
	}
	name = strings.TrimSpace(name)
	if !appaccess.ValidName(name) {
		return appaccess.DirectoryToken{}, "", fmt.Errorf("%w: name must be 1 to %d characters", appaccess.ErrInvalid, appaccess.MaxName)
	}
	days, err = appaccess.Days(days, appaccess.DefaultCredentialDays, appaccess.MaxCredentialDays)
	if err != nil {
		return appaccess.DirectoryToken{}, "", err
	}
	secret, err := randomSecret(appaccess.DirectoryTokenPrefix)
	if err != nil {
		return appaccess.DirectoryToken{}, "", err
	}
	now := s.now()
	created, err := s.store.CreateDirectoryToken(ctx, appaccess.DirectoryToken{
		ID: uuid.NewString(), OrganizationID: orgID, ApplicationID: app.ID, Name: name, CreatedBy: userID,
		CreatedAt: now, ExpiresAt: now.Add(time.Duration(days) * 24 * time.Hour), TokenHash: mcpHash(secret),
	})
	if err != nil {
		return appaccess.DirectoryToken{}, "", err
	}
	return created, secret, nil
}

func (s *AppAccessService) RevokeDirectoryToken(ctx context.Context, userID, orgID int64, tokenID string, snapshot rbac.Snapshot) error {
	if err := requireOrgAdmin(userID, orgID, snapshot); err != nil {
		return err
	}
	return s.store.RevokeDirectoryToken(ctx, orgID, tokenID, userID)
}

func randomSecret(prefix string) (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(buf), nil
}

// CreateDelegation records the caller's consent for one organization.
func (s *AppAccessService) CreateDelegation(ctx context.Context, userID int64, orgPublicID, applicationID string, scopes []string, days int) (appaccess.Delegation, error) {
	app, err := s.application(applicationID)
	if err != nil {
		return appaccess.Delegation{}, err
	}
	normalized, err := appaccess.NormalizeScopes(scopes)
	if err != nil {
		return appaccess.Delegation{}, err
	}
	days, err = appaccess.Days(days, appaccess.DefaultDelegationDays, appaccess.MaxDelegationDays)
	if err != nil {
		return appaccess.Delegation{}, err
	}
	orgID, found, err := s.store.OrganizationByPublicID(ctx, strings.TrimSpace(orgPublicID))
	if err != nil {
		return appaccess.Delegation{}, err
	}
	if !found {
		return appaccess.Delegation{}, appaccess.ErrNotMember
	}
	now := s.now()
	return s.store.CreateDelegation(ctx, appaccess.Delegation{
		ID: uuid.NewString(), OrganizationID: orgID, UserID: userID, ApplicationID: app.ID, Scopes: normalized,
		CreatedAt: now, ExpiresAt: now.Add(time.Duration(days) * 24 * time.Hour),
	})
}

func (s *AppAccessService) ListDelegations(ctx context.Context, userID int64) ([]appaccess.Delegation, error) {
	return s.store.ListDelegations(ctx, userID)
}

func (s *AppAccessService) RevokeDelegation(ctx context.Context, userID int64, delegationID string) error {
	return s.store.RevokeDelegation(ctx, userID, delegationID)
}

// DirectoryCaller is a resolved directory token.
type DirectoryCaller struct {
	Token        appaccess.DirectoryToken
	Organization string
}

func (s *AppAccessService) ResolveDirectoryToken(ctx context.Context, raw string) (DirectoryCaller, error) {
	if !strings.HasPrefix(raw, appaccess.DirectoryTokenPrefix) || len(raw) > 128 {
		return DirectoryCaller{}, appaccess.ErrForbidden
	}
	token, org, err := s.store.ResolveDirectoryToken(ctx, mcpHash(raw), s.now())
	if err != nil {
		return DirectoryCaller{}, err
	}
	return DirectoryCaller{Token: token, Organization: org}, nil
}

// MembersPage is one page of a member snapshot. Watermark is the feed
// position taken when the snapshot started: read invalidations from it and
// refresh authoritative state, never replay notifications as permission deltas.
type MembersPage struct {
	Organization  string             `json:"organization_id"`
	ApplicationID string             `json:"application_id"`
	Members       []appaccess.Member `json:"members"`
	Watermark     string             `json:"watermark"`
	NextPageToken string             `json:"next_page_token,omitempty"`
	Complete      bool               `json:"complete"`
}

type membersPageToken struct {
	After     int64  `json:"a"`
	Watermark string `json:"w"`
}

func (s *AppAccessService) Members(ctx context.Context, caller DirectoryCaller, pageToken string, limit int) (MembersPage, error) {
	limit = pageLimit(limit)
	var state membersPageToken
	if pageToken != "" {
		raw, err := base64.RawURLEncoding.DecodeString(pageToken)
		if err != nil || json.Unmarshal(raw, &state) != nil || state.After < 0 {
			return MembersPage{}, fmt.Errorf("%w: malformed page token", appaccess.ErrInvalid)
		}
		if _, err := appaccess.ParseCursor(state.Watermark); err != nil {
			return MembersPage{}, err
		}
	} else {
		position, err := s.store.FeedPosition(ctx)
		if err != nil {
			return MembersPage{}, err
		}
		state.Watermark = position.String()
	}
	members, err := s.store.ListMembers(ctx, caller.Token.OrganizationID, state.After, limit+1)
	if err != nil {
		return MembersPage{}, err
	}
	page := MembersPage{Organization: caller.Organization, ApplicationID: caller.Token.ApplicationID, Watermark: state.Watermark}
	if len(members) > limit {
		members = members[:limit]
		next, _ := json.Marshal(membersPageToken{After: members[len(members)-1].MembershipID, Watermark: state.Watermark})
		page.NextPageToken = base64.RawURLEncoding.EncodeToString(next)
	} else {
		page.Complete = true
	}
	page.Members = members
	return page, nil
}

// EventsPage is one page of the change feed.
type EventsPage struct {
	ApplicationID string            `json:"application_id"`
	Organization  string            `json:"organization_id"`
	Events        []appaccess.Event `json:"events"`
	Cursor        string            `json:"cursor"`
	HasMore       bool              `json:"has_more"`
}

func (s *AppAccessService) Events(ctx context.Context, caller DirectoryCaller, after string, limit int) (EventsPage, error) {
	limit = pageLimit(limit)
	cursor, err := appaccess.ParseCursor(after)
	if err != nil {
		return EventsPage{}, err
	}
	events, next, err := s.store.ListEvents(ctx, caller.Token.OrganizationID, caller.Organization, cursor, limit+1)
	if err != nil {
		return EventsPage{}, err
	}
	page := EventsPage{Organization: caller.Organization, ApplicationID: caller.Token.ApplicationID, Cursor: next.String()}
	if len(events) > limit {
		events = events[:limit]
		page.HasMore = true
		page.Cursor = events[len(events)-1].Cursor
	}
	page.Events = events
	return page, nil
}

func pageLimit(limit int) int {
	if limit <= 0 {
		return appaccess.DefaultPageSize
	}
	return min(limit, appaccess.MaxPageSize)
}

// PruneEvents drops events past the retention window.
func (s *AppAccessService) PruneEvents(ctx context.Context) (int64, error) {
	return s.store.PruneEvents(ctx, s.now().Add(-s.cfg.EventRetention))
}

// ApplicationIDs lists registered application ids.
func (s *AppAccessService) ApplicationIDs() []string {
	ids := []string{}
	for _, app := range s.cfg.Registry.All() {
		ids = append(ids, app.ID)
	}
	slices.Sort(ids)
	return ids
}

// AvailableApplication is an application the person may delegate to: it is
// enabled in an organization they are an active member of.
type AvailableApplication struct {
	OrganizationID   string `json:"organization_id"`
	OrganizationName string `json:"organization_name"`
	ApplicationID    string `json:"application_id"`
	ApplicationName  string `json:"application_name"`
}

func (s *AppAccessService) AvailableApplications(ctx context.Context, userID int64) ([]AvailableApplication, error) {
	out := []AvailableApplication{}
	for _, app := range s.cfg.Registry.All() {
		facts, err := s.store.EligibilityFacts(ctx, userID, app.ID, "")
		if err != nil {
			return nil, err
		}
		for _, f := range facts {
			if f.ApplicationOn && !f.Archived {
				out = append(out, AvailableApplication{OrganizationID: f.OrganizationPub, OrganizationName: f.OrganizationName, ApplicationID: app.ID, ApplicationName: app.Name})
			}
		}
	}
	return out, nil
}
