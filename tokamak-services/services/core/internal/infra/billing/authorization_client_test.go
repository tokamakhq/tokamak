package billing_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/infra/billing"
)

func newClient(t *testing.T, h http.HandlerFunc) (*billing.AuthorizationClient, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return billing.NewAuthorizationClient(billing.ClientConfig{
		BaseURL:      srv.URL,
		ServiceToken: "svc_billing_test",
		TokenScope:   "billing:authorize",
		Timeout:      2 * time.Second,
	}, zerolog.New(io.Discard)), srv
}

func authorizeReq() billingadmission.AuthorizeRequest {
	return billingadmission.AuthorizeRequest{
		ChargeEventID:    uuid.New(),
		BillingSubjectID: "org_00000000000000ab",
		MaxAmount:        decimal.RequireFromString("5.000000000000"),
		Currency:         "USD",
		PricingVersion:   "pv-1",
		OperationEpoch:   time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC),
		OpID:             uuid.New(),
	}
}

// grantBody is the answer a conforming peer gives to authorizeReq(): the exact
// requested ceiling, at the canonical scale, in the requested currency. Anything
// else is a protocol violation and is tested as one.
func grantBody(amount, currency string) string {
	return `{"code":"authorized","authorized_amount":"` + amount + `","currency":"` + currency + `"}`
}

// TestAuthorize_SendsTheADR0001SemanticCore pins the wire shape. Every field of
// the Authorize semantic core (AZ-6's table) must be on the wire, or billing
// cannot compare a retry against the stored operation — and a comparison that
// omits a field is a field the protocol has promised not to notice.
func TestAuthorize_SendsTheADR0001SemanticCore(t *testing.T) {
	var got map[string]any
	var authHeader, contentType string

	client, _ := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/internal/v1/authorizations", r.URL.Path)
		authHeader = r.Header.Get("Authorization")
		contentType = r.Header.Get("Content-Type")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(grantBody("5.000000000000", "USD")))
	})

	req := authorizeReq()
	res, err := client.Authorize(context.Background(), req)
	require.NoError(t, err)
	require.True(t, res.Granted)

	require.Equal(t, "Bearer svc_billing_test", authHeader,
		"the scoped service token authorises the CALLER; the customer is named in the payload")
	require.Equal(t, "application/json", contentType)

	require.Equal(t, req.ChargeEventID.String(), got["charge_event_id"])
	require.Equal(t, "org_00000000000000ab", got["billing_subject_id"])
	require.Equal(t, "USD", got["currency"])
	require.Equal(t, "pv-1", got["pricing_version"])
	require.Equal(t, req.OpID.String(), got["op_id"])
	require.Contains(t, got, "operation_epoch")

	// Amounts are decimal STRINGS. A JSON number decodes to float64 in most
	// decoders, and a float money value is a rounding error waiting for a large
	// enough figure.
	require.IsType(t, "", got["max_amount"])
	require.Equal(t, "5.000000000000", got["max_amount"],
		"the scale is FIXED at 12 to match numeric(24,12) on both sides")

	// There is deliberately no transport idempotency header: charge_event_id in
	// the payload IS the key (ADR-0001 §2), and a second key would be a second
	// answer to "is this the same operation".
	require.Empty(t, got["idempotency_key"])
}

