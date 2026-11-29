package inference

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"tokamak/contract/utils/crypto"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/credentialsource"
)

// TestForwardPassthrough_RotatesCredentialOnRejection is the Claude Pool's
// promise inside a byte-for-byte forward: a pooled token the upstream rejects
// before producing anything is swapped for the next credential, the SAME bytes
// are re-sent, and the client only ever sees the answer that succeeded.
func TestForwardPassthrough_RotatesCredentialOnRejection(t *testing.T) {
	var calls int32
	var auths []string
	var bodies []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		auths = append(auths, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Error"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"type":"message","id":"msg_ok","usage":{"input_tokens":3,"output_tokens":4}}`))
	}))
	defer ts.Close()

	first := &credentialsource.Credential{Secret: "tok-1", Scheme: credentialsource.SchemeBearer, Source: credentialsource.SourcePool}
	second := &credentialsource.Credential{Secret: "tok-2", Scheme: credentialsource.SchemeBearer, Source: credentialsource.SourcePool}
	var seen []int
	rec := httptest.NewRecorder()
	status, usage, err := NewInferenceProvider(nil).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider:   newPassthroughProvider(ts.URL + "/v1"),
		Path:       "/messages",
		Body:       []byte(`{"model":"claude-x","max_tokens":1}`),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Method:     http.MethodPost,
		Credential: first,
		RetryCredential: func(status int, header http.Header, body string) (*credentialsource.Credential, bool) {
			seen = append(seen, status)
			if header.Get("Retry-After") == "" || !strings.Contains(body, "rate_limit_error") {
				t.Errorf("the hook must see the rejected attempt's headers and body head; got %v %q", header, body)
			}
			if len(seen) == 1 {
				return second, true
			}
			return nil, false
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK || rec.Code != http.StatusOK {
		t.Fatalf("the client must only see the successful attempt: %d / %d", status, rec.Code)
	}
	if len(auths) != 2 || auths[0] != "Bearer tok-1" || auths[1] != "Bearer tok-2" {
		t.Fatalf("expected one attempt per credential in order, got %v", auths)
	}
	if bodies[0] != bodies[1] {
		t.Fatalf("the re-sent body must be byte-identical: %q vs %q", bodies[0], bodies[1])
	}
	if !strings.Contains(rec.Body.String(), `"id":"msg_ok"`) {
		t.Fatalf("client body: %s", rec.Body.String())
	}
	if usage == nil || usage.Credential != second || usage.ResponseID != "msg_ok" || !usage.Found || usage.PromptTokens != 3 {
		t.Fatalf("usage must name the credential that answered and the id it minted: %+v", usage)
	}
}

