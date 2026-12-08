package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/rbac"
	"tokamak/auth/internal/infrastructure/oidc"
	"tokamak/contract/dbutil"
	"tokamak/contract/utils/crypto"
)

var (
	ErrNoCredential            = errors.New("no supported credential")
	ErrUnsupportedCredential   = errors.New("unsupported credential")
	ErrInvalidCredential       = errors.New("invalid credential")
	ErrIdentityNotFound        = errors.New("identity not found")
	ErrPermissionSnapshotEmpty = errors.New("permission snapshot empty")
	// ErrNotOrgMember is returned by SetActiveOrganization when the caller is
	// not an active member of the requested organization.
	ErrNotOrgMember = errors.New("not a member of organization")
	// ErrAccountSuspended is a valid credential of an unusable account
	// (suspended, deleted, or removed during resolution). It is an
	// ErrInvalidCredential to every caller that does not ask.
	ErrAccountSuspended = fmt.Errorf("%w: account suspended", ErrInvalidCredential)
)

// DefaultRebindIssuers are the issuers Tokamak deployments have moved
// accounts away from: the pre-Keycloak sign-ins (jan_legacy, GitHub), an
// operator's pre-provisioned row (pending://…), and the realms staging and dev
// used before auth.example.com/realms/tokamak. Only an account under one of these
// may be re-keyed to a new sign-in identity by its verified email
// (TOKAMAK_AUTH_REBIND_FROM_ISSUERS overrides; a trailing * is a prefix).
const DefaultRebindIssuers = "jan_legacy,https://github.com,pending://*,https://auth-stag.example.com/realms/acme,https://auth-dev.example.com/realms/tokamak"

type StoreConfig struct {
	WorkspaceOrganization string
	DSN                   string
	Schema                string
	JWTSecret             string
	JWTIssuer             string
	JWTAudience           string
	RequireIssuer         bool
	EncryptionSecret      string
	// APIKeyLastUsedInterval debounces api_keys.last_used_at: an accepted key
	// is stamped at most once per interval (apikey_last_used.go). Zero writes
	// on every validation.
	APIKeyLastUsedInterval time.Duration
}

type Store struct {
	workspaceOrgID   int64
	db               *sql.DB
	jwtSecret        string
	jwtIssuer        string
	jwtAudience      string
	requireIssuer    bool
	encryptionSecret string

	// oidc is the optional Keycloak / RS256 validator. When non-nil,
	// IdentityFromBearer routes tokens whose alg header is RS256 to this
	// validator instead of the HMAC path, and upserts new subjects into
	// the configured auth schema's users table on first hit.
	oidc              *oidc.Validator
	selfSignupEnabled func(context.Context) bool
	// loginCheck applies organization SSO to every session credential
	// (application.SSOService.CheckLogin): a brokered login must stay inside
	// its connection's domains, and an enforced domain admits nothing else.
	loginCheck func(ctx context.Context, email, identityProvider string) error
	// brokerCheck holds a realm account to the domains of every organization
	// provider it is linked to; it runs when a subject is first seen or its
	// email changes (application.SSOService.CheckAccountProvenance).
	brokerCheck func(ctx context.Context, subject, email string) error

	// lastUsedInterval and lastUsed debounce api_keys.last_used_at; see
	// apikey_last_used.go.
	lastUsedInterval time.Duration
	lastUsed         *lastUsedDebouncer

	// rebindExact and rebindPrefixes are the issuers an account may be
	// re-keyed away from by verified email (SetRebindIssuers). Empty: never.
	rebindExact    []string
	rebindPrefixes []string
}

// SetRebindIssuers sets the issuers UpsertUser may re-key an account away
// from. An entry ending in * matches by prefix.
func (s *Store) SetRebindIssuers(entries []string) {
	if s == nil {
		return
	}
	s.rebindExact, s.rebindPrefixes = nil, nil
	for _, e := range entries {
		e = strings.TrimSpace(e)
		switch {
		case e == "" || e == "*":
			continue
		case strings.HasSuffix(e, "*"):
			s.rebindPrefixes = append(s.rebindPrefixes, strings.TrimSuffix(e, "*"))
		default:
			s.rebindExact = append(s.rebindExact, e)
		}
	}
}

// AttachOIDCValidator installs the OIDC validator on the store. Must be
// called before IdentityFromBearer can accept RS256 tokens.
func (s *Store) AttachOIDCValidator(v *oidc.Validator) {
	if s == nil {
		return
	}
	s.oidc = v
}

// SetBrokerCheck installs the broker-link check (see brokerCheck).
func (s *Store) SetBrokerCheck(check func(ctx context.Context, subject, email string) error) {
	if s != nil {
		s.brokerCheck = check
	}
}

// SetLoginCheck installs the organization SSO check on session credentials.
func (s *Store) SetLoginCheck(check func(ctx context.Context, email, identityProvider string) error) {
	if s != nil {
		s.loginCheck = check
	}
}

func (s *Store) checkLogin(ctx context.Context, email, identityProvider string) error {
	if s.loginCheck == nil {
		return nil
	}
	return s.loginCheck(ctx, email, identityProvider)
}

// OIDCReady returns true when the OIDC validator is configured and has
// fetched at least one signing key.
func (s *Store) OIDCReady() bool {
	if s == nil || s.oidc == nil {
		return false
	}
	return s.oidc.Ready()
}

func (s *Store) SetSelfSignupEligibility(lookup func(context.Context) bool) {
	if s != nil {
		s.selfSignupEnabled = lookup
	}
}

type Identity struct {
	// PublicID is the account's stable id (usr_…), set on the OIDC path for
	// connected applications. Not part of the identity response.
	PublicID      string `json:"-"`
	TeamID        int64  `json:"team_id,omitempty"`
	ID            string `json:"id"`
	Subject       string `json:"subject"`
	Username      string `json:"username,omitempty"`
	Email         string `json:"email,omitempty"`
	EmailVerified bool   `json:"email_verified"`
	Name          string `json:"name,omitempty"`
	Picture       string `json:"picture,omitempty"`
	AuthMethod    string `json:"auth_method,omitempty"`
	APIKeyID      string `json:"api_key_id,omitempty"`
	APIKeySource  string `json:"api_key_source,omitempty"`
	// KeyClass mirrors api_keys.kind ("inference" | "management") for
	// API-key principals and is empty for every other credential shape.
	// The gateway reads it to enforce class routing: a management key is
	// refused on inference route policies. Empty must therefore never be
	// treated as "management".
	KeyClass       string `json:"key_class,omitempty"`
	IsSystem       bool   `json:"is_system,omitempty"`
	OrganizationID int64  `json:"organization_id"`
	RBACVersion    int64  `json:"rbac_version"`

	// BillingSubjectID is the canonical billing subject (core
	// organizations.public_id, `org_…`) that PAYS for requests made with this
	// credential. Contract BS-1/PB-7.
	//
	// It is resolved differently per credential shape, and the difference is
	// the point:
	//
	//   - API KEY: the key's own immutable binding (PB-2). Never the owner's
	//     live active org — that would be a mutable payer, which is a
	//     cost-shifting vector and makes historical spend un-attributable.
	//   - SESSION BEARER: the caller's active org. A session is not a
	//     long-lived credential whose payer can be pinned at mint, and org
	//     membership legitimately confers access to that org's shared credit
	//     pool (plan §4.6). PB-5 is satisfied because the value comes from
	//     server-side state (users.active_organization_id, writable only
	//     through a membership-checked endpoint), not from anything the caller
	//     puts on the request.
	//
	// Empty means unbound ⇒ free-models-only (PB-3). It must never be
	// back-filled from OrganizationID by a consumer: that column is numeric
	// and ambiguous between two stores (BS-3).
	BillingSubjectID string `json:"billing_subject_id,omitempty"`

	// AgentType / AgentID / AgentRevision are the key's manual agent
	// classification (contract/agentattr) at the
	// moment the credential was validated. Empty/zero for non-API-key
	// credentials and unassigned keys. The gateway mints them into the
	// tokamak.principal.agent_* claims; core stamps them on the usage fact.
	AgentType     string `json:"agent_type,omitempty"`
	AgentID       string `json:"agent_id,omitempty"`
	AgentRevision int64  `json:"agent_revision,omitempty"`

	// ServiceAccountID is the owning agent's public id (sa_…) when the
	// credential is an agent key; empty otherwise. ID is then
	// the agent's backing principal, never a person.
	ServiceAccountID string `json:"service_account_id,omitempty"`
	// CaptureCap is that agent's data-capture ceiling, read
	// live with the key like the agent itself: inherit, metadata_only or off.
	// Empty for every credential that is not an agent key.
	CaptureCap string `json:"capture_cap,omitempty"`
	// PrincipalKind is "service" for an agent's backing principal and
	// "human" (or empty, for shapes that do not read it) for a person.
	PrincipalKind string `json:"principal_kind,omitempty"`
}

// IsServicePrincipal reports whether the identity is an agent's backing
// principal. Account routes refuse it: an agent key calls models, nothing else.
func (i Identity) IsServicePrincipal() bool {
	return i.ServiceAccountID != "" || i.PrincipalKind == "service"
}

type PermissionSnapshot = rbac.Snapshot