// TestAuthorize_AmountsAreRenderedAtAFixedScale is the protocol hazard the
// fixed scale exists to close, and it is not cosmetic.
//
// ADR-0001 §6 compares a retry against the STORED operation field by field, as
// strings. decimal.String() trims trailing zeros, so the same amount reaches the
// wire as "5" from one computation and "5.000000000000" from billing's
// numeric(24,12) column — and those strings are unequal, so a legitimate
// transport retry would be classified DIVERGENT and answered 409
// authorization_semantics_conflict WITH AN ALERT (AZ-13). That is a paged
// incident manufactured by a formatting difference.
//
// The test drives several spellings of the same value and asserts they all
// render identically.
func TestAuthorize_AmountsAreRenderedAtAFixedScale(t *testing.T) {
	for _, spelling := range []string{"5", "5.0", "5.00", "5.000000000000"} {
		var got map[string]any
		client, _ := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(grantBody("5.000000000000", "USD")))
		})

		req := authorizeReq()
		req.MaxAmount = decimal.RequireFromString(spelling)
		_, err := client.Authorize(context.Background(), req)
		require.NoError(t, err)
		require.Equal(t, "5.000000000000", got["max_amount"],
			"%q must render identically to every other spelling of the same amount, or a "+
				"retry compares DIVERGENT against billing's stored value", spelling)
	}

	// And a value with real sub-micro precision survives at full scale — the
	// whole reason the storage is numeric(24,12).
	var got map[string]any
	client, _ := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(grantBody("0.000000000001", "USD")))
	})
	req := authorizeReq()
	req.MaxAmount = decimal.RequireFromString("0.000000000001")
	res, err := client.Authorize(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "0.000000000001", got["max_amount"])
	require.True(t, res.AuthorizedAmount.Equal(decimal.RequireFromString("0.000000000001")))
}

// TestAuthorize_RejectsARequestThatCannotBeSentFaithfully. Both refusals are
// about what core ASKS for, and both are refused before the round trip because
// sending them would obtain a hold that then has to be compensated.
func TestAuthorize_RejectsARequestThatCannotBeSentFaithfully(t *testing.T) {
	called := false
	client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(grantBody("5.000000000000", "USD")))
	})

	for _, tc := range []struct {
		name    string
		mutate  func(*billingadmission.AuthorizeRequest)
		problem string
	}{
		{
			"a zero ceiling bounds nothing (AZ-27)",
			func(r *billingadmission.AuthorizeRequest) { r.MaxAmount = decimal.Zero },
			"must be positive",
		},
		{
			"a negative ceiling is a sign error",
			func(r *billingadmission.AuthorizeRequest) {
				r.MaxAmount = decimal.RequireFromString("-1")
			},
			"must be positive",
		},
		{
			// amountString would silently ROUND it, so core would freeze one figure
			// and billing would reserve another.
			"more precision than the canonical scale",
			func(r *billingadmission.AuthorizeRequest) {
				r.MaxAmount = decimal.RequireFromString("5.0000000000001")
			},
			"canonical scale",
		},
		{
			"no currency: an amount without one is not a money value",
			func(r *billingadmission.AuthorizeRequest) { r.Currency = "" },
			"needs a currency",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := authorizeReq()
			tc.mutate(&req)
			_, err := client.Authorize(context.Background(), req)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.problem)
			require.False(t, called, "and no request may be sent at all")
		})
	}
}

