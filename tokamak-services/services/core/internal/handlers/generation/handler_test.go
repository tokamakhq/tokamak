package generation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/contract"
	"tokamak/core/internal/domain/billinggeneration"
)

// ── The generation lookup (plan §4.6) ───────────────────────────────────────
//
// The properties under test are the ones that would be expensive to get wrong:
//
//  1. A generation belonging to another organization answers 404, NOT 403 — a 403
//     confirms that an execution id exists, which turns the endpoint into an
//     oracle over other orgs' traffic.
//  2. The scope reaches the REPOSITORY. A handler that filtered after the fetch
//     would pass the same 404 assertion while loading another org's money into
//     this process, so the fake records what it was asked rather than only what it
//     answered.
//  3. The correlation search always answers a LIST, and an empty result is a
//     successful 200 rather than a 404 (A0 EX-5: the value is not unique, so "no
//     matches" is a definite answer to a search).
//  4. `total_cost` is the customer charge and renders as an exact JSON number.

const (
	callerOrg  = 42
	callerSubj = "org_00000000deadbeef"
	// wrongSubj is what the org-id -> subject RESOLVER answers in every test in
	// this file, and it is deliberately not callerSubj.
	//
	// That is the C1 pin, applied to the whole suite at once: the readable subject
	// comes from the signed `tokamak.billing.subject_id` claim, so no assertion
	// here may pass because the resolver agreed with it. Before the fix the
	// resolver decided the scope and every scope assertion below saw this value.
	wrongSubj    = "org_00000000feedface"
	foreignOrg   = 99
	fixedExecStr = "11111111-2222-3333-4444-555555555555"
)

type fakeRepo struct {
	gen  *billinggeneration.Generation
	list []billinggeneration.Generation
	err  error

	// What the handler asked for. Asserted directly, because "the scope reached the
	// query" is the security property and an answer alone cannot demonstrate it.
	gotScope     billinggeneration.Scope
	gotExecution uuid.UUID
	gotClientID  string
	gotLimit     int
	calls        int
}

func (f *fakeRepo) Get(_ context.Context, scope billinggeneration.Scope,
	executionID uuid.UUID) (*billinggeneration.Generation, error) {
	f.calls++
	f.gotScope, f.gotExecution = scope, executionID
	if f.err != nil {
		return nil, f.err
	}
	return f.gen, nil
}

func (f *fakeRepo) ListByClientRequestID(_ context.Context, scope billinggeneration.Scope,
	clientRequestID string, limit int) ([]billinggeneration.Generation, error) {
	f.calls++
	f.gotScope, f.gotClientID, f.gotLimit = scope, clientRequestID, limit
	if f.err != nil {
		return nil, f.err
	}
	return f.list, nil
}

func call(t *testing.T, h *Handler, method, target string, orgID int64) *httptest.ResponseRecorder {
	t.Helper()
	return callAs(t, h, method, target, orgID, callerSubj)
}

// callAs is call with the signed payer claim spelled out, so a test can drive
// the case auth actually emits for a caller who is no longer an admissible payer
// for their active org: a numeric organization id and NO subject.
func callAs(t *testing.T, h *Handler, method, target string,
	orgID int64, subject string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(method, target, nil)
	if orgID > 0 {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
			Principal: contract.Principal{
				ID: 7, OrgID: orgID, Type: contract.PrincipalAPIKey,
				BillingSubjectID: subject,
			},
		})
	}
	if strings.HasPrefix(target, "/v1/generations") {
		h.ListGenerations(c)
	} else {
		h.GetGeneration(c)
	}
	return rec
}

