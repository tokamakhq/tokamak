package passthrough

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/credentialsource"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/infra/inference"
	middlewares "tokamak/core/internal/middleware"
)

type fakeForwarder struct {
	gotCapture int
	called     bool
	gotBody    string
	gotPath    string
	status     int
	usage      *inference.PassthroughUsage
	returnErr  error
}

func (f *fakeForwarder) ForwardPassthrough(_ context.Context, w http.ResponseWriter, req inference.PassthroughRequest) (int, *inference.PassthroughUsage, error) {
	f.called = true
	f.gotCapture = req.CaptureBody
	f.gotBody = string(req.Body)
	f.gotPath = req.Path
	if f.returnErr != nil {
		return 0, nil, f.returnErr
	}
	w.WriteHeader(f.status)
	_, _ = w.Write([]byte("upstream-bytes"))
	return f.status, f.usage, nil
}

func newCtx(body string, capture bool) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	if capture {
		middlewares.CaptureRawBody(c)
	}
	return c, rec
}

func passthroughProvider(bool) *domainmodel.Provider {
	return &domainmodel.Provider{ID: 1, PublicID: "prov_x", DisplayName: "X", Metadata: map[string]string{}}
}

// TestHandle_ForwardsRawBodyAndRecordsUsage is the happy path: the exact captured
// bytes go to the forwarder and usage is reported once.
func TestHandle_ForwardsRawBodyAndRecordsUsage(t *testing.T) {
	const body = `{"model":"m","unknown":{"a":1}}`
	c, rec := newCtx(body, true)
	fwd := &fakeForwarder{status: http.StatusOK, usage: &inference.PassthroughUsage{Found: true, PromptTokens: 3, CompletionTokens: 4}}

	var recorded int
	handled, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/messages",
		func(status int, u *inference.PassthroughUsage, ids UsageIdentity) bool {
			recorded++
			if status != http.StatusOK || u.PromptTokens != 3 || u.CompletionTokens != 4 {
				t.Fatalf("recorder got status=%d usage=%+v", status, u)
			}
			// No gate is wired in, so nothing was minted and nothing was reserved.
			// The pre-billing behaviour is a supported configuration, and the two
			// nils are what say so.
			if ids.ExecutionID != nil {
				t.Fatalf("execution id = %q with no admission gate wired in", *ids.ExecutionID)
			}
			if ids.ReservationGroupID != nil {
				t.Fatalf("reservation group = %q with no admission gate wired in", *ids.ReservationGroupID)
			}
			return true
		}, Admission{})

	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v, want handled with no error", handled, err)
	}
	if fwd.gotBody != body {
		t.Fatalf("forwarded body differs.\n got: %s\nwant: %s", fwd.gotBody, body)
	}
	if fwd.gotPath != "/messages" {
		t.Fatalf("path: got %q", fwd.gotPath)
	}
	if recorded != 1 {
		t.Fatalf("expected exactly 1 usage record, got %d", recorded)
	}
	if rec.Body.String() != "upstream-bytes" {
		t.Fatalf("client body: got %q", rec.Body.String())
	}
}

// TestHandle_NoRawBodyFailsClosed is the important safety property: without a
// captured body, forwarding would send an EMPTY request upstream. It must fall
// back to the transforming path instead.
func TestHandle_NoRawBodyFailsClosed(t *testing.T) {
	c, _ := newCtx(`{"model":"m"}`, false) // CaptureRawBody deliberately not called
	fwd := &fakeForwarder{status: http.StatusOK}

	handled, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/messages", nil, Admission{})

	if handled || err != nil {
		t.Fatalf("handled=%v err=%v, want handled=false", handled, err)
	}
	if fwd.called {
		t.Fatal("must not forward when no raw body was captured — that would send an empty body upstream")
	}
}

// TestHandle_NilProviderAndForwarder covers the defensive paths.
func TestHandle_NilProviderAndForwarder(t *testing.T) {
	c, _ := newCtx(`{"model":"m"}`, true)
	if handled, _ := Forward(context.Background(), c, nil, passthroughProvider(true), "/messages", nil, Admission{}); handled {
		t.Fatal("nil forwarder must fall through")
	}
	if handled, _ := Forward(context.Background(), c, &fakeForwarder{}, nil, "/messages", nil, Admission{}); handled {
		t.Fatal("nil provider must fall through")
	}
}

// TestHandle_ForwardErrorIsHandledNotFallenThrough — once we commit to
// passthrough, an error must be reported, not silently retried down the
// transforming path (which would double-send the request upstream).
func TestHandle_ForwardErrorIsHandledNotFallenThrough(t *testing.T) {
	c, _ := newCtx(`{"model":"m"}`, true)
	fwd := &fakeForwarder{returnErr: errors.New("upstream unreachable")}

	handled, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/messages", nil, Admission{})

	if !handled {
		t.Fatal("a forward failure must still count as handled")
	}
	if err == nil {
		t.Fatal("expected the forward error to be returned")
	}
}

// TestHandle_NoUsageStillReachesTheRecorderButWritesNoRow.
//
// The invariant is unchanged: a provider that reports nothing must not produce a
// zero-token usage row that looks measured. What changed is WHERE it is enforced.
//
// Forward used to skip the recorder entirely on this path, and that was a hold left
// standing: the forward consumed the customer's authorization, so an attempt with no
// settlement keeps their credit reserved until the finalizer sweeps it (ADR-0002
// AT-16/AT-39). The recorder is now always reached — it is the only place that can
// settle — and RecordUsage is what declines to write the analytics row, and declines
// ownership of the reservation when there is no gate to settle with.
//
// TestRecordUsage_NoUsageMeansNoDischarge is the other half: it asserts the recorder
// writes nothing and discharges nothing on this path.
func TestHandle_NoUsageStillReachesTheRecorderButWritesNoRow(t *testing.T) {
	c, _ := newCtx(`{"model":"m"}`, true)
	fwd := &fakeForwarder{status: http.StatusOK, usage: &inference.PassthroughUsage{Found: false}}

	called, owned := false, true
	handled, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/messages",
		func(_ int, u *inference.PassthroughUsage, _ UsageIdentity) bool {
			called = true
			if u != nil && u.Found {
				t.Error("the recorder was told usage was found when it was not")
			}
			// The real recorder answers false here: there is nothing to record and, with
			// no gate, nothing to settle — so Forward's deferred discharge stays in
			// charge of the reservation.
			owned = false
			return owned
		},
		Admission{})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !handled {
		t.Fatal("the forward was served, so it is handled")
	}
	if !called {
		t.Fatal("the recorder must be reached even with no usage reported, or a forward " +
			"whose upstream said nothing about cost leaves its hold standing until the " +
			"finalizer sweeps it")
	}
	if owned {
		t.Fatal("with nothing recorded and no gate, ownership of the reservation must stay " +
			"with Forward's defer")
	}
}

