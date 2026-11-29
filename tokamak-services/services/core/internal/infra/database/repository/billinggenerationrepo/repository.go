// Package billinggenerationrepo answers the `GET /v1/generation` read against
// PostgreSQL.
//
// It is READ-ONLY — no INSERT, no UPDATE, no transaction — and every query
// carries the caller's scope in its WHERE clause. Filtering in SQL rather than
// after the fetch is the difference between "not yours" and "not found": a query
// that returns the row and then compares owners in Go has already loaded another
// org's money into this process, and the comparison is one refactor away from
// being dropped.
package billinggenerationrepo

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/billinggeneration"
	"tokamak/core/internal/infra/database/transaction"
)

// PostgresRepository implements the read port.
type PostgresRepository struct {
	db *transaction.Database
}

var _ billinggeneration.Repository = (*PostgresRepository)(nil)

// NewPostgresRepository binds the repository to the database handle.
func NewPostgresRepository(db *transaction.Database) *PostgresRepository {
	return &PostgresRepository{db: db}
}

func (r *PostgresRepository) conn(ctx context.Context) *gorm.DB {
	return r.db.GetTx(ctx).WithContext(ctx)
}

// row is the flat projection the two queries share.
//
// It is a hand-written row struct rather than a GORM association graph because
// the join spans four tables owned by three different writers, two of the joins
// are OUTER (a generation may have no settlement and no usage row yet), and the
// serving-provider pick is a rule rather than a relationship. An association
// graph would express none of that and would issue four queries to get it wrong.
type row struct {
	ExecutionID      uuid.UUID `gorm:"column:execution_id"`
	ClientRequestID  *string   `gorm:"column:client_request_id"`
	BillingSubjectID string    `gorm:"column:billing_subject_id"`

	AttemptState  string `gorm:"column:attempt_state"`
	AdmissionKind string `gorm:"column:admission_kind"`
	BillingMode   string `gorm:"column:billing_mode"`
	HasAttempt    bool   `gorm:"column:has_attempt"`

	Resolution              *string          `gorm:"column:resolution"`
	CustomerCharge          *decimal.Decimal `gorm:"column:customer_charge"`
	RatedActual             *decimal.Decimal `gorm:"column:rated_actual"`
	RatedActualKnown        *bool            `gorm:"column:rated_actual_known"`
	AuthorizedAmount        *decimal.Decimal `gorm:"column:authorized_amount"`
	Currency                *string          `gorm:"column:currency"`
	PricingVersion          *string          `gorm:"column:pricing_version"`
	SettlementPolicyVersion *string          `gorm:"column:settlement_policy_version"`

	Model            *string `gorm:"column:model"`
	Provider         *string `gorm:"column:provider"`
	RoutingTarget    *string `gorm:"column:routing_target"`
	Stream           *bool   `gorm:"column:stream"`
	PromptTokens     *int    `gorm:"column:prompt_tokens"`
	CompletionTokens *int    `gorm:"column:completion_tokens"`
	CacheReadTokens  *int    `gorm:"column:cache_read_tokens"`
	CacheWriteTokens *int    `gorm:"column:cache_write_tokens"`
	TotalTokens      *int    `gorm:"column:total_tokens"`
	HasUsage         bool    `gorm:"column:has_usage"`

	ServingProvider   *string `gorm:"column:serving_provider"`
	ProviderRequestID *string `gorm:"column:provider_request_id"`

	CreatedAt              time.Time  `gorm:"column:created_at"`
	ProviderFirstContactAt *time.Time `gorm:"column:provider_first_contact_at"`
	SettledAt              *time.Time `gorm:"column:settled_at"`
}