// TestAuthorize_RejectsAnUnusableGrant runs at the layer
// that can see the RENDERING as well as the value.
//
// The client used to parse authorized_amount and accept whatever came back. Every
// case here is an answer core would otherwise have frozen onto the attempt as the
// figure every settlement is validated against (AT-20), and each one is answered
// with unavailability — so the coordinator compensates and the client sees a 503,
// never a 402.
func TestAuthorize_RejectsAnUnusableGrant(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		problem string
	}{
		{
			// "5" and "5.000000000000" are the same number and different strings, and
			// ADR-0001 §6 compares operations AS STRINGS. A peer that renders the first
			// will classify its own stored value as DIVERGENT on the next retry and
			// answer 409 with an alert (AZ-13), so accepting it means core has confirmed
			// a hold whose retry is a paged incident.
			"a noncanonical rendering of the right number",
			`{"code":"authorized","authorized_amount":"5","currency":"USD"}`,
			"canonical scale",
		},
		{
			"trailing-zero-trimmed rendering",
			`{"code":"authorized","authorized_amount":"5.00","currency":"USD"}`,
			"canonical scale",
		},
		{
			"a zero ceiling", grantBody("0.000000000000", "USD"), "bounds nothing",
		},
		{
			"a negative ceiling", grantBody("-5.000000000000", "USD"), "bounds nothing",
		},
		{
			"another currency", grantBody("5.000000000000", "EUR"), "does not bound this request",
		},
		{
			"no currency at all",
			`{"code":"authorized","authorized_amount":"5.000000000000"}`,
			"does not bound this request",
		},
		{
			"less than was asked for", grantBody("1.250000000000", "USD"), "partial authorization",
		},
		{
			"more than was asked for", grantBody("9.000000000000", "USD"), "partial authorization",
		},
		{
			"an unparseable amount",
			`{"code":"authorized","authorized_amount":"lots","currency":"USD"}`,
			"is not a decimal",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.body))
			})
			res, err := client.Authorize(context.Background(), authorizeReq())
			require.Error(t, err)
			require.ErrorIs(t, err, billingadmission.ErrBillingUnavailable,
				"an unusable grant is unavailability, so the coordinator answers 503 and "+
					"compensates rather than telling a funded customer to buy credits (AZ-31)")
			require.Contains(t, err.Error(), tc.problem)
			require.False(t, res.Granted)
			require.Equal(t, int64(1), client.ProtocolMismatches(),
				"failing closed is not enough: a peer answering off-protocol must also RAISE "+
					"something, or the 503 is indistinguishable from an outage")
		})
	}
}

// TestAuthorize_AcceptsTheExactGrant is the positive half: a conforming answer is
// accepted and its currency is carried through, so the coordinator can check it
// too rather than trusting this client to have done so.
func TestAuthorize_AcceptsTheExactGrant(t *testing.T) {
	for _, body := range []string{
		grantBody("5.000000000000", "USD"),
		// stored_result is the protocol's answer to an equal retry, and it grants the
		// same hold (AZ-12).
		`{"code":"stored_result","authorized_amount":"5.000000000000","currency":"USD"}`,
	} {
		client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(body))
		})
		res, err := client.Authorize(context.Background(), authorizeReq())
		require.NoError(t, err, "body %s", body)
		require.True(t, res.Granted)
		require.True(t, res.AuthorizedAmount.Equal(decimal.RequireFromString("5")))
		require.Equal(t, "USD", res.Currency,
			"the currency travels to the domain so the layer that COMPENSATES can check it")
		require.Zero(t, client.ProtocolMismatches())
	}
}

