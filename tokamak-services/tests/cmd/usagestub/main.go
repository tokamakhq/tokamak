// Command usagestub is a deterministic, credential-free upstream for local
// usage tests. It serves native Chat, Messages, Responses and Images shapes,
// makes no outbound calls and stores no request data. See scripts/performance
// for the local-only measurement manifest contract. Explicit :9876 binding is
// retained for the existing dev-container invocation; local default is loopback.
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
	"time"
)

const (
	modelOK   = "usagestub-mini"
	modelFail = "usagestub-error"
)

func main() {
	c := defaultConfig()
	addr := flag.String("addr", "127.0.0.1:9876", "listen address (local default; :9876 is for isolated dev containers)")
	flag.IntVar(&c.InputTokens, "input-tokens", c.InputTokens, "synthetic input tokens")
	flag.IntVar(&c.OutputTokens, "output-tokens", c.OutputTokens, "synthetic output tokens")
	flag.IntVar(&c.CachedTokens, "cached-tokens", c.CachedTokens, "synthetic cached input tokens")
	flag.IntVar(&c.CacheCreate, "cache-create-tokens", c.CacheCreate, "Messages cache creation tokens")
	flag.IntVar(&c.CacheCreate1h, "cache-create-1h-tokens", c.CacheCreate1h, "Messages 1h cache creation subset")
	flag.IntVar(&c.ReasoningTokens, "reasoning-tokens", c.ReasoningTokens, "Responses reasoning output subset")
	flag.IntVar(&c.ImageCount, "image-count", c.ImageCount, "default synthetic image count (1..10)")
	flag.DurationVar(&c.FirstDelay, "first-delay", c.FirstDelay, "stream delay before first event (0..1m)")
	flag.DurationVar(&c.Delay, "delay", c.Delay, "usagestub-delay pre-header delay (0..1m)")
	flag.DurationVar(&c.Idle, "idle", c.Idle, "usagestub-idle pause after first event (0..1m)")
	flag.IntVar(&c.ErrorStatus, "error-status", c.ErrorStatus, "error-model HTTP status (400..599)")
	flag.IntVar(&c.TerminateAfter, "terminate-after", c.TerminateAfter, "terminate-model maximum data frames before incomplete EOF (1..32)")
	flag.Parse()
	if flag.NArg() != 0 {
		log.Fatal("unexpected positional arguments")
	}
	if err := rejectSecretEnvironment(os.Environ()); err != nil {
		log.Fatal(err)
	}
	if err := c.validate(); err != nil {
		log.Fatal(err)
	}
	server := &http.Server{
		Addr: *addr, Handler: newStub(c).handler(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 3*time.Minute + 5*time.Second, IdleTimeout: 30 * time.Second,
		MaxHeaderBytes: 16 << 10,
	}
	log.Printf("usagestub listening on %s (synthetic only; no upstream credentials)", *addr)
	log.Fatal(server.ListenAndServe())
}

func handleModels(w http.ResponseWriter, _ *http.Request) {
	data := make([]map[string]any, 0, 6)
	for _, model := range []string{modelOK, modelFail, modelDelay, modelIdle, modelTerminate, modelZero} {
		data = append(data, map[string]any{"id": model, "object": "model", "owned_by": "usagestub"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// Kept for the legacy regression tests and existing in-package test callers.
func handleChat(w http.ResponseWriter, r *http.Request) {
	legacyStub.chat(w, r)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
