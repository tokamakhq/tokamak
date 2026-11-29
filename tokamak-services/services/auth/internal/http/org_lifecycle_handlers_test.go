package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	authpostgres "tokamak/auth/internal/repository/postgres"
)

// fakeLifecycleStore records the calls the receiver makes and lets a test
// script the mirror's state (absent, tombstoned, already archived).
type fakeLifecycleStore struct {
	mirrorFound bool
	tombstoned  bool
	archived    bool
	liveKeys    int64
	// mirrorPublicID is the subject the mirror row carries. Empty means "the
	// mirror has no public_id yet", which the real store treats as
	// not-a-mismatch rather than a refusal.
	mirrorPublicID string

	archiveCalls []bool // the `archived` argument of each call, in order
	tombstones   int
	facts        []authpostgres.OrgLifecycleFact
	outcomes     []authpostgres.OrgLifecycleOutcome

	failTerminalize error
	failRecord      error
}

func (f *fakeLifecycleStore) SetOrganizationMirrorArchived(_ *gin.Context, _ int64, billingSubjectID string, archived bool, _ time.Time) (authpostgres.OrgLifecycleOutcome, error) {
	f.archiveCalls = append(f.archiveCalls, archived)
	out := authpostgres.OrgLifecycleOutcome{MirrorFound: f.mirrorFound}
	if !f.mirrorFound {
		return out, nil
	}
	if f.mirrorPublicID != "" && billingSubjectID != "" && f.mirrorPublicID != billingSubjectID {
		out.Refusal = authpostgres.RefusalSubjectMismatch
		return out, nil
	}
	if f.tombstoned {
		out.Refusal = authpostgres.RefusalSubjectTerminal
		return out, nil
	}
	if archived == f.archived {
		return out, nil // duplicate: nothing changed
	}
	f.archived = archived
	out.Applied = true
	return out, nil
}

// TerminalizeOrganizationMirror models the real store's single transaction:
// the revocation and the tombstone succeed or fail together, so the fake has no
// way to express "revoked but not tombstoned".
func (f *fakeLifecycleStore) TerminalizeOrganizationMirror(_ *gin.Context, _ int64, billingSubjectID string, _ time.Time) (authpostgres.OrgLifecycleOutcome, error) {
	f.tombstones++
	if f.failTerminalize != nil {
		return authpostgres.OrgLifecycleOutcome{}, f.failTerminalize
	}
	out := authpostgres.OrgLifecycleOutcome{MirrorFound: f.mirrorFound}
	if !f.mirrorFound {
		return out, nil
	}
	if f.mirrorPublicID != "" && billingSubjectID != "" && f.mirrorPublicID != billingSubjectID {
		out.Refusal = authpostgres.RefusalSubjectMismatch
		return out, nil
	}
	out.KeysRevoked = f.liveKeys
	f.liveKeys = 0
	if !f.tombstoned {
		f.tombstoned = true
		f.archived = true
	}
	out.Applied = out.KeysRevoked > 0 || out.MirrorFound
	return out, nil
}

func (f *fakeLifecycleStore) RecordOrgLifecycleFact(_ *gin.Context, fact authpostgres.OrgLifecycleFact, outcome authpostgres.OrgLifecycleOutcome) error {
	if f.failRecord != nil {
		return f.failRecord
	}
	f.facts = append(f.facts, fact)
	f.outcomes = append(f.outcomes, outcome)
	return nil
}

func lifecycleRequest(t *testing.T, kind string, body any) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost,
		"/api/auth/internal/organizations/lifecycle/"+kind, strings.NewReader(string(raw)))
	c.Request.Header.Set("Content-Type", "application/json")
	return c, rec
}

func decodeLifecycleResponse(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return out
}

func singleSubjectBody() map[string]any {
	return map[string]any{
		"org_id":             int64(7),
		"billing_subject_id": "org_00000000000000a7",
		"subject_version":    int64(101),
		"occurred_at":        "2026-08-23T09:30:00Z",
		"actor":              "usr_9",
	}
}