// TestAuthorize_RefusalMapping is the ADR-0001 §9 table on the wire. The one
// that matters most is that nothing except a CONFIRMED insufficiency becomes a
// 402: telling a funded customer to buy credits because billing answered oddly
// is an accuracy failure (AZ-31).
func TestAuthorize_RefusalMapping(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantCode   string
		wantRetry  bool
		wantErr    bool
	}{
		{
			"insufficient credit is 402", http.StatusPaymentRequired,
			`{"code":"insufficient_credit","message":"available 0.10 < 5.00"}`,
			402, billingadmission.CodeInsufficientCredit, false, false,
		},
		{
			"frozen wallet is the documented freeze response", http.StatusForbidden,
			`{"code":"billing_frozen","message":"dispute open"}`,
			403, billingadmission.CodeBillingFrozen, false, false,
		},
		{
			"unbillable shape is 422", http.StatusUnprocessableEntity,
			`{"code":"not_safely_billable","message":"no max_tokens and no clamp"}`,
			422, billingadmission.CodeNotSafelyBillable, false, false,
		},
		{
			"authorize over a tombstone is 503, never a fresh hold", http.StatusConflict,
			`{"code":"authorization_cancelled","message":"compensated"}`,
			503, billingadmission.CodeBillingUnavailable, true, false,
		},
		{
			// A 5xx has no refusal to pass through: it is an outage, and the
			// coordinator turns it into 503 after compensating.
			"a 5xx is an error, not a refusal", http.StatusBadGateway,
			`{"code":"upstream_down"}`,
			0, "", false, true,
		},
		{
			// A semantics conflict means a retry asserted something different. It is
			// a bug to page on, not a balance statement — so it must not become 402.
			"a semantics conflict is an error", http.StatusConflict,
			`{"code":"authorization_semantics_conflict"}`,
			0, "", false, true,
		},
		{
			"outside the replay horizon is an error", http.StatusGone,
			`{"code":"outside_replay_horizon"}`,
			0, "", false, true,
		},

		// ── Status/code MISMATCHES ─────────────────────────
		//
		// The status alone is not enough. A 402 carrying billing_unavailable — a
		// plausible shape from a peer whose own dependency is down — used to become
		// "confirmed insufficient credit", which is exactly the accuracy failure
		// AZ-31 exists to prevent: a funded customer told to buy credits because
		// something else broke.
		{
			"402 carrying an unavailability code is NOT insufficient credit",
			http.StatusPaymentRequired,
			`{"code":"billing_unavailable","message":"our ledger is down"}`,
			0, "", false, true,
		},
		{
			"402 with no code at all is not a balance statement",
			http.StatusPaymentRequired, `{}`,
			0, "", false, true,
		},
		{
			"402 with an unrecognised code is not a balance statement",
			http.StatusPaymentRequired, `{"code":"something_new"}`,
			0, "", false, true,
		},
		{
			"403 carrying the wrong code is not a freeze",
			http.StatusForbidden, `{"code":"insufficient_credit"}`,
			0, "", false, true,
		},
		{
			"422 carrying the wrong code is not an unbillable shape",
			http.StatusUnprocessableEntity, `{"code":"billing_frozen"}`,
			0, "", false, true,
		},
		{
			// The other direction: a genuine refusal code arriving on a status the
			// protocol does not pair it with. Fail closed rather than pick whichever
			// half looks more authoritative.
			"a refusal code on a 200 is not a refusal", http.StatusOK,
			`{"code":"insufficient_credit"}`,
			0, "", false, true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})

			res, err := client.Authorize(context.Background(), authorizeReq())
			if tc.wantErr {
				require.Error(t, err)
				require.ErrorIs(t, err, billingadmission.ErrBillingUnavailable,
					"an unclassifiable answer must be reported as unavailability, so the "+
						"coordinator answers 503 rather than 402 (AZ-31)")
				return
			}
			require.NoError(t, err)
			require.False(t, res.Granted)
			require.NotNil(t, res.Refusal)
			require.Equal(t, tc.wantStatus, res.Refusal.HTTPStatus)
			require.Equal(t, tc.wantCode, res.Refusal.Code)
			require.Equal(t, tc.wantRetry, res.Refusal.RetryAfter)
		})
	}
}

// TestAuthorize_A2xxThatIsNotAGrantIsNotAGrant. Proceeding on a 200 whose code
// is not "authorized" would dispatch against a hold that does not exist, and the
// settlement would then have no authorization to capture from.
func TestAuthorize_A2xxThatIsNotAGrantIsNotAGrant(t *testing.T) {
	for _, body := range []string{
		`{"code":"continue_processing"}`,
		`{"code":"cancelled"}`,
		`{"code":"authorized"}`, // no amount at all
		`not json`,
	} {
		client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(body))
		})
		res, err := client.Authorize(context.Background(), authorizeReq())
		require.Error(t, err, "body %q must not be read as a grant", body)
		require.False(t, res.Granted)
	}
}

// TestUnconfiguredClientFailsClosed is the property that lets this package land
// before billing is deployed without becoming a hazard.
//
// A client that silently succeeded when unconfigured would turn a missing
// environment variable into free inference for every ENFORCED org — and it would
// look exactly like a working deployment, because nothing would error.
func TestUnconfiguredClientFailsClosed(t *testing.T) {
	for _, cfg := range []billing.ClientConfig{
		{},
		{BaseURL: "http://billing:8093"},   // no token
		{ServiceToken: "svc_billing_test"}, // no URL
	} {
		client := billing.NewAuthorizationClient(cfg, zerolog.New(io.Discard))
		require.False(t, client.Configured())

		_, err := client.Authorize(context.Background(), authorizeReq())
		require.ErrorIs(t, err, billingadmission.ErrBillingUnavailable)

		require.ErrorIs(t, client.Cancel(context.Background(), billingadmission.CancelRequest{
			ChargeEventID: uuid.New(),
		}), billingadmission.ErrBillingUnavailable)

		require.ErrorIs(t, client.Strand(context.Background(), billingadmission.StrandRequest{
			ChargeEventID: uuid.New(),
		}), billingadmission.ErrBillingUnavailable)
	}
}