func OpenStore(ctx context.Context, cfg StoreConfig) (*Store, error) {
	if cfg.EncryptionSecret == "" {
		return nil, errors.New("EncryptionSecret is required")
	}
	if strings.TrimSpace(cfg.DSN) == "" {
		return nil, ErrNoCredential
	}
	schema, err := normalizeIdentifier(cfg.Schema, "tokamak_auth")
	if err != nil {
		return nil, err
	}
	// Bind the connection pool to the target schema via Postgres'
	// `search_path` runtime option. After this every query in this file
	// can reference tables unqualified — Postgres resolves them to the
	// configured schema.
	bound, berr := dbutil.WithSearchPath(cfg.DSN, schema)
	if berr != nil {
		return nil, berr
	}
	db, err := sql.Open("pgx", bound)
	if err != nil {
		return nil, fmt.Errorf("open auth store: %w", err)
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping auth store: %w", err)
	}
	var workspaceOrgID int64
	if cfg.WorkspaceOrganization != "" {
		err := db.QueryRowContext(ctx, `
SELECT id FROM organizations
WHERE public_id = $1 AND deleted_at IS NULL AND archived_at IS NULL AND NOT is_personal`,
			cfg.WorkspaceOrganization).Scan(&workspaceOrgID)
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("resolve configured workspace organization: %w", err)
		}
	}
	return &Store{
		workspaceOrgID:   workspaceOrgID,
		db:               db,
		jwtSecret:        strings.TrimSpace(cfg.JWTSecret),
		jwtIssuer:        strings.TrimSpace(cfg.JWTIssuer),
		jwtAudience:      strings.TrimSpace(cfg.JWTAudience),
		requireIssuer:    cfg.RequireIssuer,
		encryptionSecret: strings.TrimSpace(cfg.EncryptionSecret),
		lastUsedInterval: cfg.APIKeyLastUsedInterval,
		lastUsed:         newLastUsedDebouncer(lastUsedMaxKeys),
	}, nil
}

func (s *Store) WorkspaceOrganizationID() int64 {
	if s == nil {
		return 0
	}
	return s.workspaceOrgID
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// ListUserOrganizations returns the active organizations the user belongs to,
// flagging which one is currently active. Sourced from auth's own mirror
// (memberships + organizations) so the switcher stays consistent with the
// active_organization_id the gateway enforces.
func (s *Store) ListUserOrganizations(ctx context.Context, userID int64) ([]identity.OrganizationMembership, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT o.id, o.public_id, COALESCE(o.slug, ''), o.name, m.role_name,
       (o.id = COALESCE(NULLIF($2::bigint, 0), u.active_organization_id, 0)) AS active,
       o.is_personal
FROM memberships m
JOIN organizations o ON o.id = m.organization_id
JOIN users u ON u.id = m.user_id
WHERE m.user_id = $1
  AND ($2::bigint = 0 OR o.id = $2)
  AND m.status = 'active'
  AND m.deleted_at IS NULL
  AND o.deleted_at IS NULL
  AND o.archived_at IS NULL
  AND u.deleted_at IS NULL
ORDER BY o.name, o.id`, userID, s.workspaceOrgID)
	if err != nil {
		return nil, fmt.Errorf("list user organizations: %w", err)
	}
	defer rows.Close()

	var out []identity.OrganizationMembership
	for rows.Next() {
		var m identity.OrganizationMembership
		if err := rows.Scan(&m.ID, &m.PublicID, &m.Slug, &m.Name, &m.Role, &m.Active, &m.IsPersonal); err != nil {
			return nil, fmt.Errorf("scan user organization: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate user organizations: %w", err)
	}
	return out, nil
}

// SetActiveOrganization points the user's active organization at orgID after
// confirming an active membership exists. The membership check both authorizes
// the switch and guarantees the active_organization_id FK (-> organizations)
// holds. Returns ErrNotOrgMember when the caller is not a member.
//
// The check and the write share one READ COMMITTED transaction that locks the
// membership row FOR SHARE first. A concurrent disable or
// removal holds that row FOR UPDATE until it commits, so the switch waits, then
// re-evaluates the predicate on the committed row (status 'disabled' or the row
// gone) and refuses — it can no longer write an org that the disable's
// endOrgSessionsTx has just cleared. Lock order matches the membership
// transactions: memberships row, then users row. A personal org is a
// membership like any other, so switching to it is unaffected.
func (s *Store) SetActiveOrganization(ctx context.Context, userID, orgID int64) error {
	if s == nil {
		return ErrNoCredential
	}
	if s.workspaceOrgID != 0 && orgID != s.workspaceOrgID {
		return ErrNotOrgMember
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin organization switch: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	if err := setMemberSyncLockTimeout(ctx, tx); err != nil {
		return err
	}
	var one int
	err = tx.QueryRowContext(ctx, `
SELECT 1 FROM memberships m
JOIN organizations o ON o.id = m.organization_id
WHERE m.user_id = $1 AND m.organization_id = $2
  AND m.status = 'active' AND m.deleted_at IS NULL
  AND o.archived_at IS NULL
FOR SHARE OF m`, userID, orgID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotOrgMember
	}
	if err != nil {
		return fmt.Errorf("check organization membership: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE users SET active_organization_id = $2, updated_at = now()
WHERE id = $1 AND deleted_at IS NULL`, userID, orgID); err != nil {
		return fmt.Errorf("set active organization: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit organization switch: %w", err)
	}
	tx = nil
	return nil
}

// IsOrgMember reports whether the user holds an active membership in orgID.
// It is the read-only twin of SetActiveOrganization's membership check (same
// predicate, no UPDATE) — used to authorize pinning a new API key to an
// explicitly-requested org without moving the caller's active org.
func (s *Store) IsOrgMember(ctx context.Context, userID, orgID int64) (bool, error) {
	if s == nil {
		return false, ErrNoCredential
	}
	if userID <= 0 || orgID <= 0 || (s.workspaceOrgID != 0 && orgID != s.workspaceOrgID) {
		return false, nil
	}
	var exists bool
	err := s.db.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1 FROM memberships m
  JOIN organizations o ON o.id = m.organization_id
  WHERE m.user_id = $1 AND m.organization_id = $2
    AND m.status = 'active' AND m.deleted_at IS NULL
    AND o.archived_at IS NULL AND o.deleted_at IS NULL
)`, userID, orgID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check organization membership: %w", err)
	}
	return exists, nil
}

func (s *Store) FindUserByID(ctx context.Context, id int64) (identity.User, bool, error) {
	if s == nil {
		return identity.User{}, false, ErrNoCredential
	}
	var out identity.User
	err := s.db.QueryRowContext(ctx, `
SELECT id, public_id, auth_provider, issuer, subject,
       COALESCE(username, ''), COALESCE(email, ''), COALESCE(name, ''), COALESCE(picture, ''),
       COALESCE(active_organization_id, 0), created_at, updated_at, email_verified
FROM users
WHERE id = $1 AND deleted_at IS NULL`, id).Scan(
		&out.ID,
		&out.PublicID,
		&out.AuthProvider,
		&out.Issuer,
		&out.Subject,
		&out.Username,
		&out.Email,
		&out.Name,
		&out.Picture,
		&out.ActiveOrganizationID,
		&out.CreatedAt,
		&out.UpdatedAt,
		&out.EmailVerified,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return identity.User{}, false, nil
		}
		return identity.User{}, false, fmt.Errorf("find auth user by id: %w", err)
	}
	return out, true, nil
}

// upsertUserReturning is the column list every UpsertUser branch returns;
// callers append one extra expression reporting whether the row was inserted.
const upsertUserReturning = `
RETURNING id, public_id, auth_provider, issuer, subject,
       COALESCE(username, ''), COALESCE(email, ''), COALESCE(name, ''), COALESCE(picture, ''),
       COALESCE(active_organization_id, 0), created_at, updated_at, email_verified`

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func (s *Store) UpsertUser(ctx context.Context, in identity.ExternalIdentity) (identity.User, error) {
	if s == nil {
		return identity.User{}, ErrNoCredential
	}
	issuer := strings.TrimSpace(in.Issuer)
	subject := strings.TrimSpace(in.Subject)
	if issuer == "" || subject == "" {
		return identity.User{}, ErrInvalidCredential
	}
	provider := strings.TrimSpace(in.Provider)
	if provider == "" {
		provider = "keycloak"
	}

	scanUser := func(row *sql.Row) (identity.User, bool, error) {
		var u identity.User
		var inserted bool
		err := row.Scan(
			&u.ID,
			&u.PublicID,
			&u.AuthProvider,
			&u.Issuer,
			&u.Subject,
			&u.Username,
			&u.Email,
			&u.Name,
			&u.Picture,
			&u.ActiveOrganizationID,
			&u.CreatedAt,
			&u.UpdatedAt,
			&u.EmailVerified,
			&inserted,
		)
		return u, inserted, err
	}

	// Fast path: the (issuer, subject) pair already owns a row — refresh
	// the mutable profile fields, matching the previous ON CONFLICT
	// DO UPDATE semantics (soft-deleted rows included, as before).
	out, _, err := scanUser(s.db.QueryRowContext(ctx, `
UPDATE users SET
  auth_provider = $1,
  username = COALESCE(NULLIF($4, ''), users.username),
  email = COALESCE(NULLIF($5, ''), users.email),
  email_verified = ($8 AND NULLIF($5, '') IS NOT NULL),
  name = COALESCE(NULLIF($6, ''), users.name),
  picture = COALESCE(NULLIF($7, ''), users.picture),
  updated_at = now()
WHERE issuer = $2 AND subject = $3
`+upsertUserReturning+`, false`,
		provider, issuer, subject, in.Username, in.Email, in.Name, in.Picture, in.EmailVerified))
	if err == nil {
		return out, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return identity.User{}, fmt.Errorf("refresh auth user: %w", err)
	}

	// Rebind path: no row owns this (issuer, subject) yet, but the IdP
	// vouched for the email (email_verified) and exactly one live user
	// carries it under a DIFFERENT issuer. Re-key that row instead of
	// inserting a duplicate. This is what lets a Keycloak realm switch
	// (new issuer URL + new subject UUIDs) and re-provisioned invited
	// accounts converge on the existing user — memberships, RBAC grants
	// and API keys all hang off users.id and survive untouched. Zero or
	// 2+ email matches fall through to a fresh insert: guessing between
	// ambiguous rows would risk binding the login to someone else's
	// account. Same-issuer matches never rebind — within one realm the
	// subject is the identity, and email reuse there must not steal rows.
	// Only an account under an issuer Tokamak has moved away from may be
	// re-keyed (DefaultRebindIssuers): an email match alone never links an
	// identity from anywhere else.
	exact, _ := json.Marshal(nonNilStrings(s.rebindExact))
	prefixes, _ := json.Marshal(nonNilStrings(s.rebindPrefixes))
	if email := strings.TrimSpace(in.Email); email != "" && in.EmailVerified && (len(s.rebindExact) > 0 || len(s.rebindPrefixes) > 0) {
		out, _, err = scanUser(s.db.QueryRowContext(ctx, `