// TestOrgLifecycleSwitchIsTotal proves applyOrgLifecycleFact handles every
// kind orgLifecycleKinds() declares. A kind added to core's authsync without a
// branch here would otherwise be answered 400 and the fact dropped.
func TestOrgLifecycleSwitchIsTotal(t *testing.T) {
	for _, kind := range orgLifecycleKinds() {
		t.Run(kind, func(t *testing.T) {
			store := &fakeLifecycleStore{mirrorFound: true}
			body := singleSubjectBody()
			if kind == kindOrgMerged {
				body = map[string]any{
					"from_org_id":             int64(7),
					"from_billing_subject_id": "org_00000000000000a7",
					"into_org_id":             int64(8),
					"into_billing_subject_id": "org_00000000000000a8",
					"subject_version":         int64(102),
				}
			}
			c, rec := lifecycleRequest(t, kind, body)
			serveOrgLifecycleFact(c, store, kind)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body = %s, want 200", rec.Code, rec.Body.String())
			}
			if len(store.facts) != 1 {
				t.Fatalf("recorded %d facts, want 1 — every fact must be durable", len(store.facts))
			}
			if store.facts[0].Kind != kind {
				t.Errorf("recorded kind = %q, want %q", store.facts[0].Kind, kind)
			}
		})
	}
}

func TestOrgLifecycleUnknownKindIsRefusedPermanently(t *testing.T) {
	store := &fakeLifecycleStore{mirrorFound: true}
	c, rec := lifecycleRequest(t, "org.teleported", singleSubjectBody())
	serveOrgLifecycleFact(c, store, "org.teleported")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (permanent: retrying reproduces it)", rec.Code)
	}
	if store.tombstones != 0 || len(store.archiveCalls) != 0 {
		t.Error("an unknown kind must not reach any materializing write")
	}
}

func TestOrgArchivedSetsArchivedAt(t *testing.T) {
	store := &fakeLifecycleStore{mirrorFound: true}
	c, rec := lifecycleRequest(t, kindOrgArchived, singleSubjectBody())
	serveOrgLifecycleFact(c, store, kindOrgArchived)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if len(store.archiveCalls) != 1 || !store.archiveCalls[0] {
		t.Fatalf("archive calls = %v, want [true]", store.archiveCalls)
	}
	got := decodeLifecycleResponse(t, rec)
	if got["applied"] != true {
		t.Errorf("applied = %v, want true", got["applied"])
	}
	if got["subject_version"] != float64(101) {
		t.Errorf("subject_version = %v, want 101 echoed back", got["subject_version"])
	}
	if store.facts[0].OccurredAt.UTC() != time.Date(2026, 8, 23, 9, 30, 0, 0, time.UTC) {
		t.Errorf("occurred_at = %s, want the payload's value", store.facts[0].OccurredAt)
	}
}

func TestOrgUnarchivedClearsArchivedAt(t *testing.T) {
	store := &fakeLifecycleStore{mirrorFound: true, archived: true}
	c, rec := lifecycleRequest(t, kindOrgUnarchived, singleSubjectBody())
	serveOrgLifecycleFact(c, store, kindOrgUnarchived)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if len(store.archiveCalls) != 1 || store.archiveCalls[0] {
		t.Fatalf("archive calls = %v, want [false]", store.archiveCalls)
	}
	if store.archived {
		t.Error("mirror should no longer be archived")
	}
}

// TestOrgLifecycleReplayIsANoOp: at-least-once delivery makes redelivery a
// certainty. The second archive changes nothing, is reported as not-applied,
// and is still recorded.
func TestOrgLifecycleReplayIsANoOp(t *testing.T) {
	store := &fakeLifecycleStore{mirrorFound: true}
	for i := range 2 {
		c, rec := lifecycleRequest(t, kindOrgArchived, singleSubjectBody())
		serveOrgLifecycleFact(c, store, kindOrgArchived)
		if rec.Code != http.StatusOK {
			t.Fatalf("delivery %d: status = %d", i, rec.Code)
		}
	}
	if !store.outcomes[0].Applied {
		t.Error("first delivery should apply")
	}
	if store.outcomes[1].Applied {
		t.Error("second delivery must be a no-op, not a re-stamp")
	}
	if len(store.facts) != 2 {
		t.Errorf("recorded %d facts, want 2 — a duplicate is still an arrival", len(store.facts))
	}
}