// TestTransportFailureIsUnavailability: a timeout or a refused connection leaves
// it unknowable whether any byte reached billing, which is exactly why the
// coordinator compensates with a tombstoning Cancel rather than assuming either
// way. What the client owes is the right error TYPE.
func TestTransportFailureIsUnavailability(t *testing.T) {
	client, srv := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv.Close() // nothing is listening now

	_, err := client.Authorize(context.Background(), authorizeReq())
	require.ErrorIs(t, err, billingadmission.ErrBillingUnavailable)
}

// TestCancel_IsTotalOverEveryTerminalAnswer. Cancel is the compensation the
// coordinator and the reaper issue unconditionally for crash point K2, so every
// answer that means "the authorization holds nothing" must be success — including
// the tombstone it creates when no row existed (AZ-7).
func TestCancel_IsTotalOverEveryTerminalAnswer(t *testing.T) {
	for _, body := range []string{
		`{"code":"cancelled"}`,
		`{"code":"cancelled_tombstone"}`,
		`{"code":"stored_result"}`,
	} {
		client, _ := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			require.Contains(t, r.URL.Path, "/cancel")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(body))
		})
		require.NoError(t, client.Cancel(context.Background(), billingadmission.CancelRequest{
			ChargeEventID:   uuid.New(),
			Reason:          "admission refused",
			NonContactProof: "attempt never left LIMIT_RESERVED",
		}), "body %q means the authorization holds nothing, so the compensation succeeded", body)
	}
}

// TestAcknowledgementPairsAreTheContractsOwn pins what the derivation produces.
//
// The pairs are DERIVED from billingcontract's transition table rather than
// listed, so an ADR change cannot leave core accepting an answer the protocol no
// longer gives. This test is the other half of that: it states, as literals, what
// the derivation currently yields, so a change to the table shows up here as a
// diff to read rather than as a silently widened or narrowed set.
//
// Both halves are visible in it. Cancel accepts NO 409 —
// `409 stranded_requires_resolution` and `409 cancel_over_capture` both leave the
// hold live. Strand accepts exactly one — `409 already_terminal`, where the money
// is resolved and there is nothing left to alarm about.
func TestAcknowledgementPairsAreTheContractsOwn(t *testing.T) {
	for _, tc := range []struct {
		op    string
		pairs map[int][]string
		// refused are answers that must NOT discharge the obligation, with the reason.
		refused map[int][]string
	}{
		{
			op: "authorize",
			pairs: map[int][]string{
				200: {"authorized", "stored_result"},
			},
			refused: map[int][]string{
				200: {"continue_processing", "cancelled", "released", "captured", "stranded"},
				409: {"authorization_cancelled", "authorization_semantics_conflict"},
			},
		},
		{
			op: "cancel",
			pairs: map[int][]string{
				200: {"cancelled", "cancelled_tombstone", "stored_result"},
			},
			refused: map[int][]string{
				// `200 authorized` is the one that used to make core write CANCELLED
				// while the customer's credit was still reserved.
				200: {"authorized", "stranded", "captured"},
				409: {"stranded_requires_resolution", "cancel_over_capture", "already_captured",
					"already_terminal", "unknown_authorization"},
				201: {"cancelled"},
			},
		},
		{
			op: "strand",
			pairs: map[int][]string{
				200: {"stranded", "stored_result"},
				409: {"already_terminal"},
			},
			refused: map[int][]string{
				200: {"authorized", "cancelled", "already_terminal"},
				409: {"unknown_authorization", "stored_result"},
				201: {"stranded"},
			},
		},
	} {
		t.Run(tc.op, func(t *testing.T) {
			got := billing.AcknowledgementPairsForTest(tc.op)
			want := map[billing.AckPairForTest]bool{}
			for status, codes := range tc.pairs {
				for _, code := range codes {
					want[billing.AckPairForTest{Status: status, Code: code}] = true
				}
			}
			require.Equal(t, want, got,
				"the set derived from the contract's table has changed; read the diff before "+
					"widening it — every extra pair is an answer that discharges a money obligation")

			for status, codes := range tc.refused {
				for _, code := range codes {
					require.False(t, got[billing.AckPairForTest{Status: status, Code: code}],
						"%d %s must not discharge a %s", status, code, tc.op)
				}
			}
		})
	}
}