UPDATE users u SET
  auth_provider = $1,
  issuer = $2,
  subject = $3,
  username = COALESCE(NULLIF($4, ''), u.username),
  email = COALESCE(NULLIF($5, ''), u.email),
  email_verified = true,
  name = COALESCE(NULLIF($6, ''), u.name),
  picture = COALESCE(NULLIF($7, ''), u.picture),
  updated_at = now()
WHERE u.id = (
  SELECT m.id FROM (
    SELECT id, issuer, count(*) OVER () AS matches
    FROM users
    WHERE lower(email) = lower($5) AND deleted_at IS NULL AND issuer <> $2
  ) m
  WHERE m.matches = 1
    AND (m.issuer IN (SELECT jsonb_array_elements_text($8::jsonb))
         OR EXISTS (SELECT 1 FROM jsonb_array_elements_text($9::jsonb) p(prefix) WHERE starts_with(m.issuer, p.prefix)))
)
  -- Recheck the locked target, not only the statement-snapshot candidate.
  -- Another claimer may have rebound it while this UPDATE waited.
  AND lower(u.email) = lower($5) AND u.deleted_at IS NULL AND u.issuer <> $2
  AND (u.issuer IN (SELECT jsonb_array_elements_text($8::jsonb))
       OR EXISTS (SELECT 1 FROM jsonb_array_elements_text($9::jsonb) p(prefix) WHERE starts_with(u.issuer, p.prefix)))
`+upsertUserReturning+`, false`,
			provider, issuer, subject, in.Username, email, in.Name, in.Picture, string(exact), string(prefixes)))
		if err == nil {
			log.Info().Int64("user_id", out.ID).Str("issuer", issuer).Str("email", out.Email).
				Msg("rebound existing user to new (issuer, subject) via verified email")
			return out, nil
		}
		// A unique violation means a concurrent request claimed the
		// (issuer, subject) pair between our fast path and here; the
		// insert below resolves to that row via ON CONFLICT.
		if !errors.Is(err, sql.ErrNoRows) && !isUniqueViolation(err) {
			return identity.User{}, fmt.Errorf("rebind auth user by email: %w", err)
		}
	}

	// New principal: first login of an identity we cannot link to any
	// existing account. ON CONFLICT keeps concurrent first logins of the
	// same identity converging on one row.
	var inserted bool
	out, inserted, err = scanUser(s.db.QueryRowContext(ctx, `
INSERT INTO users (auth_provider, issuer, subject, username, email, name, picture, updated_at, email_verified)
VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), NULLIF($6, ''), NULLIF($7, ''), now(), $8 AND NULLIF($5, '') IS NOT NULL)
ON CONFLICT (issuer, subject) DO UPDATE SET
  auth_provider = EXCLUDED.auth_provider,
  username = COALESCE(EXCLUDED.username, users.username),
  email = COALESCE(EXCLUDED.email, users.email),
  email_verified = EXCLUDED.email_verified,
  name = COALESCE(EXCLUDED.name, users.name),
  picture = COALESCE(EXCLUDED.picture, users.picture),
  updated_at = now()
`+upsertUserReturning+`, (xmax = 0)`,
		provider, issuer, subject, in.Username, in.Email, in.Name, in.Picture, in.EmailVerified))
	if err != nil {
		return identity.User{}, fmt.Errorf("upsert auth user: %w", err)
	}
	if inserted {
		// Every principal holds the platform Member baseline from birth
		// (platform.organization.view etc.) — previously seeded by core's
		// post-login materializer; with auth owning identity AND RBAC the
		// grant happens where the user is created. Best-effort: a miss is
		// repaired by the next sweep/seed, and must not fail the login.
		if err := s.ensurePlatformMember(ctx, out.ID); err != nil {
			log.Warn().Err(err).Int64("user_id", out.ID).
				Msg("platform member baseline grant failed — login proceeds, next seed/sweep repairs it")
			return out, nil //nolint:nilerr // login succeeds; grant is self-healing
		}
	}
	return out, nil
}

// ensurePlatformMember grants the platform/member system role when the user
// holds no platform-scope assignment yet. Idempotent.
func (s *Store) ensurePlatformMember(ctx context.Context, userID int64) error {
	principalID := strconv.FormatInt(userID, 10)
	var hasPlatform bool
	if err := s.db.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1 FROM rbac_assignments
  WHERE principal_kind = 'user' AND principal_id = $1 AND scope_kind = 'platform'
    AND (expires_at IS NULL OR expires_at > now())
)`, principalID).Scan(&hasPlatform); err != nil {
		return fmt.Errorf("check platform baseline: %w", err)
	}
	if hasPlatform {
		return nil
	}
	roleID, err := s.systemRoleID(ctx, "platform", "member")
	if err != nil {
		return err
	}
	_, err = s.Assign(ctx, rbac.AssignInput{
		PrincipalKind: rbac.PrincipalKindUser,
		PrincipalID:   principalID,
		RoleID:        roleID,
		ScopeKind:     "platform",
	})
	return err
}

// ensurePlatformMemberTx is ensurePlatformMember inside the caller's
// transaction (AssignTx: the same audited write, version bump and audit row),
// so a new local account and its baseline commit together on the caller's
// connection, without borrowing another one from the pool.
func (s *Store) ensurePlatformMemberTx(ctx context.Context, tx *sql.Tx, userID int64) error {
	principalID := strconv.FormatInt(userID, 10)
	var hasPlatform bool
	if err := tx.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1 FROM rbac_assignments
  WHERE principal_kind = 'user' AND principal_id = $1 AND scope_kind = 'platform'
    AND (expires_at IS NULL OR expires_at > now())
)`, principalID).Scan(&hasPlatform); err != nil {
		return fmt.Errorf("check platform baseline: %w", err)
	}
	if hasPlatform {
		return nil
	}
	roleID, err := systemRoleIDOn(ctx, tx, "platform", "member")
	if err != nil {
		return err
	}
	_, err = s.AssignTx(ctx, tx, rbac.AssignInput{
		PrincipalKind: rbac.PrincipalKindUser,
		PrincipalID:   principalID,
		RoleID:        roleID,
		ScopeKind:     "platform",
	})
	return err
}

func (s *Store) StoreRefreshToken(ctx context.Context, userID int64, tokenHash string, expiresAt time.Time) error {
	if s == nil {
		return ErrNoCredential
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO refresh_tokens (user_id, token_hash, expires_at)
VALUES ($1, $2, $3)`, userID, tokenHash, expiresAt.UTC())
	if err != nil {
		return fmt.Errorf("store auth refresh token: %w", err)
	}
	return nil
}

func (s *Store) ValidateRefreshToken(ctx context.Context, tokenHash string) (int64, error) {
	if s == nil {
		return 0, ErrNoCredential
	}
	var userID int64
	err := s.db.QueryRowContext(ctx, `
SELECT user_id
FROM refresh_tokens
WHERE token_hash = $1
  AND revoked_at IS NULL
  AND expires_at > now()
LIMIT 1`, tokenHash).Scan(&userID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrInvalidCredential
		}
		return 0, fmt.Errorf("validate auth refresh token: %w", err)
	}
	return userID, nil
}

func (s *Store) RevokeRefreshToken(ctx context.Context, tokenHash string) error {
	if s == nil {
		return ErrNoCredential
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE refresh_tokens
SET revoked_at = now()
WHERE token_hash = $1 AND revoked_at IS NULL`, tokenHash)
	if err != nil {
		return fmt.Errorf("revoke auth refresh token: %w", err)
	}
	return nil
}

// RevokeUserSessions revokes every refresh token of the Tokamak user an
// identity-provider account maps to. A password reset calls it so sessions
// minted by emailed-code sign-in (which Keycloak knows nothing about) end with
// the Keycloak ones. Access tokens already issued still expire on their own
// (JWT_ACCESS_TOKEN_TTL); what ends at once is the ability to renew them.
func (s *Store) RevokeUserSessions(ctx context.Context, issuer, subject string) error {
	if s == nil {
		return ErrNoCredential
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE refresh_tokens SET revoked_at = now()
WHERE revoked_at IS NULL
  AND user_id IN (SELECT id FROM users WHERE issuer = $1 AND subject = $2)`, issuer, subject)
	if err != nil {
		return fmt.Errorf("revoke user sessions: %w", err)
	}
	return nil
}

