package launcher

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMain doubles as a fake auth-local-user (when the test binary is copied
// under that name) and as a child that writes one oversized log line.
func TestMain(m *testing.M) {
	if strings.HasPrefix(filepath.Base(os.Args[0]), "auth-local-user") {
		dir := filepath.Dir(os.Args[0])
		if _, err := os.Stat(filepath.Join(dir, "record")); err == nil {
			// Record the invocation and succeed, mimicking bootstrap-admin:
			// with no password it succeeds only once bootstrap is complete.
			pw := "password=unset"
			if os.Getenv("TOKAMAK_LOCAL_USER_PASSWORD") != "" {
				pw = "password=set"
			}
			f, err := os.OpenFile(filepath.Join(dir, "calls.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				os.Exit(3)
			}
			enc := "enc=unset"
			if os.Getenv("TOKAMAK_AUTH_ENCRYPTION_SECRET") != "" {
				enc = "enc=set"
			}
			_, _ = f.WriteString(strings.Join(os.Args[1:], " ") + " " + pw + " " + enc + "\n")
			_ = f.Close()
			if len(os.Args) > 3 && os.Args[1] == "check-keyring" && os.Args[2] == "--fingerprint" {
				// Read-only: never writes the "keyring" file.
				if _, err := os.Stat(filepath.Join(dir, "check-keyring-absent")); err == nil {
					_, _ = os.Stdout.Write([]byte("absent" + string(rune(10))))
					os.Exit(0)
				}
				claimed, err := os.ReadFile(filepath.Join(dir, "keyring"))
				answer := "match"
				switch {
				case err != nil:
					answer = "none"
				case string(claimed) != os.Args[3]:
					answer = "mismatch"
				}
				_, _ = os.Stdout.Write([]byte(answer + "\n"))
				os.Exit(0)
			}
			if len(os.Args) > 3 && os.Args[1] == "migrate-and-claim" && os.Args[2] == "--fingerprint" {
				// Fails (database not up, connection lost) for the first N
				// runs, N being the content of "migrate-and-claim-transient".
				if n, err := os.ReadFile(filepath.Join(dir, "migrate-and-claim-transient")); err == nil {
					calls, _ := os.ReadFile(filepath.Join(dir, "calls.log"))
					limit, _ := strconv.Atoi(strings.TrimSpace(string(n)))
					if strings.Count(string(calls), "migrate-and-claim") <= limit {
						_, _ = os.Stderr.WriteString("auth-local-user: connection refused" + string(rune(10)))
						os.Exit(1)
					}
				}
				// The "database" is the bin directory: its "keyring" file holds
				// the claimed fingerprint, or the answer to force. Migration is
				// recorded in "migrated" only when the answer is claimed.
				claimed, err := os.ReadFile(filepath.Join(dir, "keyring"))
				answer := "claimed"
				switch {
				case err != nil:
					_ = os.WriteFile(filepath.Join(dir, "keyring"), []byte(os.Args[3]), 0o600)
				case string(claimed) == "force-answer-maybe":
					answer = "maybe"
				case string(claimed) != os.Args[3]:
					answer = "mismatch"
				}
				if answer == "claimed" {
					_ = os.WriteFile(filepath.Join(dir, "migrated"), nil, 0o600)
				}
				_, _ = os.Stdout.Write([]byte(answer + "\n"))
				os.Exit(0)
			}
			if len(os.Args) > 1 && os.Args[1] == "install-status" {
				// Fail (database unreachable) for the first N calls, where N
				// is the content of "install-fails"; then answer with the
				// content of "install" (default fresh).
				if n, err := os.ReadFile(filepath.Join(dir, "install-fails")); err == nil {
					calls, _ := os.ReadFile(filepath.Join(dir, "calls.log"))
					limit, _ := strconv.Atoi(strings.TrimSpace(string(n)))
					if strings.Count(string(calls), "install-status") <= limit {
						_, _ = os.Stderr.WriteString("connection refused\n")
						os.Exit(1)
					}
				}
				status, err := os.ReadFile(filepath.Join(dir, "install"))
				if err != nil {
					status = []byte("fresh")
				}
				_, _ = os.Stdout.Write(append(status, '\n'))
				os.Exit(0)
			}
			if len(os.Args) > 1 && os.Args[1] == "bootstrap-status" {
				// The answer is the content of the "status" file (default none).
				status, err := os.ReadFile(filepath.Join(dir, "status"))
				if err != nil {
					status = []byte("none")
				}
				_, _ = os.Stdout.Write(append(status, '\n'))
				_, _ = os.Stderr.WriteString("diagnostics go to stderr\n")
				os.Exit(0)
			}
			if _, err := os.Stat(filepath.Join(dir, "bootstrap-incomplete")); err == nil &&
				len(os.Args) > 1 && os.Args[1] == "bootstrap-admin" && pw == "password=unset" {
				_, _ = os.Stderr.WriteString("no password: set TOKAMAK_LOCAL_USER_PASSWORD or pipe it on stdin\n")
				os.Exit(1)
			}
			os.Exit(0)
		}
		time.Sleep(time.Hour) // a migration stuck on a lock
		os.Exit(0)
	}
	if os.Getenv("LITE_TEST_LONG_LINE") == "1" {
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("x"), 2<<20))
		_, _ = os.Stdout.Write([]byte("\nafter\n"))
		_, _ = os.Stderr.Write([]byte("last words"))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestDatabaseComponentsAreEscaped(t *testing.T) {
	cfg, err := LoadConfig(env(map[string]string{
		"TOKAMAK_LITE_DB_HOST":     "lite-db",
		"TOKAMAK_LITE_DB_NAME":     "tokamak",
		"TOKAMAK_LITE_DB_USER":     "tokamak",
		"TOKAMAK_LITE_DB_PASSWORD": " p/a@s:s?#% ",
	}))
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(cfg.AuthDatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := u.User.Password()
	if u.Host != "lite-db:5432" || u.Path != "/tokamak" || u.User.Username() != "tokamak" || pw != " p/a@s:s?#% " || u.Query().Get("sslmode") != "disable" {
		t.Fatalf("dsn %q parsed as host %q path %q password %q", cfg.AuthDatabaseURL, u.Host, u.Path, pw)
	}
	// A full URL wins over components.
	cfg, err = LoadConfig(env(map[string]string{"TOKAMAK_LITE_DATABASE_URL": "postgres://a:b@x/y", "TOKAMAK_LITE_DB_HOST": "lite-db"}))
	if err != nil || cfg.AuthDatabaseURL != "postgres://a:b@x:5432/y" || cfg.CoreDatabaseURL != "postgres://a:b@x:5432/y" {
		t.Fatalf("url: %v %q", err, cfg.AuthDatabaseURL)
	}
	for name, m := range map[string]map[string]string{
		"no name":     {"TOKAMAK_LITE_DB_HOST": "h", "TOKAMAK_LITE_DB_USER": "u"},
		"bad port":    {"TOKAMAK_LITE_DB_HOST": "h", "TOKAMAK_LITE_DB_USER": "u", "TOKAMAK_LITE_DB_NAME": "d", "TOKAMAK_LITE_DB_PORT": "x"},
		"bad sslmode": {"TOKAMAK_LITE_DB_HOST": "h", "TOKAMAK_LITE_DB_USER": "u", "TOKAMAK_LITE_DB_NAME": "d", "TOKAMAK_LITE_DB_SSLMODE": "on"},
	} {
		if _, err := LoadConfig(env(m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDatabaseLogLineHasNoCredentials(t *testing.T) {
	got := describeDSN("postgres://u:userinfo-secret@db:6432/tokamak?sslmode=require&password=query-secret")
	if got != "host db port 6432 database tokamak" {
		t.Fatalf("got %q", got)
	}
}

func TestPublicURLsAreCanonicalOrigins(t *testing.T) {
	cfg := testConfig(t, map[string]string{
		"TOKAMAK_LITE_PUBLIC_URL":       "HTTPS://T.Example.COM:443/",
		"TOKAMAK_LITE_ADMIN_PUBLIC_URL": "https://admin.t.example.com:8443",
	})
	if cfg.PublicURL != "https://t.example.com" || cfg.AdminPublicURL != "https://admin.t.example.com:8443" || cfg.Environment != "prod" {
		t.Fatalf("%+v", cfg)
	}
	for name, extra := range map[string]map[string]string{
		"userinfo":           {"TOKAMAK_LITE_PUBLIC_URL": "https://user:pw@t.example.com"},
		"query":              {"TOKAMAK_LITE_PUBLIC_URL": "https://t.example.com?tenant=1"},
		"empty query":        {"TOKAMAK_LITE_PUBLIC_URL": "https://t.example.com?"},
		"fragment":           {"TOKAMAK_LITE_PUBLIC_URL": "https://t.example.com/#x"},
		"bad port":           {"TOKAMAK_LITE_PUBLIC_URL": "https://t.example.com:99999"},
		"same origin by 443": {"TOKAMAK_LITE_PUBLIC_URL": "https://t.example.com", "TOKAMAK_LITE_ADMIN_PUBLIC_URL": "https://T.example.com:443"},
		"same origin by 80":  {"TOKAMAK_LITE_PUBLIC_URL": "http://localhost", "TOKAMAK_LITE_ADMIN_PUBLIC_URL": "http://localhost:80/"},
		"bad trusted proxy":  {"TOKAMAK_LITE_TRUSTED_PROXIES": "10.0.0.0/33"},
		"same IPv6 origin":   {"TOKAMAK_LITE_PUBLIC_URL": "http://[::1]:8080", "TOKAMAK_LITE_ADMIN_PUBLIC_URL": "http://[0:0:0:0:0:0:0:1]:8080"},
		"IPv6 zone":          {"TOKAMAK_LITE_PUBLIC_URL": "http://[fe80::1%25eth0]:8080"},
		"IPv4-mapped IPv6":   {"TOKAMAK_LITE_PUBLIC_URL": "http://[::ffff:127.0.0.1]:8080"},
		"unicode host":       {"TOKAMAK_LITE_PUBLIC_URL": "https://bücher.example"},
		"IPv4 shorthand":     {"TOKAMAK_LITE_PUBLIC_URL": "http://127.1:8080"},
		"odd character":      {"TOKAMAK_LITE_PUBLIC_URL": "http://a%20b.example"},
	} {
		m := map[string]string{"TOKAMAK_LITE_DATABASE_URL": "postgres://u:p@db/x"}
		for k, v := range extra {
			m[k] = v
		}
		if _, err := LoadConfig(env(m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestOriginHostsAreCanonical(t *testing.T) {
	for raw, want := range map[string]string{
		"http://[0:0:0:0:0:0:0:1]:8080": "http://[::1]:8080",
		"http://[2001:DB8::0:1]":        "http://[2001:db8::1]",
		"http://127.0.0.1:80":           "http://127.0.0.1",
		"https://XN--BCHER-KVA.example": "https://xn--bcher-kva.example",
	} {
		got, err := canonicalOrigin(raw)
		if err != nil || got != want {
			t.Errorf("%s: got %q %v, want %q", raw, got, err, want)
		}
	}
	if _, err := canonicalOrigin("https://bücher.example"); err == nil || !strings.Contains(err.Error(), "punycode") {
		t.Fatalf("a Unicode host must be refused with a punycode hint: %v", err)
	}
}

func TestCoupledSettingsAreLauncherOwned(t *testing.T) {
	cfg := testConfig(t, nil)
	sec := testSecrets(t, cfg)
	parent := []string{
		"TOKAMAK_AUTH_DB_SCHEMA=elsewhere", "TOKAMAK_AUTH_ENCRYPTION_SECRET=" + strings.Repeat("e", 40),
		"TOKAMAK_AUTH_JWT_SIGNING_SECRET=" + strings.Repeat("j", 40),
		"TOKAMAK_CORE_AUTH_SERVICE_TOKEN=svc_other", "TOKAMAK_CORE_DB_SCHEMA=other",
		"TOKAMAK_CORE_MODEL_PROVIDER_SECRET=" + strings.Repeat("m", 40),
		"TOKAMAK_CORE_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY=" + strings.Repeat("k", 40),
		"TOKAMAK_GATEWAY_AUTHZ_DELEGATION_KEY_ID=other",
	}
	want := map[Service][]string{
		Auth:    {"TOKAMAK_AUTH_DB_SCHEMA", "TOKAMAK_AUTH_ENCRYPTION_SECRET", "TOKAMAK_AUTH_JWT_SIGNING_SECRET"},
		Core:    {"TOKAMAK_CORE_AUTH_SERVICE_TOKEN", "TOKAMAK_CORE_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY", "TOKAMAK_CORE_DB_SCHEMA", "TOKAMAK_CORE_MODEL_PROVIDER_SECRET"},
		Gateway: {"TOKAMAK_GATEWAY_AUTHZ_DELEGATION_KEY_ID"},
	}
	asMap := func(kvs []string) map[string]string {
		m := map[string]string{}
		for _, kv := range kvs {
			k, v, _ := strings.Cut(kv, "=")
			m[k] = v
		}
		return m
	}
	var authEnv map[string]string
	for svc, keys := range want {
		vars, ignored := Environ(svc, cfg, sec, parent)
		if strings.Join(ignored, ",") != strings.Join(keys, ",") {
			t.Errorf("%s ignored %v, want %v", svc, ignored, keys)
		}
		got := asMap(vars)
		for _, k := range keys {
			if got[k] != Defaults(svc, cfg, sec)[k] {
				t.Errorf("%s: %s took the operator value", svc, k)
			}
		}
		if svc == Auth {
			authEnv = got
		}
	}
	// Bootstrap and the user command see exactly what the auth service sees.
	local := asMap(LocalUserEnviron(cfg, sec, parent, nil))
	for _, k := range localUserKeys {
		if local[k] == "" || local[k] != authEnv[k] {
			t.Errorf("%s: auth-local-user %q, auth %q", k, local[k], authEnv[k])
		}
	}
	if Defaults(Core, cfg, sec)["TOKAMAK_CORE_AUTH_SERVICE_TOKEN"] != sec.ServiceToken {
		t.Error("core must present the token bootstrap seeds")
	}
}

func proxyHeaders(t *testing.T, trusted string, remote string, in http.Header) http.Header {
	t.Helper()
	var got http.Header
	var host string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, host = r.Header.Clone(), r.Host
	}))
	defer upstream.Close()
	prefixes, err := parsePrefixes(trusted)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://tokamak.example.com/v1/models", nil)
	req.RemoteAddr = remote
	for k, v := range in {
		req.Header[k] = v
	}
	NewGatewayProxy(upstream.URL, prefixes).ServeHTTP(httptest.NewRecorder(), req)
	if host != "tokamak.example.com" {
		t.Fatalf("public host lost: %q", host)
	}
	return got
}

func TestProxyReplacesUntrustedForwardingHeaders(t *testing.T) {
	spoofed := http.Header{
		"X-Forwarded-Proto": {"https"}, "X-Forwarded-Host": {"evil.example"},
		"X-Forwarded-For": {"1.2.3.4"}, "Forwarded": {"for=1.2.3.4;proto=https"},
		"X-Forwarded-Port": {"443"}, "X-Forwarded-Prefix": {"/admin"}, "X-Real-Ip": {"1.2.3.4"},
	}
	// No trusted proxies (the default), and a peer outside the list.
	for _, trusted := range []string{"", "10.0.0.0/8"} {
		got := proxyHeaders(t, trusted, "203.0.113.7:5555", spoofed)
		if got.Get("X-Forwarded-Proto") != "http" || got.Get("X-Forwarded-Host") != "tokamak.example.com" ||
			got.Get("X-Forwarded-For") != "203.0.113.7" || got.Get("Forwarded") != "" ||
			got.Get("X-Forwarded-Port") != "" || got.Get("X-Forwarded-Prefix") != "" || got.Get("X-Real-Ip") != "" {
			t.Fatalf("trusted %q: client headers reached the gateway: %v", trusted, got)
		}
	}
}

func TestProxyKeepsTheChainOfATrustedProxy(t *testing.T) {
	got := proxyHeaders(t, "10.0.0.0/8, 192.0.2.1", "10.1.2.3:5555", http.Header{
		"X-Forwarded-Proto": {"https"}, "X-Forwarded-Host": {"tokamak.example.com"},
		"X-Forwarded-For": {"198.51.100.9"}, "Forwarded": {"for=1.2.3.4"},
		"X-Forwarded-Port": {"443"}, "X-Forwarded-Prefix": {"/admin"}, "X-Real-Ip": {"198.51.100.9"},
	})
	if got.Get("X-Forwarded-Proto") != "https" || got.Get("X-Forwarded-Host") != "tokamak.example.com" ||
		got.Get("X-Forwarded-For") != "198.51.100.9, 10.1.2.3" || got.Get("Forwarded") != "" ||
		got.Get("X-Forwarded-Port") != "" || got.Get("X-Forwarded-Prefix") != "" || got.Get("X-Real-Ip") != "" {
		t.Fatalf("trusted proxy headers: %v", got)
	}
	// A trusted peer that sends nothing gets the connection's own values.
	got = proxyHeaders(t, "10.0.0.0/8", "10.1.2.3:5555", nil)
	if got.Get("X-Forwarded-Proto") != "http" || got.Get("X-Forwarded-For") != "10.1.2.3" {
		t.Fatalf("trusted peer without headers: %v", got)
	}
}

func TestSecretsInitializationIsSerialized(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets", "lite.env")
	const n = 8
	results := make([]Secrets, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = loadSecretsFresh(path, env(nil))
		}(i)
	}
	wg.Wait()
	for i := range results {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if results[i] != results[0] {
			t.Fatal("concurrent first boots invented different secrets")
		}
	}
	stored, err := ReadSecrets(path, env(nil))
	if err != nil || stored != results[0] {
		t.Fatalf("file holds other secrets: %v", err)
	}
	release, err := lockFile(path + ".lock")
	if err != nil {
		t.Fatalf("the lock must be released: %v", err)
	}
	release()
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*.tmp"))
	if len(leftovers) != 0 {
		t.Fatalf("temporary files left: %v", leftovers)
	}
}

func TestSecretsLockIsHeldByTheKernelAndNeverDeleted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lite.env")
	release, err := lockFile(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	oldWait := lockWait
	lockWait = 200 * time.Millisecond
	defer func() { lockWait = oldWait }()
	if _, err := loadSecretsFresh(path, env(nil)); err == nil {
		t.Fatal("a held lock must not be ignored")
	}
	release()
	if _, err := os.Stat(path + ".lock"); err != nil {
		t.Fatal("the lock file is stable: releasing closes the descriptor, never deletes the file")
	}
	// A lock file left by a crashed process holds no lock.
	if _, err := loadSecretsFresh(path, env(nil)); err != nil {
		t.Fatalf("an unheld lock file must not block: %v", err)
	}
}

func TestUserCommandSecretsAreNeverGenerated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lite.env")
	if _, err := ReadSecrets(path, env(nil)); err == nil || !strings.Contains(err.Error(), "start Tokamak Lite once") {
		t.Fatalf("missing secrets: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("ReadSecrets must not create the secrets file")
	}
	if err := os.WriteFile(path, []byte("TOKAMAK_LITE_JWT_SIGNING_SECRET="+strings.Repeat("a", 64)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSecrets(path, env(nil)); err == nil {
		t.Fatal("an incomplete secrets file is an error, not a reason to generate")
	}
}

func TestChildOutputWithAHugeLineIsDrained(t *testing.T) {
	var out bytes.Buffer
	var mu sync.Mutex
	w := NewLineWriter("core", &out, &mu)
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "LITE_TEST_LONG_LINE=1")
	cmd.Stdout, cmd.Stderr = w, w
	done := make(chan error, 1)
	go func() { done <- cmd.Run() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the child blocked on its output")
	}
	w.Flush()
	got := out.String()
	want := `{"level":"warn","service":"core","message":"tokamak-lite: dropped oversized log line","bytes":2097152}` + "\nafter\nlast words\n"
	if got != want {
		t.Fatalf("output %d bytes, head %q", len(got), got[:min(len(got), 200)])
	}
}

func TestInterleavedChildrenKeepWholeRecords(t *testing.T) {
	var out bytes.Buffer
	var mu sync.Mutex
	core := NewLineWriter("core", &out, &mu)
	auth := NewLineWriter("auth", &out, &mu)
	big := `{"msg":"` + strings.Repeat("x", maxLine) + `"}`
	small := func(i int) []byte { return []byte(`{"msg":"auth ` + strconv.Itoa(i) + `"}` + "\n") }
	// Core's oversized record arrives in pieces while auth logs between them.
	_, _ = core.Write([]byte(`{"msg":"core before"}` + "\n" + big[:1000]))
	_, _ = auth.Write(small(1))
	_, _ = core.Write([]byte(big[1000 : maxLine/2]))
	_, _ = auth.Write(small(2)[:5])
	_, _ = core.Write([]byte(big[maxLine/2:]))
	_, _ = auth.Write(small(2)[5:])
	_, _ = core.Write([]byte("\n" + `{"msg":"core after"}` + "\n"))
	// And concurrently, in small chunks, as exec's copy goroutines would.
	var wg sync.WaitGroup
	for _, w := range []*LineWriter{core, auth} {
		wg.Add(1)
		go func(w *LineWriter) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				rec := small(i)
				if i%10 == 0 {
					rec = []byte(big + "\n")
				}
				for len(rec) > 0 {
					n := min(len(rec), 4096)
					_, _ = w.Write(rec[:n])
					rec = rec[n:]
				}
			}
		}(w)
	}
	wg.Wait()
	core.Flush()
	auth.Flush()
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	notices := 0
	for _, line := range lines {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unparseable line %q: %v", line[:min(len(line), 120)], err)
		}
		if rec["message"] == "tokamak-lite: dropped oversized log line" {
			notices++
		}
	}
	// 5 sequential lines (core before, auth 1, the notice, auth 2, core
	// after) + 100 concurrent records, 10 of them replaced by notices.
	if notices != 1+2*5 || len(lines) != 5+2*50 {
		t.Fatalf("%d lines, %d notices", len(lines), notices)
	}
}

func TestBootstrapHonorsTheStartTimeout(t *testing.T) {
	bin := t.TempDir()
	self, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	name := "auth-local-user"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(filepath.Join(bin, name), self, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t, map[string]string{"TOKAMAK_LITE_BIN_DIR": bin, "TOKAMAK_LITE_START_TIMEOUT": "1s"})
	sup := NewSupervisor(cfg, testSecrets(t, cfg), log.New(io.Discard, "", 0), io.Discard)
	start := time.Now()
	err = sup.Bootstrap(context.Background())
	if err == nil || !strings.Contains(err.Error(), "TOKAMAK_LITE_START_TIMEOUT") {
		t.Fatalf("err %v", err)
	}
	if elapsed := time.Since(start); elapsed > 15*time.Second {
		t.Fatalf("a hung migration held bootstrap for %s", elapsed)
	}
}

// fakeAuthLocalUser copies the test binary into a bin directory as an
// auth-local-user that records its arguments and succeeds.
func fakeAuthLocalUser(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	self, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	name := "auth-local-user"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(filepath.Join(bin, name), self, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "record"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestFirstOwnerWithOnlyTheEmail(t *testing.T) {
	bin := fakeAuthLocalUser(t)
	cfg := testConfig(t, map[string]string{"TOKAMAK_LITE_BIN_DIR": bin, "TOKAMAK_LITE_ADMIN_EMAIL": "owner@example.com"})
	sec := testSecrets(t, cfg)
	boot := func(cfg Config) (string, error) {
		_ = os.Remove(filepath.Join(bin, "calls.log"))
		err := NewSupervisor(cfg, sec, log.New(io.Discard, "", 0), io.Discard).Bootstrap(context.Background())
		calls, _ := os.ReadFile(filepath.Join(bin, "calls.log"))
		return string(calls), err
	}

	// Initialized database: bootstrap-admin, asked without a password,
	// finds its completion record and succeeds, so the restart works.
	calls, err := boot(cfg)
	if err != nil || !strings.Contains(calls, "bootstrap-admin --email owner@example.com --name Administrator password=unset") {
		t.Fatalf("restart with only the email: %v, calls %q", err, calls)
	}

	// Fresh database: the same partial pair is refused, not started without an owner.
	if err := os.WriteFile(filepath.Join(bin, "bootstrap-incomplete"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := boot(cfg); err == nil || !strings.Contains(err.Error(), "TOKAMAK_LITE_ADMIN_PASSWORD is empty") {
		t.Fatalf("fresh install with only the email: %v", err)
	}

	// With the password, the fresh install bootstraps.
	cfg.AdminPassword = "a long password"
	if calls, err := boot(cfg); err != nil || !strings.Contains(calls, "bootstrap-admin --email owner@example.com --name Administrator password=set") {
		t.Fatalf("fresh install with both: %v, calls %q", err, calls)
	}

	// No email: no bootstrap at all.
	cfg.AdminEmail, cfg.AdminPassword = "", ""
	if calls, err := boot(cfg); err != nil || strings.Contains(calls, "bootstrap-admin") {
		t.Fatalf("no email: %v, calls %q", err, calls)
	}

	// A password without an email is not a configuration error (it must not
	// block a restart or the user command); Bootstrap judges it.
	if _, err := LoadConfig(env(map[string]string{"TOKAMAK_LITE_DATABASE_URL": "postgres://u:p@db/x", "TOKAMAK_LITE_ADMIN_PASSWORD": "x"})); err != nil {
		t.Fatal(err)
	}
}

func TestPasswordWithoutEmail(t *testing.T) {
	bin := fakeAuthLocalUser(t)
	cfg := testConfig(t, map[string]string{"TOKAMAK_LITE_BIN_DIR": bin, "TOKAMAK_LITE_ADMIN_PASSWORD": "a long password"})
	sec := testSecrets(t, cfg)
	boot := func(status string) (string, string, error) {
		if err := os.WriteFile(filepath.Join(bin, "status"), []byte(status), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(bin, "calls.log"))
		var logs bytes.Buffer
		err := NewSupervisor(cfg, sec, log.New(&logs, "", 0), io.Discard).Bootstrap(context.Background())
		calls, _ := os.ReadFile(filepath.Join(bin, "calls.log"))
		return string(calls), logs.String(), err
	}
	// Not bootstrapped: refused on the first start and on every automatic
	// retry (the secrets file published by the first attempt changes nothing).
	for attempt := 1; attempt <= 2; attempt++ {
		for _, status := range []string{"none", "pending owner@example.com"} {
			calls, _, err := boot(status)
			if err == nil || !strings.Contains(err.Error(), "without TOKAMAK_LITE_ADMIN_EMAIL") || !strings.Contains(calls, "bootstrap-status") {
				t.Fatalf("attempt %d, status %q: %v (calls %q)", attempt, status, err, calls)
			}
		}
	}
	// Bootstrapped earlier: the leftover password is ignored with a warning.
	calls, logs, err := boot("complete")
	if err != nil || strings.Contains(calls, "bootstrap-admin") || !strings.Contains(logs, "ignoring TOKAMAK_LITE_ADMIN_PASSWORD") {
		t.Fatalf("complete: %v, calls %q, logs %q", err, calls, logs)
	}
	// An answer outside the contract is an error, not a guess.
	if _, _, err := boot("maybe"); err == nil || !strings.Contains(err.Error(), "unexpected answer") {
		t.Fatalf("unexpected status: %v", err)
	}
	// With an email, bootstrap-status is not consulted.
	cfg.AdminEmail = "owner@example.com"
	if calls, _, err := boot("none"); err != nil || strings.Contains(calls, "bootstrap-status") || !strings.Contains(calls, "bootstrap-admin") {
		t.Fatalf("with an email: %v, calls %q", err, calls)
	}
}

func TestExistingSecretsAreMadeDurableBeforeUse(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(data, "secrets", "lite.env")
	if _, err := loadSecretsFresh(path, env(nil)); err != nil {
		t.Fatal(err)
	}
	var synced []string
	fail := false
	old := syncDirFn
	syncDirFn = func(dir string) error {
		synced = append(synced, dir)
		if fail {
			return errors.New("injected sync failure")
		}
		return nil
	}
	defer func() { syncDirFn = old }()
	// A restart against an existing (possibly not yet durable) file syncs
	// the secrets directory, the data directory and the data directory's parent.
	if _, err := loadSecretsFresh(path, env(nil)); err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(data, "secrets"), data, filepath.Dir(data)}
	if strings.Join(synced, "|") != strings.Join(want, "|") {
		t.Fatalf("synced %v, want %v", synced, want)
	}
	// A failed sync stops startup before the keys are used.
	fail = true
	if _, err := loadSecretsFresh(path, env(nil)); err == nil || !strings.Contains(err.Error(), "injected sync failure") {
		t.Fatalf("sync failure: %v", err)
	}
}

func TestInconsistentDelegationKeyIsRefused(t *testing.T) {
	ext := externalSecrets(t)
	raw, _ := base64.StdEncoding.DecodeString(ext["TOKAMAK_LITE_DELEGATION_PRIVATE_KEY"])
	raw[ed25519.SeedSize] ^= 0xff // corrupt the public half
	ext["TOKAMAK_LITE_DELEGATION_PRIVATE_KEY"] = base64.StdEncoding.EncodeToString(raw)
	if _, err := loadSecretsFresh(filepath.Join(t.TempDir(), "lite.env"), env(ext)); err == nil {
		t.Fatal("a public half that does not match the seed was accepted")
	}
	random := make([]byte, ed25519.PrivateKeySize)
	for i := range random {
		random[i] = byte(i * 7)
	}
	ext["TOKAMAK_LITE_DELEGATION_PRIVATE_KEY"] = base64.StdEncoding.EncodeToString(random)
	if _, err := loadSecretsFresh(filepath.Join(t.TempDir(), "lite.env"), env(ext)); err == nil {
		t.Fatal("64 arbitrary bytes were accepted as a key")
	}
}

func TestExistingSecretsAreNeverRegenerated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets", "lite.env")
	first, err := loadSecretsFresh(path, env(nil))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	var kept []string
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "TOKAMAK_LITE_MODEL_PROVIDER_SECRET=") && !strings.HasPrefix(line, "TOKAMAK_LITE_POOL_ENCRYPTION_KEY=") {
			kept = append(kept, line)
		}
	}
	partial := []byte(strings.Join(kept, "\n"))
	if err := os.WriteFile(path, partial, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = loadSecretsFresh(path, env(nil))
	if err == nil || !strings.Contains(err.Error(), "TOKAMAK_LITE_MODEL_PROVIDER_SECRET, TOKAMAK_LITE_POOL_ENCRYPTION_KEY") {
		t.Fatalf("a partial secrets file must fail, naming the missing keys: %v", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(after, partial) {
		t.Fatal("a failed load must not modify the secrets file")
	}
	// Supplying the missing keys from the environment is enough, and still
	// leaves the file alone.
	s, err := loadSecretsFresh(path, env(map[string]string{
		"TOKAMAK_LITE_MODEL_PROVIDER_SECRET": first.ModelProviderSecret,
		"TOKAMAK_LITE_POOL_ENCRYPTION_KEY":   first.PoolEncryptionKey,
	}))
	if err != nil || s != first {
		t.Fatalf("env overrides complete the set: %v", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(after, partial) {
		t.Fatal("an existing secrets file is never rewritten")
	}
}

func TestAdminEmailIsNotAnAuthAllowlist(t *testing.T) {
	cfg := testConfig(t, map[string]string{"TOKAMAK_LITE_ADMIN_EMAIL": "owner@example.com", "TOKAMAK_LITE_ADMIN_PASSWORD": "a long password"})
	sec := testSecrets(t, cfg)
	for _, svc := range []Service{Gateway, Core, Auth} {
		vars, _ := Environ(svc, cfg, sec, nil)
		for _, kv := range vars {
			if strings.Contains(kv, "SYSTEM_ADMIN_EMAIL") || strings.Contains(kv, "owner@example.com") {
				t.Errorf("%s receives %s", svc, kv)
			}
		}
	}
}

// externalSecrets supplies every secret through its TOKAMAK_LITE_* name.
func externalSecrets(t *testing.T) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, spec := range secretSpecs {
		v, err := spec.gen()
		if err != nil {
			t.Fatal(err)
		}
		m[spec.name] = v
	}
	return m
}

func TestAllExternalSecretsStillMarkTheInstallInitialized(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets", "lite.env")
	ext := externalSecrets(t)
	first, err := loadSecretsFresh(path, env(ext))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("a fresh install must publish lite.env even with nothing generated: %v", err)
	}
	if strings.Contains(string(raw), "TOKAMAK_LITE_") {
		t.Fatalf("external secrets must not be copied into the file: %q", raw)
	}
	// The user command works against the initialized install.
	if s, err := ReadSecrets(path, env(ext)); err != nil || s != first {
		t.Fatalf("ReadSecrets after an all-external first boot: %v", err)
	}
	// A restart that loses one external key fails instead of generating one.
	delete(ext, "TOKAMAK_LITE_MODEL_PROVIDER_SECRET")
	if _, err := loadSecretsFresh(path, env(ext)); err == nil || !strings.Contains(err.Error(), "TOKAMAK_LITE_MODEL_PROVIDER_SECRET") {
		t.Fatalf("a missing external key must fail: %v", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(after, raw) {
		t.Fatal("the failed restart must leave lite.env alone")
	}
}

func TestTheDataDirectoryMustAlreadyExist(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "instance", "data")
	path := filepath.Join(data, "secrets", "lite.env")
	if _, err := loadSecretsFresh(path, env(nil)); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("a missing data directory must be refused: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "instance")); !os.IsNotExist(err) {
		t.Fatal("Lite must not create the data directory or its ancestors")
	}
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	// Only the secrets directory below it is created, and the syncs cover
	// it, the data directory and the data directory's parent.
	var synced []string
	old := syncDirFn
	syncDirFn = func(dir string) error { synced = append(synced, dir); return nil }
	defer func() { syncDirFn = old }()
	if _, err := loadSecretsFresh(path, env(nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(synced, "|")
	for _, d := range []string{filepath.Join(data, "secrets"), data, filepath.Dir(data)} {
		if !strings.Contains(got, d) {
			t.Fatalf("%s not synced: %v", d, synced)
		}
	}
	if strings.Contains(got, root+"|") || strings.HasSuffix(got, root) {
		t.Fatalf("nothing above the data directory's parent is synced: %v", synced)
	}
}

func TestMkdirDurable(t *testing.T) {
	root := t.TempDir()
	if err := mkdirDurable(filepath.Join(root, "a", "b")); err != nil {
		t.Fatal(err)
	}
	if err := mkdirDurable(filepath.Join(root, "a", "b")); err != nil {
		t.Fatal("an existing directory is fine:", err)
	}
	file := filepath.Join(root, "plain")
	_ = os.WriteFile(file, nil, 0o600)
	if err := mkdirDurable(filepath.Join(file, "sub")); err == nil {
		t.Fatal("a file in the path must be refused")
	}
}

func TestConfiguredPathsAreAbsolute(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	cfg := testConfig(t, map[string]string{"TOKAMAK_LITE_DATA_DIR": filepath.Join("rel", "data"), "TOKAMAK_LITE_BIN_DIR": "bin"})
	if cfg.DataDir != filepath.Join(work, "rel", "data") || cfg.BinDir != filepath.Join(work, "bin") {
		t.Fatalf("data %q bin %q", cfg.DataDir, cfg.BinDir)
	}
	for _, p := range []string{cfg.WebRoot, cfg.AdminRoot, cfg.DocsRoot, cfg.SecretsPath()} {
		if !filepath.IsAbs(p) || !strings.HasPrefix(p, work) {
			t.Errorf("%q is not absolute under the working directory", p)
		}
	}
	// Core runs with BinDir as its working directory, so what it is handed
	// must not depend on that.
	for k, v := range Defaults(Core, cfg, Secrets{}) {
		if strings.HasSuffix(k, "_PATH") || strings.HasSuffix(k, "_DIR") {
			if !filepath.IsAbs(v) || !strings.HasPrefix(v, cfg.DataDir) {
				t.Errorf("%s=%q is not under the absolute data directory", k, v)
			}
		}
	}
}

func TestListenersShutDownTogether(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	customer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release // a long inference stream
	})}
	admin := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})}
	listen := func(srv *http.Server) string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = srv.Serve(ln) }()
		return ln.Addr().String()
	}
	customerAddr, adminAddr := listen(customer), listen(admin)
	go func() {
		resp, err := http.Get("http://" + customerAddr + "/stream")
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		// The customer server comes first, as in main: with sequential
		// shutdowns the admin listener would keep accepting until it drained.
		ShutdownServers(ctx, []*http.Server{customer, admin})
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", adminAddr, 200*time.Millisecond)
		if err != nil {
			break // the admin listener is closed while the stream still drains
		}
		_ = conn.Close()
		if time.Now().After(deadline) {
			t.Fatal("the admin listener kept accepting while the customer stream drained")
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case <-done:
		t.Fatal("shutdown returned before the customer stream finished")
	default:
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not return once both servers drained")
	}
}

func TestMissingSecretsAreGeneratedOnlyForANewDatabase(t *testing.T) {
	bin := fakeAuthLocalUser(t)
	cfg := testConfig(t, map[string]string{"TOKAMAK_LITE_BIN_DIR": bin, "TOKAMAK_LITE_START_TIMEOUT": "3s"})
	old := dbRetryInterval
	dbRetryInterval = 50 * time.Millisecond
	defer func() { dbRetryInterval = old }()
	check := func(install, fails string) (string, error) {
		for name, content := range map[string]string{"install": install, "install-fails": fails} {
			_ = os.Remove(filepath.Join(bin, name))
			if content != "" {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		_ = os.Remove(filepath.Join(bin, "calls.log"))
		err := RequireFreshInstall(context.Background(), cfg, log.New(io.Discard, "", 0))
		calls, _ := os.ReadFile(filepath.Join(bin, "calls.log"))
		return string(calls), err
	}

	// A database that already belongs to an install: refused, with recovery steps.
	if _, err := check("initialized", ""); err == nil || !strings.Contains(err.Error(), "Restore lite.env") {
		t.Fatalf("initialized database: %v", err)
	}
	// A new database, reached after the database comes up: allowed. The
	// probe gets the database settings only, not the encryption secret.
	calls, err := check("fresh", "2")
	if err != nil || strings.Count(calls, "install-status") != 3 || strings.Contains(calls, "enc=set") {
		t.Fatalf("fresh database after retries: %v, calls %q", err, calls)
	}
	// A database that never answers: bounded by the start timeout.
	start := time.Now()
	if _, err := check("fresh", "1000000"); err == nil || !strings.Contains(err.Error(), "TOKAMAK_LITE_START_TIMEOUT") {
		t.Fatalf("unreachable database: %v", err)
	}
	if time.Since(start) > 15*time.Second {
		t.Fatal("the probe ignored the start timeout")
	}
	if _, err := check("maybe", ""); err == nil || !strings.Contains(err.Error(), "unexpected answer") {
		t.Fatalf("unexpected answer: %v", err)
	}

}

// loadSecretsFresh is LoadSecrets against a database confirmed new.
func loadSecretsFresh(path string, getenv func(string) string) (Secrets, error) {
	return LoadSecrets(path, getenv, func() error { return nil })
}

func TestTheDatabaseCheckRunsUnderTheLockOnlyBeforeGenerating(t *testing.T) {
	data := t.TempDir()
	path := filepath.Join(data, "secrets", "lite.env")
	initialized := errors.New("initialized")
	calls := 0
	checker := func(err error) func() error {
		return func() error {
			calls++
			// The lock is held while the check runs.
			if release, lerr := lockFile(path + ".lock"); lerr == nil {
				release()
				t.Error("the database check ran without the secrets lock")
			}
			return err
		}
	}
	oldWait := lockWait
	lockWait = 100 * time.Millisecond
	defer func() { lockWait = oldWait }()

	// No lite.env: an initialized database is refused and nothing is written.
	if _, err := LoadSecrets(path, env(nil), checker(initialized)); !errors.Is(err, initialized) {
		t.Fatalf("initialized database: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("no keys may be written for an initialized database")
	}
	// No check given: generation is refused.
	if _, err := LoadSecrets(path, env(nil), nil); err == nil {
		t.Fatal("generation without a database check was allowed")
	}
	// A fresh database: generated.
	first, err := LoadSecrets(path, env(nil), checker(nil))
	if err != nil || calls != 2 {
		t.Fatalf("fresh database: %v (checks %d)", err, calls)
	}
	// lite.env exists: no check, no generation.
	if s, err := LoadSecrets(path, env(nil), checker(initialized)); err != nil || s != first || calls != 2 {
		t.Fatalf("existing lite.env: %v (checks %d)", err, calls)
	}
	// lite.env removed after an earlier start (or between a preliminary look
	// and this load): the decision is made here, under the lock, and refused.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSecrets(path, env(nil), checker(initialized)); !errors.Is(err, initialized) || calls != 3 {
		t.Fatalf("removed lite.env: %v (checks %d)", err, calls)
	}
	// Every secret external: nothing to generate, so no check.
	if _, err := LoadSecrets(filepath.Join(t.TempDir(), "lite.env"), env(externalSecrets(t)), checker(initialized)); err != nil || calls != 3 {
		t.Fatalf("all-external secrets: %v (checks %d)", err, calls)
	}
}

func TestStaticFilesCannotEscapeThroughSymlinks(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, docs := t.TempDir(), t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "index.html"), []byte("APP"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "inside.txt"), []byte("INSIDE"), 0o644)
	links := map[string]string{
		filepath.Join(root, "leak.txt"):      filepath.Join(outside, "secret.txt"),
		filepath.Join(root, "leakdir"):       outside,
		filepath.Join(docs, "leak.html"):     filepath.Join(outside, "secret.txt"),
		filepath.Join(root, "alias.txt"):     "inside.txt",                      // relative, stays inside
		filepath.Join(root, "abs-alias.txt"): filepath.Join(root, "inside.txt"), // absolute: os.Root refuses it
		filepath.Join(root, "relative.txt"):  filepath.Join("..", filepath.Base(outside), "secret.txt"),
		filepath.Join(root, "devnull-alias"): os.DevNull,
	}
	for link, target := range links {
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable here: %v", err)
		}
	}
	h, err := WebSite(root, docs).Handler(http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	closeSite(t, h)
	for path, want := range map[string]string{
		"/inside.txt":         "INSIDE",
		"/alias.txt":          "INSIDE",
		"/abs-alias.txt":      "APP",
		"/leak.txt":           "APP", // refused: falls back to the app
		"/leakdir/secret.txt": "APP",
		"/relative.txt":       "APP",
		"/devnull-alias":      "APP",
		"/docs/leak":          "404 page not found\n",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if got := rec.Body.String(); got != want || strings.Contains(got, "SECRET") {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
}

func TestKeyringFingerprint(t *testing.T) {
	ext := externalSecrets(t)
	a, err := loadSecretsFresh(filepath.Join(t.TempDir(), "lite.env"), env(ext))
	if err != nil {
		t.Fatal(err)
	}
	fp := a.Fingerprint()
	if len(fp) != 64 || fp != a.Fingerprint() {
		t.Fatalf("fingerprint %q is not a stable SHA-256", fp)
	}
	for _, spec := range secretSpecs {
		if strings.Contains(fp, *spec.get(&a)) {
			t.Fatal("the fingerprint must not contain a secret")
		}
		b := a
		*spec.get(&b) += "x"
		if b.Fingerprint() == fp {
			t.Errorf("changing %s does not change the fingerprint", spec.name)
		}
	}
}

func TestTwoKeyringsCannotShareOneDatabase(t *testing.T) {
	bin := fakeAuthLocalUser(t) // one "database" for both launchers
	first := testConfig(t, map[string]string{"TOKAMAK_LITE_BIN_DIR": bin})
	second := testConfig(t, map[string]string{"TOKAMAK_LITE_BIN_DIR": bin}) // its own data dir
	firstSec, secondSec := testSecrets(t, first), testSecrets(t, second)
	boot := func(cfg Config, sec Secrets) error {
		return NewSupervisor(cfg, sec, log.New(io.Discard, "", 0), io.Discard).Bootstrap(context.Background())
	}
	if err := boot(first, firstSec); err != nil {
		t.Fatalf("first launcher claims the database: %v", err)
	}
	if err := boot(first, firstSec); err != nil {
		t.Fatalf("the same keyring restarts: %v", err)
	}
	err := boot(second, secondSec)
	if err == nil || !strings.Contains(err.Error(), "different set of secrets") {
		t.Fatalf("a second keyring against the same database: %v", err)
	}
	calls, _ := os.ReadFile(filepath.Join(bin, "calls.log"))
	if strings.Count(string(calls), "seed-service-token") != 2 {
		t.Fatalf("the refused launcher must stop before seeding anything: %q", calls)
	}
	for _, spec := range secretSpecs {
		if strings.Contains(err.Error(), *spec.get(&secondSec)) {
			t.Fatal("the error must not reveal a secret")
		}
	}
	_ = os.WriteFile(filepath.Join(bin, "keyring"), []byte("force-answer-maybe"), 0o600)
	if err := boot(first, firstSec); err == nil || !strings.Contains(err.Error(), "unexpected answer") {
		t.Fatalf("unexpected answer: %v", err)
	}
}

func TestDefaultOriginsFollowTheListenerPorts(t *testing.T) {
	cfg := testConfig(t, map[string]string{"TOKAMAK_LITE_WEB_PORT": "9080", "TOKAMAK_LITE_ADMIN_PORT": "9081"})
	if cfg.PublicURL != "http://localhost:9080" || cfg.AdminPublicURL != "http://localhost:9081" {
		t.Fatalf("%s %s", cfg.PublicURL, cfg.AdminPublicURL)
	}
	cfg = testConfig(t, map[string]string{"TOKAMAK_LITE_WEB_PORT": "9080", "TOKAMAK_LITE_PUBLIC_URL": "https://t.example.com", "TOKAMAK_LITE_ADMIN_PUBLIC_URL": "https://admin.t.example.com"})
	if cfg.PublicURL != "https://t.example.com" || cfg.AdminPublicURL != "https://admin.t.example.com" {
		t.Fatalf("explicit URLs win: %s %s", cfg.PublicURL, cfg.AdminPublicURL)
	}
}

func TestMissingSiteDirectoriesFailStartup(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-app")
	if _, err := AdminSite(missing).Handler(http.NotFoundHandler()); err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("missing app directory: %v", err)
	}
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "index.html"), []byte("APP"), 0o644)
	missingDocs := filepath.Join(t.TempDir(), "no-such-docs")
	if _, err := WebSite(root, missingDocs).Handler(http.NotFoundHandler()); err == nil || !strings.Contains(err.Error(), missingDocs) {
		t.Fatalf("missing docs directory: %v", err)
	}
}

func TestSecretsMustSuitTheirConsumers(t *testing.T) {
	valid := "svc_lite_" + strings.Repeat("a", 40)
	for name, token := range map[string]string{
		"space":     "svc_lite_ " + strings.Repeat("a", 40),
		"control":   "svc_lite_" + strings.Repeat("a", 20) + string(rune(7)) + strings.Repeat("a", 20),
		"non-ASCII": "svc_lite_" + strings.Repeat("a", 30) + "é",
		"too long":  strings.Repeat("a", maxSecretLength+1),
		"too short": "short",
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, "secrets", "lite.env")
		ext := externalSecrets(t)
		ext["TOKAMAK_LITE_SERVICE_TOKEN"] = token
		if _, err := loadSecretsFresh(path, env(ext)); err == nil || !strings.Contains(err.Error(), "TOKAMAK_LITE_SERVICE_TOKEN") {
			t.Errorf("%s: accepted: %v", name, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s: lite.env was published before validation", name)
		}
		// The corrected retry succeeds.
		ext["TOKAMAK_LITE_SERVICE_TOKEN"] = valid
		if _, err := loadSecretsFresh(path, env(ext)); err != nil {
			t.Errorf("%s: corrected retry: %v", name, err)
		}
	}
	ext := externalSecrets(t)
	ext["TOKAMAK_LITE_JWT_SIGNING_SECRET"] = strings.Repeat("a", 20) + " " + strings.Repeat("a", 20)
	if _, err := loadSecretsFresh(filepath.Join(t.TempDir(), "lite.env"), env(ext)); err == nil {
		t.Error("a signing secret with a space was accepted")
	}
}

func TestAnInvalidFirstBootSecretNeverClaimsTheDatabase(t *testing.T) {
	bin := fakeAuthLocalUser(t)
	cfg := testConfig(t, map[string]string{"TOKAMAK_LITE_BIN_DIR": bin})
	ext := externalSecrets(t)
	ext["TOKAMAK_LITE_SERVICE_TOKEN"] = "svc lite token with spaces in it, quite long"
	// main stops when LoadSecrets fails, before Bootstrap could claim.
	if _, err := loadSecretsFresh(cfg.SecretsPath(), env(ext)); err == nil {
		t.Fatal("invalid token accepted")
	}
	if _, err := os.Stat(filepath.Join(bin, "keyring")); !os.IsNotExist(err) {
		t.Fatal("the database was claimed")
	}
	ext["TOKAMAK_LITE_SERVICE_TOKEN"] = "svc_lite_" + strings.Repeat("b", 40)
	sec, err := loadSecretsFresh(cfg.SecretsPath(), env(ext))
	if err != nil {
		t.Fatal(err)
	}
	if err := NewSupervisor(cfg, sec, log.New(io.Discard, "", 0), io.Discard).Bootstrap(context.Background()); err != nil {
		t.Fatalf("corrected retry: %v", err)
	}
	if claimed, _ := os.ReadFile(filepath.Join(bin, "keyring")); string(claimed) != sec.Fingerprint() {
		t.Fatal("the corrected keyring must be the one claimed")
	}
}

func TestUserCommandRequiresTheMatchingKeyring(t *testing.T) {
	bin := fakeAuthLocalUser(t)
	cfg := testConfig(t, map[string]string{"TOKAMAK_LITE_BIN_DIR": bin})
	sec := testSecrets(t, cfg)
	run := func() (string, error) {
		_ = os.Remove(filepath.Join(bin, "calls.log"))
		err := RunUserCommand(context.Background(), cfg, sec, []string{"set-password", "--email", "a@example.com"}, "a long password", nil, io.Discard, io.Discard)
		calls, _ := os.ReadFile(filepath.Join(bin, "calls.log"))
		return string(calls), err
	}
	// No claim yet: refused, and nothing is claimed.
	calls, err := run()
	if err == nil || !strings.Contains(err.Error(), "not been claimed") || strings.Contains(calls, "set-password") || strings.Contains(calls, "claim-keyring") {
		t.Fatalf("unclaimed: %v, calls %q", err, calls)
	}
	if _, err := os.Stat(filepath.Join(bin, "keyring")); !os.IsNotExist(err) {
		t.Fatal("the user command must never claim the database")
	}
	// Another install's keyring: refused.
	_ = os.WriteFile(filepath.Join(bin, "keyring"), []byte("someone-else"), 0o600)
	calls, err = run()
	if err == nil || !strings.Contains(err.Error(), "different set of secrets") || strings.Contains(calls, "set-password") {
		t.Fatalf("mismatch: %v, calls %q", err, calls)
	}
	// This install's keyring: forwarded.
	_ = os.WriteFile(filepath.Join(bin, "keyring"), []byte(sec.Fingerprint()), 0o600)
	calls, err = run()
	if err != nil || !strings.Contains(calls, "set-password --email a@example.com password=set") {
		t.Fatalf("match: %v, calls %q", err, calls)
	}
}

func TestOnlyAnEmptySecretIsAbsent(t *testing.T) {
	for name, value := range map[string]string{"spaces": "   ", "tab": "\t", "padded": " " + strings.Repeat("a", 40) + " "} {
		path := filepath.Join(t.TempDir(), "secrets", "lite.env")
		ext := externalSecrets(t)
		ext["TOKAMAK_LITE_MODEL_PROVIDER_SECRET"] = value
		if _, err := loadSecretsFresh(path, env(ext)); err == nil || !strings.Contains(err.Error(), "TOKAMAK_LITE_MODEL_PROVIDER_SECRET") {
			t.Errorf("%s: accepted (or a key was generated in its place): %v", name, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s: lite.env was published", name)
		}
	}
}

func TestServiceTokenIsABearerToken68(t *testing.T) {
	for _, tok := range []string{"svc_lite_" + strings.Repeat("a", 30) + ",x", "svc_lite_" + strings.Repeat("a", 30) + `"x"`, "svc_lite_" + strings.Repeat("a", 30) + ";x", "svc_lite_" + strings.Repeat("a", 30) + "=x"} {
		bin := fakeAuthLocalUser(t)
		cfg := testConfig(t, map[string]string{"TOKAMAK_LITE_BIN_DIR": bin})
		ext := externalSecrets(t)
		ext["TOKAMAK_LITE_SERVICE_TOKEN"] = tok
		if _, err := loadSecretsFresh(cfg.SecretsPath(), env(ext)); err == nil || !strings.Contains(err.Error(), "Bearer") {
			t.Errorf("%q accepted: %v", tok, err)
		}
		if _, err := os.Stat(filepath.Join(bin, "keyring")); !os.IsNotExist(err) {
			t.Errorf("%q: the database was claimed", tok)
		}
	}
	for _, tok := range []string{"svc_lite_" + strings.Repeat("a", 40), strings.Repeat("A-z.~+/", 6) + "==", strings.Repeat("a", 40) + "="} {
		ext := externalSecrets(t)
		ext["TOKAMAK_LITE_SERVICE_TOKEN"] = tok
		if _, err := loadSecretsFresh(filepath.Join(t.TempDir(), "lite.env"), env(ext)); err != nil {
			t.Errorf("%q refused: %v", tok, err)
		}
	}
}

func TestMigrateAndClaimIsOneStep(t *testing.T) {
	bin := fakeAuthLocalUser(t)
	cfg := testConfig(t, map[string]string{"TOKAMAK_LITE_BIN_DIR": bin, "TOKAMAK_LITE_START_TIMEOUT": "2s"})
	sec := testSecrets(t, cfg)
	old := dbRetryInterval
	dbRetryInterval = 50 * time.Millisecond
	defer func() { dbRetryInterval = old }()
	// Only the persistent-failure case needs the short budget; the others
	// run several fake-binary steps, which the race detector slows down.
	short, generous := cfg, cfg
	generous.StartTimeout = 20 * time.Second
	run := generous
	boot := func(files map[string]string) ([]string, bool, error) {
		for _, f := range []string{"keyring", "migrated", "migrate-and-claim-transient", "calls.log"} {
			_ = os.Remove(filepath.Join(bin, f))
		}
		for f, content := range files {
			_ = os.WriteFile(filepath.Join(bin, f), []byte(content), 0o600)
		}
		err := NewSupervisor(run, sec, log.New(io.Discard, "", 0), io.Discard).Bootstrap(context.Background())
		raw, _ := os.ReadFile(filepath.Join(bin, "calls.log"))
		var steps []string
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), string(rune(10))) {
			if f := strings.Fields(line); len(f) > 0 {
				steps = append(steps, f[0])
			}
		}
		_, merr := os.Stat(filepath.Join(bin, "migrated"))
		return steps, merr == nil, err
	}
	order := func(steps []string) string { return strings.Join(steps, ",") }

	// Claimed by another keyring: refused, never migrated, nothing after it.
	steps, migrated, err := boot(map[string]string{"keyring": "someone-else"})
	if err == nil || !strings.Contains(err.Error(), "Nothing was migrated") || migrated || order(steps) != "migrate-and-claim" {
		t.Fatalf("mismatch: %v, migrated %v, steps %v", err, migrated, steps)
	}
	// A mismatch behind transient failures: retried, then refused, never migrated.
	steps, migrated, err = boot(map[string]string{"keyring": "someone-else", "migrate-and-claim-transient": "2"})
	if err == nil || !strings.Contains(err.Error(), "Nothing was migrated") || migrated || order(steps) != "migrate-and-claim,migrate-and-claim,migrate-and-claim" {
		t.Fatalf("transient then mismatch: %v, migrated %v, steps %v", err, migrated, steps)
	}
	// Failing every time: stops at the start timeout.
	run = short
	_, migrated, err = boot(map[string]string{"migrate-and-claim-transient": "1000000"})
	run = generous
	if err == nil || !strings.Contains(err.Error(), "TOKAMAK_LITE_START_TIMEOUT") || migrated {
		t.Fatalf("persistent failure: %v, migrated %v", err, migrated)
	}
	// Unclaimed (after a transient failure), and claimed by this keyring:
	// claimed, then bootstrap carries on.
	for name, files := range map[string]map[string]string{
		"unclaimed": {"migrate-and-claim-transient": "1"},
		"ours":      {"keyring": sec.Fingerprint()},
	} {
		steps, migrated, err = boot(files)
		if err != nil || !migrated || !strings.Contains(order(steps), "migrate-and-claim,seed-service-token") {
			t.Fatalf("%s: %v, migrated %v, steps %v", name, err, migrated, steps)
		}
		if strings.Contains(order(steps), "install-status") || strings.Contains(order(steps), "check-keyring") {
			t.Fatalf("%s: no separate preflight is run: %v", name, steps)
		}
	}
	if claimed, _ := os.ReadFile(filepath.Join(bin, "keyring")); string(claimed) != sec.Fingerprint() {
		t.Fatal("the database must be claimed for this keyring")
	}
	// An answer outside the contract is an error.
	_, _, err = boot(map[string]string{"keyring": "force-answer-maybe"})
	if err == nil || !strings.Contains(err.Error(), "unexpected answer") {
		t.Fatalf("unexpected answer: %v", err)
	}
}

func TestStaticBranchesAcceptOnlyReads(t *testing.T) {
	h, proxied := site(t)
	for _, path := range []string{"/auth/callback", "/auth/reset-password", "/docs/getting-started/introduction", "/docs", "/assets/main-AbCdEf123.js", "/", "/analytics", "/index.html"} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
			if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
				t.Errorf("%s %s: %d", method, path, rec.Code)
			}
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, path, nil))
		if rec.Code == http.StatusMethodNotAllowed {
			t.Errorf("HEAD %s refused", path)
		}
	}
	// API paths keep every method.
	before := len(*proxied)
	for _, path := range []string{"/v1/chat/completions", "/auth/password/login", "/api/auth/me"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		if rec.Body.String() != "API" {
			t.Errorf("POST %s: %d %q", path, rec.Code, rec.Body.String())
		}
	}
	if len(*proxied) != before+3 {
		t.Fatal("API POSTs must reach the gateway")
	}
}

