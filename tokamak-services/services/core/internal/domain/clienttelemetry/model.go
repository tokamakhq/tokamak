// Package clienttelemetry stores reported client activity separately from routed
// inference. It has no usage recorder, pricing, reservation or billing dependency.
package clienttelemetry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

const MaxRecords = 2000

type Scope struct {
	UserID                 uint
	OrganizationID, TeamID *uint
	APIKeyID               *string
}

type Event struct {
	ID     string
	Scope  Scope
	Signal string
	Client string
	// Name is the record's own (namespaced) name; Kind is what the adapter
	// registry says it means. Reads fold and count by Kind, never by Name.
	Name       string
	Kind       Kind
	Operation  string
	Model      string
	OccurredAt time.Time
	DurationMS *float64
	Failed     bool
	// Data holds only allowlisted metric values/temporality, never raw bodies.
	Data json.RawMessage
	// SessionID is the client-declared session identity (OTel `session.id`),
	// bounded to 64 label-shaped characters. It groups events into a
	// client_sessions row and never grants scope: the scope is the
	// authenticated principal's.
	SessionID string
	// LaunchID is the id `tokamak launch` minted for the exporting process
	// (X-Tokamak-Launch-Id / tokamak.launch.id); the same id rides on the
	// inference requests, which is how the reconciler joins the two sides.
	// PromptID names the prompt a record belongs to and RequestRef the
	// request id the client saw on its inference response, when the client
	// records them. All three are bounded labels.
	LaunchID   string
	PromptID   string
	RequestRef string
	// Attrs is the ALLOWLISTED attribute subset (AllowedAttributes), never the
	// raw attribute set. Nil means none survived.
	Attrs map[string]string
	// Numeric is the value of a numeric metric point (sum or gauge), used only
	// to fold the session projection. Delta reports delta temporality; a
	// cumulative sum is never added into a counter (it would double count).
	Numeric *float64
	Delta   bool
	// PromptText is the body of a `user_prompt` event when the client exported
	// it (OTEL_LOG_USER_PROMPTS). It is NEVER written to
	// client_telemetry_events: the ingest service blanks it unless the
	// organization has FeatureInsightsPromptSummaries on, and the repository then
	// stores it in the short-lived client_prompt_captures table only.
	// Excluded from every JSON shape so no diagnostic or log can carry it.
	PromptText string `json:"-"`
	// Tokens is one response's client-reported token breakdown by canonical
	// class, read off a log record whose rule has TokenAttrs (Codex's
	// response.completed). It feeds the session fold only and, like
	// PromptText, never reaches the event row or any JSON shape.
	Tokens map[string]int64 `json:"-"`
}

// MaxPromptLength bounds a captured prompt (the schema CHECK). Longer prompts are
// truncated, not dropped: the summariser wants the ask, not the paste.
const MaxPromptLength = 16384

type Repository interface {
	Store(context.Context, []Event) error
}

// Sample is one record NAME a client exported (never a value), with the kind
// the registry gave it: the operator's view of what a client sends and what
// is still unmapped. Bounded per client and signal by the repository.
type Sample struct {
	Client, Signal, Name string
	Kind                 Kind
	Count                int64
}

// SampleRecorder is the optional persistence side of the vocabulary sampler;
// a repository that does not implement it records nothing.
type SampleRecorder interface {
	RecordSamples(context.Context, []Sample) error
}

// ExportContext is what the transport knew about an export beyond its body:
// the declared client (X-Client-Name) and the launch id header.
type ExportContext struct {
	Client   string
	LaunchID string
}

// ParseResult is one export after sanitisation.
type ParseResult struct {
	Events []Event
	// Rejected counts records outside the retention window or over the
	// metadata limits (reported back as OTLP partial success).
	Rejected int64
	// Samples are the distinct record names of this export with the kind
	// each was given (bounded), for the vocabulary sampler.
	Samples []Sample
}

// CapturePolicy decides whether an organization's prompt text may be kept
// long enough to be summarised. It is the organization's own switch
// (organization.FeatureInsightsPromptSummaries); nil means never.
type CapturePolicy interface {
	PromptCaptureEnabled(ctx context.Context, organizationID uint) bool
}

type Service struct {
	repo    Repository
	capture CapturePolicy
}

func NewService(repo Repository) *Service { return &Service{repo: repo} }

// NewServiceWithCapture is NewService plus the prompt-capture switch.
func NewServiceWithCapture(repo Repository, capture CapturePolicy) *Service {
	return &Service{repo: repo, capture: capture}
}

// Ingest stores one export's events under the authenticated scope.
func (s *Service) Ingest(ctx context.Context, scope Scope, events []Event) error {
	return s.IngestExport(ctx, scope, &ParseResult{Events: events})
}

// IngestExport is Ingest plus the vocabulary samples the parse produced,
// recorded best-effort after the events are stored: a sampler failure never
// fails an export.
func (s *Service) IngestExport(ctx context.Context, scope Scope, result *ParseResult) error {
	if scope.UserID == 0 || scope.OrganizationID == nil || *scope.OrganizationID == 0 {
		return errors.New("authenticated telemetry organization and principal required")
	}
	if result == nil {
		return nil
	}
	events := result.Events
	if len(events) > MaxRecords {
		return errors.New("telemetry batch exceeds record limit")
	}
	if s == nil || s.repo == nil {
		if len(events) == 0 {
			return nil
		}
		return errors.New("client telemetry persistence unavailable")
	}
	if len(events) == 0 {
		s.recordSamples(ctx, result.Samples)
		return nil
	}
	// Prompt text leaves this function only when the organization asked for
	// summaries; otherwise the attribute is gone before persistence, exactly
	// as every other unlisted attribute is.
	keepPrompts := s.capture != nil && s.capture.PromptCaptureEnabled(ctx, *scope.OrganizationID)
	owned := make([]Event, len(events))
	for i, event := range events {
		event.Scope = scope
		if !keepPrompts {
			event.PromptText = ""
		}
		// The same export from two credentials/tenants must never collide.
		identity, _ := json.Marshal(struct {
			Scope      Scope
			Signal, ID string
		}{scope, event.Signal, event.ID})
		hash := sha256.Sum256(identity)
		event.ID = hex.EncodeToString(hash[:])
		owned[i] = event
	}
	if err := s.repo.Store(ctx, owned); err != nil {
		return err
	}
	s.recordSamples(ctx, result.Samples)
	return nil
}

func (s *Service) recordSamples(ctx context.Context, samples []Sample) {
	if len(samples) == 0 {
		return
	}
	if rec, ok := s.repo.(SampleRecorder); ok {
		_ = rec.RecordSamples(ctx, samples)
	}
}