// selectClause is the projection both queries share.
//
// THE SERVING PROVIDER IS A LATERAL PICK, not a plain join, and the ordering is
// the rule AT-13 and AT-14 imply together: a fallback APPENDS a child, so the
// interaction that served the request is the one the settlement found billable;
// when none is billable (a RELEASE, or an attempt still in flight) the last child
// is the best available answer, because it is the one that was in progress. A
// plain join would multiply the row by the number of provider interactions and a
// `MAX(child_seq)` would silently prefer a FAILED fallback over the primary that
// actually served.
const selectClause = `
	a.execution_id                          AS execution_id,
	a.client_request_id                     AS client_request_id,
	a.billing_subject_id                    AS billing_subject_id,
	a.state                                 AS attempt_state,
	a.admission_kind                        AS admission_kind,
	a.billing_mode                          AS billing_mode,
	TRUE                                    AS has_attempt,
	a.authorized_amount                     AS authorized_amount,
	a.settlement_policy_version             AS settlement_policy_version,
	a.created_at                            AS created_at,
	a.provider_first_contact_at             AS provider_first_contact_at,
	res.resolution                          AS resolution,
	res.customer_charge                     AS customer_charge,
	res.rated_actual                        AS rated_actual,
	res.rated_actual_known                  AS rated_actual_known,
	COALESCE(res.currency, a.currency)      AS currency,
	COALESCE(res.pricing_version, a.pricing_version) AS pricing_version,
	tu.model                                AS model,
	tu.provider                             AS provider,
	tu.routing_target                       AS routing_target,
	tu.stream                               AS stream,
	tu.prompt_tokens                        AS prompt_tokens,
	tu.completion_tokens                    AS completion_tokens,
	tu.cache_read_tokens                    AS cache_read_tokens,
	tu.cache_creation_tokens                AS cache_write_tokens,
	tu.total_tokens                         AS total_tokens,
	(tu.id IS NOT NULL)                     AS has_usage,
	tu.settled_at                           AS settled_at,
	child.provider_key                      AS serving_provider,
	child.provider_request_id               AS provider_request_id`

// fromClause joins the settlement, the usage row and the serving interaction
// onto the attempt.
const fromClause = `
	FROM billing_attempts a
	LEFT JOIN billing_settlement_resolutions res
	       ON res.execution_id = a.execution_id
	LEFT JOIN token_usage tu
	       ON tu.execution_id = a.execution_id
	LEFT JOIN LATERAL (
	    SELECT p.provider_key, p.provider_request_id
	      FROM billing_attempt_providers p
	     WHERE p.execution_id = a.execution_id
	     ORDER BY p.billable DESC, p.child_seq DESC
	     LIMIT 1
	) child ON TRUE`

// Get answers one generation for one subject.
func (r *PostgresRepository) Get(ctx context.Context, scope billinggeneration.Scope,
	executionID uuid.UUID) (*billinggeneration.Generation, error) {
	if !scope.Valid() {
		// An unbound principal owns no generations. Answering "not found" rather than
		// running a query with an empty subject is what keeps `billing_subject_id = ''`
		// from ever reaching the WHERE clause, where it would match nothing today and
		// something the day a bug writes an empty subject.
		return nil, nil
	}

	if scope.BillingSubjectID != "" {
		var out row
		err := r.conn(ctx).Raw(
			"SELECT"+selectClause+fromClause+
				" WHERE a.execution_id = ? AND a.billing_subject_id = ?",
			executionID, scope.BillingSubjectID,
		).Scan(&out).Error
		if err != nil {
			return nil, r.fail(ctx, "read the generation", err,
				"3f0a6d21-9c47-4b58-8e13-7a5d2c9f4b60")
		}
		if out.ExecutionID != uuid.Nil {
			gen := out.toDomain()
			return &gen, nil
		}
	}

	// NO ATTEMPT ROW. This is a request served with billing switched off, which
	// has only a usage row and is attributed by the NUMERIC organization id — the
	// subject string does not exist for it. Skipping this second query would make
	// every generation on a DISABLED deployment invisible to the customer who
	// produced it, which is most generations until the plan §9 rollout finishes.
	return r.getFromUsage(ctx, scope, executionID)
}