func TestUserCommandRefusesAnAbsentClaimTable(t *testing.T) {
	bin := fakeAuthLocalUser(t)
	cfg := testConfig(t, map[string]string{"TOKAMAK_LITE_BIN_DIR": bin})
	sec := testSecrets(t, cfg)
	_ = os.WriteFile(filepath.Join(bin, "check-keyring-absent"), nil, 0o600)
	err := RunUserCommand(context.Background(), cfg, sec, []string{"set-password", "--email", "a@example.com"}, "a long password", nil, io.Discard, io.Discard)
	calls, _ := os.ReadFile(filepath.Join(bin, "calls.log"))
	if err == nil || !strings.Contains(err.Error(), "not been claimed") || strings.Contains(string(calls), "set-password") {
		t.Fatalf("absent: %v, calls %q", err, calls)
	}
}

func TestAnAppWithoutIndexIsRefused(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "other.html"), []byte("x"), 0o644)
	if _, err := AdminSite(root).Handler(http.NotFoundHandler()); err == nil || !strings.Contains(err.Error(), "no index.html") {
		t.Fatalf("missing index: %v", err)
	}
	_ = os.Mkdir(filepath.Join(root, "index.html"), 0o755) // a directory is not an entry point
	if _, err := AdminSite(root).Handler(http.NotFoundHandler()); err == nil {
		t.Fatal("index.html as a directory was accepted")
	}
}

