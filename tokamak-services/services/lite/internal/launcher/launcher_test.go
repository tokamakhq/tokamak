package launcher

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func testConfig(t *testing.T, extra map[string]string) Config {
	t.Helper()
	m := map[string]string{"TOKAMAK_LITE_DATABASE_URL": "postgres://u:p@db:5432/tokamak?sslmode=disable", "TOKAMAK_LITE_DATA_DIR": t.TempDir()}
	for k, v := range extra {
		m[k] = v
	}
	cfg, err := LoadConfig(env(m))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func testSecrets(t *testing.T, cfg Config) Secrets {
	t.Helper()
	s, err := loadSecretsFresh(cfg.SecretsPath(), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestConfigDefaultsAndEnvironment(t *testing.T) {
	cfg := testConfig(t, nil)
	if cfg.PublicURL != "http://localhost:8080" || cfg.AdminPublicURL != "http://localhost:8081" || cfg.WebPort != 8080 || cfg.AdminPort != 8081 {
		t.Fatalf("defaults: %+v", cfg)
	}
	if cfg.Environment != "dev" {
		t.Fatalf("an http address is a local evaluation: %s", cfg.Environment)
	}
	cfg = testConfig(t, map[string]string{"TOKAMAK_LITE_PUBLIC_URL": "https://t.example.com/", "TOKAMAK_LITE_ADMIN_PUBLIC_URL": "https://admin.t.example.com"})
	if cfg.Environment != "prod" || cfg.PublicURL != "https://t.example.com" {
		t.Fatalf("https runs the production profile: %+v", cfg)
	}
}

func TestConfigRefusals(t *testing.T) {
	base := map[string]string{"TOKAMAK_LITE_DATABASE_URL": "postgres://u:p@db/x"}
	for name, extra := range map[string]map[string]string{
		"no database":        {"TOKAMAK_LITE_DATABASE_URL": ""},
		"not postgres":       {"TOKAMAK_LITE_DATABASE_URL": "mysql://db/x"},
		"url with path":      {"TOKAMAK_LITE_PUBLIC_URL": "https://t.example.com/app"},
		"same origins":       {"TOKAMAK_LITE_ADMIN_PUBLIC_URL": "http://localhost:8080"},
		"same ports":         {"TOKAMAK_LITE_ADMIN_PORT": "8080"},
		"internal port":      {"TOKAMAK_LITE_WEB_PORT": "18080"},
		"prod over http":     {"TOKAMAK_ENVIRONMENT": "prod"},
		"stag not supported": {"TOKAMAK_ENVIRONMENT": "stag"},
	} {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		if _, err := LoadConfig(env(m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSecretsAreGeneratedOnceAndKept(t *testing.T) {
	cfg := testConfig(t, nil)
	first := testSecrets(t, cfg)
	info, err := os.Stat(cfg.SecretsPath())
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 && os.PathSeparator == '/' {
		t.Fatalf("secrets file must be private: %v", mode)
	}
	second := testSecrets(t, cfg)
	if first != second {
		t.Fatal("a restart must reuse the stored secrets")
	}
	key, err := base64.StdEncoding.DecodeString(first.DelegationPrivateKey)
	if err != nil || len(key) != 64 {
		t.Fatal("delegation key must be a base64 Ed25519 private key")
	}
	if !strings.HasPrefix(first.ServiceToken, "svc_lite_") {
		t.Fatalf("service token: %q", first.ServiceToken)
	}
	override := strings.Repeat("z", 40)
	s, err := loadSecretsFresh(cfg.SecretsPath(), env(map[string]string{"TOKAMAK_LITE_JWT_SIGNING_SECRET": override}))
	if err != nil || s.JWTSigningSecret != override {
		t.Fatalf("an operator value wins: %v", err)
	}
	if _, err := loadSecretsFresh(filepath.Join(t.TempDir(), "x.env"), env(map[string]string{"TOKAMAK_LITE_MODEL_PROVIDER_SECRET": "short"})); err == nil {
		t.Fatal("a weak operator secret is refused")
	}
}

// catalog reads the configuration contract the services validate against.
func catalog(t *testing.T) (map[string]map[string]bool, map[string][]string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "contract", "configenv", "catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Entries []struct {
			Service string `json:"service"`
			Key     string `json:"key"`
			Runtime string `json:"runtime"`
		} `json:"entries"`
		Forbidden map[string][]string `json:"forbidden"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	known := map[string]map[string]bool{}
	for _, e := range c.Entries {
		if known[e.Service] == nil {
			known[e.Service] = map[string]bool{}
		}
		known[e.Service][e.Runtime] = true
	}
	return known, c.Forbidden
}

func TestEveryDefaultIsACatalogedRuntimeName(t *testing.T) {
	cfg := testConfig(t, map[string]string{"TOKAMAK_LITE_ADMIN_EMAIL": "a@example.com", "TOKAMAK_LITE_ADMIN_PASSWORD": "long enough password"})
	sec := testSecrets(t, cfg)
	known, _ := catalog(t)
	for _, svc := range []Service{Gateway, Core, Auth} {
		for k := range Defaults(svc, cfg, sec) {
			if !known[string(svc)][k] {
				t.Errorf("%s: %s is not in the configuration catalog", svc, k)
			}
		}
	}
}

func TestEnvironmentsDoNotLeakAcrossServices(t *testing.T) {
	cfg := testConfig(t, nil)
	sec := testSecrets(t, cfg)
	_, forbidden := catalog(t)
	parent := []string{
		"PATH=/bin", "JWT_SIGNING_SECRET=x", "TOKAMAK_AUTH_DB_DSN=postgres://other",
		"TOKAMAK_CORE_INSIGHTS_SUMMARY_MODEL=gpt-x", "TOKAMAK_GATEWAY_HTTP_PORT=9999",
		"TOKAMAK_LITE_ADMIN_PASSWORD=secret", "UNRELATED=1",
	}
	for _, svc := range []Service{Gateway, Core, Auth} {
		vars, ignored := Environ(svc, cfg, sec, parent)
		got := map[string]string{}
		for _, kv := range vars {
			k, v, _ := strings.Cut(kv, "=")
			got[k] = v
		}
		for _, f := range forbidden[string(svc)] {
			if _, ok := got[f]; ok {
				t.Errorf("%s receives forbidden %s", svc, f)
			}
		}
		for k := range got {
			if strings.HasPrefix(k, "TOKAMAK_") && k != "TOKAMAK_ENVIRONMENT" && !strings.HasPrefix(k, svc.prefix()) {
				t.Errorf("%s receives another service's %s", svc, k)
			}
		}
		if got["PATH"] != "/bin" || got["TOKAMAK_ENVIRONMENT"] != "dev" {
			t.Errorf("%s: process basics missing", svc)
		}
		switch svc {
		case Core:
			if got["TOKAMAK_CORE_INSIGHTS_SUMMARY_MODEL"] != "gpt-x" {
				t.Error("operator settings for core reach core")
			}
			if got["TOKAMAK_CORE_BILLING_MODE"] != "DISABLED" || got["TOKAMAK_CORE_BILLING_URL"] != "" || got["TOKAMAK_CORE_BILLING_UI_DISABLED"] != "true" {
				t.Error("billing must be off")
			}
		case Gateway:
			if got["TOKAMAK_GATEWAY_HTTP_PORT"] != "18080" || len(ignored) != 1 || ignored[0] != "TOKAMAK_GATEWAY_HTTP_PORT" {
				t.Errorf("Lite owns the internal port: %v %v", got["TOKAMAK_GATEWAY_HTTP_PORT"], ignored)
			}
			if got["TOKAMAK_GATEWAY_BILLING_URL"] != "" {
				t.Error("billing is not mounted")
			}
		case Auth:
			if !strings.HasPrefix(got["TOKAMAK_AUTH_DB_DSN"], "postgres://u:p@db") {
				t.Error("the database is Lite's, not an operator override")
			}
			if got["TOKAMAK_AUTH_PASSWORD_DIRECTORY"] != "local" || got["TOKAMAK_AUTH_REFRESH_COOKIE_SECURE"] != "false" {
				t.Errorf("auth: %v %v", got["TOKAMAK_AUTH_PASSWORD_DIRECTORY"], got["TOKAMAK_AUTH_REFRESH_COOKIE_SECURE"])
			}
		}
	}
}

// closeSite releases the site's opened directories before t's temporary
// directories are removed (Windows cannot remove a directory held open).
func closeSite(t *testing.T, h http.Handler) {
	t.Helper()
	if c, ok := h.(io.Closer); ok {
		t.Cleanup(func() { _ = c.Close() })
	}
}

func site(t *testing.T) (http.Handler, *[]string) {
	t.Helper()
	root, docs := t.TempDir(), t.TempDir()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(root, "index.html"), []byte("APP"), 0o644))
	must(os.MkdirAll(filepath.Join(root, "assets"), 0o755))
	must(os.WriteFile(filepath.Join(root, "assets", "main-AbCdEf123.js"), []byte("JS"), 0o644))
	must(os.MkdirAll(filepath.Join(root, "settings"), 0o755))
	must(os.MkdirAll(filepath.Join(docs, "getting-started"), 0o755))
	must(os.WriteFile(filepath.Join(docs, "getting-started", "introduction.html"), []byte("DOCS"), 0o644))
	var proxied []string
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied = append(proxied, r.URL.Path)
		_, _ = w.Write([]byte("API"))
	})
	h, err := WebSite(root, docs).Handler(api)
	if err != nil {
		t.Fatal(err)
	}
	closeSite(t, h)
	return h, &proxied
}

func TestSiteRouting(t *testing.T) {
	h, proxied := site(t)
	for path, want := range map[string]string{
		"/":                         "APP",
		"/analytics":                "APP",
		"/settings":                 "APP", // a directory never shadows the route
		"/auth/callback":            "APP",
		"/auth/reset-password":      "APP",
		"/assets/main-AbCdEf123.js": "JS",
		"/v1/chat/completions":      "API",
		"/v1/auth-config":           "API",
		"/auth/password/login":      "API",
		"/api/auth/me":              "API",
		"/.well-known/oauth-authorization-server": "API",
		"/healthz":                           "API",
		"/docs/getting-started/introduction": "DOCS",
		"/../../etc/passwd":                  "APP",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if body := rec.Body.String(); body != want {
			t.Errorf("%s: got %q, want %q", path, body, want)
		}
	}
	if len(*proxied) == 0 {
		t.Fatal("API paths must reach the gateway")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/main-AbCdEf123.js", nil))
	if !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("hashed assets: %v", rec.Header())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/docs/missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("a missing docs page is a 404, not the app: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/analytics", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("only reads are app routes: %d", rec.Code)
	}
}

func TestAdminSiteHasNoDocsAndAStrictPolicy(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "index.html"), []byte("CONSOLE"), 0o644)
	h, err := AdminSite(root).Handler(http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	closeSite(t, h)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/docs/x", nil))
	if rec.Body.String() != "CONSOLE" || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("console: %q %v", rec.Body.String(), rec.Header())
	}
}

func TestProxyKeepsThePublicHostAndStreams(t *testing.T) {
	var gotHost, gotFwd string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotFwd = r.Host, r.Header.Get("X-Forwarded-Host")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: 1\n\n"))
	}))
	defer upstream.Close()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://tokamak.example.com/v1/models", nil)
	NewGatewayProxy(upstream.URL, nil).ServeHTTP(rec, req)
	if gotHost != "tokamak.example.com" || gotFwd != "tokamak.example.com" || rec.Body.String() != "data: 1\n\n" {
		t.Fatalf("host %q fwd %q body %q", gotHost, gotFwd, rec.Body.String())
	}
}