// getFromUsage answers a generation that billing never admitted.
func (r *PostgresRepository) getFromUsage(ctx context.Context, scope billinggeneration.Scope,
	executionID uuid.UUID) (*billinggeneration.Generation, error) {
	if scope.OrganizationID == 0 {
		return nil, nil
	}
	var out row
	err := r.conn(ctx).Raw(`
		SELECT tu.execution_id      AS execution_id,
		       FALSE                AS has_attempt,
		       tu.model             AS model,
		       tu.provider          AS provider,
		       tu.routing_target    AS routing_target,
		       tu.stream            AS stream,
		       tu.prompt_tokens     AS prompt_tokens,
		       tu.completion_tokens AS completion_tokens,
		       tu.cache_read_tokens AS cache_read_tokens,
		       tu.cache_creation_tokens AS cache_write_tokens,
		       tu.total_tokens      AS total_tokens,
		       TRUE                 AS has_usage,
		       tu.settled_at        AS settled_at,
		       tu.created_at        AS created_at
		  FROM token_usage tu
		 WHERE tu.execution_id = ? AND tu.organization_id = ?
		   -- THE ABSENCE OF AN ATTEMPT IS ENFORCED, not assumed.
		   --
		   -- This path exists for a generation billing never admitted, and the
		   -- caller reaches it whenever the subject-scoped query above found
		   -- nothing -- which includes the case where the attempt exists and
		   -- belongs to SOMEBODY ELSE. Without this clause, a usage row that
		   -- carries this organization id beside a foreign attempt would hand the
		   -- caller another subject's generation. token_usage.organization_id is
		   -- filled by a sole-membership lookup and by producers that resolve it
		   -- separately from the billing subject, so the two are not guaranteed to
		   -- agree, and a tenancy boundary may not rest on their agreeing.
		   AND NOT EXISTS (
		       SELECT 1 FROM billing_attempts a
		        WHERE a.execution_id = tu.execution_id
		   )`,
		executionID, int64(scope.OrganizationID), //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	).Scan(&out).Error
	if err != nil {
		return nil, r.fail(ctx, "read the unbilled generation", err,
			"5c8b1e70-2d34-4a96-b0f5-6e39a7c81d42")
	}
	if out.ExecutionID == uuid.Nil {
		return nil, nil
	}
	gen := out.toDomain()
	return &gen, nil
}

// ListByClientRequestID answers the A0 EX-5 correlation search.
//
// It reads ATTEMPTS, which is where `client_request_id` is stored — so a
// deployment or org that billing has not admitted at all produces no attempts and
// therefore no matches. That is a genuine limitation of the column's placement
// (plan §4.4 puts it on the attempt row) rather than a bug here, and the handler
// documents it rather than papering over it with an empty 200 that looks like a
// definite answer.
func (r *PostgresRepository) ListByClientRequestID(ctx context.Context, scope billinggeneration.Scope,
	clientRequestID string, limit int) ([]billinggeneration.Generation, error) {
	if scope.BillingSubjectID == "" || clientRequestID == "" {
		return nil, nil
	}
	if limit <= 0 || limit > billinggeneration.MaxListLimit {
		limit = billinggeneration.DefaultListLimit
	}

	var rows []row
	err := r.conn(ctx).Raw(
		"SELECT"+selectClause+fromClause+
			" WHERE a.client_request_id = ? AND a.billing_subject_id = ?"+
			" ORDER BY a.created_at DESC, a.execution_id DESC LIMIT ?",
		clientRequestID, scope.BillingSubjectID, limit,
	).Scan(&rows).Error
	if err != nil {
		return nil, r.fail(ctx, "list generations by client request id", err,
			"9a41c25e-7f83-4d60-91b2-0c4e8d63af57")
	}
	out := make([]billinggeneration.Generation, 0, len(rows))
	for i := range rows {
		out = append(out, rows[i].toDomain())
	}
	return out, nil
}

// Tables are named UNQUALIFIED, as every other raw query in this tree does: the
// connection's search_path already points at the configured core schema, so
// spelling it here would be a second place for it to be wrong.

func (r *PostgresRepository) fail(ctx context.Context, what string, err error, id string) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	return platformerrors.NewError(ctx,
		platformerrors.LayerRepository,
		platformerrors.ErrorTypeInternal,
		"failed to "+what,
		err,
		id)
}

