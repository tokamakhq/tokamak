// Package unknownmodel records an inference request answered 404 because
// nothing can serve the model it named.
//
// Every such answer is counted, on the existing reject series and on
// tokamak_inference_unknown_model_total by endpoint family and by what
// answered it, and is logged at most once per credential per SampleInterval.
// The log line names the requested model, truncated to MaxLoggedModelBytes,
// with the organization, principal and API-key row id, so a client stuck in a
// loop on a model Tokamak does not carry can be identified from logs alone. It
// never carries the request body or any credential material.
package unknownmodel

import (
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	"tokamak/core/internal/domain/inferencemetrics"
)

// SampleInterval is the shortest gap between two log lines for one credential.
const SampleInterval = time.Minute

// MaxLoggedModelBytes bounds the logged model string. The field is
// caller-supplied and may be any length up to the body limit.
const MaxLoggedModelBytes = 128

// samplerMaxKeys bounds the sampler's memory. Keys are authenticated
// credentials (an API-key row id, or a user id), never caller-chosen strings.
const samplerMaxKeys = 4096

// Note records one unknown-model 404 written by a dialect handler.
func Note(c *gin.Context, model string) {
	note(c, model, inferencemetrics.UnknownModelHandler)
}

// NoteReplayed records one unknown-model 404 the model gate replayed.
func NoteReplayed(c *gin.Context, model string) {
	note(c, model, inferencemetrics.UnknownModelReplayed)
}

// notedKey marks a request answered as an unknown model, so the model gate
// records only that 404 and never another one a handler might write.
const notedKey = "tokamak.unknown_model_noted"

// Noted reports whether Note or NoteReplayed ran for this request.
func Noted(c *gin.Context) bool { return c != nil && c.GetBool(notedKey) }

func note(c *gin.Context, model, answeredBy string) {
	inferencemetrics.ObserveReject(inferencemetrics.StageModel, inferencemetrics.CodeModelNotFound)
	path := ""
	if c != nil {
		c.Set(notedKey, true)
		path = c.FullPath()
	}
	inferencemetrics.ObserveUnknownModel(inferencemetrics.EndpointFamily(path), answeredBy)
	defaultSampler.record(c, path, model, answeredBy, time.Now())
}

var defaultSampler = newSampler(SampleInterval, samplerMaxKeys)

type samplerEntry struct {
	last       time.Time
	suppressed int
}

type sampler struct {
	interval time.Duration
	max      int
	mu       sync.Mutex
	entries  map[string]*samplerEntry
	// emit is the log sink; tests replace it.
	emit func(line logLine)
}

// logLine is what one sampled log line carries.
type logLine struct {
	Path          string
	Model         string
	ModelBytes    int
	OrgID         int64
	UserID        int64
	PrincipalType string
	APIKeyID      string
	AnsweredBy    string
	Suppressed    int
}

func newSampler(interval time.Duration, max int) *sampler {
	return &sampler{interval: interval, max: max, entries: map[string]*samplerEntry{}, emit: writeLog}
}

func (s *sampler) record(c *gin.Context, path, model, answeredBy string, now time.Time) {
	var principal contract.Principal
	if c != nil {
		if ar, ok := contract.AuthorizedRequestFromContext(c); ok {
			principal = ar.Principal
		}
	}
	key := "anonymous"
	switch {
	case principal.APIKeyID != "":
		key = "k:" + principal.APIKeyID
	case principal.ID > 0:
		key = "u:" + strconv.FormatInt(principal.ID, 10)
	}
	suppressed, ok := s.allow(key, now)
	if !ok {
		return
	}
	s.emit(logLine{
		Path:          path,
		Model:         Truncate(model, MaxLoggedModelBytes),
		ModelBytes:    len(model),
		OrgID:         principal.OrgID,
		UserID:        principal.ID,
		PrincipalType: string(principal.Type),
		APIKeyID:      principal.APIKeyID,
		AnsweredBy:    answeredBy,
		Suppressed:    suppressed,
	})
}

// allow reports whether key may log at now, and how many lines it suppressed
// since its last one.
func (s *sampler) allow(key string, now time.Time) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[key]
	if ok && now.Sub(e.last) < s.interval && !now.Before(e.last) {
		e.suppressed++
		return 0, false
	}
	if !ok {
		if len(s.entries) >= s.max {
			s.evictLocked(now)
		}
		e = &samplerEntry{}
		s.entries[key] = e
	}
	suppressed := e.suppressed
	e.last, e.suppressed = now, 0
	return suppressed, true
}

// evictLocked drops idle entries, or everything when none is idle. Losing an
// entry only lets that credential log one line early.
func (s *sampler) evictLocked(now time.Time) {
	for k, e := range s.entries {
		if now.Sub(e.last) >= s.interval {
			delete(s.entries, k)
		}
	}
	if len(s.entries) >= s.max {
		s.entries = make(map[string]*samplerEntry, s.max)
	}
}

func writeLog(l logLine) {
	log.Warn().
		Str("path", l.Path).
		Str("model", l.Model).
		Int("model_bytes", l.ModelBytes).
		Int64("org_id", l.OrgID).
		Int64("user_id", l.UserID).
		Str("principal_type", l.PrincipalType).
		Str("api_key_id", l.APIKeyID).
		Str("answered_by", l.AnsweredBy).
		Int("suppressed_since_last", l.Suppressed).
		Msg("[inference] unknown model requested (sampled: at most one line per credential per minute)")
}

// Truncate cuts s to at most max bytes without splitting a UTF-8 sequence.
func Truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