// TestForwardPassthrough_RelaysTheRejectionWhenNothingIsLeft pins the other
// half: when the hook declines, the rejected answer — status, headers and the
// body head that was read to decide — reaches the client intact.
func TestForwardPassthrough_RelaysTheRejectionWhenNothingIsLeft(t *testing.T) {
	const rejection = `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(rejection))
	}))
	defer ts.Close()

	rec := httptest.NewRecorder()
	status, usage, err := NewInferenceProvider(nil).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider:   newPassthroughProvider(ts.URL + "/v1"),
		Path:       "/messages",
		Body:       []byte(`{}`),
		Method:     http.MethodPost,
		Credential: &credentialsource.Credential{Secret: "tok-1", Scheme: credentialsource.SchemeBearer, Source: credentialsource.SourcePool},
		RetryCredential: func(int, http.Header, string) (*credentialsource.Credential, bool) {
			return nil, false
		},
		CaptureBody: 64,
	})
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusUnauthorized || rec.Code != http.StatusUnauthorized || rec.Body.String() != rejection {
		t.Fatalf("the rejection must be relayed byte-for-byte: %d %s", rec.Code, rec.Body.String())
	}
	if usage == nil || usage.ErrorBody != rejection {
		t.Fatalf("the error body head must still be captured for the credential source: %+v", usage)
	}
	if len(usage.BodyHead) != 64 || string(usage.BodyHead) != rejection[:64] {
		t.Fatalf("CaptureBody must keep exactly the first N bytes: %q", usage.BodyHead)
	}
}

// TestForwardPassthrough_NoHookMeansNoRotation: without a hook a 429 is simply
// the provider's answer, as for any other status.
func TestForwardPassthrough_NoHookMeansNoRotation(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`slow down`))
	}))
	defer ts.Close()
	rec := httptest.NewRecorder()
	status, _, err := NewInferenceProvider(nil).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL + "/v1"), Path: "/chat/completions", Body: []byte(`{}`), Method: http.MethodPost,
		Credential: credentialsource.ProviderKey("k"),
	})
	if err != nil || status != http.StatusTooManyRequests || atomic.LoadInt32(&calls) != 1 || rec.Body.String() != "slow down" {
		t.Fatalf("got err=%v status=%d calls=%d body=%q", err, status, calls, rec.Body.String())
	}
}

// TestForwardPassthrough_RotatesToTheProviderKey: a hook may hand back nil,
// meaning "the provider's own key"; the forwarder must resolve it and switch
// the auth scheme, and the usage must then report no pooled credential.
func TestForwardPassthrough_RotatesToTheProviderKey(t *testing.T) {
	var auths, apiKeys []string
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		auths = append(auths, r.Header.Get("Authorization"))
		apiKeys = append(apiKeys, r.Header.Get("X-API-Key"))
		if n == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"bad token"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"type":"message","id":"msg_pk"}`))
	}))
	defer ts.Close()

	const secret = "0123456789abcdef0123456789abcdef"
	encrypted, err := crypto.EncryptString(secret, "sk-provider-own")
	if err != nil {
		t.Fatal(err)
	}
	provider := newPassthroughProvider(ts.URL + "/v1")
	provider.Kind = "anthropic"
	provider.EncryptedAPIKey = encrypted
	rec := httptest.NewRecorder()
	status, usage, err := NewInferenceProvider(&config.Config{ModelProviderSecret: secret}).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider:   provider,
		Path:       "/messages",
		Body:       []byte(`{}`),
		Method:     http.MethodPost,
		Credential: &credentialsource.Credential{Secret: "pooled", Scheme: credentialsource.SchemeBearer, Source: credentialsource.SourcePool},
		RetryCredential: func(int, http.Header, string) (*credentialsource.Credential, bool) {
			return nil, true // fall back to the provider's own key
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK || atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("status %d calls %d", status, calls)
	}
	if auths[0] != "Bearer pooled" || auths[1] != "" || apiKeys[1] != "sk-provider-own" {
		t.Fatalf("the second attempt must authenticate with the provider key scheme: auths=%v apiKeys=%v", auths, apiKeys)
	}
	if usage == nil || usage.Credential != nil {
		t.Fatalf("a provider-key answer must not be attributed to a pooled credential: %+v", usage)
	}
}

// TestForwardPassthrough_RotationIsBounded: a hook that never declines cannot
// spin the forwarder forever.
func TestForwardPassthrough_RotationIsBounded(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer ts.Close()
	rec := httptest.NewRecorder()
	cred := &credentialsource.Credential{Secret: "t", Scheme: credentialsource.SchemeBearer, Source: credentialsource.SourcePool}
	status, _, err := NewInferenceProvider(nil).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL + "/v1"), Path: "/messages", Body: []byte(`{}`), Method: http.MethodPost,
		Credential:      cred,
		RetryCredential: func(int, http.Header, string) (*credentialsource.Credential, bool) { return cred, true },
	})
	if err != nil || status != http.StatusTooManyRequests {
		t.Fatalf("err=%v status=%d", err, status)
	}
	if got := atomic.LoadInt32(&calls); got != maxCredentialRotations+1 {
		t.Fatalf("expected the ceiling to stop rotation after %d attempts, got %d", maxCredentialRotations+1, got)
	}
}