func (s *Store) CreateAPIKey(ctx context.Context, key apikey.Key) (apikey.Key, error) {
	if s == nil {
		return apikey.Key{}, ErrNoCredential
	}
	if key.DefaultTeamID > 0 {
		return s.createDefaultTeamKey(ctx, key)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return apikey.Key{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op once committed
	created, err := insertAPIKey(ctx, tx, key)
	if err != nil {
		return apikey.Key{}, err
	}
	if err := tx.Commit(); err != nil {
		return apikey.Key{}, err
	}
	return created, nil
}

// insertAPIKey is the ONE api_keys INSERT statement.
//
// It takes a rowQuerier rather than the pool so the mint that must re-prove
// PP-3's owner view can run it on that verification's TRANSACTION
// (CreateAPIKeyVerifyingOwnerView). Two copies of this statement would be the
// obvious alternative and the wrong one: the copy on the transactional path is
// exactly the one whose column list must not drift.
func insertAPIKey(ctx context.Context, q rowQuerier, key apikey.Key) (apikey.Key, error) {
	tx, ok := q.(*sql.Tx)
	if !ok {
		return apikey.Key{}, fmt.Errorf("API key issuance requires a transaction")
	}
	if err := prepareKeyIssuance(ctx, tx, key); err != nil {
		return apikey.Key{}, err
	}
	kind := key.Kind
	if kind == "" {
		kind = apikey.KindInference
	}
	// billing_subject_id and provisioning_intent_id are mutually exclusive in
	// practice (bound vs pending_org) but the INSERT does not enforce that:
	// the caller that resolves the binding is the one that knows which case it
	// is, and a CHECK here would have to be relaxed the moment an intent
	// activates and writes both.
	// Agent classification is optional at mint. When present the row
	// starts at revision 1 and the audit trigger records that first
	// assignment; when absent every agent column stays NULL and the revision
	// is 0, which is what the edit endpoint's expected_revision compares to.
	// An agent key has no user owner: user_id stays NULL and the
	// owning service account and its container are recorded instead, exactly
	// the schema shape its single-owner CHECK and container triggers enforce.
	// It carries no agent classification (ck_api_keys_service_inference).
	row := q.QueryRowContext(ctx, `
INSERT INTO api_keys (user_id, organization_id, name, prefix, suffix, hash, source, kind, is_system, expires_at,
                      billing_subject_id, provisioning_intent_id, default_team_id, installation_id, client_name,
                      agent_type, agent_label, agent_key, agent_revision, agent_assigned_at, agent_assigned_by,
                      service_account_id, team_id)
VALUES (NULLIF($1::bigint, 0), NULLIF($2, 0), $3, $4, $5, $6, $7, $8, $9, $10, NULLIF($11, ''), NULLIF($12, '')::uuid, NULLIF($13,0),NULLIF($14,'')::uuid,NULLIF($15,''),
        NULLIF($16::text, ''), NULLIF($17::text, ''), NULLIF($18::text, ''),
        CASE WHEN $16::text <> '' THEN 1 ELSE 0 END,
        CASE WHEN $16::text <> '' THEN now() END,
        CASE WHEN $16::text <> '' THEN NULLIF($1::bigint, 0) END,
        NULLIF($19::bigint, 0), NULLIF($20::bigint, 0))
RETURNING `+apiKeyColumns,
		key.UserID, key.OrganizationID, key.Name, key.Prefix, key.Suffix, key.Hash, key.Source,
		string(kind), key.IsSystem, key.ExpiresAt.UTC(),
		strings.TrimSpace(key.BillingSubjectID), strings.TrimSpace(key.ProvisioningIntentID), key.DefaultTeamID, key.InstallationID, key.ClientName,
		key.AgentType, key.AgentLabel, key.AgentID, key.ServiceAccountID, key.TeamID)
	created, err := scanAPIKey(row)
	if err != nil {
		return apikey.Key{}, fmt.Errorf("create auth api key: %w", err)
	}
	return created, nil
}

func (s *Store) ListAPIKeys(ctx context.Context, userID int64, includeSystem bool) ([]apikey.Key, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	//nolint:gosec // G202: only package-level column lists and fixed placeholders are concatenated; values are bound parameters
	query := `
SELECT ` + apiKeyColumns + `
FROM api_keys
WHERE user_id = $1`
	args := []any{userID}
	if !includeSystem {
		query += " AND is_system = false"
	}
	query += " ORDER BY created_at DESC"
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list auth api keys: %w", err)
	}
	defer rows.Close()
	var out []apikey.Key
	for rows.Next() {
		key, err := scanAPIKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, key)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate auth api keys: %w", err)
	}
	return out, nil
}

// ListAPIKeysByIDs returns the user's keys whose ids are in ids (system keys
// included), newest first. The predicate is user_id AND id, so an id the user
// does not own is simply absent from the answer.
func (s *Store) ListAPIKeysByIDs(ctx context.Context, userID int64, ids []string) ([]apikey.Key, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	if len(ids) == 0 {
		return []apikey.Key{}, nil
	}
	//nolint:gosec // G202: only package-level column lists and fixed placeholders are concatenated; values are bound parameters
	rows, err := s.db.QueryContext(ctx, `
SELECT `+apiKeyColumns+`
FROM api_keys
WHERE user_id = $1 AND id::text = ANY($2)
ORDER BY created_at DESC`, userID, ids)
	if err != nil {
		return nil, fmt.Errorf("list auth api keys by id: %w", err)
	}
	defer rows.Close()
	out := make([]apikey.Key, 0, len(ids))
	for rows.Next() {
		key, err := scanAPIKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, key)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate auth api keys by id: %w", err)
	}
	return out, nil
}

func (s *Store) FindAPIKeyByID(ctx context.Context, id string) (apikey.Key, bool, error) {
	if s == nil {
		return apikey.Key{}, false, ErrNoCredential
	}
	//nolint:gosec // G202: only package-level column lists and fixed placeholders are concatenated; values are bound parameters
	row := s.db.QueryRowContext(ctx, `
SELECT `+apiKeyColumns+`
FROM api_keys
WHERE id::text = $1`, id)
	key, err := scanAPIKey(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return apikey.Key{}, false, nil
		}
		return apikey.Key{}, false, err
	}
	return key, true, nil
}

func (s *Store) FindActiveSystemAPIKey(ctx context.Context, userID int64) (apikey.Key, bool, error) {
	if s == nil {
		return apikey.Key{}, false, ErrNoCredential
	}
	// disabled_at is filtered too: "get or create an ACTIVE system key" must
	// not hand back a key an operator disabled — otherwise the caller
	// receives a credential every validation path refuses.
	//nolint:gosec // G202: only package-level column lists and fixed placeholders are concatenated; values are bound parameters
	row := s.db.QueryRowContext(ctx, `
SELECT `+apiKeyColumns+`
FROM api_keys
WHERE user_id = $1
  AND is_system = true
  AND revoked_at IS NULL
  AND disabled_at IS NULL
  AND expires_at > now()
ORDER BY expires_at DESC
LIMIT 1`, userID)
	key, err := scanAPIKey(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return apikey.Key{}, false, nil
		}
		return apikey.Key{}, false, err
	}
	return key, true, nil
}

func (s *Store) RevokeAPIKey(ctx context.Context, id string, revokedAt time.Time) error {
	if s == nil {
		return ErrNoCredential
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE api_keys
SET revoked_at = $2, updated_at = now()
WHERE id::text = $1 AND revoked_at IS NULL`, id, revokedAt.UTC())
	if err != nil {
		return fmt.Errorf("revoke auth api key: %w", err)
	}
	return nil
}

// SetAPIKeyDisabled flips the key's reversible disabled state and returns
// the updated row. The bool is false when no live key matched — either the
// id does not exist or the key is REVOKED, which is terminal: a revoked key
// can never be re-enabled, so the WHERE clause refuses it here as well as in
// the application-layer pre-check.
//
// Disabling is idempotent: COALESCE keeps the original disabled_at instant so
// a double-click cannot reset the audit trail. Enabling clears the column
// unconditionally (enabling an already-enabled key is a no-op write).
func (s *Store) SetAPIKeyDisabled(ctx context.Context, id string, disabled bool) (apikey.Key, bool, error) {
	if s == nil {
		return apikey.Key{}, false, ErrNoCredential
	}
	if disabled {
		return s.setAPIKeyDisabledRow(ctx, s.db.QueryRowContext(ctx, `
UPDATE api_keys
SET disabled_at = COALESCE(disabled_at, now()), updated_at = now()
WHERE id::text = $1 AND revoked_at IS NULL
RETURNING `+apiKeyColumns, id))
	}
	// Re-enabling clears the reason with the instant. A key an organization
	// disabled with the owner's membership does not match: only
	// the membership sync turns it back on, so the owner cannot re-arm a key
	// in an org that has switched them off.
	//
	// Re-enable: lock the owner's membership in the key's organization FIRST
	// (lockMembershipsTx, the lock every membership writer takes before the
	// keys) and refuse while it is disabled. A disable
	// that commits first is seen after the wait; one that starts later waits
	// for this commit and then turns the re-enabled key off with its own
	// reason. The refusal changes nothing: the key keeps the instant and the
	// reason (NULL: the owner's own switch) it had.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return apikey.Key{}, false, fmt.Errorf("begin api key enable: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := setMemberSyncLockTimeout(ctx, tx); err != nil {
		return apikey.Key{}, false, err
	}
	var userID, orgID sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
SELECT user_id, organization_id FROM api_keys WHERE id::text = $1`, id).Scan(&userID, &orgID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return apikey.Key{}, false, nil
		}
		return apikey.Key{}, false, fmt.Errorf("read api key owner: %w", err)
	}
	if userID.Valid && orgID.Valid {
		locked, err := lockMembershipsTx(ctx, tx, orgID.Int64, userID.Int64)
		if err != nil {
			return apikey.Key{}, false, err
		}
		if locked[userID.Int64] {
			return apikey.Key{}, false, apikey.ErrDisabledByOrganization
		}
	}
	// The binding the lock was taken for must still be the key's binding.
	key, ok, err := s.setAPIKeyDisabledRow(ctx, tx.QueryRowContext(ctx, `
UPDATE api_keys
SET disabled_at = NULL, disabled_reason = NULL, updated_at = now()
WHERE id::text = $1 AND revoked_at IS NULL
  AND (disabled_reason IS NULL OR disabled_reason NOT IN ('`+apikey.DisabledReasonOrgMembershipDisabled+`', '`+apikey.DisabledReasonOrgMembershipRemoved+`'))
  AND organization_id IS NOT DISTINCT FROM $2
RETURNING `+apiKeyColumns, id, orgID))
	if err != nil || !ok {
		return key, ok, err
	}
	if err := tx.Commit(); err != nil {
		return apikey.Key{}, false, fmt.Errorf("commit api key enable: %w", err)
	}
	return key, true, nil
}

func (s *Store) setAPIKeyDisabledRow(ctx context.Context, row *sql.Row) (apikey.Key, bool, error) {
	key, err := scanAPIKey(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return apikey.Key{}, false, nil
		}
		return apikey.Key{}, false, fmt.Errorf("set auth api key disabled: %w", err)
	}
	return key, true, nil
}

func (s *Store) HardDeleteAPIKey(ctx context.Context, id string) error {
	if s == nil {
		return ErrNoCredential
	}
	_, err := s.db.ExecContext(ctx, "DELETE FROM api_keys WHERE id::text = $1", id)
	if err != nil {
		return fmt.Errorf("delete auth api key: %w", err)
	}
	return nil
}

func (s *Store) RBACVersion(ctx context.Context) (int64, error) {
	version, err := s.rbacVersion(ctx)
	return int64(version), err
}