// TestReversibleTransitionOnATombstonedOrgIsRefused pins BS-11c: DELETED is
// terminal. A reordered or redelivered org.unarchived must not resurrect a
// tombstoned org, and the refusal must be RECORDED, not silently ignored.
func TestReversibleTransitionOnATombstonedOrgIsRefused(t *testing.T) {
	store := &fakeLifecycleStore{mirrorFound: true, tombstoned: true, archived: true}
	c, rec := lifecycleRequest(t, kindOrgUnarchived, singleSubjectBody())
	serveOrgLifecycleFact(c, store, kindOrgUnarchived)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 with a named refusal", rec.Code)
	}
	got := decodeLifecycleResponse(t, rec)
	if got["refusal"] != authpostgres.RefusalSubjectTerminal {
		t.Errorf("refusal = %v, want %q", got["refusal"], authpostgres.RefusalSubjectTerminal)
	}
	if got["applied"] != false {
		t.Errorf("applied = %v, want false", got["applied"])
	}
	if len(store.facts) != 1 || store.outcomes[0].Refusal == "" {
		t.Error("the refusal must be recorded durably")
	}
	if !store.tombstoned {
		t.Error("the tombstone must survive a reversible transition")
	}
}

// TestOrgDeletedTombstonesAndRevokesInOneCall: the tombstone and the key
// revocation are ONE transaction in the store, so the receiver makes one call
// and cannot observe a half-applied terminalization.
//
// The two-statement version (revoke, then tombstone) left a window in which a
// key bound between them stayed LIVE on an org the caller had just been told
// was terminal — the PB-3 downgrade hazard, and unfixable by reordering.
func TestOrgDeletedTombstonesAndRevokesInOneCall(t *testing.T) {
	store := &fakeLifecycleStore{mirrorFound: true, liveKeys: 3}
	c, rec := lifecycleRequest(t, kindOrgDeleted, singleSubjectBody())
	serveOrgLifecycleFact(c, store, kindOrgDeleted)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if store.tombstones != 1 {
		t.Fatalf("terminalize calls = %d, want exactly 1", store.tombstones)
	}
	got := decodeLifecycleResponse(t, rec)
	if got["keys_revoked"] != float64(3) {
		t.Errorf("keys_revoked = %v, want 3", got["keys_revoked"])
	}
	if !store.tombstoned {
		t.Error("the mirror row must be tombstoned in place")
	}
	if store.liveKeys != 0 {
		t.Errorf("live keys = %d, want 0", store.liveKeys)
	}
}

// TestOrgDeletedRetriesWhenTerminalizationFails: a failed transaction leaves
// nothing applied and must answer 5xx so core retries.
func TestOrgDeletedRetriesWhenTerminalizationFails(t *testing.T) {
	store := &fakeLifecycleStore{mirrorFound: true, liveKeys: 2, failTerminalize: errMissingOrgID}
	c, rec := lifecycleRequest(t, kindOrgDeleted, singleSubjectBody())
	serveOrgLifecycleFact(c, store, kindOrgDeleted)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 so core retries", rec.Code)
	}
	if store.tombstoned {
		t.Error("a failed transaction must leave the mirror untouched")
	}
	if store.liveKeys != 2 {
		t.Errorf("live keys = %d, want 2 (nothing revoked)", store.liveKeys)
	}
	if len(store.facts) != 0 {
		t.Error("an unapplied fact must not be recorded as applied")
	}
}

// TestAppliedFactThatCannotBeRecordedIsRetried. The audit row is the only
// durable record on the auth side that a financial fact arrived. Answering 200
// with it missing makes core mark the outbox row dispatched and never re-send —
// the silently-dropped event BS-11 forbids. So a record failure is a 5xx, and
// the retry is safe because the materializing writes are idempotent.
func TestAppliedFactThatCannotBeRecordedIsRetried(t *testing.T) {
	store := &fakeLifecycleStore{mirrorFound: true, failRecord: errMissingOrgID}
	c, rec := lifecycleRequest(t, kindOrgArchived, singleSubjectBody())
	serveOrgLifecycleFact(c, store, kindOrgArchived)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 so core retries", rec.Code)
	}
}

