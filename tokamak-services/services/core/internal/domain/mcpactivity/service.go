package mcpactivity

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"
)

const RetentionDays = 30

var ErrInvalid = errors.New("invalid MCP activity query")
var writes = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "tokamak_mcp_history_writes_total", Help: "Organization MCP history persistence attempts; failure does not change the tool response."}, []string{"outcome"})

func PrometheusCollectors() []prometheus.Collector { return []prometheus.Collector{writes} }

type Record struct {
	ID             int64     `json:"id,string"`
	OrganizationID int64     `json:"-"`
	ActorID        int64     `json:"actor_id,string"`
	CreatedAt      time.Time `json:"created_at"`
	RequestID      string    `json:"request_id"`
	GrantID        string    `json:"grant_id"`
	TraceID        string    `json:"trace_id"`
	HTTPMethod     string    `json:"http_method"`
	HTTPStatus     int       `json:"http_status"`
	MCPMethod      string    `json:"mcp_method"`
	Tool           string    `json:"tool"`
	Outcome        string    `json:"outcome"`
	DurationMS     int64     `json:"duration_ms"`
}

type Query struct {
	OrganizationID, ActorID int64
	Since                   time.Time
	BeforeID                int64
	Outcome                 string
	Limit                   int
}

type Summary struct {
	Requests          int64   `json:"requests"`
	Successful        int64   `json:"successful"`
	Denied            int64   `json:"denied"`
	Failed            int64   `json:"failed"`
	AverageDurationMS float64 `json:"average_duration_ms"`
	P95DurationMS     float64 `json:"p95_duration_ms"`
}

type Page struct {
	OrganizationID int64     `json:"organization_id"`
	Scope          string    `json:"scope"`
	Since          time.Time `json:"since"`
	RetentionDays  int       `json:"retention_days"`
	Summary        Summary   `json:"summary"`
	Records        []Record  `json:"records"`
	NextCursor     string    `json:"next_cursor,omitempty"`
}

type Repository interface {
	Append(context.Context, Record) error
	Read(context.Context, Query) (Page, error)
	Cleanup(context.Context, time.Time) error
}

type Service struct {
	repo         Repository
	startCleanup sync.Once
}

func NewService(repo Repository) *Service { return &Service{repo: repo} }

// Record never changes admission or the protocol result. It attempts one bounded
// write even when the caller has disconnected; operational logs remain available
// if history persistence fails. No body or credential fields exist in Record.
func (s *Service) Record(ctx context.Context, record Record) {
	if s == nil || s.repo == nil || record.OrganizationID <= 0 || record.ActorID <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := s.repo.Append(ctx, record); err != nil {
		writes.WithLabelValues("error").Inc()
		log.Warn().Int64("organization_id", record.OrganizationID).Str("request_id", record.RequestID).Msg("mcp_history_write_failed")
		return
	}
	writes.WithLabelValues("ok").Inc()
}

// StartCleanup is tied to the HTTP server lifecycle, so retention continues even
// when no organization is making MCP calls. Each replica deletes disjoint batches.
func (s *Service) StartCleanup(ctx context.Context) {
	if s == nil || s.repo == nil {
		return
	}
	s.startCleanup.Do(func() {
		go func() {
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for {
				if ctx.Err() != nil {
					return
				}
				cleanupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				err := s.repo.Cleanup(cleanupCtx, time.Now().UTC().AddDate(0, 0, -RetentionDays))
				cancel()
				if err != nil && ctx.Err() == nil {
					log.Warn().Msg("mcp_history_cleanup_failed")
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	})
}

func (s *Service) Read(ctx context.Context, query Query) (Page, error) {
	if s == nil || s.repo == nil || query.OrganizationID <= 0 || query.ActorID < 0 || query.BeforeID < 0 || query.Limit < 1 || query.Limit > 100 || !ValidOutcome(query.Outcome) {
		return Page{}, ErrInvalid
	}
	now := time.Now().UTC()
	oldest := now.AddDate(0, 0, -RetentionDays)
	if query.Since.IsZero() || query.Since.Before(oldest) {
		query.Since = oldest
	}
	if query.Since.After(now) {
		return Page{}, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	page, err := s.repo.Read(ctx, query)
	page.OrganizationID, page.Since, page.RetentionDays = query.OrganizationID, query.Since, RetentionDays
	page.Scope = "self"
	if query.ActorID == 0 {
		page.Scope = "organization"
	}
	return page, err
}

func ValidOutcome(value string) bool {
	switch value {
	case "", "success", "denied", "invalid", "not_found", "rate_limited", "cancelled", "timeout", "error", "panic":
		return true
	}
	return false
}