func settledGeneration(t *testing.T) *billinggeneration.Generation {
	t.Helper()
	charge := decimal.RequireFromString("0.001234567891")
	rated := decimal.RequireFromString("0.002")
	ceiling := decimal.RequireFromString("0.5")
	contact := time.Date(2026, 8, 29, 10, 0, 0, 0, time.UTC)
	settled := contact.Add(1500 * time.Millisecond)
	latency := int64(1500)
	return &billinggeneration.Generation{
		ExecutionID:      uuid.MustParse(fixedExecStr),
		BillingSubjectID: callerSubj,
		Status:           billinggeneration.StatusFinal,
		Resolution:       "CAPTURE",
		AdmissionKind:    "CREDIT_AUTHORIZED",
		BillingMode:      "ENFORCED",
		AttemptState:     "SETTLED",
		Money: billinggeneration.Money{
			Currency:         "USD",
			CustomerCharge:   &charge,
			RatedActual:      &rated,
			AuthorizedAmount: &ceiling,
			PricingVersion:   "pv-1",
		},
		Model:                  "vendor/model",
		RoutingTarget:          "vendor/model-upstream",
		Provider:               "openai",
		ServingProvider:        "openai-fallback",
		ProviderRequestID:      "req_upstream_1",
		Streamed:               true,
		Usage:                  &billinggeneration.TokenCounts{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
		CreatedAt:              contact.Add(-time.Second),
		ProviderFirstContactAt: &contact,
		SettledAt:              &settled,
		LatencyMs:              &latency,
	}
}

func TestGetGenerationReturnsTheSettledCharge(t *testing.T) {
	repo := &fakeRepo{gen: settledGeneration(t)}
	h := NewHandler(repo)

	rec := call(t, h, http.MethodGet, "/v1/generation?id="+fixedExecStr, callerOrg)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	data := dataObject(t, rec.Body.Bytes())
	require.Equal(t, fixedExecStr, data["id"])
	require.Equal(t, "final", data["billing_status"])
	require.Equal(t, "CAPTURE", data["resolution"])
	require.Equal(t, json.Number("0.001234567891"), data["total_cost"],
		"total_cost is the customer charge, rendered with its exact digits")
	require.Equal(t, json.Number("0.002"), data["rated_cost"],
		"the rated figure travels under its own name; on a capped capture it is larger")
	require.Equal(t, json.Number("0.5"), data["authorized_amount"])
	require.Equal(t, json.Number("100"), data["native_tokens_prompt"])
	require.Equal(t, json.Number("50"), data["native_tokens_completion"])
	require.Equal(t, "openai", data["provider_name"])
	require.Equal(t, "openai-fallback", data["serving_provider"],
		"after a fallback the serving provider is not the one admission started with")
	require.Equal(t, "vendor/model-upstream", data["upstream_model"])
	require.Equal(t, json.Number("1500"), data["latency_ms"])
	require.Equal(t, true, data["streamed"])

	// 2. THE SCOPE REACHED THE QUERY.
	require.Equal(t, callerSubj, repo.gotScope.BillingSubjectID)
	require.Equal(t, uint(callerOrg), repo.gotScope.OrganizationID)
	require.Equal(t, uuid.MustParse(fixedExecStr), repo.gotExecution)
}

// TestAForeignGenerationIs404NotFound is property 1.
//
// The repository answers nil for an execution id that is not the caller's,
// because the scope is in its WHERE clause — so the handler genuinely cannot tell
// "no such generation" from "somebody else's", and the status code must not
// pretend otherwise.
func TestAForeignGenerationIs404NotFound(t *testing.T) {
	repo := &fakeRepo{gen: nil}
	h := NewHandler(repo)

	rec := call(t, h, http.MethodGet, "/v1/generation?id="+fixedExecStr, foreignOrg)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "forbid",
		"a 403 would confirm the execution id exists")

	require.Equal(t, 1, repo.calls)
	require.Equal(t, uint(foreignOrg), repo.gotScope.OrganizationID,
		"the caller's own scope is what was queried, never the row's")
}

func TestAMalformedIDIsRejectedBeforeAnyQuery(t *testing.T) {
	repo := &fakeRepo{gen: settledGeneration(t)}
	h := NewHandler(repo)

	for _, bad := range []string{"", "not-a-uuid", "1234"} {
		rec := call(t, h, http.MethodGet, "/v1/generation?id="+bad, callerOrg)
		require.Equal(t, http.StatusBadRequest, rec.Code, "id=%q body=%s", bad, rec.Body.String())
	}
	require.Zero(t, repo.calls, "a malformed id must not reach the database")
}

func TestAPrincipalWithNoOrganizationIsRefused(t *testing.T) {
	repo := &fakeRepo{gen: settledGeneration(t)}
	h := NewHandler(repo)

	rec := call(t, h, http.MethodGet, "/v1/generation?id="+fixedExecStr, 0)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Zero(t, repo.calls)
}

