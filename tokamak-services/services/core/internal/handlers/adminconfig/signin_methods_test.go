package adminconfig

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/adminconfig"
	"tokamak/core/internal/domain/signinsettings"
)

func boolp(v bool) *bool { return &v }

// A deployment that can serve everything, with Google on and the email
// methods at their env defaults.
func fullView() signInView {
	return signInView{
		google: true, defaultGoogle: true,
		authOK: true,
		auth: signinsettings.State{
			Effective: signinsettings.Switches{Password: true},
			Capable:   signinsettings.Switches{Password: true, EmailCode: true, SelfSignup: true},
			Defaults:  signinsettings.Switches{Password: true},
			Overrides: map[string]bool{},
		},
	}
}

func TestPlanRefusesAnEmptyChange(t *testing.T) {
	_, refusal := planSignInChange(fullView(), signInChange{})
	if refusal == nil || refusal.Status != http.StatusBadRequest || refusal.Code != "invalid_request" {
		t.Fatalf("%+v", refusal)
	}
}

func TestPlanWritesOnlyWhatChanges(t *testing.T) {
	plan, refusal := planSignInChange(fullView(), signInChange{
		Password:  boolp(true),  // already on: not rewritten
		EmailCode: boolp(true),  // newly on
		Google:    boolp(true),  // already on
		Microsoft: boolp(false), // already off
	})
	if refusal != nil {
		t.Fatal(refusal)
	}
	if plan.IdpChanged || len(plan.Auth) != 1 || plan.Auth["email_code"] != true {
		t.Fatalf("a no-op field must not pin an override: %+v", plan)
	}

	plan, _ = planSignInChange(fullView(), signInChange{Microsoft: boolp(true)})
	if !plan.IdpChanged || plan.IdpValue != "google,microsoft" || len(plan.Auth) != 0 {
		t.Fatalf("provider buttons are one LOGIN_METHODS value: %+v", plan)
	}
}

func TestPlanNeverLeavesNobodyAbleToSignIn(t *testing.T) {
	v := fullView()
	// Google and password are the only two methods on.
	if _, refusal := planSignInChange(v, signInChange{Google: boolp(false), Password: boolp(false)}); refusal == nil || refusal.Code != "no_sign_in_method" || refusal.Status != http.StatusConflict {
		t.Fatalf("turning off the last methods: %+v", refusal)
	}
	if plan, refusal := planSignInChange(v, signInChange{Google: boolp(false)}); refusal != nil || plan.IdpValue != config.LoginMethodsNone {
		t.Fatalf("no buttons is fine while a Tokamak method is on: %+v %+v", plan, refusal)
	}
	// Swapping one for another in the same save is allowed.
	if _, refusal := planSignInChange(v, signInChange{Google: boolp(false), Password: boolp(false), EmailCode: boolp(true)}); refusal != nil {
		t.Fatalf("a swap leaves something on: %+v", refusal)
	}
	// Self sign-up is not a way in by itself.
	only := fullView()
	only.google, only.auth.Effective = false, signinsettings.Switches{EmailCode: true, SelfSignup: true}
	if _, refusal := planSignInChange(only, signInChange{EmailCode: boolp(false)}); refusal == nil {
		t.Fatal("sign-up alone is not a sign-in method")
	}
}

func TestPlanRefusesWhatTheDeploymentCannotServe(t *testing.T) {
	v := fullView()
	v.auth.Capable.EmailCode = false
	v.auth.NotConfigured = map[string]string{"email_code": "Email delivery is not configured (INVITATION_SMTP_*)."}
	_, refusal := planSignInChange(v, signInChange{EmailCode: boolp(true)})
	if refusal == nil || refusal.Status != http.StatusConflict || refusal.Code != "not_configured" || refusal.Setting != "email_code" || !strings.Contains(refusal.Reason, "INVITATION_SMTP") {
		t.Fatalf("%+v", refusal)
	}
	if _, refusal := planSignInChange(v, signInChange{EmailCode: boolp(false), Google: boolp(true)}); refusal != nil {
		t.Fatalf("turning something off is never refused for configuration: %+v", refusal)
	}
}

