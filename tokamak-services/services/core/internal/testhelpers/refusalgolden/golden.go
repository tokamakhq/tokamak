// Package refusalgolden holds the captured wire bodies of core's admission
// refusals on the three frozen dialect routes, and the helpers the tests that
// pin them share.
//
// The frozen-API pin test (routes/v1/frozen_api_pin_test.go) pins only the path
// and method matrix; its own comment says response shapes are not pinned. These
// golden files are that missing half for refusals: every body a Tokamak refusal
// can put on POST /v1/chat/completions, /v1/messages and /v1/responses, rendered
// by the real writers behind the real middleware, one file per (route, case).
//
// A change to a refusal body therefore shows up as a diff under testdata/, which
// is the review. Regenerate with:
//
//	UPDATE_REFUSAL_GOLDEN=1 go test ./internal/bootstrap/httpserver/routes/v1/ ./internal/handlers/...
//
// and read the diff before committing it.
package refusalgolden

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/handlers/creditgate"
)

// UpdateEnv names the environment variable that rewrites the golden files
// instead of comparing against them.
const UpdateEnv = "UPDATE_REFUSAL_GOLDEN"

// The frozen dialect routes, as the directory names under testdata/.
const (
	RouteChat      = "chat"
	RouteMessages  = "messages"
	RouteResponses = "responses"
)

// Paths maps each route name to the frozen path it is served on.
var Paths = map[string]string{
	RouteChat:      "/v1/chat/completions",
	RouteMessages:  "/v1/messages",
	RouteResponses: "/v1/responses",
}

// Routes lists the route names in a stable order.
func Routes() []string { return []string{RouteChat, RouteMessages, RouteResponses} }

// Dir is the directory the golden files live in.
func Dir() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		panic("refusalgolden: cannot locate the package directory")
	}
	return filepath.Join(filepath.Dir(file), "testdata")
}

// Path is the golden file for one route and case.
func Path(route, name string) string {
	return filepath.Join(Dir(), route, name+".golden")
}

// Render is the canonical text form of a response: the status line, every
// response header sorted by name, a blank line, then the body as indented JSON
// (or verbatim when it is not JSON). Indenting does not reorder anything, so
// the field order on the wire is the field order in the file.
func Render(status int, header http.Header, body []byte) string {
	var b strings.Builder
	fmt.Fprintf(&b, "HTTP %d\n", status)
	names := make([]string, 0, len(header))
	for name := range header {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, v := range header[name] {
			fmt.Fprintf(&b, "%s: %s\n", name, v)
		}
	}
	b.WriteString("\n")
	var pretty bytes.Buffer
	if json.Indent(&pretty, body, "", "  ") == nil {
		b.Write(pretty.Bytes())
	} else {
		b.Write(body)
	}
	b.WriteString("\n")
	return b.String()
}

// Compare checks a recorded response against its golden file, or rewrites the
// file when UPDATE_REFUSAL_GOLDEN is set.
func Compare(t testing.TB, route, name string, rec *httptest.ResponseRecorder) {
	t.Helper()
	got := Render(rec.Code, rec.Header(), rec.Body.Bytes())
	path := Path(route, name)
	if os.Getenv(UpdateEnv) != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		return
	}
	want, err := os.ReadFile(path) //nolint:gosec // G304: path is built from the test's own route and name
	if err != nil {
		t.Fatalf("read golden %s: %v (run with %s=1 to create it)", path, err, UpdateEnv)
	}
	if got != string(want) {
		t.Errorf("refusal body drifted from %s\n--- want\n%s\n--- got\n%s", path, want, got)
	}
}

// RefusingGate is a REAL creditgate.Gate, wired so that a paid request from a
// principal with an organization but no signed billing subject is refused with
// the A0 PP-2 principal_provisioning 503 before any billing peer is contacted.
//
// It lets a handler test drive a real refusal through the real producer and the
// real route writer without standing up the billing service: billing is on
// (Enabled), the activation ceiling is AUTHORITY, and the principal the test
// supplies carries no `tokamak.billing.subject_id`.
func RefusingGate() *creditgate.Gate {
	log := zerolog.Nop()
	coordinator := billingadmission.NewCoordinator(billingadmission.Deps{}, billingadmission.Config{}, log)
	return creditgate.New(creditgate.Deps{
		Coordinator: coordinator,
		Enabled:     func() bool { return true },
		Authority:   func() bool { return true },
	}, log)
}