// TestTheReadableSubjectIsTheSignedClaimNeverTheNumericOrg is the C1 read-side
// pin (plan §3 C1, contract BS-3/PB-8).
//
// The identity under test is the one AUTH ACTUALLY EMITS for a user who was
// removed from the organization they were last active in: `organization_id` is
// still B (`users.active_organization_id` survives the removal, and auth
// deliberately does not narrow the numeric claim — it is the RBAC/analytics
// scope), and there is NO billing-subject claim, because the admissibility
// subquery requires a live ACTIVE membership.
//
// Before C1 this handler translated that numeric claim and handed the caller org
// B's per-request CHARGES for as long as the credential lived. The `wrongSubj`
// resolver answer stands in for that translation: if it reaches the scope, the
// leak is back.
//
// What the caller is left with is the numeric-org half — `token_usage` rows for
// generations billing never admitted — and that is deliberate rather than
// residual: `token_usage` is attributed by numeric org throughout the service,
// the repository's `NOT EXISTS (billing_attempts …)` clause keeps every BILLED
// generation out of it, and re-scoping the unbilled half is a tenancy question
// rather than a payer one.
func TestTheReadableSubjectIsTheSignedClaimNeverTheNumericOrg(t *testing.T) {
	for name, tc := range map[string]struct {
		claim       string
		wantSubject string
	}{
		"a signed claim is the readable subject": {callerSubj, callerSubj},
		"no claim leaves the subject half empty": {"", ""},
		// Whitespace is not a subject. BS-2 makes it opaque and case-sensitive, so
		// the only legal normalisation is "trim, then require non-empty".
		"a whitespace claim is no claim": {"   ", ""},
	} {
		t.Run(name, func(t *testing.T) {
			repo := &fakeRepo{gen: settledGeneration(t)}
			h := NewHandler(repo)

			rec := callAs(t, h, http.MethodGet,
				"/v1/generation?id="+fixedExecStr, callerOrg, tc.claim)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			require.Equal(t, tc.wantSubject, repo.gotScope.BillingSubjectID,
				"the payer claim decides which subject's charges are readable; the numeric "+
					"organization id must never be translated into one here")
			require.NotEqual(t, wrongSubj, repo.gotScope.BillingSubjectID,
				"the org-id -> subject resolver answered, and its answer reached the query")
			require.Equal(t, uint(callerOrg), repo.gotScope.OrganizationID,
				"the numeric id stays as the tenancy filter for the UNBILLED half")
		})
	}
}