// TestForward_ReturnsForwardErrorSentinel is what the callers' error handling
// depends on. Forward's failure path deliberately writes nothing (no status line
// is committed yet), so each caller must write its own envelope — and the chat
// route additionally has to tell a passthrough failure apart from an ordinary
// model-communication error, which it answers with a synthetic 200 fallback.
// Without a detectable sentinel, a passthrough upstream outage would reach the
// caller as a fake success.
func TestForward_ReturnsForwardErrorSentinel(t *testing.T) {
	c, rec := newCtx(`{"model":"m"}`, true)
	cause := errors.New("upstream unreachable")
	fwd := &fakeForwarder{returnErr: cause}

	handled, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/messages", nil, Admission{})

	if !handled {
		t.Fatal("a forward failure must still count as handled")
	}
	var fe *ForwardError
	if !errors.As(err, &fe) {
		t.Fatalf("expected a *ForwardError so callers can detect it, got %T: %v", err, err)
	}
	if !errors.Is(err, cause) {
		t.Fatalf("ForwardError must unwrap to the cause, got %v", err)
	}
	if !strings.Contains(fe.Error(), "upstream unreachable") {
		t.Fatalf("message should carry the cause, got %q", fe.Error())
	}
	// Nothing may have been written: the caller owns the envelope.
	if rec.Body.Len() != 0 {
		t.Fatalf("Forward must not write a body on the error path, got %q", rec.Body.String())
	}
}

// TestForwardError_NilSafety covers the zero value and a nil cause, since these
// are compared and formatted on error paths.
func TestForwardError_NilSafety(t *testing.T) {
	var nilErr *ForwardError
	if nilErr.Error() == "" {
		t.Fatal("a nil *ForwardError must still format")
	}
	if nilErr.Unwrap() != nil {
		t.Fatal("a nil *ForwardError must unwrap to nil")
	}
	empty := &ForwardError{}
	if empty.Error() == "" || empty.Unwrap() != nil {
		t.Fatalf("empty ForwardError misbehaves: %q / %v", empty.Error(), empty.Unwrap())
	}
}

// ── The reservation's last owner ────────────────────────────────────────────

// failingTokenRepo drops every token_usage insert. The embedded nil interface
// satisfies the rest of the (large) repository method set at compile time and
// panics loudly if this test ever reaches one, which is the behaviour a fake
// should have.
type failingTokenRepo struct{ tokenusage.Repository }

func (failingTokenRepo) Create(context.Context, *tokenusage.TokenUsage) error {
	return errors.New("token_usage is unavailable")
}

// CreateBatchWithRollups is the path RecordUsage actually reaches: the service
// funnels a single record through RecordUsageBatch. Without it the embedded nil
// interface panics, which looks like a crash in the code under test rather than
// the insert failure this fake exists to simulate.
func (failingTokenRepo) CreateBatchWithRollups(context.Context, []*tokenusage.TokenUsage) (int64, error) {
	return 0, errors.New("token_usage is unavailable")
}

// recordingLimitRepo captures the finalize the fallback is supposed to perform.
type recordingLimitRepo struct {
	usagelimits.Repository

	mu        sync.Mutex
	finalized []string
	amounts   []usagelimits.Amount
	cancelled []string
}

func (r *recordingLimitRepo) FinalizeReservationGroup(
	_ context.Context, groupID string, actual usagelimits.Amount,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finalized = append(r.finalized, groupID)
	r.amounts = append(r.amounts, actual)
	return nil
}

// CancelReservationGroup records the cancel arm of Forward's deferred lattice,
// so a test can tell "handed back" from "left alone".
func (r *recordingLimitRepo) CancelReservationGroup(_ context.Context, groupID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancelled = append(r.cancelled, groupID)
	return nil
}

func (r *recordingLimitRepo) cancels() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.cancelled...)
}

func (r *recordingLimitRepo) snapshot() ([]string, []usagelimits.Amount) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.finalized...), append([]usagelimits.Amount(nil), r.amounts...)
}