// TestCancel_RefusesAnAnswerThatIsNotAnAcknowledgement. Cancel accepted ANY 2xx, so `200 authorized` — a peer that answered the
// wrong operation, or one whose codes drifted — made core write CANCELLED over an
// authorization that still held the customer's credit. AT-8 makes that a false
// terminal statement, and terminal statements stop anyone looking again.
func TestCancel_RefusesAnAnswerThatIsNotAnAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"a 200 carrying a grant code", http.StatusOK, `{"code":"authorized"}`},
		{"a 200 carrying no code at all", http.StatusOK, `{}`},
		{"a 200 carrying an unknown code", http.StatusOK, `{"code":"something_new"}`},
		{"a 200 saying the hold was stranded", http.StatusOK, `{"code":"stranded"}`},
		// 201 is not in the protocol's table at all: every Cancel answer is a 200.
		{"a 201 carrying the right code", http.StatusCreated, `{"code":"cancelled"}`},
		{"a 409 carrying an acknowledgement code", http.StatusConflict, `{"code":"cancelled"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			err := client.Cancel(context.Background(), billingadmission.CancelRequest{
				ChargeEventID: uuid.New(), Reason: "admission refused",
			})
			require.Error(t, err,
				"the compensation must stay OWED: the claim is never cleared, so the reaper "+
					"retries rather than core recording a release that may not have happened")
			require.Equal(t, int64(1), client.ProtocolMismatches(),
				"and the disagreement must be raised, not merely returned")
		})
	}
}

// TestStrand_RefusesAnAnswerThatIsNotAnAcknowledgement is the other half of
// Cancel's guard, and the obligation it protects is subtler than Cancel's.
//
// strand_pending exists because the local UNCERTAIN transition and the
// billing-side alarm are two different facts. Clearing it on an arbitrary answer
// leaves a hold that is ACTIVE with no alarm on it — indistinguishable from a
// healthy reservation — and the reaper's recovery for an UNCERTAIN row is
// "finalize", never "strand again", so nothing would ever look at it again.
func TestStrand_RefusesAnAnswerThatIsNotAnAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"a 200 carrying an unrelated code", http.StatusOK, `{"code":"authorized"}`},
		{"a 200 carrying no code", http.StatusOK, `{}`},
		// The old code accepted already_terminal / stored_result at ANY status.
		{"already_terminal on a 500", http.StatusInternalServerError, `{"code":"already_terminal"}`},
		{"stored_result on a 409", http.StatusConflict, `{"code":"stored_result"}`},
		{"a 201 carrying the right code", http.StatusCreated, `{"code":"stranded"}`},
		{"unknown_authorization: billing has no row to alarm on", http.StatusConflict,
			`{"code":"unknown_authorization"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			err := client.Strand(context.Background(), billingadmission.StrandRequest{
				ChargeEventID: uuid.New(), Reason: "stale at DISPATCHING",
			})
			require.Error(t, err, "strand_pending must stay set so the reaper keeps retrying")
			require.Equal(t, int64(1), client.ProtocolMismatches())
		})
	}
}

