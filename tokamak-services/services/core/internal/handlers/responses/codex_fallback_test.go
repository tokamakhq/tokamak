package responses

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/inference"
)

// codexSSEForwarder stands in for the provider: it answers every forwarded
// POST /v1/responses with the smallest Responses stream Codex accepts.
type codexSSEForwarder struct{ posts atomic.Int32 }

func (f *codexSSEForwarder) ForwardPassthrough(_ context.Context, w http.ResponseWriter, _ inference.PassthroughRequest) (int, *inference.PassthroughUsage, error) {
	n := f.posts.Add(1)
	id := fmt.Sprintf("resp_codex_%d", n)
	item := map[string]any{
		"type": "message", "id": "msg_" + id, "role": "assistant", "status": "completed",
		"content": []any{map[string]any{"type": "output_text", "text": "hi", "annotations": []any{}}},
	}
	usage := map[string]any{
		"input_tokens": 10, "input_tokens_details": map[string]any{"cached_tokens": 0},
		"output_tokens": 1, "output_tokens_details": map[string]any{"reasoning_tokens": 0}, "total_tokens": 11,
	}
	events := []map[string]any{
		{"type": "response.created", "response": map[string]any{"id": id, "object": "response", "status": "in_progress"}},
		{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{
			"type": "message", "id": "msg_" + id, "role": "assistant", "status": "in_progress", "content": []any{}}},
		{"type": "response.output_text.delta", "item_id": "msg_" + id, "output_index": 0, "content_index": 0, "delta": "hi"},
		{"type": "response.output_item.done", "output_index": 0, "item": item},
		{"type": "response.completed", "response": map[string]any{
			"id": id, "object": "response", "status": "completed", "output": []any{item}, "usage": usage}},
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	for _, e := range events {
		b, _ := json.Marshal(e)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], b)
	}
	return http.StatusOK, &inference.PassthroughUsage{ResponseID: id, Found: true, PromptTokens: 10, CompletionTokens: 1}, nil
}

// TestCodexFallsBackToHTTPSOn426 runs the REAL Codex CLI against the REAL
// /v1/responses registration with WebSocket transport enabled on its provider,
// and shows it falls back to HTTPS on the first upgrade instead of retrying.
//
// Opt-in, because it needs the Codex binary: set TOKAMAK_CODEX_BIN (the B8 gate
// was run with codex-cli 0.156.1 from the perf-captures harness). Linux or
// macOS; Codex is started with a throwaway CODEX_HOME and a scrubbed
// environment, and every proxied connection is refused.
func TestCodexFallsBackToHTTPSOn426(t *testing.T) {
	bin := os.Getenv("TOKAMAK_CODEX_BIN")
	if bin == "" {
		t.Skip("set TOKAMAK_CODEX_BIN to a codex binary to run the real-client check")
	}
	gin.SetMode(gin.TestMode)

	var upgrades, other atomic.Int32
	fwd := &codexSSEForwarder{}
	h := &ResponseHandler{
		forwarder: fwd,
		resolver:  &fakeResolver{pm: &domainmodel.ProviderModel{ID: 4, ModelPublicID: "gpt-5.1-codex", ProviderOriginalModelID: "gpt-5.1-codex"}},
		routes:    &memRoutes{},
	}
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		if isWebSocketUpgrade(c.Request) {
			upgrades.Add(1)
		} else if c.Request.Method != http.MethodPost || c.Request.URL.Path != "/v1/responses" {
			other.Add(1)
		}
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{
			ID: 7, OrgID: 42, Type: contract.PrincipalAPIKey, APIKeyID: "key_codex",
		}})
		c.Next()
	})
	ran := false
	NewResponseRoute(h, upgradeAuthGate{ran: &ran}).RegisterRouter(engine.Group("/v1"))
	srv := httptest.NewServer(engine)
	defer srv.Close()

	home := t.TempDir()
	codexHome := filepath.Join(home, "codex")
	project := filepath.Join(home, "project")
	for _, d := range []string{codexHome, project, filepath.Join(home, "tmp")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	config := fmt.Sprintf(`model = "gpt-5.1-codex"
model_provider = "tokamak"

[model_providers.tokamak]
name = "tokamak"
base_url = "%s/v1"
env_key = "TOKAMAK_API_KEY"
wire_api = "responses"
requires_openai_auth = false
supports_websockets = true
`, srv.URL)
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "exec", "--skip-git-repo-check", "say hi")
	cmd.Dir = project
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CODEX_HOME=" + codexHome,
		"TMPDIR=" + filepath.Join(home, "tmp"), "TERM=dumb", "NO_COLOR=1", "LANG=C.UTF-8",
		"TOKAMAK_API_KEY=sk_test_codex_fallback",
		// Startup traffic to chatgpt.com / github.com goes nowhere.
		"HTTPS_PROXY=http://127.0.0.1:9", "HTTP_PROXY=http://127.0.0.1:9",
		"https_proxy=http://127.0.0.1:9", "http_proxy=http://127.0.0.1:9",
		"NO_PROXY=127.0.0.1,localhost", "no_proxy=127.0.0.1,localhost",
	}
	start := time.Now()
	out, err := cmd.CombinedOutput()
	wall := time.Since(start)
	t.Logf("codex exit=%v wall=%s upgrades=%d posts=%d other=%d", err, wall.Round(100*time.Millisecond),
		upgrades.Load(), fwd.posts.Load(), other.Load())
	if err != nil {
		t.Fatalf("codex exec failed: %v\n%s", err, out)
	}
	if got := upgrades.Load(); got != 1 {
		t.Fatalf("codex made %d WebSocket upgrade attempts, want exactly 1 (the 426 must end them)\n%s", got, out)
	}
	if fwd.posts.Load() < 1 {
		t.Fatalf("codex never fell back to POST /v1/responses\n%s", out)
	}
	if strings.Contains(strings.ToLower(string(out)), "reconnecting") {
		t.Fatalf("codex retried the upgrade instead of falling back\n%s", out)
	}
}