// TestWithNoPayerClaimNoBilledGenerationIsReadable states the consequence in the
// repository's own terms, so the pin does not rest on the scope struct alone.
//
// `Scope.Valid()` is still true (the numeric org is present), so the read runs —
// and both halves of the query then decline: the subject-scoped half is skipped
// on an empty subject, and the correlation search has nowhere to look because
// `client_request_id` lives only on the attempt row.
func TestWithNoPayerClaimNoBilledGenerationIsReadable(t *testing.T) {
	scope := billinggeneration.Scope{OrganizationID: callerOrg}
	require.True(t, scope.Valid(),
		"a numeric org still owns the unbilled half; the read is not refused outright")
	require.Empty(t, scope.BillingSubjectID,
		"and no attempt row — which is where every charge lives — can match it")

	repo := &fakeRepo{list: []billinggeneration.Generation{*settledGeneration(t)}}
	h := NewHandler(repo)

	rec := callAs(t, h, http.MethodGet,
		"/v1/generations?client_request_id=retry-loop-7", callerOrg, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Empty(t, repo.gotScope.BillingSubjectID,
		"the correlation search reads billing_attempts, so an unbound caller must reach it "+
			"with no subject rather than with the org's translated one")
}

// ── The correlation search ──────────────────────────────────────────────────

func TestListByClientRequestIDAlwaysAnswersAList(t *testing.T) {
	one := settledGeneration(t)
	crid := "retry-loop-7"
	one.ClientRequestID = &crid
	repo := &fakeRepo{list: []billinggeneration.Generation{*one}}
	h := NewHandler(repo)

	rec := call(t, h, http.MethodGet, "/v1/generations?client_request_id=retry-loop-7", callerOrg)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var out struct {
		Data    []map[string]any `json:"data"`
		HasMore bool             `json:"has_more"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Len(t, out.Data, 1, "one match is still a LIST: the value is not unique (A0 EX-5)")
	require.Equal(t, "retry-loop-7", out.Data[0]["client_request_id"])
	require.False(t, out.HasMore)

	require.Equal(t, "retry-loop-7", repo.gotClientID)
	require.Equal(t, callerSubj, repo.gotScope.BillingSubjectID)
	require.Equal(t, billinggeneration.DefaultListLimit, repo.gotLimit)
}

// TestAnEmptySearchIs200WithAnEmptyArray — never a 404, and never `null`.
func TestAnEmptySearchIs200WithAnEmptyArray(t *testing.T) {
	repo := &fakeRepo{list: nil}
	h := NewHandler(repo)

	rec := call(t, h, http.MethodGet, "/v1/generations?client_request_id=nothing", callerOrg)
	require.Equal(t, http.StatusOK, rec.Code)
	require.JSONEq(t, `{"data":[],"has_more":false}`, rec.Body.String())
}

func TestTheSearchRequiresItsValue(t *testing.T) {
	repo := &fakeRepo{}
	h := NewHandler(repo)

	rec := call(t, h, http.MethodGet, "/v1/generations", callerOrg)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Zero(t, repo.calls)
}

func TestTheLimitIsClampedRatherThanRefused(t *testing.T) {
	repo := &fakeRepo{}
	h := NewHandler(repo)

	rec := call(t, h, http.MethodGet, "/v1/generations?client_request_id=x&limit=100000", callerOrg)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, billinggeneration.MaxListLimit, repo.gotLimit,
		"a page-size preference must not become an error the caller cannot act on")

	rec = call(t, h, http.MethodGet, "/v1/generations?client_request_id=x&limit=-1", callerOrg)
	require.Equal(t, http.StatusBadRequest, rec.Code, "a negative page is a client mistake")
}

// TestHasMoreIsSetWhenThePageFills tells a caller to ask for the next one.
func TestHasMoreIsSetWhenThePageFills(t *testing.T) {
	gens := make([]billinggeneration.Generation, 2)
	for i := range gens {
		gens[i] = *settledGeneration(t)
	}
	repo := &fakeRepo{list: gens}
	h := NewHandler(repo)

	rec := call(t, h, http.MethodGet, "/v1/generations?client_request_id=x&limit=2", callerOrg)
	require.Equal(t, http.StatusOK, rec.Code)
	var out struct {
		HasMore bool `json:"has_more"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.True(t, out.HasMore)
}

// ── The unbilled and undecided shapes ───────────────────────────────────────

// TestAPendingGenerationPublishesNoCharge — the charge is undecided, and a zero
// would be a claim the finalizer is about to contradict.
func TestAPendingGenerationPublishesNoCharge(t *testing.T) {
	gen := settledGeneration(t)
	gen.Status = billinggeneration.StatusPending
	gen.Resolution = ""
	gen.AttemptState = "PROVIDER_ACCEPTED"
	gen.Money.CustomerCharge = nil
	gen.Money.RatedActual = nil
	gen.SettledAt = nil
	gen.LatencyMs = nil

	h := NewHandler(&fakeRepo{gen: gen})
	rec := call(t, h, http.MethodGet, "/v1/generation?id="+fixedExecStr, callerOrg)
	require.Equal(t, http.StatusOK, rec.Code)

	data := dataObject(t, rec.Body.Bytes())
	require.Equal(t, "pending", data["billing_status"])
	require.NotContains(t, data, "total_cost")
	require.NotContains(t, data, "rated_cost")
	require.NotContains(t, data, "resolution")
	require.NotContains(t, data, "latency_ms")
	// The ceiling is still published: the request was admitted under one.
	require.Equal(t, json.Number("0.5"), data["authorized_amount"])
}

// TestAnUnmeteredGenerationOmitsTheTokenCounts — "not measured" and "measured as
// nothing" are different answers, and zeros would render the second.
func TestAnUnmeteredGenerationOmitsTheTokenCounts(t *testing.T) {
	gen := settledGeneration(t)
	gen.Usage = nil

	h := NewHandler(&fakeRepo{gen: gen})
	rec := call(t, h, http.MethodGet, "/v1/generation?id="+fixedExecStr, callerOrg)
	require.Equal(t, http.StatusOK, rec.Code)

	data := dataObject(t, rec.Body.Bytes())
	require.NotContains(t, data, "native_tokens_prompt")
	require.NotContains(t, data, "native_tokens_total")
}

func TestARepositoryFailureIsNotA404(t *testing.T) {
	h := NewHandler(&fakeRepo{err: errors.New("boom")})
	rec := call(t, h, http.MethodGet, "/v1/generation?id="+fixedExecStr, callerOrg)
	require.NotEqual(t, http.StatusNotFound, rec.Code,
		"an unreadable database must not be reported as an absent generation")
	require.GreaterOrEqual(t, rec.Code, 500)
}

// dataObject decodes the envelope with UseNumber, so money assertions are on the
// digits that went over the wire rather than on a float64 the test produced.
func dataObject(t *testing.T, body []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	var out struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, dec.Decode(&out))
	require.NotNil(t, out.Data, "body: %s", string(body))
	return out.Data
}
