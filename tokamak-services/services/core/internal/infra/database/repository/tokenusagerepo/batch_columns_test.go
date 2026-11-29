package tokenusagerepo

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"tokamak/core/internal/domain/tokenusage"
)

// TestBatchColumnsAndArgsStayInLockstep is the guard the execution_id regression
// needed and did not have.
//
// `batchInsertColumns` and `batchRowArgs` are two hand-maintained lists that must
// agree in LENGTH and ORDER. Nothing enforces that: a column omitted from the
// first is simply never written — no error, no NULL violation, no failing test —
// and a value omitted from the second silently shifts every later column into the
// wrong slot, which is worse.
//
// That is exactly how the A0 EX-3 fix reached production doing nothing:
// `execution_id` was written by the row-at-a-time `Create` (and by every test
// that used it) while `Submit()` -> the batch writer -> `CreateBatchWithRollups`,
// the path real traffic takes, dropped it on every insert.
func TestBatchColumnsAndArgsStayInLockstep(t *testing.T) {
	args := batchRowArgs(&tokenusage.TokenUsage{CreatedAt: time.Now()})
	if len(args) != len(batchInsertColumns) {
		t.Fatalf("batchRowArgs emits %d values but batchInsertColumns declares %d; "+
			"a mismatch either drops a column silently or shifts every later value "+
			"into the wrong column", len(args), len(batchInsertColumns))
	}
}

// TestBatchInsertCarriesExecutionID pins the specific column, by position rather
// than by presence — a column can be listed and still receive the wrong value if
// the two lists drift.
func TestBatchInsertCarriesExecutionID(t *testing.T) {
	idx := -1
	for i, c := range batchInsertColumns {
		if c == "execution_id" {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatal("execution_id is not in batchInsertColumns; the batch path — the one " +
			"real traffic takes — would write NULL for every row (A0 EX-3)")
	}
	id := uuid.NewString()
	args := batchRowArgs(&tokenusage.TokenUsage{ExecutionID: &id, CreatedAt: time.Now()})
	got, ok := args[idx].(*string)
	if !ok || got == nil || *got != id {
		t.Fatalf("batchRowArgs[%d] (the execution_id slot) = %#v, want %q", idx, args[idx], id)
	}
}

// TestBatchInsertCarriesCredentialSource pins the Claude Pool's two attribution
// columns by position, the same way execution_id is pinned:
// listed-but-misaligned is the failure mode the lockstep test alone cannot see.
func TestBatchInsertCarriesCredentialSource(t *testing.T) {
	pos := map[string]int{}
	for i, c := range batchInsertColumns {
		pos[c] = i
	}
	srcIdx, ok := pos["credential_source"]
	if !ok {
		t.Fatal("credential_source is not in batchInsertColumns; every pooled row would lose its attribution on the batch path")
	}
	idIdx, ok := pos["pool_credential_id"]
	if !ok {
		t.Fatal("pool_credential_id is not in batchInsertColumns")
	}
	src := "pool"
	id := int64(42)
	args := batchRowArgs(&tokenusage.TokenUsage{CredentialSource: &src, PoolCredentialID: &id, CreatedAt: time.Now()})
	if got, ok := args[srcIdx].(*string); !ok || got == nil || *got != "pool" {
		t.Fatalf("batchRowArgs[%d] (credential_source) = %#v, want %q", srcIdx, args[srcIdx], src)
	}
	if got, ok := args[idIdx].(*int64); !ok || got == nil || *got != 42 {
		t.Fatalf("batchRowArgs[%d] (pool_credential_id) = %#v, want 42", idIdx, args[idIdx])
	}
}

// TestBatchInsertCarriesInsightsLinkIdentities pins the three client-attached
// identities Insights joins telemetry by by position: launch id, client
// session id and the request id the client saw. Listed-but-misaligned is the
// failure the lockstep test alone cannot see.
func TestBatchInsertCarriesInsightsLinkIdentities(t *testing.T) {
	pos := map[string]int{}
	for i, c := range batchInsertColumns {
		pos[c] = i
	}
	launch, session, upstream := "0f1e2d3c4b5a69788796a5b4c3d2e1f0", "8f1c2d3e-4b5a-6c7d-8e9f-0a1b2c3d4e5f", "req_011CTfixture"
	args := batchRowArgs(&tokenusage.TokenUsage{LaunchID: &launch, ClientSessionID: &session, UpstreamRequestID: &upstream, CreatedAt: time.Now()})
	for col, want := range map[string]string{"launch_id": launch, "client_session_id": session, "upstream_request_id": upstream} {
		idx, ok := pos[col]
		if !ok {
			t.Fatalf("%s is not in batchInsertColumns; the batch path would write NULL for every row and Insights could never join by it", col)
		}
		if got, ok := args[idx].(*string); !ok || got == nil || *got != want {
			t.Fatalf("batchRowArgs[%d] (%s) = %#v, want %q", idx, col, args[idx], want)
		}
	}
}

// TestBatchInsertCarriesCacheCreation1h pins the one-hour cache-write column
// by position.
func TestBatchInsertCarriesCacheCreation1h(t *testing.T) {
	idx := -1
	for i, c := range batchInsertColumns {
		if c == "cache_creation_1h_tokens" {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatal("cache_creation_1h_tokens is not in batchInsertColumns; every 1h write would be metered as 5m on the batch path")
	}
	args := batchRowArgs(&tokenusage.TokenUsage{CacheCreationTokens: 900, CacheCreation1hTokens: 700, CreatedAt: time.Now()})
	if got, ok := args[idx].(int); !ok || got != 700 {
		t.Fatalf("batchRowArgs[%d] (cache_creation_1h_tokens) = %#v, want 700", idx, args[idx])
	}
}

// TestBatchPayloadKeepsRoutingDecisionAnObject: the jsonb payload must carry
// routing_decision as the JSON object it is, not as a string of escaped JSON —
// record_usage_batch's jsonb_to_recordset stores whatever JSON value it finds.
func TestBatchPayloadKeepsRoutingDecisionAnObject(t *testing.T) {
	doc := `{"policy_version":"request-quote-v1","model_route":{"requested":"tokamak/auto","tier":"fast"}}`
	raw, err := json.Marshal(batchPayload([]*tokenusage.TokenUsage{{RoutingDecision: &doc, CreatedAt: time.Now()}}))
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	if got := string(rows[0]["routing_decision"]); got != doc {
		t.Fatalf("routing_decision in the batch payload = %s, want the object %s", got, doc)
	}

	none, _ := json.Marshal(batchPayload([]*tokenusage.TokenUsage{{CreatedAt: time.Now()}}))
	if err := json.Unmarshal(none, &rows); err != nil || string(rows[0]["routing_decision"]) != "null" {
		t.Fatalf("no decision must stay null, got %s", rows[0]["routing_decision"])
	}
}

// TestBatchInsertCarriesTags pins the caller-tags column by position.
func TestBatchInsertCarriesTags(t *testing.T) {
	idx := -1
	for i, c := range batchInsertColumns {
		if c == "tags" {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatal("tags is not in batchInsertColumns; every tag would be dropped on the batch path")
	}
	args := batchRowArgs(&tokenusage.TokenUsage{Tags: pq.StringArray{"exp-42"}, CreatedAt: time.Now()})
	if got, ok := args[idx].(pq.StringArray); !ok || len(got) != 1 || got[0] != "exp-42" {
		t.Fatalf("batchRowArgs[%d] (tags) = %#v, want [exp-42]", idx, args[idx])
	}
}
