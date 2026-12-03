//go:build unix

package launcher

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestAFifoInTheStaticRootDoesNotBlock(t *testing.T) {
	root, docs := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("APP"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(root, "pipe"), filepath.Join(docs, "pipe.html")} {
		if err := syscall.Mkfifo(p, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h, err := WebSite(root, docs).Handler(http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	closeSite(t, h)
	for path, want := range map[string]string{"/pipe": "APP", "/docs/pipe": "404 page not found\n"} {
		done := make(chan string, 1)
		go func() {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			done <- rec.Body.String()
		}()
		select {
		case got := <-done:
			if got != want {
				t.Errorf("%s: got %q, want %q", path, got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: opening a FIFO blocked the request", path)
		}
	}
}