// TestRecordUsage_ReleasesTheReservationWhenTheRowCannotBeWritten.
//
// This is a quota leak, and the sequence that produces it has three steps that
// each look correct alone. Forward hands ownership of the reservation to the
// recorder the moment it calls one — it has to, because writing the row FINALIZES
// the reservation and finalizing twice would double-count. usagetracking.Record
// finalizes only after the token_usage insert succeeds (its own
// TestServiceRecordSkipsFinalizeWhenTokenWriteFails pins that). So when the
// insert fails after retries, the row is lost, Forward's deferred discharge was
// already suppressed, and nothing releases the hold — every passthrough customer
// stays charged for the rest of the limit window on a token_usage outage.
//
// The recorder's goroutine is the last place that can be caught, so this asserts
// it is caught there.
func TestRecordUsage_ReleasesTheReservationWhenTheRowCannotBeWritten(t *testing.T) {
	tracking := usagetracking.NewService(
		tokenusage.NewService(failingTokenRepo{}), nil, nil, zerolog.Nop())
	limitRepo := &recordingLimitRepo{}
	limits := usagelimits.NewService(limitRepo)

	c, _ := newCtx(`{"model":"m"}`, false)
	group := "grp_passthrough_1"
	RecordUsage(c, tracking, limits, 42, "gpt-5", "openai", http.StatusOK,
		&inference.PassthroughUsage{Found: true, PromptTokens: 11, CompletionTokens: 7},
		UsageIdentity{ReservationGroupID: &group})

	// Record retries on its own schedule (200ms + 1s) before giving up, so the
	// fallback cannot be observed synchronously.
	deadline := time.Now().Add(10 * time.Second)
	for {
		groups, amounts := limitRepo.snapshot()
		if len(groups) == 1 {
			if groups[0] != group {
				t.Fatalf("finalized the wrong group: %q", groups[0])
			}
			// FINALIZED with the ACTUAL total, not the estimate: the upstream was
			// reached and 18 tokens were genuinely consumed. Cancelling would hand back
			// capacity for work that happened.
			if amounts[0].TotalTokens != 18 || amounts[0].Requests != 1 {
				t.Fatalf("finalized with %+v, want 1 request and 18 tokens", amounts[0])
			}
			return
		}
		if len(groups) > 1 {
			t.Fatalf("the reservation must be discharged exactly once, got %d", len(groups))
		}
		if time.Now().After(deadline) {
			t.Fatal("the reservation was never released after the token_usage write was lost")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestRecordUsage_ReleasesTheReservationWithNoUsageTrackingWiredIn.
//
// The second hole in the same handover. Forward suppresses its deferred discharge
// as soon as it calls a recorder, and the recorder used to return silently when no
// usage-tracking service was wired in — so the row was never written, the finalize
// that rides on writing it never happened, and the hold was outstanding for the
// whole limit window. Returning early is not the same as having nothing to do.
func TestRecordUsage_ReleasesTheReservationWithNoUsageTrackingWiredIn(t *testing.T) {
	limitRepo := &recordingLimitRepo{}
	limits := usagelimits.NewService(limitRepo)

	c, _ := newCtx(`{"model":"m"}`, false)
	group := "grp_no_tracking"
	RecordUsage(c, nil, limits, 42, "gpt-5", "openai", http.StatusOK,
		&inference.PassthroughUsage{Found: true, PromptTokens: 4, CompletionTokens: 6},
		UsageIdentity{ReservationGroupID: &group})

	// Synchronous on this path: there is no row to write, so there is no goroutine.
	groups, amounts := limitRepo.snapshot()
	if len(groups) != 1 || groups[0] != group {
		t.Fatalf("expected exactly one finalize of %q, got %v", group, groups)
	}
	if amounts[0].TotalTokens != 10 {
		t.Fatalf("finalized with %d tokens, want the 10 the upstream reported",
			amounts[0].TotalTokens)
	}
}

// TestRecordUsage_AnInconsistentReportFinalizesTheLimitOnTheHeadlineFigures.
//
// The gated path refuses to RATE a report that contradicts itself; the no-gate
// path had no such rule and summed the four raw figures into the quota finalize
// and the row's total. A negative class released more quota than the request
// consumed, and an OpenAI cached count larger than its prompt charged the same
// tokens twice against the limit. The unrated rule applies here too: headline
// pair plus the disjoint cache-write class, each clamped at zero.
func TestRecordUsage_AnInconsistentReportFinalizesTheLimitOnTheHeadlineFigures(t *testing.T) {
	cases := map[string]struct {
		usage inference.PassthroughUsage
		want  int
	}{
		"a negative class is clamped, not subtracted": {
			usage: inference.PassthroughUsage{Found: true, Inconsistent: true, Contradiction: "negative completion_tokens",
				PromptTokens: 1000, CompletionTokens: -400, CacheWriteTokens: 50},
			want: 1050,
		},
		"an overlapping cache-read is not summed on top of the prompt it is part of": {
			usage: inference.PassthroughUsage{Found: true, Inconsistent: true, Contradiction: "cached_tokens exceeds prompt_tokens",
				PromptTokens: 100, CompletionTokens: 5, CacheReadTokens: 400},
			want: 105,
		},
		"a consistent report is unchanged: all four classes": {
			usage: inference.PassthroughUsage{Found: true,
				PromptTokens: 4, CompletionTokens: 91, CacheReadTokens: 120000, CacheWriteTokens: 8000},
			want: 128095,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			limitRepo := &recordingLimitRepo{}
			limits := usagelimits.NewService(limitRepo)
			c, _ := newCtx(`{"model":"m"}`, false)
			group := "grp_inconsistent"
			u := tc.usage
			RecordUsage(c, nil, limits, 42, "gpt-5", "openai", http.StatusOK, &u,
				UsageIdentity{ReservationGroupID: &group})

			groups, amounts := limitRepo.snapshot()
			if len(groups) != 1 || groups[0] != group {
				t.Fatalf("expected exactly one finalize of %q, got %v", group, groups)
			}
			if amounts[0].TotalTokens != int64(tc.want) {
				t.Fatalf("finalized with %d tokens, want %d", amounts[0].TotalTokens, tc.want)
			}
		})
	}

	// And the ROW's total says the same, so the figure an operator sums agrees
	// with the quota that was finalized — while the four classes keep the
	// provider's own figures as evidence of the contradiction.
	repo := &capturingTokenRepo{}
	tracking := usagetracking.NewService(tokenusage.NewService(repo), nil, nil, zerolog.Nop())
	c, _ := newCtx(`{"model":"m"}`, false)
	RecordUsage(c, tracking, nil, 42, "gpt-5", "openai", http.StatusOK,
		&inference.PassthroughUsage{Found: true, Inconsistent: true, Contradiction: "cached_tokens exceeds prompt_tokens",
			PromptTokens: 100, CompletionTokens: 5, CacheReadTokens: 400},
		UsageIdentity{})
	rows := repo.snapshot()
	if len(rows) != 1 {
		t.Fatalf("expected exactly one token_usage row, got %d", len(rows))
	}
	if rows[0].TotalTokens != 105 || rows[0].CacheReadTokens != 400 || rows[0].PromptTokens != 100 {
		t.Fatalf("row = total %d / prompt %d / cache_read %d; want 105 / 100 / 400", rows[0].TotalTokens, rows[0].PromptTokens, rows[0].CacheReadTokens)
	}
}

// Unknown usage retains a request fact but leaves reservation release with Forward.
func TestRecordUsage_NoUsageMeansNoDischarge(t *testing.T) {
	limitRepo := &recordingLimitRepo{}
	limits := usagelimits.NewService(limitRepo)
	c, _ := newCtx(`{"model":"m"}`, false)
	group := "grp_unfound"

	RecordUsage(c, nil, limits, 42, "gpt-5", "openai", http.StatusOK,
		&inference.PassthroughUsage{Found: false}, UsageIdentity{ReservationGroupID: &group})
	RecordUsage(c, nil, limits, 42, "gpt-5", "openai", http.StatusOK,
		nil, UsageIdentity{ReservationGroupID: &group})

	if groups, _ := limitRepo.snapshot(); len(groups) != 0 {
		t.Fatalf("discharged %v for a request the upstream never reported on", groups)
	}
}

// TestRecordUsage_NilLimitServiceIsSafe. The pre-billing configuration wires no
// limit service and mints no group, and the fallback must be a no-op rather than
// a panic on a background goroutine — which would take the process down.
func TestRecordUsage_NilLimitServiceIsSafe(t *testing.T) {
	tracking := usagetracking.NewService(
		tokenusage.NewService(failingTokenRepo{}), nil, nil, zerolog.Nop())
	c, _ := newCtx(`{"model":"m"}`, false)
	RecordUsage(c, tracking, nil, 42, "gpt-5", "openai", http.StatusOK,
		&inference.PassthroughUsage{Found: true, PromptTokens: 1},
		UsageIdentity{})
	// The goroutine outlives the call; give it long enough to reach the fallback
	// and crash the process if it is going to.
	time.Sleep(1500 * time.Millisecond)
}

// TestParseBodyShape reads the two fields in a forwarded body that change what it
// can COST.
//
// The `n` case is the one that mattered: passthrough forwards the caller's bytes
// unchanged, so a body asking for four completions gets four — and a ceiling that
// did not read `n` authorized one completion's worth for a request that could be
// rated for four. The over-cap refusal downstream is only reachable if the number
// is read here first.
func TestParseBodyShape(t *testing.T) {
	i := func(v int64) *int64 { return &v }
	cases := []struct {
		name string
		body string
		want bodyShape
	}{
		{"empty object", `{}`, bodyShape{}},
		{"not json at all", `<xml/>`, bodyShape{}},
		{"a json array is not an object", `[1,2,3]`, bodyShape{}},
		{"an explicit null is absent, not unreadable", `{"max_tokens":null,"n":3}`,
			bodyShape{Choices: 3}},
		{"openai max_tokens", `{"max_tokens":100}`, bodyShape{MaxOutputTokens: i(100)}},
		{"openai max_completion_tokens", `{"max_completion_tokens":200}`,
			bodyShape{MaxOutputTokens: i(200)}},
		{"responses max_output_tokens", `{"max_output_tokens":300}`,
			bodyShape{MaxOutputTokens: i(300)}},
		// The provider honours one spelling and this layer cannot know which, so the
		// bound has to cover the dearest possibility.
		{"the largest spelling wins", `{"max_tokens":100,"max_output_tokens":900}`,
			bodyShape{MaxOutputTokens: i(900)}},
		{"a non-positive limit is no limit", `{"max_tokens":0}`, bodyShape{}},
		{"n is read", `{"n":4}`, bodyShape{Choices: 4}},
		{"n of one is read as one", `{"n":1}`, bodyShape{Choices: 1}},
		{"a non-positive n is ignored", `{"n":0}`, bodyShape{}},
		{"both", `{"max_tokens":50,"n":3}`, bodyShape{MaxOutputTokens: i(50), Choices: 3}},

		// EACH FIELD IS DECODED INDEPENDENTLY. A struct decode made every cost-bearing
		// field hostage to every other one: `"max_tokens": "512"` (a string, which some
		// clients send) failed the whole Unmarshal, and the empty shape it returned was
		// then priced as one completion with no declared limit — while forty were
		// forwarded.
		{"a string limit alongside a valid n keeps the n", `{"max_tokens":"512","n":40}`,
			bodyShape{Choices: 40, Unreadable: "max_tokens"}},
		{"a string limit alongside a readable one keeps the readable one",
			`{"max_tokens":"512","max_output_tokens":900}`,
			bodyShape{MaxOutputTokens: i(900), Unreadable: "max_tokens"}},
		{"an unreadable n is reported", `{"n":{"count":4}}`, bodyShape{Unreadable: "n"}},
		{"an unrelated malformed field does not matter", `{"metadata":{"a":[1,"b"]},"n":2}`,
			bodyShape{Choices: 2}},

		// DUPLICATE KEYS. JSON does not forbid them, and a map or struct decode keeps
		// only the LAST — while an upstream parser that keeps the first would produce
		// the other value. This layer cannot know which the provider does, so the
		// maximum over all occurrences is the only bound that holds for both.
		{"a later smaller n does not lower the bound", `{"n":40,"n":1}`, bodyShape{Choices: 40}},
		{"an earlier smaller n does not lower it either", `{"n":1,"n":40}`, bodyShape{Choices: 40}},
		{"the largest duplicate limit wins", `{"max_tokens":900,"max_tokens":100}`,
			bodyShape{MaxOutputTokens: i(900)}},
		{"an unreadable duplicate is still reported", `{"n":4,"n":"many"}`,
			bodyShape{Choices: 4, Unreadable: "n"}},

		// CASE. encoding/json matches struct fields case-insensitively, so these bound
		// a struct field and would have vanished from an exact-match map — taking the
		// declared limit with them.
		{"an upper-cased limit is still read", `{"MAX_TOKENS":900}`,
			bodyShape{MaxOutputTokens: i(900)}},
		{"a mixed-case n is still read", `{"N":40}`, bodyShape{Choices: 40}},
		{"mixed case across spellings", `{"Max_Tokens":100,"MaxOutputTokens":0,"max_output_tokens":900}`,
			bodyShape{MaxOutputTokens: i(900)}},

		// A body that stops mid-object cannot be claimed to have been fully read.
		{"a truncated object is unboundable", `{"n":2,"max_tokens":`,
			bodyShape{Choices: 2, Unreadable: "<malformed body>"}},

		// NESTED objects and arrays are skipped whole. A key of the same name inside
		// one is not this request's limit, and picking it up would bound the request
		// on an unrelated number.
		{"a nested n is not this request's n", `{"metadata":{"n":40},"n":2}`,
			bodyShape{Choices: 2}},
		{"a nested limit is not this request's limit",
			`{"tools":[{"max_tokens":9999}],"max_tokens":100}`,
			bodyShape{MaxOutputTokens: i(100)}},

		// NUMBER SHAPES. Several serializers emit an integer as 100.0, and refusing
		// that would 422 ordinary traffic; a genuine fraction rounds UP so the value
		// stays a bound for a provider that truncates AND one that rounds.
		{"an integral float is read", `{"max_tokens":100.0}`, bodyShape{MaxOutputTokens: i(100)}},
		// A GENUINE fraction is refused, not rounded. No provider takes a fractional
		// token count, so nobody can say what one means — and rounding up looked
		// conservative while leaving `1e-400` to ceil to 1, authorizing a single token
		// for a body whose limit a provider would ignore entirely.
		{"a fractional limit is unreadable", `{"max_tokens":100.5}`,
			bodyShape{Unreadable: "max_tokens"}},
		{"a vanishing exponent cannot buy a one-token bound", `{"max_tokens":1e-400}`,
			bodyShape{Unreadable: "max_tokens"}},
		{"exponent notation is read", `{"max_tokens":1e3}`, bodyShape{MaxOutputTokens: i(1000)}},
		// Past int64 there is no bound to be had, and substituting MaxInt64 would
		// produce a ceiling nobody could pay.
		{"a value past int64 is unreadable", `{"max_tokens":1e30}`,
			bodyShape{Unreadable: "max_tokens"}},
		{"a boolean limit is unreadable", `{"max_tokens":true}`,
			bodyShape{Unreadable: "max_tokens"}},
		{"an object limit is unreadable", `{"max_tokens":{"value":5}}`,
			bodyShape{Unreadable: "max_tokens"}},
		{"an array n is unreadable", `{"n":[1,2]}`, bodyShape{Unreadable: "n"}},

		// STRUCTURAL COMPLETENESS. Decoder.More() returning false is not proof the
		// object closed — it also returns false at EOF and at either delimiter — so
		// these walked out of the loop looking complete. A body only partly read
		// cannot be claimed to have had every cost field seen.
		{"a missing close brace is unboundable", `{"n":2`,
			bodyShape{Choices: 2, Unreadable: "<malformed body>"}},
		{"the wrong close delimiter is unboundable", `{"n":2]`,
			bodyShape{Choices: 2, Unreadable: "<malformed body>"}},
		{"trailing content after the object is unboundable", `{"n":2} {"n":40}`,
			bodyShape{Choices: 2, Unreadable: "<malformed body>"}},
		{"trailing junk after the object is unboundable", `{"n":2}garbage`,
			bodyShape{Choices: 2, Unreadable: "<malformed body>"}},
		{"trailing whitespace is fine", "{\"n\":2}\n  \t",
			bodyShape{Choices: 2}},

		// UNICODE FOLD. encoding/json matches struct fields by Unicode case folding,
		// not by lowercasing, so `max_tokenſ` (U+017F LONG S) binds a field tagged
		// `max_tokens` in the provider's own decoder while surviving ToLower unchanged.
		// A limit this layer could not see is a limit it did not bound.
		{"a long-s key still names max_tokens", "{\"max_tokenſ\":900}",
			bodyShape{MaxOutputTokens: i(900)}},
		{"a kelvin-sign key is not n", "{\"K\":40}", bodyShape{}},

		// EXACT ARITHMETIC. float64 loses exactly the digits that decide these, and
		// every loss is in the under-bounding direction.
		//
		// A fraction float64 cannot even see: it becomes exactly 100.0, so a
		// float-based reader would have called it an integer and accepted it.
		{"a fraction under float resolution is still a fraction", `{"max_tokens":100.00000000000000001}`,
			bodyShape{Unreadable: "max_tokens"}},
		// An integer past 2^53 that float64 cannot hold: 9007199254740993 becomes
		// ...992, one token short of what the provider will honour.
		{"an integer past 2^53 is exact", `{"max_tokens":9007199254740993}`,
			bodyShape{MaxOutputTokens: i(9007199254740993)}},
		// 2^63 and MaxInt64 are the SAME float64, so the range check passed and the
		// conversion overflowed to a negative int64 - which then read as "no limit
		// declared" and left the request completely unbounded.
		{"2^63 overflows and is unreadable, not absent", `{"max_tokens":9223372036854775808}`,
			bodyShape{Unreadable: "max_tokens"}},
		{"MaxInt64 itself is readable", `{"max_tokens":9223372036854775807}`,
			bodyShape{MaxOutputTokens: i(9223372036854775807)}},
		// An integral float past int64 is out of range, not merely imprecise.
		{"an integral float past MaxInt64 is unreadable", `{"max_tokens":1e19}`,
			bodyShape{Unreadable: "max_tokens"}},
		{"a large integral float in range is exact", `{"max_tokens":1e18}`,
			bodyShape{MaxOutputTokens: i(1000000000000000000)}},
		// AN EXPONENT IS BOUNDED BY ITS SCALE, not by its length, and believing
		// otherwise left a hole: `1e1000000` is NINE characters and inside big.Rat's
		// own limit, so SetString would build some three million bits for a body that
		// fits in a tweet. That is CPU and memory amplification on the request path,
		// before admission, and it lands on the uncharged rows too — a billing
		// inspection nobody pays for becoming an outage.
		{"an exponent past big.Rat's own limit is unreadable", `{"max_tokens":1e999999999}`,
			bodyShape{Unreadable: "max_tokens"}},
		{"a short exponent big.Rat WOULD evaluate is refused first", `{"max_tokens":1e1000000}`,
			bodyShape{Unreadable: "max_tokens"}},
		{"a tiny short exponent is refused too", `{"max_tokens":1e-1000000}`,
			bodyShape{Unreadable: "max_tokens"}},
		// Just past the bound, and just inside it. 1e100 is far past int64, so nothing
		// inside the bound can be a usable limit the guard wrongly refuses.
		{"an exponent at the bound is evaluated, then rejected for range",
			`{"max_tokens":1e100}`, bodyShape{Unreadable: "max_tokens"}},
		{"an exponent past the bound is refused without evaluating",
			`{"max_tokens":1e101}`, bodyShape{Unreadable: "max_tokens"}},
		{"a zero exponent however spelled is fine", `{"max_tokens":512e0}`,
			bodyShape{MaxOutputTokens: i(512)}},
		{"a signed zero exponent is fine", `{"max_tokens":512e+00}`,
			bodyShape{MaxOutputTokens: i(512)}},
		// The LENGTH cap, exercised with a literal that is actually over it (44 digits)
		// rather than by an exponent that trips a different guard.
		{"a literal past the length cap is unreadable",
			`{"max_tokens":11111111111111111111111111111111111111111111}`,
			bodyShape{Unreadable: "max_tokens"}},
		// Negative values are ignored as limits, and must not become huge ones.
		// A negative FRACTION is unreadable like any other; a negative integer is
		// simply not a limit.
		{"a negative fraction is unreadable", `{"max_tokens":-5.5}`,
			bodyShape{Unreadable: "max_tokens"}},
		{"a negative integer is no limit", `{"max_tokens":-5}`, bodyShape{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseBodyShape([]byte(tc.body))
			if got.Choices != tc.want.Choices {
				t.Fatalf("choices: got %d want %d", got.Choices, tc.want.Choices)
			}
			if got.Unreadable != tc.want.Unreadable {
				t.Fatalf("unreadable: got %q want %q", got.Unreadable, tc.want.Unreadable)
			}
			switch {
			case tc.want.MaxOutputTokens == nil && got.MaxOutputTokens != nil:
				t.Fatalf("max output: got %d want nil", *got.MaxOutputTokens)
			case tc.want.MaxOutputTokens != nil && got.MaxOutputTokens == nil:
				t.Fatalf("max output: got nil want %d", *tc.want.MaxOutputTokens)
			case tc.want.MaxOutputTokens != nil && *got.MaxOutputTokens != *tc.want.MaxOutputTokens:
				t.Fatalf("max output: got %d want %d", *got.MaxOutputTokens, *tc.want.MaxOutputTokens)
			}
		})
	}
}

// TestLargerLimit is the merge rule between what a caller already resolved and
// what the raw body says.
//
// Preferring the caller's value was an under-bound. Each of the three dialect
// handlers reads its OWN spelling — chat reads max_tokens, responses reads
// max_output_tokens — and passes that in, while the forward sends every spelling
// the body carries. A caller-supplied 100 next to a body's 900 was bounded at 100
// and a provider honouring the larger field could produce 900.
func TestLargerLimit(t *testing.T) {
	i := func(v int64) *int64 { return &v }
	deref := func(p *int64) string {
		if p == nil {
			return "nil"
		}
		return strconv.FormatInt(*p, 10)
	}
	cases := []struct {
		name string
		a, b *int64
		want *int64
	}{
		{"neither", nil, nil, nil},
		{"only the caller's", i(100), nil, i(100)},
		{"only the body's", nil, i(900), i(900)},
		{"the body is larger", i(100), i(900), i(900)},
		{"the caller is larger", i(900), i(100), i(900)},
		{"equal", i(500), i(500), i(500)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := largerLimit(tc.a, tc.b)
			if deref(got) != deref(tc.want) {
				t.Fatalf("got %s want %s", deref(got), deref(tc.want))
			}
		})
	}
}

// TestForward_MergesTheBodyShapeIntoTheAdmission asserts what Forward actually
// hands the gate, not what the parser can do on its own.
//
// It reaches into admit() with a real Admission so the merge, the choice count and
// the unreadable-field report are observed as the gate would see them — the
// earlier version of this test used a nil gate and watched the outbound bytes,
// which proves the body was forwarded unchanged and nothing about the ceiling.
func TestForward_MergesTheBodyShapeIntoTheAdmission(t *testing.T) {
	cases := []struct {
		name           string
		body           string
		callerLimit    *int64
		wantLimit      *int64
		wantChoices    int64
		wantUnreadable string
	}{
		{
			name: "the caller's smaller spelling does not win",
			// chat read max_tokens and passed 100; the body also declares 900 under the
			// Responses spelling, and every byte of it is forwarded.
			body:        `{"max_tokens":100,"max_output_tokens":900,"n":2}`,
			callerLimit: func() *int64 { v := int64(100); return &v }(),
			wantLimit:   func() *int64 { v := int64(900); return &v }(),
			wantChoices: 2,
		},
		{
			name:        "the caller's larger value survives a smaller body",
			body:        `{"max_tokens":50}`,
			callerLimit: func() *int64 { v := int64(4000); return &v }(),
			wantLimit:   func() *int64 { v := int64(4000); return &v }(),
		},
		{
			name:        "nothing declared anywhere stays nil",
			body:        `{"model":"m"}`,
			callerLimit: nil,
			wantLimit:   nil,
		},
		{
			name:           "an unreadable cost field is reported, and the readable ones survive",
			body:           `{"max_tokens":"512","n":7}`,
			callerLimit:    nil,
			wantLimit:      nil,
			wantChoices:    7,
			wantUnreadable: "max_tokens",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// THE ADMISSION FORWARD ACTUALLY BUILDS, captured at the seam. Calling
			// parseBodyShape and largerLimit here instead would pass just as happily if
			// Forward stopped assigning their result, which is the whole thing under
			// test.
			var got Admission
			restore := captureAdmission(t, &got)
			defer restore()

			c, _ := newCtx(tc.body, true)
			fwd := &fakeForwarder{status: http.StatusOK}
			handled, err := Forward(context.Background(), c, fwd, passthroughProvider(true),
				"/v1/messages", nil, Admission{DeclaredMaxOutputTokens: tc.callerLimit})
			if err != nil || !handled {
				t.Fatalf("handled=%v err=%v", handled, err)
			}

			switch {
			case tc.wantLimit == nil && got.DeclaredMaxOutputTokens != nil:
				t.Fatalf("limit: got %d want nil", *got.DeclaredMaxOutputTokens)
			case tc.wantLimit != nil && got.DeclaredMaxOutputTokens == nil:
				t.Fatalf("limit: got nil want %d", *tc.wantLimit)
			case tc.wantLimit != nil && *got.DeclaredMaxOutputTokens != *tc.wantLimit:
				t.Fatalf("limit: got %d want %d", *got.DeclaredMaxOutputTokens, *tc.wantLimit)
			}
			if got.Choices != tc.wantChoices {
				t.Fatalf("choices: got %d want %d", got.Choices, tc.wantChoices)
			}
			if got.UnreadableCostField != tc.wantUnreadable {
				t.Fatalf("unreadable: got %q want %q", got.UnreadableCostField, tc.wantUnreadable)
			}
			// And the body still goes out unchanged: reading it is permitted, rewriting
			// it is the one thing passthrough promises not to do.
			if fwd.gotBody != tc.body {
				t.Fatalf("the body must go out unchanged.\n got: %s\nwant: %s", fwd.gotBody, tc.body)
			}
		})
	}
}

