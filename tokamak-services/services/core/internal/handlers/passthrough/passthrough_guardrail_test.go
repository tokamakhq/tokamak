package passthrough

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/core/internal/domain/guardrail"
	"tokamak/core/internal/domain/guardrail/guardrailtest"
	"tokamak/core/internal/handlers/guardrailhook"
	"tokamak/core/internal/infra/inference"
)

type outputCapturingForwarder struct {
	fakeForwarder
	output   inference.ResponseFilter
	encoding string
}

func (f *outputCapturingForwarder) ForwardPassthrough(ctx context.Context, w http.ResponseWriter, req inference.PassthroughRequest) (int, *inference.PassthroughUsage, error) {
	f.output = req.Output
	f.encoding = req.Header.Get("Accept-Encoding")
	return f.fakeForwarder.ForwardPassthrough(ctx, w, req)
}

func guardedCtx(t *testing.T, body, path, apiKey string, rules ...guardrail.Rule) (*gin.Context, *httptestRecorder) {
	t.Helper()
	repo := guardrailtest.New()
	svc := guardrail.NewService(repo, guardrailtest.Features{9: true}, []byte("s"), zerolog.Nop())
	if _, err := svc.Create(context.Background(), 9, guardrail.Policy{Name: "org-default", Enabled: true, IsDefault: true, Rules: rules}, "admin"); err != nil {
		t.Fatal(err)
	}
	c, rec := newCtx(body, true)
	c.Request.URL.Path = path
	c.Request.Header.Set("Accept-Encoding", "gzip")
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 5, OrgID: 9, APIKeyID: apiKey}})
	guardrailhook.Middleware(svc)(c)
	return c, &httptestRecorder{rec.Body, rec}
}

type httptestRecorder struct {
	body interface{ String() string }
	rec  interface {
		Header() http.Header
	}
}

const fakeGitHubPAT = "ghp_aB3dE5gH7jK9mN1pQ3sT5vW7yZ0bC2eF4hJ6"

// A mask rewrites only the matched value; the forwarder (and so the provider,
// the archive and data capture) receives the protected bytes.
func TestGuardrailMaskReachesTheForwarder(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"token ` + fakeGitHubPAT + ` please"}],"extra":{"k":[1,2]}}`
	c, _ := guardedCtx(t, body, "/v1/chat/completions", "",
		guardrail.Rule{ID: "secrets", Type: guardrail.RuleSecrets, Stage: guardrail.StageInput, Action: guardrail.ActionMask, Enabled: true})
	fwd := &fakeForwarder{status: http.StatusOK}
	handled, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/chat/completions", nil, Admission{})
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	want := strings.Replace(body, fakeGitHubPAT, "[GITHUB_PAT]", 1)
	if fwd.gotBody != want {
		t.Fatalf("forwarded body:\n got %s\nwant %s", fwd.gotBody, want)
	}
	if got := c.Writer.Header().Get(guardrail.HeaderName); got != "masked" {
		t.Fatalf("%s = %q", guardrail.HeaderName, got)
	}
}

// A block is answered before admission: the forwarder is never called and no
// usage is recorded. The refusal is in the route's own dialect.
func TestGuardrailBlockNeverForwards(t *testing.T) {
	body := `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"card 4111 1111 1111 1111"}]}`
	c, rec := guardedCtx(t, body, "/v1/messages", "",
		guardrail.Rule{ID: "pii", Type: guardrail.RulePII, Stage: guardrail.StageInput, Action: guardrail.ActionBlock, Enabled: true,
			Entities: []string{"credit_card"}})
	fwd := &fakeForwarder{status: http.StatusOK}
	recorded := 0
	handled, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/messages",
		func(int, *inference.PassthroughUsage, UsageIdentity) bool { recorded++; return true }, Admission{})
	if err != nil || !handled || fwd.called || recorded != 0 {
		t.Fatalf("handled=%v err=%v forwarded=%v recorded=%d", handled, err, fwd.called, recorded)
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(rec.body.String()), &env); err != nil {
		t.Fatalf("refusal is not JSON: %s", rec.body.String())
	}
	errObj, _ := env["error"].(map[string]any)
	if env["type"] != "error" || errObj["code"] != guardrail.CodeBlocked || strings.Contains(rec.body.String(), "4111") {
		t.Fatalf("anthropic refusal: %s", rec.body.String())
	}
	if c.Writer.Status() != http.StatusBadRequest {
		t.Fatalf("status %d", c.Writer.Status())
	}
}

// count_tokens sends the prompt to a provider too, so it is screened.
func TestGuardrailScreensCountTokens(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"ssh ` + fakeGitHubPAT + `"}]}`
	c, _ := guardedCtx(t, body, "/v1/messages/count_tokens", "",
		guardrail.Rule{ID: "secrets", Type: guardrail.RuleSecrets, Stage: guardrail.StageInput, Action: guardrail.ActionMask, Enabled: true})
	fwd := &fakeForwarder{status: http.StatusOK}
	if _, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/messages/count_tokens", nil, Admission{}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fwd.gotBody, fakeGitHubPAT) {
		t.Fatalf("count_tokens leaked the secret: %s", fwd.gotBody)
	}
}

