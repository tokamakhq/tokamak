package capture

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// EnvelopeVersion is the capture record schema version.
const EnvelopeVersion = 1

// Event is everything the request path hands over: buffers that already
// exist (the raw body, the captured response head, the usage figures) and
// the labels usagemeta stamped. Building the stored record from it happens in
// the writer goroutine, never on the request path.
type Event struct {
	ExecutionID    string
	OrganizationID uint
	UserID         string
	TeamID         *int64
	APIKeyID       string

	ClientName      string
	UserAgent       string
	LaunchID        string
	ClientSessionID string
	RunID           string
	WorkloadClass   string
	Tags            []string
	TagsRejected    int
	RequestID       string
	TraceID         string

	Route            string
	Stream           bool
	ModelRequested   string
	ModelUpstream    string
	ModelEchoed      string
	Provider         string
	CredentialSource string

	// Request is the caller's body as sent. ForwardedModel/IncludeUsageForced
	// are the only two edits a forward may make, recorded as a diff.
	Request            []byte
	ForwardedModel     string
	IncludeUsageForced bool
	RequestHeaders     map[string]string

	Status            int
	UpstreamStatus    int
	ErrorClass        string
	FinishReason      string
	ErrorBody         string
	Response          []byte
	ResponseSSE       bool
	ResponseTruncated bool
	// ResponseOmitted is set when the memory budget was exhausted and only a
	// preview head was kept.
	ResponseOmitted bool
	ResponseHeaders map[string]string

	PromptTokens        int
	CompletionTokens    int
	CacheReadTokens     int
	CacheCreationTokens int
	CacheCreation1h     int
	UsageReported       bool

	DurationMS int
	TTFTMS     int
	StartedAt  time.Time
	EndedAt    time.Time

	Decision Decision
	// ReservedBytes is the memory-budget weight this event holds until the
	// writer has built it.
	ReservedBytes int64
}

// IndexRow is one capture_records row (no body bytes).
type IndexRow struct {
	ExecutionID         string    `json:"execution_id"`
	OrganizationID      uint      `json:"organization_id"`
	UserID              string    `json:"user_id,omitempty"`
	TeamID              *int64    `json:"team_id,omitempty"`
	APIKeyID            string    `json:"api_key_id,omitempty"`
	LaunchID            string    `json:"launch_id,omitempty"`
	ClientSessionID     string    `json:"client_session_id,omitempty"`
	RunID               string    `json:"run_id,omitempty"`
	Route               string    `json:"route"`
	Dialect             string    `json:"dialect"`
	ModelRequested      string    `json:"model_requested,omitempty"`
	ModelUpstream       string    `json:"model_upstream,omitempty"`
	Provider            string    `json:"provider,omitempty"`
	ClientName          string    `json:"client_name,omitempty"`
	WorkloadClass       string    `json:"workload_class,omitempty"`
	Tags                []string  `json:"tags"`
	TagsRejected        int       `json:"tags_rejected"`
	CaptureMode         Mode      `json:"capture_mode"`
	Status              int       `json:"status"`
	UpstreamStatus      int       `json:"upstream_status"`
	ErrorClass          string    `json:"error_class,omitempty"`
	FinishReason        string    `json:"finish_reason,omitempty"`
	Stream              bool      `json:"stream"`
	Partial             bool      `json:"partial"`
	Truncated           bool      `json:"truncated"`
	ContentOmitted      bool      `json:"content_omitted"`
	ReassemblyError     string    `json:"reassembly_error,omitempty"`
	PromptTokens        int       `json:"prompt_tokens"`
	CompletionTokens    int       `json:"completion_tokens"`
	CacheReadTokens     int       `json:"cache_read_tokens"`
	CacheCreationTokens int       `json:"cache_creation_tokens"`
	DurationMS          int       `json:"duration_ms"`
	TTFTMS              int       `json:"ttft_ms"`
	RequestBytes        int       `json:"request_bytes"`
	ResponseBytes       int       `json:"response_bytes"`
	Redactions          int       `json:"redactions"`
	BlockCount          int       `json:"block_count"`
	StorageProvider     string    `json:"storage_provider"`
	Bucket              string    `json:"bucket"`
	ObjectKey           string    `json:"object_key"`
	StoredBytes         int       `json:"stored_bytes"`
	PreviewText         string    `json:"preview_text,omitempty"`
	CreatedAt           time.Time `json:"created_at"`
	ExpiresAt           time.Time `json:"expires_at"`
}