// TestSubjectMismatchIsRefusedAndRecorded: the numeric org id and the canonical
// subject in one fact name DIFFERENT organizations. Applying either reading
// would revoke or tombstone the wrong org while the audit trail claimed the
// other — the corruption BS-3 exists to prevent. Fail closed.
func TestSubjectMismatchIsRefusedAndRecorded(t *testing.T) {
	for _, kind := range []string{kindOrgArchived, kindOrgUnarchived, kindOrgDeleted} {
		t.Run(kind, func(t *testing.T) {
			store := &fakeLifecycleStore{
				mirrorFound:    true,
				liveKeys:       2,
				mirrorPublicID: "org_ffffffffffffffff",
			}
			c, rec := lifecycleRequest(t, kind, singleSubjectBody())
			serveOrgLifecycleFact(c, store, kind)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 with a named refusal", rec.Code)
			}
			got := decodeLifecycleResponse(t, rec)
			if got["refusal"] != authpostgres.RefusalSubjectMismatch {
				t.Errorf("refusal = %v, want %q", got["refusal"], authpostgres.RefusalSubjectMismatch)
			}
			if got["applied"] != false {
				t.Errorf("applied = %v, want false", got["applied"])
			}
			if store.tombstoned || store.liveKeys != 2 {
				t.Error("a mismatched fact must not tombstone or revoke anything")
			}
			if len(store.facts) != 1 {
				t.Error("the refusal must be recorded durably")
			}
		})
	}
}

// TestMalformedSubjectIsRefused: a non-empty check is not enough. Without the
// shape check any string — whitespace, a numeric id, another tenant's id — is
// accepted as the subject a tombstone and a key revocation get attributed to.
func TestMalformedSubjectIsRefused(t *testing.T) {
	for _, subject := range []string{
		"not-a-subject",
		"org_TOOSHORT",
		"org_0123456789ABCDEF",        // uppercase hex
		"org_0123456789abcdef0",       // 17 chars
		"prefix-org_0123456789abcdef", // not anchored at the start
		"org_0123456789abcdef-suffix", // not anchored at the end
	} {
		t.Run(subject, func(t *testing.T) {
			store := &fakeLifecycleStore{mirrorFound: true}
			body := singleSubjectBody()
			body["billing_subject_id"] = subject
			c, rec := lifecycleRequest(t, kindOrgArchived, body)
			serveOrgLifecycleFact(c, store, kindOrgArchived)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 for subject %q", rec.Code, subject)
			}
			if len(store.archiveCalls) != 0 {
				t.Error("a malformed subject must not reach a write")
			}
		})
	}
}

// TestMissingSubjectVersionIsRefused: subject_version is the order-carrier of
// BS-11a. A fact without one cannot be ordered against any other, so accepting
// it would put an unorderable row in the ledger of what auth saw.
func TestMissingSubjectVersionIsRefused(t *testing.T) {
	store := &fakeLifecycleStore{mirrorFound: true}
	body := singleSubjectBody()
	delete(body, "subject_version")
	c, rec := lifecycleRequest(t, kindOrgArchived, body)
	serveOrgLifecycleFact(c, store, kindOrgArchived)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if len(store.archiveCalls) != 0 {
		t.Error("an unorderable fact must not reach a write")
	}
}

// TestMalformedOccurredAtIsRefused: substituting now() for an unparseable
// timestamp silently rewrites the fact, and that timestamp is stamped into the
// tombstone and the audit row — a permanent financial record.
func TestMalformedOccurredAtIsRefused(t *testing.T) {
	store := &fakeLifecycleStore{mirrorFound: true}
	body := singleSubjectBody()
	body["occurred_at"] = "yesterday-ish"
	c, rec := lifecycleRequest(t, kindOrgArchived, body)
	serveOrgLifecycleFact(c, store, kindOrgArchived)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if len(store.archiveCalls) != 0 {
		t.Error("must not write with an invented timestamp")
	}
}

