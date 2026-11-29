package archive

import (
	"encoding/json"
	"time"
)

// ArchiveRecord represents metadata for an archived request/response payload.
type ArchiveRecord struct {
	ID                  int64     `json:"id"`
	RequestID           string    `json:"request_id"`
	UserID              string    `json:"user_id"`
	ChatProjectID       *string   `json:"chat_project_id,omitempty"`
	Model               string    `json:"model"`
	Provider            string    `json:"provider"`
	PromptTokens        int       `json:"prompt_tokens"`
	CompletionTokens    int       `json:"completion_tokens"`
	TotalTokens         int       `json:"total_tokens"`
	RequestType         string    `json:"request_type"`
	S3Bucket            string    `json:"s3_bucket"`
	S3Key               string    `json:"s3_key"`
	PayloadSizeBytes    int64     `json:"payload_size_bytes"`
	CompressedSizeBytes int64     `json:"compressed_size_bytes"`
	ArchivedAt          time.Time `json:"archived_at"`
	CreatedAt           time.Time `json:"created_at"`
}

// ArchivePayload is the full payload written to S3.
type ArchivePayload struct {
	RequestID string          `json:"request_id"`
	UserID    string          `json:"user_id"`
	ProjectID *string         `json:"project_id,omitempty"`
	Model     string          `json:"model"`
	Provider  string          `json:"provider"`
	Timestamp time.Time       `json:"timestamp"`
	Request   json.RawMessage `json:"request"`
	Response  json.RawMessage `json:"response"`
	Usage     ArchiveUsage    `json:"usage"`
	Metadata  ArchiveMetadata `json:"metadata,omitempty"`
}

// ArchiveUsage holds token usage within the payload.
type ArchiveUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ArchiveMetadata holds extra context.
type ArchiveMetadata struct {
	Stream      bool    `json:"stream"`
	ClientName  *string `json:"client_name,omitempty"`
	RequestType string  `json:"request_type"`
}

// ArchiveFilter provides optional filters for querying archive records.
type ArchiveFilter struct {
	UserID    *string
	Model     *string
	StartDate *time.Time
	EndDate   *time.Time
	Limit     int
	Offset    int
}
