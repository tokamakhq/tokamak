package clienttelemetry

import (
	"context"
	"strings"
	"testing"
	"time"

	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logpb "go.opentelemetry.io/proto/otlp/logs/v1"
	resource "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"
)

type captureRepo struct{ stored []Event }

func (r *captureRepo) Store(_ context.Context, events []Event) error {
	r.stored = append(r.stored, events...)
	return nil
}

type capturePolicy struct{ on map[uint]bool }

func (p capturePolicy) PromptCaptureEnabled(_ context.Context, org uint) bool { return p.on[org] }

func promptRecord(now time.Time, prompt string) *logs.ExportLogsServiceRequest {
	record := &logpb.LogRecord{
		TimeUnixNano: uint64(now.UnixNano()),
		Body:         &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: "claude_code.user_prompt"}},
		Attributes: []*common.KeyValue{
			attr("event.name", "user_prompt"),
			attr("session.id", "8f1c2d3e-4b5a-6c7d-8e9f-0a1b2c3d4e5f"),
			attr("prompt", prompt),
		},
	}
	return &logs.ExportLogsServiceRequest{ResourceLogs: []*logpb.ResourceLogs{{
		Resource:  &resource.Resource{Attributes: []*common.KeyValue{attr("service.name", "claude-code")}},
		ScopeLogs: []*logpb.ScopeLogs{{LogRecords: []*logpb.LogRecord{record}}},
	}}}
}

func TestParseCarriesPromptTextOutsideAttrsAndBoundsIt(t *testing.T) {
	now := time.Now().UTC()
	long := strings.Repeat("é", MaxPromptLength) // 2 bytes per rune: must cut on a rune edge
	wire, _ := proto.Marshal(promptRecord(now, "  fix the CORS preflight on the gateway  "))
	events, _, err := Parse("logs", wire, true, "claude-code", now)
	if err != nil || len(events) != 1 {
		t.Fatalf("parse: %v %d", err, len(events))
	}
	if events[0].PromptText != "fix the CORS preflight on the gateway" {
		t.Fatalf("prompt text = %q", events[0].PromptText)
	}
	if _, leaked := events[0].Attrs["prompt"]; leaked {
		t.Fatal("prompt must never be an event attribute")
	}
	wire, _ = proto.Marshal(promptRecord(now, long))
	events, _, err = Parse("logs", wire, true, "claude-code", now)
	if err != nil || len(events) != 1 {
		t.Fatalf("parse long: %v", err)
	}
	if got := events[0].PromptText; len(got) > MaxPromptLength || !strings.HasPrefix(long, got) || strings.ContainsRune(got, '�') {
		t.Fatalf("long prompt not truncated on a rune boundary: len=%d", len(got))
	}
	// A non-prompt record never carries text even if a client attaches one.
	other := promptRecord(now, "should not survive")
	other.ResourceLogs[0].ScopeLogs[0].LogRecords[0].Body = &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: "claude_code.api_request"}}
	other.ResourceLogs[0].ScopeLogs[0].LogRecords[0].Attributes[0] = attr("event.name", "api_request")
	wire, _ = proto.Marshal(other)
	events, _, _ = Parse("logs", wire, true, "claude-code", now)
	if len(events) != 1 || events[0].PromptText != "" {
		t.Fatalf("api_request carried prompt text: %+v", events)
	}
}

func TestIngestBlanksPromptTextUnlessTheOrganizationOptedIn(t *testing.T) {
	org := uint(7)
	scope := Scope{UserID: 3, OrganizationID: &org}
	events := []Event{{ID: "a", Signal: "logs", Name: "claude_code.user_prompt", OccurredAt: time.Now(), SessionID: "s1", PromptText: "the ask"}}

	off := &captureRepo{}
	if err := NewServiceWithCapture(off, capturePolicy{on: map[uint]bool{}}).Ingest(context.Background(), scope, events); err != nil {
		t.Fatal(err)
	}
	if off.stored[0].PromptText != "" {
		t.Fatal("prompt text survived ingest for an organization that did not opt in")
	}
	none := &captureRepo{}
	if err := NewService(none).Ingest(context.Background(), scope, events); err != nil {
		t.Fatal(err)
	}
	if none.stored[0].PromptText != "" {
		t.Fatal("prompt text survived ingest with no capture policy at all")
	}
	on := &captureRepo{}
	if err := NewServiceWithCapture(on, capturePolicy{on: map[uint]bool{7: true}}).Ingest(context.Background(), scope, events); err != nil {
		t.Fatal(err)
	}
	if on.stored[0].PromptText != "the ask" {
		t.Fatalf("prompt text lost for an opted-in organization: %q", on.stored[0].PromptText)
	}
	// The caller's slice is never mutated: a retry after a failed store must
	// still see the text it was handed.
	if events[0].PromptText != "the ask" {
		t.Fatal("ingest mutated the caller's events")
	}
}