// An output rule hands the forward a response filter and asks the provider for
// an unencoded answer; without one the caller's headers go through untouched.
func TestGuardrailOutputPlanAndEncoding(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"hello"}]}`
	c, _ := guardedCtx(t, body, "/v1/chat/completions", "",
		guardrail.Rule{ID: "secrets", Type: guardrail.RuleSecrets, Stage: guardrail.StageBoth, Action: guardrail.ActionMask, Enabled: true})
	fwd := &outputCapturingForwarder{fakeForwarder: fakeForwarder{status: http.StatusOK}}
	if _, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/chat/completions", nil, Admission{}); err != nil {
		t.Fatal(err)
	}
	if fwd.output == nil || fwd.encoding != "identity" {
		t.Fatalf("output filter=%v accept-encoding=%q", fwd.output, fwd.encoding)
	}
	c2, _ := guardedCtx(t, body, "/v1/chat/completions", "",
		guardrail.Rule{ID: "secrets", Type: guardrail.RuleSecrets, Stage: guardrail.StageInput, Action: guardrail.ActionMask, Enabled: true})
	fwd2 := &outputCapturingForwarder{fakeForwarder: fakeForwarder{status: http.StatusOK}}
	if _, err := Forward(context.Background(), c2, fwd2, passthroughProvider(true), "/chat/completions", nil, Admission{}); err != nil {
		t.Fatal(err)
	}
	if fwd2.output != nil || fwd2.encoding != "gzip" {
		t.Fatalf("input-only policy must leave the answer path alone: filter=%v encoding=%q", fwd2.output, fwd2.encoding)
	}
}

// The key's explicit binding wins over the organization default.
func TestGuardrailKeyBinding(t *testing.T) {
	repo := guardrailtest.New()
	svc := guardrail.NewService(repo, guardrailtest.Features{9: true}, nil, zerolog.Nop())
	ctx := context.Background()
	if _, err := svc.Create(ctx, 9, guardrail.Policy{Name: "default", Enabled: true, IsDefault: true, Rules: []guardrail.Rule{
		{ID: "pii", Type: guardrail.RulePII, Stage: guardrail.StageInput, Action: guardrail.ActionFlag, Enabled: true, Entities: []string{"email"}}}}, "a"); err != nil {
		t.Fatal(err)
	}
	strict, err := svc.Create(ctx, 9, guardrail.Policy{Name: "strict", Enabled: true, Rules: []guardrail.Rule{
		{ID: "pii", Type: guardrail.RulePII, Stage: guardrail.StageInput, Action: guardrail.ActionBlock, Enabled: true, Entities: []string{"email"}}}}, "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Bind(ctx, 9, "key-ci", "ci", strict.PublicID, "a"); err != nil {
		t.Fatal(err)
	}
	for key, wantForward := range map[string]bool{"key-dev": true, "key-ci": false} {
		c, _ := newCtx(`{"model":"m","messages":[{"role":"user","content":"jane@acme.com"}]}`, true)
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 5, OrgID: 9, APIKeyID: key}})
		guardrailhook.Middleware(svc)(c)
		fwd := &fakeForwarder{status: http.StatusOK}
		if _, err := Forward(ctx, c, fwd, passthroughProvider(true), "/chat/completions", nil, Admission{}); err != nil {
			t.Fatal(err)
		}
		if fwd.called != wantForward {
			t.Fatalf("%s: forwarded=%v, want %v", key, fwd.called, wantForward)
		}
	}
}
