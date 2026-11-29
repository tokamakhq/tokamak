package server

import (
	"context"
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tokamak/gateway/internal/delegation"
)

func testPoller(t *testing.T, url string, plane *trafficPlane) *runtimeConfigPoller {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	minter, err := delegation.NewMinter("test-kid", privateKey)
	if err != nil {
		t.Fatal(err)
	}
	return &runtimeConfigPoller{
		url:    url + "/v1/internal/runtime-config/gateway",
		client: &http.Client{Timeout: 2 * time.Second},
		minter: minter,
		plane:  plane,
	}
}

func TestPollerAppliesSnapshotAndSkipsUnchangedFingerprint(t *testing.T) {
	calls := 0
	var authHeader string
	body := `{"service":"gateway","fingerprint":"aaa","settings":{"TOKAMAK_GATEWAY_RL_ORG_RPM":"7000"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		authHeader = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	p := testPlane(t)
	poller := testPoller(t, srv.URL, p)
	poller.pollOnce(context.Background())

	if p.traffic().OrgRPM != 7000 {
		t.Fatalf("delivered override not applied: %d", p.traffic().OrgRPM)
	}
	// The endpoint is cluster-private and authed by a gateway-minted JWT; a
	// poller that forgot the header would 401 forever and look like "core has
	// no overrides", which is indistinguishable from working.
	if !strings.HasPrefix(authHeader, "Bearer ") {
		t.Fatalf("request carried no bearer token: %q", authHeader)
	}

	// An unchanged fingerprint must not re-publish: apply() rebuilds the
	// snapshot and pokes both limiters, so polling would otherwise churn them
	// every interval forever.
	p.apply(map[string]string{}) // local edit the poller must not undo
	poller.pollOnce(context.Background())
	if calls != 2 {
		t.Fatalf("expected the poller to still fetch, got %d calls", calls)
	}
	if p.traffic().OrgRPM != 3000 {
		t.Fatal("an unchanged fingerprint must not re-apply the snapshot")
	}

	// A moved fingerprint does apply again.
	body = `{"service":"gateway","fingerprint":"bbb","settings":{"TOKAMAK_GATEWAY_RL_ORG_RPM":"8000"}}`
	poller.pollOnce(context.Background())
	if p.traffic().OrgRPM != 8000 {
		t.Fatalf("a changed fingerprint must re-apply: %d", p.traffic().OrgRPM)
	}
}

// Every failure has to read as "no news", never as "the operator cleared every
// override". Applying an empty set on error would strip the gateway's limits
// during exactly the incident where they matter.
func TestPollerKeepsCurrentSettingsOnFailure(t *testing.T) {
	var respond func(w http.ResponseWriter)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		respond(w)
	}))
	defer srv.Close()

	p := testPlane(t)
	poller := testPoller(t, srv.URL, p)

	respond = func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(`{"service":"gateway","fingerprint":"aaa","settings":{"TOKAMAK_GATEWAY_RL_ORG_RPM":"7000"}}`))
	}
	poller.pollOnce(context.Background())
	if p.traffic().OrgRPM != 7000 {
		t.Fatal("setup: override did not apply")
	}

	for name, fn := range map[string]func(w http.ResponseWriter){
		"500":       func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) },
		"401":       func(w http.ResponseWriter) { w.WriteHeader(http.StatusUnauthorized) },
		"404":       func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) },
		"malformed": func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"service":`)) },
		"other service": func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"service":"core","fingerprint":"zzz","settings":{}}`))
		},
		"no fingerprint": func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"service":"gateway","settings":{}}`)) },
		"empty 200 body": func(w http.ResponseWriter) {},
	} {
		respond = fn
		poller.pollOnce(context.Background())
		if got := p.traffic().OrgRPM; got != 7000 {
			t.Errorf("%s: settings changed on a failed poll: %d", name, got)
		}
	}

	// And a good response after the outage still lands.
	respond = func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(`{"service":"gateway","fingerprint":"ccc","settings":{}}`))
	}
	poller.pollOnce(context.Background())
	if p.traffic().OrgRPM != 3000 {
		t.Fatal("poller did not recover after the outage")
	}
}

// An unreachable core is the common case during a rolling deploy, and the
// gateway must simply keep serving what it has.
func TestPollerSurvivesUnreachableCore(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()

	p := testPlane(t)
	p.apply(map[string]string{rtOrgRPM: "7000"})
	poller := testPoller(t, url, p)
	poller.pollOnce(context.Background())

	if p.traffic().OrgRPM != 7000 {
		t.Fatalf("an unreachable core must not change the running settings: %d", p.traffic().OrgRPM)
	}
}

// The gateway must not read an unbounded body from a service it does not
// control the memory of.
func TestPollerRejectsOversizedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"service":"gateway","fingerprint":"aaa","settings":{"TOKAMAK_GATEWAY_RL_ORG_RPM":"7000","pad":"` +
			strings.Repeat("x", runtimeConfigMaxBody) + `"}}`))
	}))
	defer srv.Close()

	p := testPlane(t)
	poller := testPoller(t, srv.URL, p)
	poller.pollOnce(context.Background())

	if p.traffic().OrgRPM != 3000 {
		t.Fatalf("an oversized body must be discarded, not applied: %d", p.traffic().OrgRPM)
	}
}

// startRuntimeConfigPoller must be inert without the pieces it needs, rather
// than logging an error every interval for the lifetime of the process.
func TestStartRuntimeConfigPollerDeclinesWithoutItsInputs(t *testing.T) {
	p := testPlane(t)
	base := Config{RuntimeConfigEnabled: true, CoreURL: "", RuntimeConfigPollInterval: time.Minute}
	startRuntimeConfigPoller(context.Background(), base, nil, p)

	base.CoreURL = "http://127.0.0.1:1"
	startRuntimeConfigPoller(context.Background(), base, nil, p)

	off := base
	off.RuntimeConfigEnabled = false
	startRuntimeConfigPoller(context.Background(), off, nil, p)

	if p.traffic().OrgRPM != 3000 {
		t.Fatal("a declined poller must leave the deployed settings in place")
	}
}
