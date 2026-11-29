package keycloakdir

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tokamak/auth/internal/domain/idpsync"
)

func TestAccountStateClassifiesKeycloakAnswers(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/realms/tokamak/protocol/openid-connect/token", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "svc", "expires_in": 300})
	})
	mux.HandleFunc("/admin/realms/tokamak/users/", func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/admin/realms/tokamak/users/") {
		case "on":
			_, _ = io.WriteString(w, `{"id":"on","enabled":true}`)
		case "off":
			_, _ = io.WriteString(w, `{"id":"off","enabled":false}`)
		case "gone":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"User not found"}`)
		case "proxy404":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<html>not here</html>`)
		case "boom":
			w.WriteHeader(http.StatusBadGateway)
		case "throttled":
			w.WriteHeader(http.StatusTooManyRequests)
		case "forbidden":
			w.WriteHeader(http.StatusForbidden)
		case "garbled":
			_, _ = io.WriteString(w, `not json`)
		case "teapot":
			w.WriteHeader(http.StatusTeapot)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	dir, err := New(Config{BaseURL: srv.URL, Realm: "tokamak", LoginClientID: "tokamak-client", ServiceClientID: "tokamak-auth", ServiceClientSecret: "s"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for subject, want := range map[string]idpsync.AccountState{
		"on":   idpsync.AccountEnabled,
		"off":  idpsync.AccountDisabled,
		"gone": idpsync.AccountMissing,
	} {
		got, err := dir.AccountState(ctx, subject)
		if err != nil || got != want {
			t.Errorf("%s: got %v %v, want %v", subject, got, err, want)
		}
	}
	for _, subject := range []string{"proxy404", "boom", "throttled", "forbidden"} {
		if _, err := dir.AccountState(ctx, subject); !errors.Is(err, idpsync.ErrDirectoryUnavailable) {
			t.Errorf("%s: want ErrDirectoryUnavailable, got %v", subject, err)
		}
	}
	for _, subject := range []string{"garbled", "teapot", ""} {
		state, err := dir.AccountState(ctx, subject)
		if err == nil || errors.Is(err, idpsync.ErrDirectoryUnavailable) || state != idpsync.AccountUnknown {
			t.Errorf("%s: want a per-account error, got %v %v", subject, state, err)
		}
	}
}

func TestAccountStateUnreachableIsAnOutage(t *testing.T) {
	dir, err := New(Config{BaseURL: "http://127.0.0.1:1", Realm: "tokamak", LoginClientID: "c", ServiceClientID: "s", ServiceClientSecret: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dir.AccountState(context.Background(), "u1"); !errors.Is(err, idpsync.ErrDirectoryUnavailable) {
		t.Fatalf("want ErrDirectoryUnavailable, got %v", err)
	}
}