func (s *Store) IsPlatformAdmin(ctx context.Context, userID int64) (bool, error) {
	if s == nil {
		return false, ErrNoCredential
	}
	// Role permissions expand through the inheritance closure so a custom
	// platform role inheriting from Admin/Owner also counts.
	rows, err := s.db.QueryContext(ctx, `
WITH RECURSIVE`+roleClosureCTE+`
SELECT p.name
FROM rbac_assignments a
JOIN role_closure c ON c.root_id = a.role_id
JOIN rbac_role_grants g ON g.role_id = c.role_id
JOIN rbac_permission_catalog p ON p.id = g.permission_id
WHERE a.principal_kind = 'user'
  AND a.principal_id = $1
  AND a.scope_kind = 'platform'
  AND (a.expires_at IS NULL OR a.expires_at > now())`, strconv.FormatInt(userID, 10))
	if err != nil {
		return false, fmt.Errorf("load auth platform permissions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var permission string
		if err := rows.Scan(&permission); err != nil {
			return false, fmt.Errorf("scan auth platform permission: %w", err)
		}
		if permission == "admin.users.manage" || permission == "admin.workspace.manage" || permission == "org.admin" {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate auth platform permissions: %w", err)
	}
	return false, nil
}

func (s *Store) ListRBACPermissions(ctx context.Context) ([]rbac.Permission, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, public_id, name, COALESCE(description, ''), scope_kind, resource, action
FROM rbac_permission_catalog
ORDER BY scope_kind, resource, action, name`)
	if err != nil {
		return nil, fmt.Errorf("list auth rbac permissions: %w", err)
	}
	defer rows.Close()
	var out []rbac.Permission
	for rows.Next() {
		var permission rbac.Permission
		if err := rows.Scan(
			&permission.ID,
			&permission.PublicID,
			&permission.Name,
			&permission.Description,
			&permission.ScopeKind,
			&permission.Resource,
			&permission.Action,
		); err != nil {
			return nil, fmt.Errorf("scan auth rbac permission: %w", err)
		}
		out = append(out, permission)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate auth rbac permissions: %w", err)
	}
	return out, nil
}

type apiKeyScanner interface {
	Scan(dest ...any) error
}

// apiKeyColumns is the single projection every api_keys read/RETURNING uses.
//
// attributed_team_id is computed, never stored: attributedTeamSQL resolves the
// explicit default_team_id or, for a key that predates the team question, the
// owner's derived team — the very expression ValidateAPIKey puts in the
// delegation claim. Reporting it here is what lets the key list say "this key
// attributes to team X" truthfully for a legacy key whose stored column is
// NULL, instead of "no team attribution" while its spend lands on a team.
// Keeping it in one place is what stops a new column (kind, disabled_at —
// the schema) from being surfaced by some queries and silently
// dropped by others, which would make a key look enabled on one code path
// and disabled on another.
// The binding columns are part of the same projection for
// the same reason: a read path that dropped billing_subject_id would report a
// bound key as unbound, i.e. as free-tier, and a read path that dropped
// provisioning_intent_id would report a pending_org key as legacy-unbound —
// the exact conflation PB-12 forbids.
//
// provisioning_state is resolved through the intent, never stored on the key:
// a copy would go stale the instant core advanced the intent, and the whole
// point of the column is to answer "may this key serve inference right now".
// The correlated subquery costs nothing on the overwhelmingly common path
// because provisioning_intent_id is NULL there.
var apiKeyColumns = `id::text, COALESCE(user_id, 0), COALESCE(organization_id, 0), name, prefix, suffix, hash, source,
       kind, is_system, expires_at, revoked_at, disabled_at, last_used_at, created_at, updated_at,
       COALESCE(billing_subject_id, ''), COALESCE(provisioning_intent_id::text, ''),
       COALESCE((SELECT i.state FROM org_provisioning_intents i WHERE i.id = api_keys.provisioning_intent_id), ''), COALESCE(default_team_id,0),
       ` + attributedTeamSQL("api_keys") + `, COALESCE(installation_id::text,''), COALESCE(client_name,''),
       COALESCE(agent_type, ''), COALESCE(agent_label, ''), COALESCE(agent_key, ''), COALESCE(agent_revision, 0), agent_assigned_at,
       COALESCE(service_account_id, 0), COALESCE(team_id, 0), COALESCE(disabled_reason, '')`

// scanAPIKey expects both owner columns to arrive already coalesced to 0.
//
// api_keys.user_id became NULLable in the schema: a service-account-owned key
// records its owner in service_account_id and leaves user_id NULL. Key.UserID
// is a plain int64, so a NULL would fail the scan with an opaque conversion
// error rather than a clean result. Two of the three callers filter on
// `user_id = $1`, which no NULL row can satisfy, but FindAPIKeyByID selects on
// the id alone and would hit the first service-account key written. Coalescing
// in the query — the same thing the nullable organization_id has always done
// here — keeps "no user owner" reading as 0 for every caller.
func scanAPIKey(scanner apiKeyScanner) (apikey.Key, error) {
	var key apikey.Key
	var kind string
	err := scanner.Scan(
		&key.ID,
		&key.UserID,
		&key.OrganizationID,
		&key.Name,
		&key.Prefix,
		&key.Suffix,
		&key.Hash,
		&key.Source,
		&kind,
		&key.IsSystem,
		&key.ExpiresAt,
		&key.RevokedAt,
		&key.DisabledAt,
		&key.LastUsedAt,
		&key.CreatedAt,
		&key.UpdatedAt,
		&key.BillingSubjectID,
		&key.ProvisioningIntentID,
		&key.ProvisioningState,
		&key.DefaultTeamID,
		&key.AttributedTeamID,
		&key.InstallationID,
		&key.ClientName,
		&key.AgentType,
		&key.AgentLabel,
		&key.AgentID,
		&key.AgentRevision,
		&key.AgentAssignedAt,
		&key.ServiceAccountID,
		&key.TeamID,
		&key.DisabledReason,
	)
	if err != nil {
		return apikey.Key{}, err
	}
	key.Kind = apikey.Kind(kind)
	return key, nil
}

func (s *Store) IdentityFromBearer(ctx context.Context, rawToken string) (Identity, bool, error) {
	if s == nil {
		return Identity{}, false, ErrNoCredential
	}
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return Identity{}, false, ErrNoCredential
	}
	// API keys (Tokamak-minted sk_live_* / sk_test_* / sk-* tokens) must
	// dispatch to ValidateAPIKey before the JWT parsers run — otherwise
	// the gateway's identity-resolution call (GET /api/auth/identity with
	// Authorization: Bearer sk_live_...) tries to parse the API key as a
	// JWT, fails, and returns 401. ValidateAPIKey hashes the raw token
	// and looks it up in tokamak_auth.api_keys; mirrors the dispatch
	// shape tokamak-core's auth middleware (isLikelyAPIKeyToken) uses.
	if looksLikeAPIKey(rawToken) {
		return s.ValidateAPIKey(ctx, rawToken)
	}
	// Peek the JWT header so RS256 tokens issued by an external OIDC
	// provider (Keycloak today) get routed to the OIDC validator, while
	// HS256 self-signed tokens stay on the HMAC path. If we can't read the
	// header, fall through to the HMAC code so behavior matches pre-OIDC.
	if alg, headerErr := oidc.PeekAlgorithm(rawToken); headerErr == nil && alg == "RS256" {
		return s.identityFromOIDCBearer(ctx, rawToken)
	}
	if s.jwtSecret == "" {
		return Identity{}, false, ErrUnsupportedCredential
	}
	claims := jwt.MapClaims{}
	opts := []jwt.ParserOption{jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired()}
	if s.jwtAudience != "" {
		opts = append(opts, jwt.WithAudience(s.jwtAudience))
	}
	token, err := jwt.ParseWithClaims(rawToken, claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method %s", t.Method.Alg())
		}
		return []byte(s.jwtSecret), nil
	}, opts...)
	if err != nil || token == nil || !token.Valid {
		return Identity{}, false, ErrInvalidCredential
	}
	issuer := claimString(claims, "iss")
	purpose, present := claims["type"]
	if (present && purpose != "access") || (!present && claims["tokamak.token.lightweight"] != true) {
		return Identity{}, false, ErrInvalidCredential
	}
	if s.requireIssuer && s.jwtIssuer != "" && issuer != s.jwtIssuer {
		return Identity{}, false, ErrInvalidCredential
	}
	subject := claimString(claims, "sub")
	if subject == "" {
		return Identity{}, false, ErrInvalidCredential
	}

	identity, err := s.findUserForToken(ctx, issuer, subject)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// A token with a valid signature but no users row is NOT an
			// identity. Fabricating one from claims here let the gateway
			// mint delegations for nonexistent users, which core's
			// self-heal then mirrored as placeholder principals on every
			// request — the June 2026 invite-flow runaway that minted
			// 200+ duplicate users for a single invitee. Reject instead;
			// the caller must re-authenticate through the IdP so the
			// OIDC path can (re)provision a real account.
			return Identity{}, false, ErrInvalidCredential
		}
		return Identity{}, false, err
	}
	// Tokens auth signs itself (emailed code, preview) never come through an
	// organization's provider, so an enforced domain refuses them.
	if err := s.checkLogin(ctx, identity.Email, ""); err != nil {
		return Identity{}, false, err
	}
	identity.AuthMethod = "jwt"
	identity.RBACVersion = maxInt64(identity.RBACVersion, claimInt64(claims, "tokamak.rbac_version"))
	return s.restrictSessionWorkspace(ctx, identity)
}

// Keep account-level access available for verified-domain enrollment while
// assigning a workspace and billing subject only to active members.
func (s *Store) restrictSessionWorkspace(ctx context.Context, out Identity) (Identity, bool, error) {
	if s.workspaceOrgID == 0 {
		return out, true, nil
	}
	userID, err := strconv.ParseInt(out.ID, 10, 64)
	if err != nil {
		return Identity{}, false, fmt.Errorf("resolve workspace session user: %w", err)
	}
	subject, err := s.sessionBillingSubject(ctx, userID, s.workspaceOrgID)
	if err != nil {
		return Identity{}, false, err
	}
	out.OrganizationID = 0
	out.BillingSubjectID = subject
	if subject != "" {
		out.OrganizationID = s.workspaceOrgID
	}
	return out, true, nil
}

// identityFromOIDCBearer validates an RS256 OIDC token, ensures the subject
// has a row in tokamak_auth.users (upserting on first hit), and returns the
// canonical identity. Token validation failures map to ErrInvalidCredential.
func (s *Store) identityFromOIDCBearer(ctx context.Context, rawToken string) (Identity, bool, error) {
	if s == nil || s.oidc == nil {
		return Identity{}, false, ErrUnsupportedCredential
	}
	claims, err := s.oidc.Validate(ctx, rawToken)
	if err != nil {
		return Identity{}, false, fmt.Errorf("%w: %w", ErrInvalidCredential, err)
	}
	out, err := s.IdentityFromOIDCClaims(ctx, claims)
	if err != nil {
		return Identity{}, false, err
	}
	return s.restrictSessionWorkspace(ctx, out)
}

// IdentityFromOIDCClaims resolves validated realm claims to a live account:
// upsert (refresh, re-key or create), then every account rule a session must
// pass. Shared by session bearers and connected-application eligibility, so
// an application's sign-in is held to the same rules as Tokamak's own.
func (s *Store) IdentityFromOIDCClaims(ctx context.Context, claims oidc.Claims) (Identity, error) {
	// Before any account is created or rebound: an organization's provider may
	// only vouch for its own verified domains, and an enforced domain may only
	// sign in through its organization's provider.
	if err := s.checkLogin(ctx, claims.Email, claims.IdentityProvider); err != nil {
		return Identity{}, err
	}
	// A login without the claim (a realm password, Keycloak's own page) can
	// still be an account an organization's provider created for an address
	// outside its domains. Ask Keycloak for the account's provider links
	// whenever Tokamak first meets the subject or its email changes.
	if s.brokerCheck != nil {
		stored, found, err := s.storedEmail(ctx, claims.Issuer, claims.Subject)
		if err != nil {
			return Identity{}, err
		}
		if !found || !strings.EqualFold(strings.TrimSpace(stored), strings.TrimSpace(claims.Email)) {
			if err := s.brokerCheck(ctx, claims.Subject, claims.Email); err != nil {
				return Identity{}, err
			}
		}
	}
	external := identity.ExternalIdentity{
		Provider:      "keycloak",
		Issuer:        claims.Issuer,
		Subject:       claims.Subject,
		Username:      claims.PreferredUsername,
		Email:         claims.Email,
		EmailVerified: claims.EmailVerified,
		Name:          claims.Name,
		Picture:       claims.Picture,
	}
	user, err := s.UpsertUser(ctx, external)
	if err != nil {
		return Identity{}, fmt.Errorf("upsert oidc identity: %w", err)
	}
	// A suspended or deleted account must not resolve to a live identity, even though the
	// IdP still vouches for the token. The API-key/HMAC paths gate on
	// disabled_at inline in SQL; the OIDC path upserts unconditionally (to keep
	// the profile fresh for re-activation), so the suspend check lives here.
	// Rejecting mid-flight means an admin's deactivate takes effect on the
	// user's very next gateway request, not only when their token expires.
	if disabled, derr := s.userDisabledByID(ctx, user.ID); derr != nil {
		return Identity{}, fmt.Errorf("check disabled: %w", derr)
	} else if disabled {
		return Identity{}, ErrAccountSuspended
	}
	version, _ := s.rbacVersion(ctx)
	// The payer for a session credential is the caller's active org (see
	// Identity.BillingSubjectID). A lookup failure or an org-less user leaves
	// this empty, which reads as unbound ⇒ free-models-only (PB-3) — the
	// fail-closed answer, and never a fallback to the numeric org id.
	//
	// Resolved through sessionBillingSubject so this path applies the SAME
	// admissibility rule as the HMAC path's sessionIdentityColumns: active
	// membership in a live, non-archived org. organizationPublicID would have
	// been wrong here — it checks the ORG is admissible but not that the caller
	// is still a MEMBER, which is the former-member cost-shifting hole
	// documented on sessionBillingSubject.
	//
	// The error is PROPAGATED, not discarded. "No admissible payer" already has
	// its own representation (an empty subject, from no matching row), so an
	// error here is a database failure — and answering it with an empty subject
	// would silently reclassify a paying session as unbound for the duration of
	// the blip. The HMAC path fails the whole identity lookup on a database
	// error because the subject rides in the same query; this makes the OIDC
	// path agree.
	subject, err := s.sessionBillingSubject(ctx, user.ID, user.ActiveOrganizationID)
	if err != nil {
		return Identity{}, fmt.Errorf("resolve oidc session payer: %w", err)
	}
	out := Identity{
		ID:               strconv.FormatInt(user.ID, 10),
		Subject:          user.Subject,
		Username:         user.Username,
		Email:            user.Email,
		EmailVerified:    user.EmailVerified,
		Name:             user.Name,
		Picture:          user.Picture,
		AuthMethod:       "oidc",
		OrganizationID:   user.ActiveOrganizationID,
		RBACVersion:      int64(version),
		BillingSubjectID: subject,
		PublicID:         user.PublicID,
	}
	return out, nil
}

func (s *Store) ValidateAPIKey(ctx context.Context, apiKey string) (Identity, bool, error) {
	if s == nil {
		return Identity{}, false, ErrNoCredential
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return Identity{}, false, ErrNoCredential
	}
	hash := hashAPIKey(apiKey)
	//nolint:gosec // G202: only package-level column lists and fixed placeholders are concatenated; values are bound parameters
	row := s.db.QueryRowContext(ctx, `
SELECT
  u.id::text,
  u.subject,
  COALESCE(u.username, ''),
  COALESCE(u.email, ''),
  COALESCE(u.name, ''),
  COALESCE(u.picture, ''),
  -- Org resolution: when the key was minted with an explicit organization_id
  -- (snapshotted from the owner's active org at creation), that org is
  -- authoritative and the key stays PINNED to it — switching the owner's
  -- active org no longer moves the key. Only keys with a NULL/0 org (created
  -- before the column, or while the owner had no active org) fall back to the
  -- owner's live active_organization_id.
  --
  -- This is the RBAC/analytics scope and it stays exactly as it was. It is
  -- NOT the payer: contract PB-8 keeps the two independent, and PB-2 requires
  -- the payer to be immutable, which a fallback to a live active org is not.
  -- The payer is billing_subject_id below.
  COALESCE(NULLIF(k.organization_id, 0), u.active_organization_id, 0),
  k.id::text,
  k.source,
  k.kind,
  k.is_system,
  COALESCE((SELECT schema_version FROM rbac_meta WHERE id = 1), 1),
  -- The payer. Snapshotted at mint (immutable, PB-2) and falling back to the
  -- bound org's mirrored public_id only for a key bound before the snapshot
  -- column existed. Crucially the join is on k.organization_id ALONE — never
  -- on the COALESCE above — so a floating key resolves NO subject and is
  -- correctly reported as unbound (PB-3, free-models-only) rather than
  -- silently spending whichever org its owner last switched to.
  COALESCE(NULLIF(k.billing_subject_id, ''), bo.public_id, ''),
  COALESCE(k.provisioning_intent_id::text, ''),
  COALESCE(pi.state, ''),
  -- The team this credential attributes to: attributedTeamSQL, shared with
  -- the owner-facing projection so a key listing reports exactly the team the
  -- next request will carry. See that function for the derivation contract.
  `+attributedTeamSQL("k")+`,
  -- The manual agent classification as it stands for THIS request (000028).
  -- Read live with the credential, never cached: an owner's reassignment
  -- applies to the next admitted request and the revision says which one.
  COALESCE(k.agent_type, ''),
  COALESCE(k.agent_key, ''),
  COALESCE(k.agent_revision, 0),
  -- Resolve live team authority in this same credential snapshot. No cache or
  -- extra round-trip: removal must refuse the key, never drop its attribution.
  -- Keep the membership predicates aligned with defaultTeamMembershipQuery.
  CASE WHEN k.default_team_id IS NULL THEN true ELSE EXISTS (
    SELECT 1 FROM rbac_assignments a
    JOIN memberships m ON m.user_id = k.user_id AND m.organization_id = k.organization_id
    JOIN organizations o ON o.id = m.organization_id
    WHERE a.principal_kind = 'user' AND a.principal_id = k.user_id::text
      AND a.scope_kind = 'team' AND a.scope_id = k.default_team_id AND a.organization_id = k.organization_id
      AND (a.expires_at IS NULL OR a.expires_at > now())
      AND m.status = 'active' AND m.deleted_at IS NULL
      AND o.archived_at IS NULL AND o.deleted_at IS NULL
      AND EXISTS (SELECT 1 FROM rbac_role_grants g JOIN rbac_permission_catalog p ON p.id = g.permission_id
                  WHERE g.role_id = a.role_id AND p.name = 'team.view')
  ) END,
  -- An agent key (000032) resolves through its service account's backing
  -- principal; a personal key through its owner. The account must be live.
  COALESCE(sa.public_id, ''),
  -- The agent's capture ceiling, live: a change applies to the next request.
  COALESCE(sa.capture_mode, ''),
  u.principal_kind
FROM api_keys k
LEFT JOIN service_accounts sa ON sa.id = k.service_account_id
JOIN users u ON u.id = COALESCE(k.user_id, sa.principal_user_id)
LEFT JOIN organizations bo ON bo.id = k.organization_id
LEFT JOIN org_provisioning_intents pi ON pi.id = k.provisioning_intent_id
WHERE k.hash = $1
  AND ($2::bigint = 0 OR (bo.id = $2 AND bo.archived_at IS NULL AND bo.deleted_at IS NULL))
  AND k.revoked_at IS NULL
  -- Reversible disable (migration 000014) is refused with exactly the same
  -- shape as revoked/expired: no row -> ErrIdentityNotFound. Because the
  -- last_used_at write below only runs after a row is scanned, a refused
  -- attempt against a disabled key leaves last_used_at untouched.
  AND k.disabled_at IS NULL
  AND k.expires_at > now()
  AND u.deleted_at IS NULL
  AND u.disabled_at IS NULL
  AND (k.service_account_id IS NULL OR (sa.disabled_at IS NULL AND sa.deleted_at IS NULL))
  -- A disabled membership is no membership: a user-owned key bound to
  -- an org where its owner's membership is disabled never validates,
  -- whatever its own disabled_at says (an owner-switched-off key re-enabled
  -- while the membership was disabled, or a race with the disable). Same
  -- refusal shape as a disabled key.
  AND NOT EXISTS (SELECT 1 FROM memberships dm
    WHERE dm.organization_id = k.organization_id AND dm.user_id = k.user_id
      AND dm.disabled_at IS NOT NULL)
LIMIT 1`, hash, s.workspaceOrgID)
	var out Identity
	var intentID, intentState string
	var defaultTeamAllowed bool
	if err := row.Scan(
		&out.ID,
		&out.Subject,
		&out.Username,
		&out.Email,
		&out.Name,
		&out.Picture,
		&out.OrganizationID,
		&out.APIKeyID,
		&out.APIKeySource,
		&out.KeyClass,
		&out.IsSystem,
		&out.RBACVersion,
		&out.BillingSubjectID,
		&intentID,
		&intentState,
		&out.TeamID,
		&out.AgentType,
		&out.AgentID,
		&out.AgentRevision,
		&defaultTeamAllowed,
		&out.ServiceAccountID,
		&out.CaptureCap,
		&out.PrincipalKind,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Identity{}, false, ErrIdentityNotFound
		}
		return Identity{}, false, fmt.Errorf("validate auth api key: %w", err)
	}
	// A pending_org key is LIVE (not revoked, not disabled, not expired) so it
	// passes the WHERE above — which is why the refusal is evaluated here on
	// the scanned row rather than added as another predicate. It has to be:
	// PP-2 demands a DISTINCT answer (503 while provisioning, 403 once it
	// cannot succeed), and a WHERE clause can only produce "no row", i.e. 401
	// "bad credential", which would send the caller off to regenerate a key
	// that is in fact perfectly good and merely not ready.
	//
	// The last_used_at stamp is deliberately skipped on this path, exactly as
	// it is for a disabled key: a credential that was refused was not used.
	probe := apikey.Key{
		BillingSubjectID:     out.BillingSubjectID,
		ProvisioningIntentID: intentID,
		ProvisioningState:    intentState,
	}
	if refusal := probe.ProvisioningRefusal(); refusal.Status != 0 {
		if refusal.Retryable {
			return Identity{}, false, apikey.ErrOrgProvisioningPending
		}
		return Identity{}, false, apikey.ErrOrgProvisioningFailed
	}
	if !defaultTeamAllowed {
		return Identity{}, false, apikey.ErrDefaultTeamUnavailable
	}
	out.AuthMethod = "api_key"
	// Debounced: at most one write per key per lastUsedInterval, so the
	// column reads "used within the interval" (apikey_last_used.go).
	s.touchAPIKeyLastUsed(ctx, out.APIKeyID)
	return out, true, nil
}

func (s *Store) PermissionSnapshot(ctx context.Context, userID string) (PermissionSnapshot, bool, error) {
	if s == nil {
		return PermissionSnapshot{}, false, ErrNoCredential
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return PermissionSnapshot{}, false, ErrIdentityNotFound
	}
	userIDInt, err := strconv.ParseInt(userID, 10, 64)
	if err != nil || userIDInt <= 0 {
		return PermissionSnapshot{}, false, ErrIdentityNotFound
	}
	version, err := s.rbacVersion(ctx)
	if err != nil {
		return PermissionSnapshot{}, false, err
	}
	// Direct assignments UNION entity-attached scope role grants, with role
	// permissions expanded through the inheritance closure (custom roles
	// hold permissions only via inheritance). A scoped grant applies to
	// principals with any live assignment at that scope; platform grants
	// apply to everyone. This is the single permission resolution for the
	// platform — the authorize gate, /me/permissions, and peer services
	// (via the internal snapshot endpoint) all read it.
	rows, err := s.db.QueryContext(ctx, `
WITH RECURSIVE`+roleClosureCTE+`
SELECT
  a.scope_kind,
  COALESCE(a.scope_id, 0),
  p.name
FROM rbac_assignments a
JOIN role_closure c ON c.root_id = a.role_id
JOIN rbac_role_grants g ON g.role_id = c.role_id
JOIN rbac_permission_catalog p ON p.id = g.permission_id
WHERE a.principal_kind = 'user'
  AND a.principal_id = $1
  AND ($2::bigint = 0 OR a.scope_kind NOT IN ('org', 'team')
       OR CASE WHEN a.scope_kind = 'org' THEN a.scope_id ELSE a.organization_id END = $2)
  AND (a.expires_at IS NULL OR a.expires_at > now())
  -- A membership disabled in an org is no membership there: its
  -- org-scope grants and the team-scope grants under it resolve nothing,
  -- while the rows stay for re-enable.
  AND `+notUnderDisabledMembership("a")+`
UNION
SELECT
  srg.scope_kind,
  COALESCE(srg.scope_id, 0),
  p.name
FROM rbac_scope_role_grants srg
JOIN role_closure c ON c.root_id = srg.role_id
JOIN rbac_role_grants g ON g.role_id = c.role_id
JOIN rbac_permission_catalog p ON p.id = g.permission_id
WHERE (srg.expires_at IS NULL OR srg.expires_at > now())
  AND (
    srg.scope_kind = 'platform'
    OR EXISTS (
      SELECT 1 FROM rbac_assignments a2
      WHERE a2.principal_kind = 'user'
        AND a2.principal_id = $1
        AND ($2::bigint = 0 OR a2.scope_kind NOT IN ('org', 'team')
             OR CASE WHEN a2.scope_kind = 'org' THEN a2.scope_id ELSE a2.organization_id END = $2)
        AND a2.scope_kind = srg.scope_kind
        AND a2.scope_id = srg.scope_id
        AND (a2.expires_at IS NULL OR a2.expires_at > now())
        AND `+notUnderDisabledMembership("a2")+`
    )
  )`, strconv.FormatInt(userIDInt, 10), s.workspaceOrgID)
	if err != nil {
		return PermissionSnapshot{}, false, fmt.Errorf("load auth permissions: %w", err)
	}
	defer rows.Close()

	out := PermissionSnapshot{
		UserID:      uint(userIDInt),
		Permissions: map[string]map[string]bool{},
		Version:     version,
	}
	for rows.Next() {
		var kind string
		var scopeID int64
		var permission string
		if err := rows.Scan(&kind, &scopeID, &permission); err != nil {
			return PermissionSnapshot{}, false, fmt.Errorf("scan auth permission: %w", err)
		}
		key := scopeKey(kind, scopeID)
		if out.Permissions[key] == nil {
			out.Permissions[key] = map[string]bool{}
		}
		out.Permissions[key][permission] = true
	}
	if err := rows.Err(); err != nil {
		return PermissionSnapshot{}, false, fmt.Errorf("iterate auth permissions: %w", err)
	}
	if len(out.Permissions) == 0 {
		return out, false, ErrPermissionSnapshotEmpty
	}
	return out, true, nil
}

func (s *Store) rbacVersion(ctx context.Context) (int, error) {
	var version int
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(schema_version, 1) FROM rbac_meta WHERE id = 1").Scan(&version)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 1, nil
		}
		return 0, fmt.Errorf("load auth rbac version: %w", err)
	}
	return version, nil
}

// sessionIdentityColumns is the projection both findUserForToken branches
// read. billing_subject_id is resolved from the user's ACTIVE org — the
// correct payer for a session credential, and deliberately different from the
// API-key rule (see Identity.BillingSubjectID for why).
//
// The subject is resolved through an ADMISSIBILITY subquery, not a plain join
// on active_organization_id, and that is the load-bearing part.
// users.active_organization_id is an ordinary FK with `ON DELETE SET NULL` and
// no membership invariant: it survives the org being ARCHIVED and it survives
// the user's MEMBERSHIP BEING REMOVED. Reading it directly as the payer
// therefore let a former member keep charging an organization indefinitely —
// they picked it while a member, lost access, and every subsequent delegation
// token still named that org as payer. Anti-spoofing (PB-5) was satisfied;
// admissibility was not, and the result was a cost-shifting hole rather than a
// policy choice.
//
// So the subject is emitted only while an ACTIVE membership in a
// NON-ARCHIVED, non-deleted org still exists. When it does not, the subject is
// empty and the caller is unbound ⇒ free-models-only (PB-3), which is the
// fail-closed answer. The numeric organization_id is deliberately left alone:
// it is the RBAC/analytics scope (PB-8), it has its own semantics, and
// narrowing it here would change authorization behaviour rather than billing.
const sessionIdentityColumns = `u.id::text, u.subject, COALESCE(u.username, ''), COALESCE(u.email, ''), u.email_verified,
       COALESCE(u.name, ''), COALESCE(u.picture, ''), COALESCE(u.active_organization_id, 0),
       COALESCE((SELECT schema_version FROM rbac_meta WHERE id = 1), 1),
       COALESCE((
         SELECT ao.public_id
         FROM organizations ao
         JOIN memberships m ON m.organization_id = ao.id AND m.user_id = u.id
         WHERE ao.id = u.active_organization_id
           AND ao.deleted_at IS NULL
           AND ao.archived_at IS NULL
           AND m.status = 'active'
           AND m.deleted_at IS NULL
       ), '')`

func (s *Store) findUserForToken(ctx context.Context, issuer, subject string) (Identity, error) {
	var out Identity
	scan := func(row *sql.Row) error {
		return row.Scan(
			&out.ID, &out.Subject, &out.Username, &out.Email, &out.EmailVerified, &out.Name, &out.Picture,
			&out.OrganizationID, &out.RBACVersion, &out.BillingSubjectID,
		)
	}
	if id, err := strconv.ParseInt(subject, 10, 64); err == nil && id > 0 {
		err := scan(s.db.QueryRowContext(ctx, `
SELECT `+sessionIdentityColumns+`
FROM users u
WHERE u.id = $1 AND u.deleted_at IS NULL AND u.disabled_at IS NULL`, id))
		if err == nil {
			return out, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Identity{}, fmt.Errorf("load auth user by id: %w", err)
		}
	}
	err := scan(s.db.QueryRowContext(ctx, `
SELECT `+sessionIdentityColumns+`
FROM users u
WHERE u.issuer = $1 AND u.subject = $2 AND u.deleted_at IS NULL AND u.disabled_at IS NULL`, issuer, subject))
	if err != nil {
		return Identity{}, err
	}
	return out, nil
}

// sessionBillingSubject resolves a SESSION credential's payer under exactly
// the admissibility rule sessionIdentityColumns encodes: the active org's
// public_id, but only while the caller still holds an ACTIVE membership in a
// non-archived, non-deleted org.
//
// It exists because the OIDC bearer path cannot use sessionIdentityColumns —
// it upserts the user first and then has a `users` row in hand rather than a
// query to project — and resolving the payer from `active_organization_id`
// alone is not equivalent. That column is a plain FK with no membership
// invariant: it survives the org being archived AND it survives the caller's
// membership being removed. Reading it directly let a FORMER member keep
// charging an organization indefinitely — they selected it while a member, lost
// access, and every subsequent delegation token still named that org as payer.
// PB-5 (no caller-selected payers) was satisfied; admissibility was not.
//
// NO row means unbound ⇒ free-models-only (PB-3), the fail-closed outcome, and
// is returned as ("", nil). Every OTHER error is propagated: a timeout, a
// cancellation or a connection failure is not evidence that the caller has no
// payer, and swallowing it would silently downgrade a paying session to unbound
// for the duration of a database blip. The sibling HMAC path gets this for free
// because it projects the subject in the same query that loads the user — an
// error there fails the whole identity lookup — so propagating here is what
// makes the two paths fail the same way, not just succeed the same way.
//
// The numeric organization_id is deliberately NOT narrowed the same way: it is
// the RBAC/analytics scope (PB-8) with its own semantics, and changing it here
// would alter authorization rather than billing.
//
// The join cannot multiply rows: memberships carries
// `ux_auth_memberships_org_user UNIQUE (organization_id, user_id)` (auth
// memberships), so at most one membership row exists per (org, user). That
// is load-bearing for the sibling path rather than for this one — the HMAC
// projection uses a scalar subquery, which would raise "more than one row
// returned by a subquery used as an expression" if duplicates were possible.
//
// No whitespace normalization, deliberately: the value must agree BYTE FOR BYTE
// with what sessionIdentityColumns projects, and that projection does not trim.
// A padded public_id is a data defect that BS-2's shape validation rejects at
// the ingress boundary; papering over it here would only hide the divergence
// from the agreement test.
func (s *Store) sessionBillingSubject(ctx context.Context, userID, activeOrgID int64) (string, error) {
	if s == nil || userID <= 0 || activeOrgID <= 0 {
		return "", nil
	}
	var publicID string
	err := s.db.QueryRowContext(ctx, `
SELECT COALESCE(ao.public_id, '')
FROM organizations ao
JOIN memberships m ON m.organization_id = ao.id AND m.user_id = $1
WHERE ao.id = $2
  AND ao.deleted_at IS NULL
  AND ao.archived_at IS NULL
  AND m.status = 'active'
  AND m.deleted_at IS NULL`, userID, activeOrgID).Scan(&publicID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("resolve session billing subject: %w", err)
	}
	return publicID, nil
}

// userDisabledByID reports whether the account is unusable: suspended,
// deleted, or missing. Resolution before this check does not guarantee that
// the account is still live; missing rows must fail closed too.
func (s *Store) userDisabledByID(ctx context.Context, userID int64) (bool, error) {
	if s == nil || userID <= 0 {
		return true, nil
	}
	var disabled bool
	err := s.db.QueryRowContext(ctx,
		`SELECT disabled_at IS NOT NULL OR deleted_at IS NOT NULL FROM users WHERE id = $1`, userID).Scan(&disabled)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		return false, fmt.Errorf("check user disabled: %w", err)
	}
	return disabled, nil
}

// SetUserDisabled suspends (disabled=true) or re-activates (disabled=false) a
// user account. Suspending gates every credential path (API keys, JWT/OIDC);
// re-activating clears the flag. Idempotent: COALESCE preserves the original
// suspend instant across repeated deactivate calls. Returns found=false when
// no live user carries the id (deleted or nonexistent) so the caller can 404.
func (s *Store) SetUserDisabled(ctx context.Context, userID int64, disabled bool) (bool, error) {
	if s == nil {
		return false, ErrNoCredential
	}
	if userID <= 0 {
		return false, ErrIdentityNotFound
	}
	var (
		res sql.Result
		err error
	)
	// An operator's suspend always records itself as the source, even over a
	// suspension the IdP lifecycle sync made: from then on the operator owns
	// it and the sync will not lift it. Re-activating clears both.
	if disabled {
		res, err = s.db.ExecContext(ctx,
			`UPDATE users SET disabled_at = COALESCE(disabled_at, now()), disabled_source = 'admin', updated_at = now() WHERE id = $1 AND deleted_at IS NULL`, userID)
	} else {
		res, err = s.db.ExecContext(ctx,
			`UPDATE users SET disabled_at = NULL, disabled_source = NULL, updated_at = now() WHERE id = $1 AND deleted_at IS NULL`, userID)
	}
	if err != nil {
		return false, fmt.Errorf("set user disabled: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("set user disabled rows affected: %w", err)
	}
	return n > 0, nil
}

// DisabledUserIDs returns, of the given user ids, the subset that is currently
// suspended. Powers core's admin People list (accurate "Enabled/Disabled"
// badge) without a per-row round trip. ids are int64 (parsed upstream, never
// raw request text), so inlining them is injection-safe and avoids a
// driver-specific array-parameter dependency.
func (s *Store) DisabledUserIDs(ctx context.Context, ids []int64) (map[int64]bool, error) {
	out := make(map[int64]bool)
	if s == nil || len(ids) == 0 {
		return out, nil
	}
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		if id > 0 {
			parts = append(parts, strconv.FormatInt(id, 10))
		}
	}
	if len(parts) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx,
		//nolint:gosec // G202: only package-level column lists and fixed placeholders are concatenated; values are bound parameters
		`SELECT id FROM users WHERE disabled_at IS NOT NULL AND deleted_at IS NULL AND id IN (`+strings.Join(parts, ",")+`)`)
	if err != nil {
		return nil, fmt.Errorf("list disabled users: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan disabled user id: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// --- Provider API Keys ---

func (s *Store) CreateProviderAPIKey(ctx context.Context, orgID int64, providerID, plaintextKey string) error {
	encryptedKey, err := crypto.EncryptString(s.encryptionSecret, plaintextKey)
	if err != nil {
		return fmt.Errorf("encrypt provider API key: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO provider_api_keys (organization_id, provider_id, encrypted_key)
		VALUES ($1, $2, $3)
		ON CONFLICT (organization_id, provider_id) DO UPDATE SET
			encrypted_key = EXCLUDED.encrypted_key,
			updated_at = now(),
			deleted_at = NULL
	`, orgID, providerID, encryptedKey)
	return err
}

func (s *Store) GetProviderAPIKey(ctx context.Context, orgID int64, providerID string) (string, error) {
	var encryptedKey string
	err := s.db.QueryRowContext(ctx, `
		SELECT encrypted_key FROM provider_api_keys
		WHERE organization_id = $1 AND provider_id = $2 AND deleted_at IS NULL
	`, orgID, providerID).Scan(&encryptedKey)
	if errors.Is(err, sql.ErrNoRows) {
		return "", apikey.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	plaintextKey, err := crypto.DecryptString(s.encryptionSecret, encryptedKey)
	if err != nil {
		return "", fmt.Errorf("decrypt provider API key: %w", err)
	}
	return plaintextKey, nil
}

func (s *Store) DeleteProviderAPIKey(ctx context.Context, orgID int64, providerID string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE provider_api_keys SET deleted_at = now()
		WHERE organization_id = $1 AND provider_id = $2 AND deleted_at IS NULL
	`, orgID, providerID)
	return err
}

func hashAPIKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// looksLikeAPIKey reports whether the raw bearer value has the shape of
// a Tokamak-issued API key, so IdentityFromBearer can route it to
// ValidateAPIKey instead of the JWT parsers. Mirrors the prefix check
// in tokamak-core/middleware/auth.go::isLikelyAPIKeyToken — kept in
// sync so the gateway and core agree on what counts as an API key.
//
// Accepts both legacy "sk_*" and common provider-style "sk-*" prefixes;
// the actual hash lookup in ValidateAPIKey is the authoritative check.
func looksLikeAPIKey(token string) bool {
	trimmed := strings.TrimSpace(strings.ToLower(token))
	if trimmed == "" {
		return false
	}
	return strings.HasPrefix(trimmed, "sk_") || strings.HasPrefix(trimmed, "sk-")
}

func claimString(claims jwt.MapClaims, key string) string {
	if value, ok := claims[key].(string); ok {
		return value
	}
	return ""
}

func claimInt64(claims jwt.MapClaims, key string) int64 {
	switch value := claims[key].(type) {
	case float64:
		return int64(value)
	case int64:
		return value
	case jsonNumber:
		i, _ := strconv.ParseInt(string(value), 10, 64)
		return i
	case string:
		i, _ := strconv.ParseInt(value, 10, 64)
		return i
	default:
		return 0
	}
}

type jsonNumber string

func scopeKey(kind string, id int64) string {
	if kind == "platform" {
		return "platform:"
	}
	return kind + ":" + strconv.FormatInt(id, 10)
}

func maxInt64(a, b int64) int64 {
	if b > a {
		return b
	}
	return a
}

func normalizeIdentifier(value, fallback string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		value = fallback
	}
	if !dbutil.PgIdentRE.MatchString(value) {
		return "", fmt.Errorf("invalid postgres identifier %q", value)
	}
	return value, nil
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}
