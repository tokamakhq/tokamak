package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

const (
	modelDelay     = "usagestub-delay"
	modelIdle      = "usagestub-idle"
	modelTerminate = "usagestub-terminate"
	modelZero      = "usagestub-zero"
	maxBodyBytes   = 2 << 20
)

// Counts are synthetic wire evidence, not tokenizer output or financial prices.
// Messages input excludes read/create cache tokens; Chat/Responses input includes
// cached tokens, exactly as in the respective native dialects.
type config struct {
	InputTokens     int
	OutputTokens    int
	CachedTokens    int
	CacheCreate     int
	CacheCreate1h   int
	ReasoningTokens int
	ImageCount      int
	FirstDelay      time.Duration
	Delay           time.Duration
	Idle            time.Duration
	ErrorStatus     int
	TerminateAfter  int
}

func defaultConfig() config {
	return config{
		InputTokens: 13, OutputTokens: 7, CachedTokens: 3, CacheCreate: 2,
		CacheCreate1h: 1, ReasoningTokens: 2, ImageCount: 1,
		FirstDelay: 50 * time.Millisecond, Delay: 250 * time.Millisecond,
		Idle: 250 * time.Millisecond, ErrorStatus: http.StatusInternalServerError, TerminateAfter: 1,
	}
}

func (c config) validate() error {
	for _, count := range []int{c.InputTokens, c.OutputTokens, c.CachedTokens, c.CacheCreate, c.CacheCreate1h, c.ReasoningTokens} {
		if count < 0 || count > 1_000_000 {
			return fmt.Errorf("synthetic token counts must be between 0 and 1000000")
		}
	}
	if c.CachedTokens > c.InputTokens || c.CacheCreate1h > c.CacheCreate || c.ReasoningTokens > c.OutputTokens {
		return fmt.Errorf("cache/reasoning detail counts must fit their native parent count")
	}
	for _, delay := range []time.Duration{c.FirstDelay, c.Delay, c.Idle} {
		if delay < 0 || delay > time.Minute {
			return fmt.Errorf("configured delays must be between 0 and 1m")
		}
	}
	if c.ErrorStatus < 400 || c.ErrorStatus > 599 || c.TerminateAfter < 1 || c.TerminateAfter > 32 || c.ImageCount < 1 || c.ImageCount > 10 {
		return fmt.Errorf("invalid bounded error status, termination frame count or image count")
	}
	return nil
}

type stub struct {
	config config
	nextID atomic.Uint64
}

func newStub(c config) *stub {
	return &stub{config: c}
}

var legacyStub = newStub(defaultConfig())

func (s *stub) handler() http.Handler {
	mux := http.NewServeMux()
	for _, prefix := range []string{"", "/v1"} {
		mux.HandleFunc(prefix+"/models", handleModels)
		mux.HandleFunc(prefix+"/chat/completions", s.chat)
		mux.HandleFunc(prefix+"/messages", s.messages)
		mux.HandleFunc(prefix+"/responses", s.responses)
		mux.HandleFunc(prefix+"/images/generations", s.images)
		mux.HandleFunc(prefix+"/images/edits", s.images)
	}
	return mux
}

func (s *stub) usageFor(model string) config {
	c := s.config
	if modelCase(model) == modelZero {
		c.InputTokens, c.OutputTokens, c.CachedTokens = 0, 0, 0
		c.CacheCreate, c.CacheCreate1h, c.ReasoningTokens = 0, 0, 0
	}
	return c
}

func modelCase(model string) string {
	return model[strings.LastIndex(model, "/")+1:]
}

func pause(ctx context.Context, delay time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	if delay == 0 {
		return true
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

func (s *stub) waitBefore(r *http.Request, model string, stream bool) bool {
	if modelCase(model) == modelDelay && !pause(r.Context(), s.config.Delay) {
		return false
	}
	if !stream && modelCase(model) == modelIdle && !pause(r.Context(), s.config.Idle) {
		return false
	}
	return r.Context().Err() == nil
}

// Local test-only server: it never loads keys, makes upstream requests or stores
// caller bodies. Reject inherited provider/financial credentials at process boot.
func rejectSecretEnvironment(environment []string) error {
	for _, item := range environment {
		name, value, _ := strings.Cut(item, "=")
		if value == "" {
			continue
		}
		upper := strings.ToUpper(name)
		for _, fragment := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "API_KEY", "APIKEY", "DSN", "DATABASE_URL", "PGPASS", "AUTHORIZATION", "COOKIE", "PRIVATE_KEY"} {
			if strings.Contains(upper, fragment) {
				return fmt.Errorf("inherited secret setting is forbidden: %s", name)
			}
		}
		for _, prefix := range []string{"TOKAMAK_", "OPENAI_", "ANTHROPIC_", "AWS_", "AZURE_", "STRIPE_", "AIRWALLEX_", "GOOGLE_APPLICATION_", "TEST_GATEWAY_", "TEST_ACCESS_"} {
			if strings.HasPrefix(upper, prefix) {
				return fmt.Errorf("inherited provider setting is forbidden: %s", name)
			}
		}
		if upper == "HTTP_PROXY" || upper == "HTTPS_PROXY" || upper == "ALL_PROXY" {
			return fmt.Errorf("inherited proxy setting is forbidden: %s", name)
		}
	}
	return nil
}