// TestOrgMergedTombstonesTheAbsorbedSide: the absorbed org is the subject
// under transition, and the survivor must be carried through to the audit
// record because auth has no alias table to resolve it in.
func TestOrgMergedTombstonesTheAbsorbedSide(t *testing.T) {
	store := &fakeLifecycleStore{mirrorFound: true, liveKeys: 1}
	body := map[string]any{
		"from_org_id":             int64(7),
		"from_billing_subject_id": "org_00000000000000a7",
		"into_org_id":             int64(8),
		"into_billing_subject_id": "org_00000000000000a8",
		"subject_version":         int64(202),
	}
	c, rec := lifecycleRequest(t, kindOrgMerged, body)
	serveOrgLifecycleFact(c, store, kindOrgMerged)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	fact := store.facts[0]
	if fact.OrgID != 7 || fact.BillingSubjectID != "org_00000000000000a7" {
		t.Errorf("fact subject = (%d, %q), want the ABSORBED side", fact.OrgID, fact.BillingSubjectID)
	}
	if fact.IntoOrgID != 8 || fact.IntoBillingSubjectID != "org_00000000000000a8" {
		t.Errorf("survivor = (%d, %q), want (8, org_…a8)", fact.IntoOrgID, fact.IntoBillingSubjectID)
	}
	if store.tombstones != 1 || !store.tombstoned {
		t.Error("a merged-away org must be tombstoned — it refuses admission")
	}
	if store.liveKeys != 0 {
		t.Errorf("live keys = %d, want 0: a merged-away org's credentials must not keep working", store.liveKeys)
	}
}

func TestOrgMergedRequiresTheSurvivor(t *testing.T) {
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"no survivor id", map[string]any{
			"from_org_id":             int64(7),
			"from_billing_subject_id": "org_00000000000000a7",
			"into_billing_subject_id": "org_00000000000000a8",
		}},
		{"no survivor subject", map[string]any{
			"from_org_id":             int64(7),
			"from_billing_subject_id": "org_00000000000000a7",
			"into_org_id":             int64(8),
		}},
		{"self merge", map[string]any{
			"from_org_id":             int64(7),
			"from_billing_subject_id": "org_00000000000000a7",
			"into_org_id":             int64(7),
			"into_billing_subject_id": "org_00000000000000a7",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeLifecycleStore{mirrorFound: true}
			c, rec := lifecycleRequest(t, kindOrgMerged, tc.body)
			serveOrgLifecycleFact(c, store, kindOrgMerged)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			if store.tombstones != 0 {
				t.Error("a merge with an unidentifiable direction must not tombstone anything")
			}
		})
	}
}

// TestLifecycleFactWithoutABillingSubjectIsRefused: BS-1 makes public_id the
// only org identifier a financial row may carry, so a fact without one cannot
// be replayed to billing later and is refused rather than half-applied.
func TestLifecycleFactWithoutABillingSubjectIsRefused(t *testing.T) {
	store := &fakeLifecycleStore{mirrorFound: true}
	c, rec := lifecycleRequest(t, kindOrgArchived, map[string]any{"org_id": int64(7)})
	serveOrgLifecycleFact(c, store, kindOrgArchived)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if len(store.archiveCalls) != 0 {
		t.Error("must not write for an unattributable fact")
	}
}

// TestLifecycleFactForAnUnmirroredOrgIsRecorded is BS-11b's delete-before-
// create ordering seen from auth: the fact arrives for an org auth has never
// mirrored. Nothing to materialize, but the arrival is still durable.
func TestLifecycleFactForAnUnmirroredOrgIsRecorded(t *testing.T) {
	store := &fakeLifecycleStore{mirrorFound: false}
	c, rec := lifecycleRequest(t, kindOrgDeleted, singleSubjectBody())
	serveOrgLifecycleFact(c, store, kindOrgDeleted)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 — a fact for an unknown org is not an error", rec.Code)
	}
	got := decodeLifecycleResponse(t, rec)
	if got["mirror_found"] != false {
		t.Errorf("mirror_found = %v, want false", got["mirror_found"])
	}
	if len(store.facts) != 1 {
		t.Error("the fact must be recorded even with nothing to apply")
	}
}