func TestStaticRootsMustNotOverlapTheDataDirectory(t *testing.T) {
	base := t.TempDir()
	data := filepath.Join(base, "data")
	app := filepath.Join(base, "app")
	for _, d := range []string{data, filepath.Join(data, "public"), app, filepath.Join(app, "web"), filepath.Join(app, "admin"), filepath.Join(app, "docs")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := testConfig(t, map[string]string{
		"TOKAMAK_LITE_DATA_DIR":   data,
		"TOKAMAK_LITE_WEB_ROOT":   filepath.Join(app, "web"),
		"TOKAMAK_LITE_ADMIN_ROOT": filepath.Join(app, "admin"),
		"TOKAMAK_LITE_DOCS_ROOT":  filepath.Join(app, "docs"),
	})
	if err := CheckStaticRoots(cfg, nil); err != nil {
		t.Fatalf("separate roots: %v", err)
	}
	for name, mutate := range map[string]func(*Config){
		"web is the data dir":     func(c *Config) { c.WebRoot = data },
		"admin inside data":       func(c *Config) { c.AdminRoot = filepath.Join(data, "public") },
		"docs contains data":      func(c *Config) { c.DocsRoot = base },
		"web through a dot alias": func(c *Config) { c.WebRoot = filepath.Join(data, "public", "..") },
	} {
		c := cfg
		mutate(&c)
		if err := CheckStaticRoots(c, nil); err == nil || !strings.Contains(err.Error(), "overlaps TOKAMAK_LITE_DATA_DIR") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A symlink alias of the data directory.
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(data, alias); err != nil {
		t.Logf("symlinks unavailable, alias case skipped: %v", err)
		return
	}
	c := cfg
	c.WebRoot = alias
	if err := CheckStaticRoots(c, nil); err == nil || !strings.Contains(err.Error(), "overlaps TOKAMAK_LITE_DATA_DIR") {
		t.Errorf("symlink alias: %v", err)
	}
}

func TestAuthAndCoreGetTheirOwnDatabaseLogins(t *testing.T) {
	cfg, err := LoadConfig(env(map[string]string{
		"TOKAMAK_LITE_DB_HOST":          "lite-db",
		"TOKAMAK_LITE_DB_NAME":          "tokamak",
		"TOKAMAK_LITE_DB_AUTH_USER":     "lite_auth",
		"TOKAMAK_LITE_DB_AUTH_PASSWORD": "auth/pw:1",
		"TOKAMAK_LITE_DB_CORE_USER":     "lite_core",
		"TOKAMAK_LITE_DB_CORE_PASSWORD": "core pw@2",
	}))
	if err != nil {
		t.Fatal(err)
	}
	login := func(dsn string) (string, string) {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		pw, _ := u.User.Password()
		return u.User.Username(), pw
	}
	if u, p := login(cfg.AuthDatabaseURL); u != "lite_auth" || p != "auth/pw:1" {
		t.Fatalf("auth login %s %s", u, p)
	}
	if u, p := login(cfg.CoreDatabaseURL); u != "lite_core" || p != "core pw@2" {
		t.Fatalf("core login %s %s", u, p)
	}
	sec := testSecrets(t, testConfig(t, nil))
	envOf := func(svc Service) map[string]string {
		vars, _ := Environ(svc, cfg, sec, nil)
		m := map[string]string{}
		for _, kv := range vars {
			k, v, _ := strings.Cut(kv, "=")
			m[k] = v
		}
		return m
	}
	if envOf(Auth)["TOKAMAK_AUTH_DB_DSN"] != cfg.AuthDatabaseURL || envOf(Core)["TOKAMAK_CORE_DB_DSN"] != cfg.CoreDatabaseURL {
		t.Fatal("each service must get its own login")
	}
	for _, kv := range LocalUserEnviron(cfg, sec, nil, nil) {
		if strings.HasPrefix(kv, "TOKAMAK_AUTH_DB_DSN=") && kv != "TOKAMAK_AUTH_DB_DSN="+cfg.AuthDatabaseURL {
			t.Fatal("auth-local-user must use auth's login")
		}
	}
	// Per-service URLs override; a service with no login is refused.
	cfg, err = LoadConfig(env(map[string]string{"TOKAMAK_LITE_DATABASE_URL": "postgres://s:s@x/y", "TOKAMAK_LITE_CORE_DATABASE_URL": "postgres://c:c@x/y"}))
	if err != nil || cfg.AuthDatabaseURL != "postgres://s:s@x:5432/y" || cfg.CoreDatabaseURL != "postgres://c:c@x:5432/y" {
		t.Fatalf("per-service URL: %v %+v", err, cfg)
	}
	if _, err := LoadConfig(env(map[string]string{"TOKAMAK_LITE_AUTH_DATABASE_URL": "postgres://a:a@x/y"})); err == nil || !strings.Contains(err.Error(), "CORE") {
		t.Fatalf("missing core login: %v", err)
	}
}

func TestStaticRootsMustNotOverlapEffectiveCoreStorage(t *testing.T) {
	base := t.TempDir()
	data := filepath.Join(base, "data")
	app := filepath.Join(base, "app")
	for _, d := range []string{data, filepath.Join(app, "web", "uploads"), filepath.Join(app, "admin"), filepath.Join(app, "docs"), filepath.Join(base, "elsewhere")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := testConfig(t, map[string]string{
		"TOKAMAK_LITE_DATA_DIR":   data,
		"TOKAMAK_LITE_BIN_DIR":    app,
		"TOKAMAK_LITE_WEB_ROOT":   filepath.Join(app, "web"),
		"TOKAMAK_LITE_ADMIN_ROOT": filepath.Join(app, "admin"),
		"TOKAMAK_LITE_DOCS_ROOT":  filepath.Join(app, "docs"),
	})
	if err := CheckStaticRoots(cfg, nil); err != nil {
		t.Fatalf("defaults under the data dir: %v", err)
	}
	for name, kv := range map[string]string{
		"capture inside the web root":          "TOKAMAK_CORE_CAPTURE_LOCAL_STORAGE_PATH=" + filepath.Join(app, "web", "uploads"),
		"media not created yet, under docs":    "TOKAMAK_CORE_MEDIA_LOCAL_STORAGE_PATH=" + filepath.Join(app, "docs", "media", "new"),
		"journal relative to core's directory": "TOKAMAK_CORE_USAGE_JOURNAL_DIR=" + filepath.Join("admin", "journal"),
		"capture containing every root":        "TOKAMAK_CORE_CAPTURE_LOCAL_STORAGE_PATH=" + base,
	} {
		key := strings.SplitN(kv, "=", 2)[0]
		if err := CheckStaticRoots(cfg, []string{kv}); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := CheckStaticRoots(cfg, []string{"TOKAMAK_CORE_CAPTURE_LOCAL_STORAGE_PATH=" + filepath.Join(base, "elsewhere")}); err != nil {
		t.Errorf("an override outside every root is fine: %v", err)
	}
	// A symlink in the override that leads into a served root.
	link := filepath.Join(base, "link-to-web")
	if err := os.Symlink(filepath.Join(app, "web"), link); err != nil {
		t.Logf("symlinks unavailable, alias case skipped: %v", err)
		return
	}
	if err := CheckStaticRoots(cfg, []string{"TOKAMAK_CORE_MEDIA_LOCAL_STORAGE_PATH=" + filepath.Join(link, "media")}); err == nil {
		t.Error("a symlinked override into a served root was accepted")
	}
}

func TestAuthAndCoreMustShareOneDatabase(t *testing.T) {
	base := map[string]string{
		"TOKAMAK_LITE_DB_HOST": "lite-db", "TOKAMAK_LITE_DB_NAME": "tokamak",
		"TOKAMAK_LITE_DB_AUTH_USER": "a", "TOKAMAK_LITE_DB_AUTH_PASSWORD": "pa",
		"TOKAMAK_LITE_DB_CORE_USER": "c", "TOKAMAK_LITE_DB_CORE_PASSWORD": "pc",
	}
	if _, err := LoadConfig(env(base)); err != nil {
		t.Fatalf("different logins, same database: %v", err)
	}
	ok := map[string]string{"TOKAMAK_LITE_AUTH_DATABASE_URL": "postgres://a:pa@LITE-DB/tokamak?sslmode=disable", "TOKAMAK_LITE_CORE_DATABASE_URL": "postgresql://c:pc@lite-db:5432/tokamak?sslmode=disable"}
	if _, err := LoadConfig(env(ok)); err != nil {
		t.Fatalf("same target spelled differently: %v", err)
	}
	for name, m := range map[string]map[string]string{
		"another database":                {"TOKAMAK_LITE_AUTH_DATABASE_URL": "postgres://a:pa@db/tokamak", "TOKAMAK_LITE_CORE_DATABASE_URL": "postgres://c:pc@db/other"},
		"another host":                    {"TOKAMAK_LITE_AUTH_DATABASE_URL": "postgres://a:pa@db/tokamak", "TOKAMAK_LITE_CORE_DATABASE_URL": "postgres://c:pc@db2/tokamak"},
		"another port":                    {"TOKAMAK_LITE_AUTH_DATABASE_URL": "postgres://a:pa@db/tokamak", "TOKAMAK_LITE_CORE_DATABASE_URL": "postgres://c:pc@db:6432/tokamak"},
		"another sslmode":                 {"TOKAMAK_LITE_AUTH_DATABASE_URL": "postgres://a:pa@db/tokamak?sslmode=require", "TOKAMAK_LITE_CORE_DATABASE_URL": "postgres://c:pc@db/tokamak?sslmode=disable"},
		"core URL over shared components": {"TOKAMAK_LITE_DB_HOST": "lite-db", "TOKAMAK_LITE_DB_NAME": "tokamak", "TOKAMAK_LITE_DB_USER": "u", "TOKAMAK_LITE_CORE_DATABASE_URL": "postgres://c:pc@elsewhere/tokamak"},
	} {
		if _, err := LoadConfig(env(m)); err == nil || !strings.Contains(err.Error(), "same database") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestEachDatabaseURLMustNameItsDatabase(t *testing.T) {
	for name, m := range map[string]map[string]string{
		"both omitted, different logins": {"TOKAMAK_LITE_AUTH_DATABASE_URL": "postgres://a:pa@db", "TOKAMAK_LITE_CORE_DATABASE_URL": "postgres://c:pc@db"},
		"both omitted with a slash":      {"TOKAMAK_LITE_AUTH_DATABASE_URL": "postgres://a:pa@db/", "TOKAMAK_LITE_CORE_DATABASE_URL": "postgres://c:pc@db/"},
		"core omitted":                   {"TOKAMAK_LITE_AUTH_DATABASE_URL": "postgres://a:pa@db/tokamak", "TOKAMAK_LITE_CORE_DATABASE_URL": "postgres://c:pc@db"},
		"shared URL without a name":      {"TOKAMAK_LITE_DATABASE_URL": "postgres://u:p@db"},
	} {
		if _, err := LoadConfig(env(m)); err == nil || !strings.Contains(err.Error(), "names no database") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A dbname option names it too.
	if _, err := LoadConfig(env(map[string]string{"TOKAMAK_LITE_AUTH_DATABASE_URL": "postgres://a:pa@db/?dbname=tokamak", "TOKAMAK_LITE_CORE_DATABASE_URL": "postgres://c:pc@db/tokamak"})); err != nil {
		t.Fatalf("dbname option: %v", err)
	}
}

func TestATargetMismatchNamesFieldsNotValues(t *testing.T) {
	_, err := LoadConfig(env(map[string]string{
		"TOKAMAK_LITE_AUTH_DATABASE_URL": "postgres://a:pa@db-one:5432/tokamak?sslmode=verify-full&sslpassword=TOPSECRET-A&application_name=x",
		"TOKAMAK_LITE_CORE_DATABASE_URL": "postgres://c:pc@db-two:6432/other?sslmode=require&sslpassword=TOPSECRET-B&application_name=x",
	}))
	if err == nil {
		t.Fatal("mismatch accepted")
	}
	msg := err.Error()
	for _, want := range []string{"host", "port", "database name", "option sslmode", "option sslpassword"} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in %q", want, msg)
		}
	}
	for _, leak := range []string{"TOPSECRET", "db-one", "db-two", "verify-full", "require", "6432", "other", "pa@", "pc@", "application_name"} {
		if strings.Contains(msg, leak) {
			t.Errorf("the error reveals %q: %q", leak, msg)
		}
	}
}

func TestDatabaseURLsCannotRedirectTheirTarget(t *testing.T) {
	for name, url := range map[string]string{
		"dbname overrides the path": "postgres://u:p@db/tokamak?dbname=other",
		"repeated dbname":           "postgres://u:p@db/?dbname=tokamak&dbname=other",
		"host option":               "postgres://u:p@db/tokamak?host=elsewhere",
		"hostaddr option":           "postgres://u:p@db/tokamak?hostaddr=10.0.0.9",
		"port option":               "postgres://u:p@db/tokamak?port=6432",
		"service option":            "postgres://u:p@db/tokamak?service=other",
		"servicefile option":        "postgres://u:p@db/tokamak?servicefile=/tmp/x",
		"multi-host authority":      "postgres://u:p@db1:5432,db2:5432/tokamak",
		"login twice":               "postgres://u:p@db/tokamak?user=other",
		"extra path segment":        "postgres://u:p@db/tokamak/x",
	} {
		if _, err := LoadConfig(env(map[string]string{"TOKAMAK_LITE_DATABASE_URL": url})); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// What the children receive is rebuilt from the validated target.
	cfg, err := LoadConfig(env(map[string]string{
		"TOKAMAK_LITE_AUTH_DATABASE_URL": "postgresql://a:pa@DB/?dbname=tokamak&sslmode=require",
		"TOKAMAK_LITE_CORE_DATABASE_URL": "postgres://c:pc@db:5432/tokamak?sslmode=require",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AuthDatabaseURL != "postgres://a:pa@db:5432/tokamak?sslmode=require" || cfg.CoreDatabaseURL != "postgres://c:pc@db:5432/tokamak?sslmode=require" {
		t.Fatalf("normalized: %q %q", cfg.AuthDatabaseURL, cfg.CoreDatabaseURL)
	}
	// A login given only as options is kept.
	cfg, err = LoadConfig(env(map[string]string{"TOKAMAK_LITE_DATABASE_URL": "postgres://db/tokamak?user=u&password=p%2Fw"}))
	if err != nil || cfg.AuthDatabaseURL != "postgres://u:p%2Fw@db:5432/tokamak" {
		t.Fatalf("option login: %v %q", err, cfg.AuthDatabaseURL)
	}
}
