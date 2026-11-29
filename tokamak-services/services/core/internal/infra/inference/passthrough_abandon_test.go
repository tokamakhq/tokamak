package inference

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"tokamak/core/internal/domain/credentialsource"
	domainmodel "tokamak/core/internal/domain/model"
)

// TestForwardPassthrough_AbandonsAnOrgKeyRejectionUnwritten is bring your own
// key's fallback seam: an organization key the upstream refuses is handed back
// to the caller with NOTHING written to the client, so the request can still be
// served on Tokamak capacity with a response of its own.
func TestForwardPassthrough_AbandonsAnOrgKeyRejectionUnwritten(t *testing.T) {
	var gotKey string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-Api-Key")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`))
	}))
	defer ts.Close()

	id := int64(42)
	cred := &credentialsource.Credential{Secret: "sk-ant-org", Scheme: credentialsource.SchemeAPIKey,
		Source: credentialsource.SourceOrgKey, OrgCredentialID: &id}
	provider := newPassthroughProvider(ts.URL + "/v1")
	provider.Kind = domainmodel.ProviderAnthropic
	var asked []int
	rec := httptest.NewRecorder()
	status, usage, err := NewInferenceProvider(nil).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: provider, Path: "/messages", Method: http.MethodPost,
		Body:       []byte(`{"model":"claude-sonnet-5","max_tokens":1}`),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Credential: cred,
		AbandonOnRejection: func(status int) bool {
			asked = append(asked, status)
			return true
		},
	})
	var abandoned *AbandonedError
	if !errors.As(err, &abandoned) || abandoned.Status != http.StatusUnauthorized {
		t.Fatalf("want an AbandonedError for 401, got status=%d err=%v", status, err)
	}
	if abandoned.ErrorBody == "" || usage != nil {
		t.Fatalf("the upstream's answer must travel on the error, not a usage: %+v %+v", abandoned, usage)
	}
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || len(rec.Header()) != 0 {
		t.Fatalf("nothing may reach the client: code=%d body=%q header=%v", rec.Code, rec.Body.String(), rec.Header())
	}
	if gotKey != "sk-ant-org" || len(asked) != 1 {
		t.Fatalf("the org key must have been sent once in the kind's header: key=%q asked=%v", gotKey, asked)
	}
}

// A success is relayed as usual, and the served credential is reported so the
// row can be attributed to the org key.
func TestForwardPassthrough_ReportsTheOrgKeyThatServed(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"message","id":"msg_ok","usage":{"input_tokens":3,"output_tokens":4}}`))
	}))
	defer ts.Close()
	id := int64(7)
	cred := &credentialsource.Credential{Secret: "k", Scheme: credentialsource.SchemeAPIKey, Source: credentialsource.SourceOrgKey, OrgCredentialID: &id}
	rec := httptest.NewRecorder()
	status, usage, err := NewInferenceProvider(nil).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL), Path: "/messages", Method: http.MethodPost, Body: []byte(`{}`),
		Credential: cred, AbandonOnRejection: func(int) bool { return true },
	})
	if err != nil || status != http.StatusOK || usage == nil || !usage.Credential.IsOrgKey() {
		t.Fatalf("status=%d err=%v usage=%+v", status, err, usage)
	}
}