// TestOrgLifecycleDispatch covers the route matcher: the two live mount
// prefixes are accepted, an unknown kind under the mount is still claimed (so
// it cannot fall through to the core-compat proxy), and anything else declines.
func TestOrgLifecycleDispatch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		method      string
		path        string
		wantKind    string
		wantHandled bool
	}{
		{"api prefix", http.MethodPost, "/api/auth/internal/organizations/lifecycle/org.archived", "org.archived", true},
		{"bare prefix", http.MethodPost, "/auth/internal/organizations/lifecycle/org.deleted", "org.deleted", true},
		{"unknown kind still claimed", http.MethodPost, "/api/auth/internal/organizations/lifecycle/org.teleported", "org.teleported", true},
		{"no kind declines", http.MethodPost, "/api/auth/internal/organizations/lifecycle/", "", false},
		{"deeper path declines", http.MethodPost, "/api/auth/internal/organizations/lifecycle/org.archived/extra", "", false},
		{"org sync path declines", http.MethodPost, "/api/auth/internal/organizations", "", false},
		{"members path declines", http.MethodPost, "/api/auth/internal/organizations/7/members", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind, ok := orgLifecycleKindFromPath(tc.path)
			if ok != tc.wantHandled {
				t.Fatalf("orgLifecycleKindFromPath(%q) handled = %v, want %v", tc.path, ok, tc.wantHandled)
			}
			if kind != tc.wantKind {
				t.Errorf("kind = %q, want %q", kind, tc.wantKind)
			}
		})
	}
}

// TestOrgLifecycleRoutesRequireAServiceToken: the receiver mutates tenancy and
// revokes credentials, so an unauthenticated call must never reach the store.
func TestOrgLifecycleRoutesRequireAServiceToken(t *testing.T) {
	c, rec := lifecycleRequest(t, kindOrgDeleted, singleSubjectBody())
	if handled := handleOrgLifecycleRoutes(c, nil, nil); !handled {
		t.Fatal("the route must claim the request rather than fall through")
	}
	if rec.Code == http.StatusOK {
		t.Fatalf("status = %d, want a refusal without a service token", rec.Code)
	}
}

// TestParseOrgLifecycleTime pins the asymmetry: an ABSENT timestamp falls back
// to receipt time (the fact still happened), a PRESENT-BUT-MALFORMED one is
// refused (substituting now() would silently rewrite a fact that is about to be
// stamped into a tombstone and an audit row).
func TestParseOrgLifecycleTime(t *testing.T) {
	before := time.Now().UTC().Add(-time.Second)
	for _, raw := range []string{"", "   "} {
		got, err := parseOrgLifecycleTime(raw)
		if err != nil {
			t.Fatalf("parseOrgLifecycleTime(%q) errored: %v", raw, err)
		}
		if got.Before(before) {
			t.Errorf("parseOrgLifecycleTime(%q) = %s, want ~now", raw, got)
		}
	}
	for _, raw := range []string{"not-a-time", "2026-13-45", "1755940200"} {
		if _, err := parseOrgLifecycleTime(raw); !errors.Is(err, errMalformedOccurredAt) {
			t.Errorf("parseOrgLifecycleTime(%q) err = %v, want errMalformedOccurredAt", raw, err)
		}
	}
	want := time.Date(2026, 8, 23, 9, 30, 0, 0, time.UTC)
	got, err := parseOrgLifecycleTime("2026-08-23T09:30:00Z")
	if err != nil {
		t.Fatalf("parseOrgLifecycleTime(rfc3339): %v", err)
	}
	if !got.Equal(want) {
		t.Errorf("parseOrgLifecycleTime(rfc3339) = %s, want %s", got, want)
	}
	// Go marshals time.Time with nanosecond precision, so the RFC3339 layout
	// must accept a fractional second — core's payloads carry one.
	if _, err := parseOrgLifecycleTime("2026-08-23T09:30:00.123456789Z"); err != nil {
		t.Errorf("fractional seconds rejected: %v", err)
	}
}
