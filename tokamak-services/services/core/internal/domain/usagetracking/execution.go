package usagetracking

import (
	"errors"
	"strings"

	"github.com/google/uuid"

	"tokamak/core/internal/domain/tokenusage"
)

// SourceOTLP identifies legacy client reports, which new usage intake rejects.
const SourceOTLP = "otlp"

var ErrClientTelemetryNotUsage = errors.New("client telemetry is not authoritative inference usage")

func isClientTelemetry(event UsageEvent) bool {
	return strings.EqualFold(strings.TrimSpace(event.Source), SourceOTLP)
}

// NewExecutionID mints one A0 EX-1 execution id.
//
// Every inference funnel site that persists a billable row obtains its id here,
// so the "exactly one, server-minted, per execution" property lives in one
// reviewable line instead of four copies of uuid.New() that can drift apart.
//
// EX-2 — never caller-suppliable — is what makes the helper mandatory rather
// than merely tidy. A handler that reached for a client-supplied correlation id
// would hand an attacker the join key between metering and money: colliding
// with a live execution id would let one request's usage row block another's,
// and after C1 the same value keys the credit authorization. The mint takes no
// arguments, so there is no parameter through which request data can reach it.
//
// It is NOT the only mint in the codebase. The admission coordinator mints the
// ATTEMPT's execution id itself (billingadmission.Coordinator.open). While the
// coordinator is off the request path those are independent and only this one
// exists per request; when C1 wires it in, the handlers must stamp the
// UsageEvent with the coordinator's id and stop calling this helper. Two
// surviving mints would make the EX-3 join between billing_attempts and
// token_usage match nothing, silently.
func NewExecutionID() *uuid.UUID {
	id := uuid.New()
	return &id
}

// executionIDColumn renders the id for the `uuid` column the GORM model exposes
// as *string. Canonical lower-case text, which is the only form PostgreSQL's
// uuid type round-trips, so a caller comparing its minted value against the
// stored one finds them identical.
//
// uuid.Nil is treated as ABSENT, and that guard is doing real work. A non-nil
// pointer to the zero UUID is what a zero-valued struct field or a forgotten
// assignment produces, and it is the one value that is both syntactically
// present and shared by every caller who makes that mistake. Written through, it
// would land as '00000000-0000-0000-0000-000000000000' and hit
// uq_token_usage_execution_id on the SECOND such request — so one bug in one
// handler would start refusing other requests' usage rows. Degrading it to NULL
// keeps the damage to the row that has the bug, and hasExecutionID makes sure it
// is still reported.
func executionIDColumn(id *uuid.UUID) *string {
	if id == nil || *id == uuid.Nil {
		return nil
	}
	s := id.String()
	return &s
}

// hasExecutionID reports whether the event carries a usable execution id.
func hasExecutionID(event UsageEvent) bool {
	return event.ExecutionID != nil && *event.ExecutionID != uuid.Nil
}

// errNoRetry marks an error the retry loop must abandon immediately.
//
// The default policy is "retry everything", which is right for a funnel whose
// failures are overwhelmingly transient. But some failures are proofs about
// state rather than accidents of timing — a key that is already taken is taken
// on every attempt — and retrying those only delays the report by the length of
// the backoff schedule while emitting misleading "retrying" warnings.
var errNoRetry = errors.New("permanent: not retryable")

// errKeyConflict means the insert was refused because a row with this event's
// key is already present.
//
// It is distinct from a lost write because the two need different
// investigations: a lost write means someone must go looking for missing data,
// while a conflict means someone must look at the row that is in the way.
//
// WHAT IT POINTEDLY DOES NOT CLAIM is that the existing row is this call's. That
// would need a read-back and a field-by-field comparison; guessing it from the
// retry attempt number is unsound, because an attempt can fail before ever
// reaching PostgreSQL, so "this is attempt 2" is no evidence that attempt 1
// committed anything. If the conflict comes from an id reuse or a request_id
// collision, THIS request's metering really is missing — so the sentinel selects
// a different alert, not a quieter one.
//
// The write is reported as a failure either way, which is safe on the axis that
// matters: Record finalizes the usage-limit reservation only on success and
// every caller finalizes in its error branch, so it is finalized exactly once
// on both paths.
var errKeyConflict = errors.New("a token_usage row already exists for this key")

// duplicateKeyIndexNames are the token_usage uniqueness guards whose violation
// means a row with this event's key is already present.
//
// ALL of them, not just the execution_id one, and the responses funnel is why.
// It sets both request_id (the response's public id) and execution_id, so a
// re-insert violates two unique indexes at once and PostgreSQL is not obliged
// to report either one in particular. Recognising only uq_token_usage_execution_id
// would classify the same event as "already recorded" or "lost" depending on
// which index the server happened to name.
var duplicateKeyIndexNames = []string{
	"uq_token_usage_execution_id",
	"uq_token_usage_otlp_request_id",
	"uq_token_usage_proxy_request_id",
	// the earlier global index, which the composite one replaces. Kept for the rollout window,
	// when a pod running new code can still meet the old schema.
	"idx_token_usage_request_id",
}

// duplicateKeyColumns back the fallback for a driver that reports the violation
// without naming the index.
var duplicateKeyColumns = []string{"execution_id", "request_id"}

// isDuplicateTokenUsageKey reports whether err is a token_usage unique-index
// violation.
//
// The authoritative answer is tokenusage.ErrDuplicateKey, which the repository
// derives from the driver's SQLSTATE 23505. That is checked first and is the path
// every production write takes.
//
// The text match below is a FALLBACK for error values that never passed through
// that mapping — a fake repository in a test, or a future write path that
// forgets to translate. It is deliberately narrow, requiring BOTH the
// unique-violation phrase AND a known index or column name, because neither half
// alone is safe: the phrase alone would swallow a violation on some unrelated
// index, and a name alone would match any error whose text merely quotes the
// failing INSERT statement. It cannot be relied on by itself — GORM and
// localized PostgreSQL builds word the message differently — which is exactly
// why the SQLSTATE mapping exists.
func isDuplicateTokenUsageKey(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, tokenusage.ErrDuplicateKey) {
		return true
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "duplicate key") {
		return false
	}
	for _, name := range duplicateKeyIndexNames {
		if strings.Contains(msg, name) {
			return true
		}
	}
	for _, col := range duplicateKeyColumns {
		if strings.Contains(msg, col) {
			return true
		}
	}
	return false
}