func TestPlanNeedsTheAuthServiceOnlyForEmailMethods(t *testing.T) {
	down := signInView{google: true, authOK: false}
	if _, refusal := planSignInChange(down, signInChange{Password: boolp(true)}); refusal == nil || refusal.Status != http.StatusBadGateway || refusal.Code != "auth_unavailable" {
		t.Fatalf("%+v", refusal)
	}
	if plan, refusal := planSignInChange(down, signInChange{Microsoft: boolp(true)}); refusal != nil || plan.IdpValue != "google,microsoft" {
		t.Fatalf("provider buttons do not depend on auth: %+v %+v", plan, refusal)
	}
	// With auth unreachable its methods count as off, so removing the last
	// button is refused rather than assumed safe.
	if _, refusal := planSignInChange(down, signInChange{Google: boolp(false)}); refusal == nil || refusal.Code != "no_sign_in_method" {
		t.Fatalf("%+v", refusal)
	}
}

func TestLoginMethodsValueRoundTrips(t *testing.T) {
	for _, tc := range []struct {
		google, microsoft bool
		value             string
	}{{true, false, "google"}, {false, true, "microsoft"}, {true, true, "google,microsoft"}, {false, false, "none"}} {
		if got := loginMethodsValue(tc.google, tc.microsoft); got != tc.value {
			t.Errorf("value(%v,%v) = %q", tc.google, tc.microsoft, got)
		}
		g, m := providerButtons(tc.value)
		if g != tc.google || m != tc.microsoft {
			t.Errorf("buttons(%q) = %v,%v", tc.value, g, m)
		}
	}
	if g, m := providerButtons("garbage"); !g || m {
		t.Error("an unreadable stored value falls back to the Google default")
	}
}

func TestResponseExplainsEachMethod(t *testing.T) {
	v := fullView()
	v.microsoft, v.idpOverridden = true, true
	v.auth.Overrides = map[string]bool{"password": true}
	v.auth.Capable.EmailCode = false
	v.auth.NotConfigured = map[string]string{"email_code": "No SMTP."}
	resp := v.response(true)

	byID := map[string]signInMethodDTO{}
	for _, m := range resp.Methods {
		byID[m.ID] = m
	}
	if !byID["google"].Enabled || byID["microsoft"].Source != "console" || byID["google"].Note == "" {
		t.Fatalf("providers: %+v", byID)
	}
	if byID["password"].Source != "console" || !byID["password"].Available {
		t.Fatalf("password: %+v", byID["password"])
	}
	if byID["email_code"].Available || byID["email_code"].Reason != "No SMTP." {
		t.Fatalf("a method the deployment cannot serve says why: %+v", byID["email_code"])
	}
	if !resp.AuthReachable || !resp.Hot || resp.SelfSignup.ID != "self_signup" {
		t.Fatalf("%+v", resp)
	}

	down := signInView{google: true}.response(true)
	for _, m := range down.Methods[2:] {
		if m.Enabled || m.Available || m.Reason == "" {
			t.Fatalf("with auth unreachable the email methods are shown as unavailable, not guessed: %+v", m)
		}
	}
}

// ── HTTP ─────────────────────────────────────────────────────────────

// fakeConfigStore stands in for the settings service. Like the real one it
// publishes a new runtime snapshot after every write, which is where the
// handler reads the buttons in force from; the stored row is only consulted
// for whether an override exists.
type fakeConfigStore struct {
	source    adminconfig.ConfigSource
	updates   []string
	reset     bool
	updateErr error
	resetErr  error
	boot      *config.Config
}