// captureAdmission swaps the admission seam for one that records what Forward
// built and then delegates, so the forward still happens.
func captureAdmission(t *testing.T, into *Admission) func() {
	t.Helper()
	original := admitForward
	admitForward = func(ctx context.Context, c *gin.Context, path string, adm Admission, body []byte) (creditgate.Ticket, error) {
		*into = adm
		return original(ctx, c, path, adm, body)
	}
	return func() { admitForward = original }
}

// TestForward_CarriesTheUnreadableFieldIntoTheGateRequest closes the last link in
// the chain end to end: a body with an unreadable cost field goes through Forward,
// and the creditgate.Request that reaches the gate carries the reason that makes
// the request unboundable.
//
// It captures the gate REQUEST rather than a refusal because building a live gate
// here would need a coordinator and a billing peer; the refusal that reason
// produces is covered in the creditgate truth-table suite
// (TestPassthroughUnboundableReasonRefusesACreditAuthorizedAdmission).
func TestForward_CarriesTheUnreadableFieldIntoTheGateRequest(t *testing.T) {
	var got creditgate.Request
	restore := captureGateRequest(t, &got)
	defer restore()

	c, _ := newCtx(`{"max_tokens":"512","n":40}`, true)
	fwd := &fakeForwarder{status: http.StatusOK}
	handled, err := Forward(context.Background(), c, fwd, passthroughProvider(true),
		"/v1/messages", nil, Admission{ModelKey: "gpt-5"})
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}

	if got.Units.Choices != 40 {
		t.Fatalf("the raw n must be priced in full, got %d", got.Units.Choices)
	}
	if !got.RefuseChoicesAboveCap {
		t.Fatal("passthrough cannot reduce n, so it must refuse above the cap rather than clamp")
	}
	if !strings.Contains(got.UnboundableReason, "max_tokens") {
		t.Fatalf("the unreadable field must reach the gate as a reason, got %q", got.UnboundableReason)
	}

	// And a clean body carries no reason at all — a non-empty one would 422 healthy
	// traffic.
	var clean creditgate.Request
	restoreClean := captureGateRequest(t, &clean)
	defer restoreClean()
	c2, _ := newCtx(`{"max_tokens":512,"n":2}`, true)
	if _, err := Forward(context.Background(), c2, &fakeForwarder{status: http.StatusOK},
		passthroughProvider(true), "/v1/messages", nil, Admission{ModelKey: "gpt-5"}); err != nil {
		t.Fatalf("err: %v", err)
	}
	if clean.UnboundableReason != "" {
		t.Fatalf("a body with nothing wrong must carry no reason, got %q", clean.UnboundableReason)
	}
	if clean.Units.MaxOutputTokens == nil || *clean.Units.MaxOutputTokens != 512 {
		t.Fatalf("the declared limit must reach the ceiling units, got %v", clean.Units.MaxOutputTokens)
	}
}