// TestRefusalMismatchAlerts.
//
// A status/code disagreement already became a 503, which is correct — but a 503
// is indistinguishable in every dashboard from a 503 caused by billing being
// down. So a peer that had started answering wrongly looked exactly like an
// outage that never resolved, and the accuracy failure AZ-31 exists to prevent
// would have been invisible for as long as the outage was tolerated.
func TestRefusalMismatchAlerts(t *testing.T) {
	var logged bytes.Buffer
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = w.Write([]byte(`{"code":"billing_unavailable","message":"our ledger is down"}`))
	}))
	t.Cleanup(srv.Close)

	client := billing.NewAuthorizationClient(billing.ClientConfig{
		BaseURL: srv.URL, ServiceToken: "svc_billing_test", Timeout: 2 * time.Second,
	}, zerolog.New(&logged))

	_, err := client.Authorize(context.Background(), authorizeReq())
	require.ErrorIs(t, err, billingadmission.ErrBillingUnavailable,
		"the 503 mapping is preserved: a funded customer is never told to buy credits because "+
			"something else broke")

	require.Equal(t, int64(1), client.ProtocolMismatches())
	line := logged.String()
	require.Contains(t, line, `"event":"billing_protocol_mismatch"`,
		"the event name is stable so an alert rule can key on it without parsing prose")
	require.Contains(t, line, `"level":"error"`)
	require.Contains(t, line, `"alert":"page"`)
	require.Contains(t, line, `"http_status":402`)
	require.Contains(t, line, `"code":"billing_unavailable"`)
	require.Contains(t, line, `"op":"authorize"`)
}

// TestCancel_RefusesToSwallowADisagreementAboutMoney. A cancel over a captured
// authorization means core believed the provider was never contacted while
// billing has a charge. That is the one case where the two sides disagree about
// money, and returning nil would hide it.
func TestCancel_RefusesToSwallowADisagreementAboutMoney(t *testing.T) {
	for _, code := range []string{"already_captured", "cancel_over_capture"} {
		client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"code":"` + code + `","message":"charge exists"}`))
		})
		err := client.Cancel(context.Background(), billingadmission.CancelRequest{
			ChargeEventID: uuid.New(),
		})
		require.Error(t, err)
		require.NotErrorIs(t, err, billingadmission.ErrBillingUnavailable,
			"this is a reconciliation alarm, not a transport problem: retrying will not fix it")
	}
}

// TestCancel_RefusesAStrandedAuthorization: a STRANDED hold is post-contact, so
// cancelling it would assert non-contact nobody established (AT-8). The caller
// must leave it for the finalizer.
func TestCancel_RefusesAStrandedAuthorization(t *testing.T) {
	client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"stranded_requires_resolution"}`))
	})
	err := client.Cancel(context.Background(), billingadmission.CancelRequest{ChargeEventID: uuid.New()})
	require.Error(t, err)
	require.Contains(t, err.Error(), "STRANDED")
}

// TestStrand_AcceptsAPostSettlementReordering. A Strand arriving after the
// attempt settled is a legitimate reordering, not a fault: the authorization is
// already terminal and there is nothing left to alarm about.
func TestStrand_AcceptsAPostSettlementReordering(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{http.StatusOK, `{"code":"stranded"}`},
		{http.StatusConflict, `{"code":"already_terminal"}`},
		{http.StatusOK, `{"code":"stored_result"}`},
	} {
		client, _ := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			require.Contains(t, r.URL.Path, "/strand")
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		})
		require.NoError(t, client.Strand(context.Background(), billingadmission.StrandRequest{
			ChargeEventID: uuid.New(),
			Reason:        "stale at DISPATCHING",
		}), "code %s must be accepted", tc.body)
	}
}