func (f *fakeConfigStore) publish(methods []string) {
	live := f.boot.Clone()
	live.LoginMethods = methods
	config.PublishRuntime(live)
}

func (f *fakeConfigStore) GetEntry(context.Context, string) (*adminconfig.AdminConfigEntry, error) {
	return &adminconfig.AdminConfigEntry{Source: f.source}, nil
}

func (f *fakeConfigStore) UpdateEntry(_ context.Context, _, value, _ string) (*adminconfig.AdminConfigEntry, error) {
	if f.updateErr != nil {
		return nil, f.updateErr
	}
	methods, _ := config.ParseLoginMethods(value)
	f.updates, f.source = append(f.updates, value), adminconfig.SourceAdmin
	f.publish(methods)
	return &adminconfig.AdminConfigEntry{}, nil
}

func (f *fakeConfigStore) ResetEntry(context.Context, string) (*adminconfig.AdminConfigEntry, error) {
	if f.resetErr != nil {
		return nil, f.resetErr
	}
	f.reset, f.source = true, adminconfig.SourceEnv
	f.publish(f.boot.LoginMethods)
	return &adminconfig.AdminConfigEntry{}, nil
}

type fakeSignIn struct {
	state  signinsettings.State
	err    error // returned by Get: the service is unreachable
	putErr error // returned by Put and Reset: the service refused the write
	puts   []map[string]bool
	resets int
	// resetKeys records the keys of each per-key Reset; a full reset records nil.
	resetKeys [][]string
	// failPutAfter makes Put fail once this many have succeeded (0 = never),
	// to exercise a rollback that cannot complete.
	failPutAfter int
}

func (f *fakeSignIn) Get(context.Context) (signinsettings.State, error) { return f.state, f.err }

func (f *fakeSignIn) Put(_ context.Context, settings map[string]bool, _ string) (signinsettings.State, error) {
	if f.putErr != nil {
		return signinsettings.State{}, f.putErr
	}
	if f.failPutAfter > 0 && len(f.puts) >= f.failPutAfter {
		return signinsettings.State{}, errors.New("auth went away")
	}
	f.puts = append(f.puts, settings)
	for k, v := range settings {
		switch k {
		case "password":
			f.state.Effective.Password = v
		case "email_code":
			f.state.Effective.EmailCode = v
		case "self_signup":
			f.state.Effective.SelfSignup = v
		}
		f.state.Overrides[k] = v
	}
	return f.state, nil
}

func (f *fakeSignIn) Reset(_ context.Context, keys ...string) (signinsettings.State, error) {
	f.resets++
	f.resetKeys = append(f.resetKeys, keys)
	if f.putErr != nil {
		return f.state, f.putErr
	}
	if len(keys) == 0 {
		f.state.Overrides = map[string]bool{}
		return f.state, nil
	}
	for _, k := range keys {
		delete(f.state.Overrides, k)
	}
	return f.state, nil
}

func signInHandler(t *testing.T, cfgStore *fakeConfigStore, auth *fakeSignIn) (*Handler, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfgStore.boot = &config.Config{LoginMethods: []string{"google"}}
	// Publish the boot snapshot, as core does at start, and leave none behind.
	cfgStore.publish(cfgStore.boot.LoginMethods)
	t.Cleanup(func() { config.PublishRuntime(nil) })
	h := &Handler{cfg: cfgStore.boot, logger: zerolog.Nop(), configStore: cfgStore, signIn: auth}
	r := gin.New()
	r.GET("/sign-in-methods", h.GetSignInMethods)
	r.PUT("/sign-in-methods", h.UpdateSignInMethods)
	r.DELETE("/sign-in-methods/override", h.ResetSignInMethods)
	return h, r
}

func call(r http.Handler, method, path, body string) (int, map[string]any) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func newFakeSignIn() *fakeSignIn {
	return &fakeSignIn{state: fullView().auth}
}