// Built is a record ready for the outbox.
type Built struct {
	ExecutionID    string
	OrganizationID uint
	Destination    string
	ObjectKey      string
	// Payload is the gzip'd envelope JSON.
	Payload []byte
	// Sidecar is the gzip'd JSON of the blocks and blobs the record references
	// (nil when it references none).
	Sidecar []byte
	Index   IndexRow
}

// Sidecar is what Built.Sidecar decodes to.
type Sidecar struct {
	Blocks map[string]json.RawMessage `json:"blocks,omitempty"`
	Blobs  map[string]SidecarBlob     `json:"blobs,omitempty"`
}

// SidecarBlob is one hoisted media object.
type SidecarBlob struct {
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

// ObjectKey is the org-first, Hive-partitioned key of a record.
func ObjectKey(prefix string, orgID uint, at time.Time, executionID string) string {
	at = at.UTC()
	return joinKey(prefix, fmt.Sprintf("org=%d/dt=%s/hour=%02d/%s.json.gz", orgID, at.Format("2006-01-02"), at.Hour(), executionID))
}

// BlockKey is where a prompt block lives in its organization's bucket.
func BlockKey(prefix string, orgID uint, sha string) string {
	return joinKey(prefix, fmt.Sprintf("org=%d/blocks/%s/%s.json.gz", orgID, sha[:2], sha))
}

// BlobKey is where a hoisted image or document lives.
func BlobKey(prefix string, orgID uint, sha string) string {
	return joinKey(prefix, fmt.Sprintf("org=%d/blobs/%s/%s", orgID, sha[:2], sha))
}

func joinKey(prefix, rest string) string {
	prefix = strings.Trim(prefix, "/")
	if prefix == "" {
		return rest
	}
	return prefix + "/" + rest
}

// Build turns an event into its stored form: reassemble, redact, split into
// blocks, hoist media, gzip. prefix is the destination's key prefix, bucket
// its name (both for the index row).
func Build(ev Event, prefix, bucket string) (Built, error) {
	dialect := DialectForRoute(ev.Route)
	if ev.ModelRequested == "" {
		var head struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(ev.Request, &head) == nil {
			ev.ModelRequested = head.Model
		}
	}
	if ev.ModelUpstream == "" {
		ev.ModelUpstream = ev.ForwardedModel
	}
	full := ev.Decision.Mode == ModeFull
	settings := ev.Decision.Settings

	asm := Assembly{}
	if len(ev.Response) > 0 && !ev.ResponseOmitted {
		asm = Assemble(dialect, ev.Response, ev.ResponseSSE, ev.ResponseTruncated)
	} else if ev.Status == 0 || ev.ErrorClass == "client_cancelled" {
		asm.Partial = true
	}

	redactions := 0
	blocks := map[string][]byte{}
	var blobs []Blob
	var request any
	preview := ""
	if full {
		var req map[string]any
		dec := json.NewDecoder(bytes.NewReader(ev.Request))
		dec.UseNumber()
		if err := dec.Decode(&req); err == nil && req != nil {
			if settings.Redact {
				var n int
				_, n = RedactValue(req)
				redactions += n
			}
			var hoisted any
			hoisted, blobs = HoistMedia(req, settings.Images)
			req, _ = hoisted.(map[string]any)
			preview = firstUserText(req)
			request = Split(req, blocks)
		} else if len(ev.Request) > 0 {
			s := string(ev.Request)
			if settings.Redact {
				var n int
				s, n = RedactString(s)
				redactions += n
			}
			request = map[string]any{"raw": s}
		}
	}

	var final any
	var rawSSE string
	if full && asm.Final != nil {
		var f any
		dec := json.NewDecoder(bytes.NewReader(asm.Final))
		dec.UseNumber()
		if dec.Decode(&f) == nil {
			if settings.Redact {
				var n int
				f, n = RedactValue(f)
				redactions += n
			}
			f, _ = HoistMedia(f, settings.Images)
			final = f
		}
	}
	// Nothing lost when the folder did not understand the stream: the raw
	// text is kept for this record even when raw_sse is off.
	if full && (settings.RawSSE || asm.Error != "") && ev.ResponseSSE && len(ev.Response) > 0 {
		rawSSE = string(ev.Response)
		if settings.Redact {
			var n int
			rawSSE, n = RedactString(rawSSE)
			redactions += n
		}
	}
	errorBody := ev.ErrorBody
	if !full {
		errorBody = ""
	} else if settings.Redact {
		var n int
		errorBody, n = RedactString(errorBody)
		redactions += n
	}

	previewText := ""
	if full {
		p := strings.TrimSpace(clip(preview, previewBytes) + "\n" + asm.Preview)
		if settings.Redact {
			p, _ = RedactString(p)
		}
		previewText = p
	}

	// The hash is over the body as redacted (when redaction is on): a digest
	// of the raw bytes would let anyone holding the record confirm a guessed
	// secret. It identifies the stored request, not the wire bytes.
	requestHash := ev.Request
	if settings.Redact && len(ev.Request) > 0 {
		redacted, _ := RedactString(string(ev.Request))
		requestHash = []byte(redacted)
	}
	requestSection := map[string]any{"bytes": len(ev.Request), "sha256": Hash(requestHash)}
	if full {
		requestSection["body"] = request
		requestSection["headers"] = ev.RequestHeaders
		diff := map[string]any{}
		if ev.ForwardedModel != "" && ev.ForwardedModel != ev.ModelRequested {
			diff["model_from"], diff["model_to"] = ev.ModelRequested, ev.ForwardedModel
		}
		if ev.IncludeUsageForced {
			diff["include_usage_forced"] = true
		}
		requestSection["forwarded_diff"] = diff
	}
	responseSection := map[string]any{
		"status": ev.Status, "upstream_status": ev.UpstreamStatus, "error_class": nz(ev.ErrorClass),
		"finish_reason": nz(ev.FinishReason), "terminal_event": nz(asm.Terminal), "partial": asm.Partial,
		"truncated": ev.ResponseTruncated, "omitted": ev.ResponseOmitted, "bytes": len(ev.Response),
		"reassembly_error": nz(asm.Error), "headers": ev.ResponseHeaders,
	}
	if full {
		responseSection["final"] = final
		if rawSSE != "" {
			responseSection["raw_sse"] = rawSSE
		}
		if errorBody != "" {
			responseSection["error_body"] = errorBody
		}
		if ev.ResponseOmitted && len(ev.Response) > 0 {
			p, _ := RedactString(string(ev.Response))
			responseSection["preview"] = p
		}
	} else {
		responseSection["final"] = "[OMITTED]"
	}

	envelope := map[string]any{
		"envelope_version": EnvelopeVersion,
		"execution_id":     ev.ExecutionID,
		"captured_at":      ev.EndedAt.UTC(),
		"capture_mode":     ev.Decision.Mode,
		"content_omitted":  ev.Decision.ContentOmitted || !full,
		"identity": map[string]any{
			"organization_id": ev.OrganizationID, "user_id": ev.UserID, "team_id": ev.TeamID, "api_key_id": nz(ev.APIKeyID),
		},
		"client": map[string]any{
			"client_name": nz(ev.ClientName), "user_agent": nz(ev.UserAgent), "launch_id": nz(ev.LaunchID),
			"client_session_id": nz(ev.ClientSessionID), "run_id": nz(ev.RunID), "workload_class": nz(ev.WorkloadClass),
			"tags": nonNilTags(ev.Tags), "tags_rejected": ev.TagsRejected, "request_id": nz(ev.RequestID), "trace_id": nz(ev.TraceID),
		},
		"routing": map[string]any{
			"route": ev.Route, "dialect": dialect, "stream": ev.Stream, "model_requested": nz(ev.ModelRequested),
			"model_upstream": nz(ev.ModelUpstream), "model_echoed": nz(ev.ModelEchoed), "provider": nz(ev.Provider),
			"credential_source": nz(ev.CredentialSource),
		},
		"request":  requestSection,
		"response": responseSection,
		"usage": map[string]any{
			"prompt_tokens": ev.PromptTokens, "completion_tokens": ev.CompletionTokens, "cache_read_tokens": ev.CacheReadTokens,
			"cache_creation_tokens": ev.CacheCreationTokens, "cache_creation_1h_tokens": ev.CacheCreation1h, "usage_reported": ev.UsageReported,
		},
		"timing": map[string]any{
			"started_at": ev.StartedAt.UTC(), "ended_at": ev.EndedAt.UTC(), "duration_ms": ev.DurationMS, "time_to_first_token_ms": ev.TTFTMS,
		},
		"redaction": map[string]any{"enabled": settings.Redact, "method": "regex", "version": RedactorVersion, "count": redactions},
		"note":      "Capture records are never billing evidence; cost lives on token_usage (join on execution_id).",
	}
	payload, err := gzipJSON(envelope)
	if err != nil {
		return Built{}, err
	}
	var sidecar []byte
	if len(blocks) > 0 || len(blobs) > 0 {
		sc := Sidecar{Blocks: map[string]json.RawMessage{}, Blobs: map[string]SidecarBlob{}}
		for h, b := range blocks {
			sc.Blocks[h] = b
		}
		for _, b := range blobs {
			sc.Blobs[b.SHA256] = SidecarBlob{MediaType: b.MediaType, Data: base64.StdEncoding.EncodeToString(b.Data)}
		}
		if sidecar, err = gzipJSON(sc); err != nil {
			return Built{}, err
		}
	}

	key := ObjectKey(prefix, ev.OrganizationID, ev.EndedAt, ev.ExecutionID)
	retention := settings.RetentionDays
	if retention <= 0 {
		retention = 90
	}
	idx := IndexRow{
		ExecutionID: ev.ExecutionID, OrganizationID: ev.OrganizationID, UserID: ev.UserID, TeamID: ev.TeamID,
		APIKeyID: ev.APIKeyID, LaunchID: ev.LaunchID, ClientSessionID: ev.ClientSessionID, RunID: ev.RunID,
		Route: ev.Route, Dialect: dialect, ModelRequested: ev.ModelRequested, ModelUpstream: ev.ModelUpstream,
		Provider: ev.Provider, ClientName: ev.ClientName, WorkloadClass: ev.WorkloadClass, Tags: nonNilTags(ev.Tags),
		TagsRejected: ev.TagsRejected, CaptureMode: ev.Decision.Mode, Status: ev.Status, UpstreamStatus: ev.UpstreamStatus,
		ErrorClass: ev.ErrorClass, FinishReason: ev.FinishReason, Stream: ev.Stream, Partial: asm.Partial,
		Truncated: ev.ResponseTruncated, ContentOmitted: ev.Decision.ContentOmitted || !full, ReassemblyError: asm.Error,
		PromptTokens: ev.PromptTokens, CompletionTokens: ev.CompletionTokens, CacheReadTokens: ev.CacheReadTokens,
		CacheCreationTokens: ev.CacheCreationTokens, DurationMS: ev.DurationMS, TTFTMS: ev.TTFTMS,
		RequestBytes: len(ev.Request), ResponseBytes: len(ev.Response), Redactions: redactions, BlockCount: len(blocks),
		StorageProvider: ev.Decision.Destination, Bucket: bucket, ObjectKey: key, StoredBytes: len(payload),
		PreviewText: previewText, CreatedAt: ev.EndedAt.UTC(), ExpiresAt: ev.EndedAt.UTC().AddDate(0, 0, retention),
	}
	return Built{ExecutionID: ev.ExecutionID, OrganizationID: ev.OrganizationID, Destination: ev.Decision.Destination,
		ObjectKey: key, Payload: payload, Sidecar: sidecar, Index: idx}, nil
}

// firstUserText finds the first user turn's text, for the search preview.
func firstUserText(req map[string]any) string {
	for _, key := range []string{"messages", "input"} {
		switch v := req[key].(type) {
		case string:
			return v
		case []any:
			for _, m := range v {
				mm, _ := m.(map[string]any)
				if mm["role"] != "user" {
					continue
				}
				switch c := mm["content"].(type) {
				case string:
					return c
				case []any:
					var parts []string
					for _, p := range c {
						pm, _ := p.(map[string]any)
						if t, _ := pm["text"].(string); t != "" && !injectedContext(t) {
							parts = append(parts, t)
						}
					}
					if len(parts) > 0 {
						return strings.Join(parts, "\n")
					}
				}
			}
		}
	}
	return ""
}

// injectedContext reports a user text block a coding agent adds around the
// person's prompt (Claude Code's <system-reminder> blocks and its environment
// preamble), which must not become the search preview or session title.
func injectedContext(t string) bool {
	t = strings.TrimSpace(t)
	return strings.HasPrefix(t, "<system-reminder>") || strings.HasPrefix(t, "<environment") ||
		strings.HasPrefix(t, "# Environment") || strings.HasPrefix(t, "<command-")
}

func gzipJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	enc := json.NewEncoder(zw)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Gunzip decodes a stored object. Objects are written gzipped, but a proxy in
// front of an organization's bucket can hand back the decoded bytes: Cloudflare
// in front of an S3-compatible origin decompresses a Content-Encoding: gzip
// body for a client that does not accept gzip, which is what the AWS SDK
// declares on every GetObject. Bytes that are not a gzip member are therefore
// taken as the already-decoded object rather than rejected.
func Gunzip(b []byte) ([]byte, error) {
	if !IsGzip(b) {
		return b, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	var out bytes.Buffer
	if _, err := out.ReadFrom(zr); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// IsGzip reports whether b starts with the gzip magic number.
func IsGzip(b []byte) bool { return len(b) >= 2 && b[0] == 0x1f && b[1] == 0x8b }

// GzipJSON is gzipJSON for callers outside the package.
func GzipJSON(v any) ([]byte, error) { return gzipJSON(v) }

func nz(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nonNilTags(t []string) []string {
	if t == nil {
		return []string{}
	}
	return t
}