// captureGateRequest swaps the admission seam for one that records the
// creditgate.Request Forward's admit() would have made.
func captureGateRequest(t *testing.T, into *creditgate.Request) func() {
	t.Helper()
	original := admitForward
	admitForward = func(_ context.Context, _ *gin.Context, _ string, adm Admission, body []byte) (creditgate.Ticket, error) {
		*into = forwardGateRequest(adm, body)
		return creditgate.Ticket{}, nil
	}
	return func() { admitForward = original }
}

// TestUnreadableFieldReason keeps the empty name meaning "nothing wrong": a
// non-empty reason makes the request unboundable, so producing one for a body with
// no problem would 422 healthy traffic.
func TestUnreadableFieldReason(t *testing.T) {
	if got := unreadableFieldReason(""); got != "" {
		t.Fatalf("an absent field must produce no reason, got %q", got)
	}
	if got := unreadableFieldReason("max_tokens"); !strings.Contains(got, "max_tokens") {
		t.Fatalf("the reason must name the field, got %q", got)
	}
}

// TestSafeToEvaluate is the guard that stands between a nine-character body and
// three million bits of arithmetic.
//
// `1e1000000` is inside big.Rat's own limit, so SetString would build 10^1000000
// before IsInt64 could reject it — CPU and memory amplification on the request
// path, before admission, hitting DISABLED, SHADOW and unenrolled requests too.
// Length cannot catch it: nine characters. The EXPONENT is what has to be bounded,
// and 10^100 is already so far past int64 that nothing inside the bound could have
// been a usable limit this refuses.
func TestSafeToEvaluate(t *testing.T) {
	cases := []struct {
		lit  string
		want bool
	}{
		{"512", true},
		{"512.0", true},
		{"-512", true},
		{"1e3", true},
		{"1e-3", true},
		{"512e0", true},
		{"512e+00", true},
		{"512E-0", true},
		{"1e100", true},  // at the bound: evaluated, then rejected for range
		{"1e101", false}, // past it: refused without evaluating
		{"1e-101", false},
		{"1e1000000", false},   // nine characters, three million bits
		{"1e-1000000", false},  //
		{"1e999999999", false}, //
		// The length cap still applies to the mantissa.
		{"11111111111111111111111111111111111111111111", false},
		{"1111111111111111111", true},
	}
	for _, tc := range cases {
		if got := safeToEvaluate(tc.lit); got != tc.want {
			t.Errorf("safeToEvaluate(%q) = %v, want %v", tc.lit, got, tc.want)
		}
	}
}