func TestSignInMethodsEndToEndThroughTheHandler(t *testing.T) {
	cfgStore := &fakeConfigStore{source: adminconfig.SourceEnv}
	auth := newFakeSignIn()
	_, r := signInHandler(t, cfgStore, auth)

	status, body := call(r, http.MethodGet, "/sign-in-methods", "")
	if status != http.StatusOK || body["auth_reachable"] != true {
		t.Fatalf("get: %d %v", status, body)
	}

	// One save changes both halves.
	status, body = call(r, http.MethodPut, "/sign-in-methods", `{"microsoft":true,"email_code":true}`)
	if status != http.StatusOK {
		t.Fatalf("put: %d %v", status, body)
	}
	if len(cfgStore.updates) != 1 || cfgStore.updates[0] != "google,microsoft" {
		t.Fatalf("provider buttons are stored as LOGIN_METHODS: %v", cfgStore.updates)
	}
	if len(auth.puts) != 1 || auth.puts[0]["email_code"] != true || len(auth.puts[0]) != 1 {
		t.Fatalf("the auth half carries only what changed: %v", auth.puts)
	}
	readBack := false
	for _, m := range body["methods"].([]any) {
		if dto := m.(map[string]any); dto["id"] == "microsoft" && dto["enabled"] == true && dto["source"] == "console" {
			readBack = true
		}
	}
	if !readBack {
		t.Fatalf("a save must read back as in force, from the live snapshot: %v", body["methods"])
	}

	// Refusals are 4xx with a stable code and write nothing.
	before := len(cfgStore.updates)
	status, body = call(r, http.MethodPut, "/sign-in-methods", `{"google":false,"microsoft":false,"password":false,"email_code":false}`)
	if status != http.StatusConflict || body["code"] != "no_sign_in_method" || len(cfgStore.updates) != before {
		t.Fatalf("lockout: %d %v", status, body)
	}
	status, body = call(r, http.MethodPut, "/sign-in-methods", `{"ldap":true}`)
	if status != http.StatusBadRequest || body["code"] != "invalid_request" {
		t.Fatalf("unknown field: %d %v", status, body)
	}
	if status, _ = call(r, http.MethodPut, "/sign-in-methods", `not json`); status != http.StatusBadRequest {
		t.Fatalf("malformed: %d", status)
	}

	// Reset clears both halves.
	status, body = call(r, http.MethodDelete, "/sign-in-methods/override", "")
	if status != http.StatusOK || !cfgStore.reset || auth.resets != 1 {
		t.Fatalf("reset: %d %v %d", status, cfgStore.reset, auth.resets)
	}
	for _, m := range body["methods"].([]any) {
		dto := m.(map[string]any)
		if dto["id"] == "microsoft" && dto["enabled"] != false {
			t.Fatalf("reset returns the provider buttons to the deployment's own list: %v", dto)
		}
	}
}

func TestAuthRefusalsAreRelayedWithTheirCode(t *testing.T) {
	cfgStore := &fakeConfigStore{source: adminconfig.SourceEnv}
	auth := newFakeSignIn()
	_, r := signInHandler(t, cfgStore, auth)

	// The auth service refuses even though the console thought it possible
	// (for example its configuration changed under us). Nothing is half-saved.
	auth.putErr = &signinsettings.Error{Status: http.StatusConflict, Code: "not_configured", Message: "not configured", Reason: "No SMTP."}
	status, body := call(r, http.MethodPut, "/sign-in-methods", `{"microsoft":true,"email_code":true}`)
	if status != http.StatusConflict || body["code"] != "not_configured" || body["reason"] != "No SMTP." {
		t.Fatalf("%d %v", status, body)
	}
	if len(cfgStore.updates) != 0 {
		t.Fatalf("the provider buttons must not change when the auth half is refused: %v", cfgStore.updates)
	}

	auth.putErr = nil
	auth.err = errors.New("connection refused")
	status, body = call(r, http.MethodGet, "/sign-in-methods", "")
	if status != http.StatusOK || body["auth_reachable"] != false {
		t.Fatalf("an unreachable auth service degrades the page, it does not fail it: %d %v", status, body)
	}
	status, body = call(r, http.MethodPut, "/sign-in-methods", `{"password":false}`)
	if status != http.StatusBadGateway || body["code"] != "auth_unavailable" {
		t.Fatalf("%d %v", status, body)
	}
}

