package githubsignals

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tokamak/core/internal/domain/outcome"
)

func TestSnapshotHeadChecksAndIdempotentNeutralCheck(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	head := strings.Repeat("a", 40)
	wrongHead := false
	updates := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/app/installations/9/access_tokens" {
			json.NewEncoder(w).Encode(map[string]any{"token": "short-lived-test", "expires_at": time.Now().Add(time.Hour)})
			return
		}
		if r.Header.Get("Authorization") != "Bearer short-lived-test" {
			t.Error("missing installation token")
		}
		switch {
		case r.URL.Path == "/repos/acme/router/pulls/7":
			fmt.Fprintf(w, `{"state":"closed","merged_at":"2026-01-01T00:00:00Z","head":{"sha":%q},"body":"<!-- tokamak-run: 448a1b96-e742-4ffc-91fd-d9811333743f -->"}`, head)
		case strings.HasSuffix(r.URL.Path, "/commits"):
			fmt.Fprint(w, `[]`)
		case strings.HasSuffix(r.URL.Path, "/reviews"):
			fmt.Fprint(w, `[{"state":"CHANGES_REQUESTED"}]`)
		case strings.HasSuffix(r.URL.Path, "/status"):
			fmt.Fprint(w, `{"statuses":[]}`)
		case strings.HasSuffix(r.URL.Path, "/check-runs") && r.Method == "GET":
			if r.URL.Query().Get("check_name") != "" {
				fmt.Fprint(w, `{"total_count":1,"check_runs":[{"id":123,"external_id":"tokamak:6:acme/router#7","app":{"id":8}}]}`)
			} else {
				checkHead := head
				if wrongHead {
					checkHead = strings.Repeat("b", 40)
				}
				fmt.Fprintf(w, `{"total_count":1,"check_runs":[{"id":1,"name":"ci","head_sha":%q,"status":"completed","conclusion":"success"}]}`, checkHead)
			}
		case r.URL.Path == "/repos/acme/router/check-runs/123" && r.Method == "PATCH":
			updates++
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body["conclusion"] != "neutral" {
				t.Error("check may block merge")
			}
			fmt.Fprint(w, `{"id":123}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	c := &Client{appID: 8, key: key, http: server.Client(), base: server.URL}
	ctx := context.Background()
	m := outcome.GitHubMapping{ID: 9, RequiredChecks: []string{"ci"}}
	j := outcome.GitHubJob{InstallationID: 9, Repository: "acme/router", PRNumber: 7}
	p, err := c.Snapshot(ctx, m, j)
	if err != nil {
		t.Fatal(err)
	}
	if !p.CIGreen || len(p.RunIDs) != 1 || p.ChangesRequested != 1 {
		t.Fatal(p)
	}
	wrongHead = true
	p, err = c.Snapshot(ctx, m, j)
	if err != nil {
		t.Fatal(err)
	}
	if p.CIGreen {
		t.Fatal("accepted CI from another head")
	}
	for i := 0; i < 2; i++ {
		id, err := c.Check(ctx, m, j, outcome.GitHubCheck{ExternalID: "tokamak:6:acme/router#7", HeadSHA: head, Summary: "cost evidence"})
		if err != nil || id != 123 {
			t.Fatal(id, err)
		}
	}
	if updates != 2 {
		t.Fatal(updates)
	}
}