// TestAnAbsurdExponentCostsNothing is the allocation half of the same property.
//
// The guard is only worth having if it runs BEFORE the arithmetic, so this
// measures: a thousand passes over `1e1000000` must stay far below what a single
// 10^1000000 costs (roughly 400KB for the value alone, before the division).
func TestAnAbsurdExponentCostsNothing(t *testing.T) {
	body := []byte(`{"max_tokens":1e1000000,"n":1e-1000000}`)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < 1000; i++ {
		shape := parseBodyShape(body)
		if shape.Unreadable == "" {
			t.Fatal("an unevaluable exponent must be reported unreadable")
		}
	}
	runtime.ReadMemStats(&after)

	const budget = 4 << 20 // 4MB over a thousand passes; one 10^1000000 is ~400KB
	if used := after.TotalAlloc - before.TotalAlloc; used > budget {
		t.Fatalf("1000 passes allocated %d bytes, over the %d budget — the exponent "+
			"guard is not running before big.Rat", used, budget)
	}
}

// TestForward_ReservationExitFollowsTheTicket, pinned on the lattice itself rather than on the predicate alone.
//
// The defect: on every "upstream reached, no usage recorded" exit — an upstream
// timeout, a broken upstream, a write failure with the client still connected —
// this defer finalized the usage-limit reservation at the ADMISSION ESTIMATE. For
// an admitted attempt those are exactly the paths AT-8 leaves to the fenced
// finalizer, and FinalizeReservationGroup touches only rows still `reserved`, so
// the finalizer's real figure was ignored forever. The reservation of an admitted
// attempt belongs to whichever settlement commits it; the producer finalizes the
// estimate only for a BYPASSED ticket, which no settlement will ever visit; and
// an upstream that was never reached is still a cancel in both modes.
//
// A 502 from the fake with no usage report is the reach-without-usage exit; a
// forwarder error is the never-reached one. The recorder is nil, so nothing else
// can discharge the reservation and whatever the repo records is the defer's.
func TestForward_ReservationExitFollowsTheTicket(t *testing.T) {
	group := "grp_lattice"
	admitted := creditgate.Ticket{Decision: billingadmission.Decision{
		Attempt: &billingattempt.Attempt{},
		Limit:   billingadmission.LimitReservation{GroupID: &group},
	}}
	bypassed := creditgate.Ticket{Decision: billingadmission.Decision{
		Bypassed: true,
		Limit:    billingadmission.LimitReservation{GroupID: &group},
	}}
	cases := []struct {
		name          string
		ticket        creditgate.Ticket
		fwd           *fakeForwarder
		wantFinalized int
		wantCancelled int
	}{
		{"admitted, upstream reached, no usage: left to the settlement",
			admitted, &fakeForwarder{status: http.StatusBadGateway}, 0, 0},
		{"bypassed, upstream reached, no usage: finalized at the estimate",
			bypassed, &fakeForwarder{status: http.StatusBadGateway}, 1, 0},
		{"admitted, upstream never reached: cancelled",
			admitted, &fakeForwarder{returnErr: errors.New("dial tcp: connection refused")}, 0, 1},
		{"bypassed, upstream never reached: cancelled",
			bypassed, &fakeForwarder{returnErr: errors.New("dial tcp: connection refused")}, 0, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original := admitForward
			admitForward = func(context.Context, *gin.Context, string, Admission, []byte) (creditgate.Ticket, error) {
				return tc.ticket, nil
			}
			defer func() { admitForward = original }()

			limitRepo := &recordingLimitRepo{}
			c, _ := newCtx(`{"model":"m"}`, true)
			_, _ = Forward(context.Background(), c, tc.fwd, passthroughProvider(true), "/v1/messages",
				nil, Admission{Limits: usagelimits.NewService(limitRepo), EstimatedInputTokens: 17})

			finalized, amounts := limitRepo.snapshot()
			if len(finalized) != tc.wantFinalized {
				t.Fatalf("finalized %d time(s) (%v), want %d", len(finalized), amounts, tc.wantFinalized)
			}
			if tc.wantFinalized == 1 && (finalized[0] != group || amounts[0].TotalTokens != 17 || amounts[0].Requests != 1) {
				t.Fatalf("finalized %q with %+v, want %q at 1 request and the 17-token estimate",
					finalized[0], amounts[0], group)
			}
			if got := limitRepo.cancels(); len(got) != tc.wantCancelled {
				t.Fatalf("cancelled %d time(s) (%v), want %d", len(got), got, tc.wantCancelled)
			}
		})
	}
}