// A failed save must not leave the auth half applied.
func TestAFailedSaveRollsTheAuthHalfBack(t *testing.T) {
	cfgStore := &fakeConfigStore{source: adminconfig.SourceEnv, updateErr: errors.New("db down")}
	auth := newFakeSignIn()
	// password already has an override (on); email_code has none.
	auth.state.Overrides = map[string]bool{"password": true}
	_, r := signInHandler(t, cfgStore, auth)

	status, _ := call(r, http.MethodPut, "/sign-in-methods", `{"password":false,"email_code":true,"microsoft":true}`)
	if status == http.StatusOK {
		t.Fatalf("a failed save must not answer 200")
	}
	if len(auth.puts) != 2 {
		t.Fatalf("expected the write and then the restore, got %v", auth.puts)
	}
	if got := auth.puts[1]; len(got) != 1 || got["password"] != true {
		t.Fatalf("the earlier override comes back: %v", got)
	}
	if len(auth.resetKeys) != 1 || len(auth.resetKeys[0]) != 1 || auth.resetKeys[0][0] != "email_code" {
		t.Fatalf("an override the save created is removed: %v", auth.resetKeys)
	}
	if auth.state.Overrides["password"] != true || len(auth.state.Overrides) != 1 {
		t.Fatalf("auth ends where it started: %v", auth.state.Overrides)
	}
}

func TestARollbackThatFailsIsReportedHonestly(t *testing.T) {
	cfgStore := &fakeConfigStore{source: adminconfig.SourceEnv, updateErr: errors.New("db down")}
	auth := newFakeSignIn()
	auth.state.Overrides = map[string]bool{"password": true} // so restoring means a Put
	auth.failPutAfter = 1                                    // the write lands, the restore does not
	_, r := signInHandler(t, cfgStore, auth)

	status, body := call(r, http.MethodPut, "/sign-in-methods", `{"password":false,"microsoft":true}`)
	if status != http.StatusInternalServerError || body["code"] != "partial_save" {
		t.Fatalf("%d %v", status, body)
	}
}

func TestAFailedResetPutsTheOverridesBack(t *testing.T) {
	cfgStore := &fakeConfigStore{source: adminconfig.SourceAdmin, resetErr: errors.New("db down")}
	auth := newFakeSignIn()
	auth.state.Overrides = map[string]bool{"password": false, "email_code": true}
	_, r := signInHandler(t, cfgStore, auth)

	status, _ := call(r, http.MethodDelete, "/sign-in-methods/override", "")
	if status == http.StatusOK {
		t.Fatal("a failed reset must not answer 200")
	}
	if len(auth.puts) != 1 || auth.puts[0]["password"] != false || auth.puts[0]["email_code"] != true {
		t.Fatalf("the overrides that were cleared come back: %v", auth.puts)
	}
}

func TestAResetTheAuthServiceRefusesChangesNothing(t *testing.T) {
	cfgStore := &fakeConfigStore{source: adminconfig.SourceAdmin}
	auth := newFakeSignIn()
	_, r := signInHandler(t, cfgStore, auth)
	auth.putErr = errors.New("connection refused")

	status, body := call(r, http.MethodDelete, "/sign-in-methods/override", "")
	if status != http.StatusBadGateway || body["code"] != "auth_unavailable" {
		t.Fatalf("%d %v", status, body)
	}
	if cfgStore.reset {
		t.Fatal("the provider buttons must not be reset when the auth half could not be")
	}
}