// toDomain converts the flat row into the read model.
func (e row) toDomain() billinggeneration.Generation {
	gen := billinggeneration.Generation{
		ExecutionID:      e.ExecutionID,
		ClientRequestID:  e.ClientRequestID,
		BillingSubjectID: e.BillingSubjectID,
		AttemptState:     e.AttemptState,
		AdmissionKind:    e.AdmissionKind,
		BillingMode:      e.BillingMode,
		Resolution:       deref(e.Resolution),
		Model:            deref(e.Model),
		Provider:         deref(e.Provider),
		RoutingTarget:    deref(e.RoutingTarget),
		ServingProvider:  deref(e.ServingProvider),
		// The provider's own id for the interaction, which is what a support ticket
		// to that provider is opened with.
		ProviderRequestID:      deref(e.ProviderRequestID),
		Streamed:               e.Stream != nil && *e.Stream,
		CreatedAt:              e.CreatedAt,
		ProviderFirstContactAt: e.ProviderFirstContactAt,
		SettledAt:              e.SettledAt,
		Money: billinggeneration.Money{
			Currency:                deref(e.Currency),
			AuthorizedAmount:        e.AuthorizedAmount,
			PricingVersion:          deref(e.PricingVersion),
			SettlementPolicyVersion: deref(e.SettlementPolicyVersion),
		},
	}

	gen.Status = billinggeneration.DeriveStatus(
		e.HasAttempt, e.AttemptState, e.AdmissionKind, e.Resolution != nil)

	// THE CHARGE IS PUBLISHED ONLY WHERE A RESOLUTION DECIDED ONE **AND THE
	// ADMISSION WAS BILLABLE**. Copying `customer_charge` in unconditionally would
	// render a NULL as zero, and a zero charge on an unsettled attempt is the one
	// lie this endpoint exists to avoid.
	//
	// `Resolution != nil` alone was not that condition. A SHADOW or
	// FREE_STATUS_APPROVED admission always resolves — `planShadow` writes a
	// SHADOW_OBSERVATION row with `customer_charge = 0` — so the resolution exists
	// and the charge is a structural zero, never a decided one. The endpoint then
	// answered `billing_status: "not_billed"` and `total_cost: "0"` in the same
	// object: two fields contradicting each other, and the zero is precisely the
	// "claim rather than a silence" the DTO's own doc forbids.
	//
	// Gated on the STATUS rather than on AdmissionKind directly, so it stays
	// correct if the set of non-billable admission kinds grows: DeriveStatus is
	// already the one place that decides what "not billed" means.
	if e.Resolution != nil && gen.Status != billinggeneration.StatusNotBilled {
		gen.Money.CustomerCharge = e.CustomerCharge
		if e.RatedActualKnown != nil && *e.RatedActualKnown {
			gen.Money.RatedActual = e.RatedActual
		}
	}

	if e.HasUsage {
		gen.Usage = &billinggeneration.TokenCounts{
			PromptTokens:     derefInt(e.PromptTokens),
			CompletionTokens: derefInt(e.CompletionTokens),
			CacheReadTokens:  derefInt(e.CacheReadTokens),
			CacheWriteTokens: derefInt(e.CacheWriteTokens),
			TotalTokens:      derefInt(e.TotalTokens),
		}
	}

	// Latency is reported only when BOTH ends exist. A span measured from the
	// attempt's creation to its settlement would include the admission round trip
	// and the queueing behind it, which is not what a caller asking about a
	// generation's latency means.
	if e.ProviderFirstContactAt != nil && e.SettledAt != nil {
		ms := e.SettledAt.Sub(*e.ProviderFirstContactAt).Milliseconds()
		if ms >= 0 {
			gen.LatencyMs = &ms
		}
	}
	return gen
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func derefInt(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}