func TestRecordUsageMissingCountsPreservesOutcome(t *testing.T) {
	for _, status := range []int{200, 502} {
		for _, finish := range []string{"", "stop", "content_filter"} {
			t.Run(strconv.Itoa(status)+"/"+finish, func(t *testing.T) {
				repo := &capturingTokenRepo{}
				tracking := usagetracking.NewService(tokenusage.NewService(repo), nil, nil, zerolog.Nop())
				c, _ := newCtx(`{"model":"m"}`, false)
				owned := RecordUsage(c, tracking, nil, 42, "gpt-5", "openai", status,
					&inference.PassthroughUsage{Found: false, FinishReason: finish}, UsageIdentity{})
				if owned {
					t.Fatal("unknown usage must leave reservation release to producer")
				}
				rows := repo.snapshot()
				if len(rows) != 1 {
					t.Fatalf("request disappeared: %d rows", len(rows))
				}
				row := rows[0]
				if row.UsageReported == nil || *row.UsageReported {
					t.Fatal("missing usage must be explicitly unknown")
				}
				expected := finish
				if expected == "" {
					expected = "usage_not_reported"
				}
				if row.FinishReason == nil || *row.FinishReason != expected {
					t.Fatalf("finish reason lost: %v", row.FinishReason)
				}
				if row.TotalTokens != 0 || !row.EstimatedCostUSD.IsZero() {
					t.Fatal("unknown usage invented consumption")
				}
				if row.Status == nil || int(*row.Status) != status {
					t.Fatal("status lost")
				}
			})
		}
	}
}