// TestActivationCeiling_RefusesWhatItCannotHonestlyServe.
//
// C1 replaced the static activation source with the billing-backed cache, but
// the boot guard it carried is the same fact and had to survive: a deployment
// whose ceiling is above DISABLED with no reachable peer would either write
// attempt rows nothing settles or 503 every billable request, and the operator
// would find out from production traffic. Refusing at boot turns that into a
// startup error with the reason in it.
func TestActivationCeiling_RefusesWhatItCannotHonestlyServe(t *testing.T) {
	log := zerolog.New(io.Discard)

	// DISABLED needs no peer: it is core's own default, and there is nothing for
	// it to be stale about while the service that enrols orgs is undeployed.
	src, err := billing.NewCachedActivationSource(nil, billing.CeilingDisabled, 0, log)
	require.NoError(t, err)
	require.Equal(t, billingattempt.ModeDisabled, src.Mode())
	require.False(t, src.DeliveryEnabled())

	_, err = billing.NewCachedActivationSource(nil, billing.CeilingShadow, 0, log)
	require.Error(t, err)
	require.Contains(t, err.Error(), "TOKAMAK_BILLING_URL")

	_, err = billing.NewCachedActivationSource(nil, billing.CeilingAuthority, 0, log)
	require.Error(t, err)

	// With a peer both are legitimate.
	peer := &fakeSnapshots{}
	shadow, err := billing.NewCachedActivationSource(peer, billing.CeilingShadow, 0, log)
	require.NoError(t, err)
	require.True(t, shadow.DeliveryEnabled())
	authority, err := billing.NewCachedActivationSource(peer, billing.CeilingAuthority, 0, log)
	require.NoError(t, err)
	require.True(t, authority.DeliveryEnabled())

	// The per-ORG state names are not ceilings. They are refused by config.Load
	// with the "per-organization" message; here the cache simply does not know
	// them.
	for _, m := range []billing.ModeCeiling{"ENFORCING", "ENFORCED", "PAUSED_CLOSED", "INVENTED"} {
		_, err := billing.NewCachedActivationSource(peer, m, 0, log)
		require.Error(t, err, "%s is not a ceiling", m)
	}
}

// TestActivationCache_DisabledCeilingAnswersLocallyWithAnExpiry pins plan r4-1
// plus the p99 property of the DISABLED default.
//
// The expiry matters because a cache entry with no valid_until is what lets a
// partitioned replica keep treating stale SHADOW as authoritative after a
// cutover; populating it even on the local answer means the coordinator's
// Expired() path is exercised in every environment rather than only after
// activation day.
//
// The "no peer contacted" assertion matters for a different reason: the default
// deployment must pay nothing for billing being compiled in, and a test is the
// only thing that keeps that true as the code grows.
func TestActivationCache_DisabledCeilingAnswersLocallyWithAnExpiry(t *testing.T) {
	peer := &fakeSnapshots{}
	src, err := billing.NewCachedActivationSource(peer, billing.CeilingDisabled, 0, zerolog.New(io.Discard))
	require.NoError(t, err)

	act, err := src.Resolve(context.Background(), "org_00000000000000ab")
	require.NoError(t, err)
	require.Equal(t, billingattempt.ModeDisabled, act.Mode)
	require.False(t, act.ValidUntil.IsZero(), "r4-1: every entry carries an expiry")
	require.False(t, act.Expired(time.Now()))
	require.True(t, act.Expired(act.ValidUntil.Add(time.Second)))
	require.Zero(t, peer.calls, "the DISABLED ceiling must contact no peer at all")

	// An empty subject is refused rather than answered DISABLED: under DISABLED
	// the coordinator proceeds unbilled, so answering it for an unresolvable
	// subject would turn an attribution bug into free inference.
	_, err = src.Resolve(context.Background(), "")
	require.Error(t, err)
}

// fakeSnapshots is a billing.SubjectSnapshotSource that answers from a script.
type fakeSnapshots struct {
	snap  billing.SubjectSnapshot
	err   error
	calls int
}

func (f *fakeSnapshots) Snapshot(context.Context, string) (billing.SubjectSnapshot, error) {
	f.calls++
	if f.err != nil {
		return billing.SubjectSnapshot{}, f.err
	}
	return f.snap, nil
}