// TestTheCapacityLimiterAssertionStillMatches guards a trap the compiler cannot.
//
// Forward reaches capacity reservation through an ANONYMOUS INTERFACE
// ASSERTION on fwd. If InferenceProvider's ReservePassthrough signature and
// that assertion drift apart, nothing fails to build: the assertion simply
// returns false, the branch is skipped, and every passthrough forward silently
// stops taking a capacity lease — no limits, no cooldown checks, no error.
//
// This test fails the moment the two disagree.
func TestTheCapacityLimiterAssertionStillMatches(t *testing.T) {
	var provider any = &inference.InferenceProvider{}
	if _, ok := provider.(interface {
		ReservePassthrough(context.Context, *domainmodel.Provider, *credentialsource.Credential, int64, string) (*credentialsource.Credential, *trafficlimit.Lease, error)
	}); !ok {
		t.Fatal("InferenceProvider no longer satisfies the capacity-limiter assertion in Forward; " +
			"passthrough would stop reserving capacity with nothing failing to compile")
	}
}

func TestUpstreamModelOfPrefersWhatTheProviderSaw(t *testing.T) {
	// A cooldown scoped by the CALLER's name after a rewrite would park a model
	// the provider never refused, and leave the refused one running.
	if got := upstreamModelOf(Admission{ModelKey: "gpt-5", UpstreamModel: "openai/gpt-5-2026"}); got != "openai/gpt-5-2026" {
		t.Fatalf("upstreamModelOf = %q, want the rewritten name", got)
	}
	// No rewrite: the caller's string is what went out.
	if got := upstreamModelOf(Admission{ModelKey: "gpt-5"}); got != "gpt-5" {
		t.Fatalf("upstreamModelOf = %q, want the caller's name", got)
	}
	if got := upstreamModelOf(Admission{}); got != "" {
		t.Fatalf("upstreamModelOf = %q, want empty", got)
	}
}

// reservingForwarder satisfies the capacity-limiter assertion in Forward and
// records the token reservation it was handed.
type reservingForwarder struct {
	fakeForwarder
	tokens int64
}

func (r *reservingForwarder) ReservePassthrough(_ context.Context, _ *domainmodel.Provider, cred *credentialsource.Credential, tokens int64, _ string) (*credentialsource.Credential, *trafficlimit.Lease, error) {
	r.tokens = tokens
	return cred, nil, nil
}

// TestForward_SystemOneCapacityReservationIsBounded pins the second
// reservation site. The traffic guard learned to bound a System One body from
// its questions; the passthrough capacity reservation computed its own figure
// with the generic estimator, which returned -1 for the same body — so under a
// provider TPM policy every /v1/systemone was refused 422 one layer below the
// fix. Both layers now share one dispatch on the dialect path.
func TestForward_SystemOneCapacityReservationIsBounded(t *testing.T) {
	original := admitForward
	admitForward = func(context.Context, *gin.Context, string, Admission, []byte) (creditgate.Ticket, error) {
		return creditgate.Ticket{}, nil
	}
	defer func() { admitForward = original }()

	body := `{"model":"jev/jev-latest","state":"Help! My payouts have been failing for 3 days.","questions":{"is_urgent":{"type":"noul","instructions":"Does this convey urgency?"}}}`
	fwd := &reservingForwarder{fakeForwarder: fakeForwarder{status: http.StatusOK}, tokens: -99}
	c, _ := newCtx(body, true)
	handled, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/systemone", nil, Admission{})
	if !handled || err != nil {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if fwd.tokens <= int64(len(body)) {
		t.Fatalf("capacity reservation = %d; a System One body must be bounded above its %d bytes, not handed to Acquire as unbounded", fwd.tokens, len(body))
	}

	// The generic dialects keep the generic estimator: no max_tokens, unbounded.
	fwd = &reservingForwarder{fakeForwarder: fakeForwarder{status: http.StatusOK}, tokens: -99}
	c, _ = newCtx(`{"model":"m","messages":[]}`, true)
	_, _ = Forward(context.Background(), c, fwd, passthroughProvider(true), "/messages", nil, Admission{})
	if fwd.tokens != -1 {
		t.Fatalf("a chat body without max_tokens reserved %d, want -1", fwd.tokens)
	}
}

// A forward that failed after core had started the stream for a slow upstream
// has already answered the client (a 200 and an error event), so Forward
// records the failure like any other and returns no error for the caller to
// render: an envelope written now would land inside the stream.
func TestForward_CommittedStreamFailureIsRecordedNotRendered(t *testing.T) {
	c, rec := newCtx(`{"model":"m","stream":true}`, true)
	fwd := &fakeForwarder{returnErr: &inference.CommittedStreamError{Cause: errors.New("upstream went quiet")}}

	var recordedStatus int
	handled, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/messages",
		func(status int, _ *inference.PassthroughUsage, ids UsageIdentity) bool {
			recordedStatus = status
			if !ids.Stream {
				t.Error("the row should say the request streamed")
			}
			return false
		}, Admission{})

	if !handled || err != nil {
		t.Fatalf("handled=%v err=%v, want handled with nothing left to render", handled, err)
	}
	if recordedStatus != http.StatusBadGateway {
		t.Fatalf("recorded status %d, want the 502 every failed forward records", recordedStatus)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("Forward itself must write nothing; the forwarder already did: %q", rec.Body.String())
	}
}

// The request's stream flag reaches the forwarder, which is what lets it start
// the stream early for a slow upstream.
func TestForward_PassesTheStreamFlag(t *testing.T) {
	for body, want := range map[string]bool{`{"model":"m","stream":true}`: true, `{"model":"m"}`: false} {
		c, _ := newCtx(body, true)
		fwd := &streamFlagForwarder{}
		if _, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/messages", nil, Admission{}); err != nil {
			t.Fatalf("forward: %v", err)
		}
		if fwd.stream != want {
			t.Fatalf("%s: Stream=%v, want %v", body, fwd.stream, want)
		}
	}
}

type streamFlagForwarder struct{ stream bool }

func (f *streamFlagForwarder) ForwardPassthrough(_ context.Context, w http.ResponseWriter, req inference.PassthroughRequest) (int, *inference.PassthroughUsage, error) {
	f.stream = req.Stream
	w.WriteHeader(http.StatusOK)
	return http.StatusOK, &inference.PassthroughUsage{}, nil
}

// The usage row keeps the request id the client saw. A stream core started
// early went out with the gateway's id, not the upstream's, so that is the one
// Claude Code logs and Insights joins on.
func TestUpstreamRequestID_FollowsWhatTheClientSaw(t *testing.T) {
	c, _ := newCtx(`{}`, false)
	c.Set("X-Request-Id", "gw-req-1")
	upstream := http.Header{"Request-Id": {"req_upstream_1"}}

	if got := upstreamRequestIDOf(c, &inference.PassthroughUsage{ResponseHeader: upstream}); got == nil || *got != "req_upstream_1" {
		t.Fatalf("relayed stream: got %v, want the upstream's id it mirrored", got)
	}
	if got := upstreamRequestIDOf(c, &inference.PassthroughUsage{ResponseHeader: upstream, EarlyCommitted: true}); got == nil || *got != "gw-req-1" {
		t.Fatalf("early-committed stream: got %v, want the gateway id it was sent", got)
	}
}
