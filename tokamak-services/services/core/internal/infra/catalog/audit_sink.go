package catalog

import (
	"context"
	"net/http"

	"tokamak/contract"
	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/domain/catalogadmin"
)

// AuditSink writes catalog admin entries to the admin audit log. Like the
// logger it wraps, it is best-effort: a failed write is logged, never
// returned.
type AuditSink struct {
	logger *audit.AdminAuditLogger
}

var _ catalogadmin.AuditSink = (*AuditSink)(nil)

// NewAuditSink adapts the admin audit logger.
func NewAuditSink(logger *audit.AdminAuditLogger) *AuditSink {
	return &AuditSink{logger: logger}
}

// Log records the entry. The actor's email comes from the request context
// when it carries the authorized request.
func (s *AuditSink) Log(ctx context.Context, e catalogadmin.Entry) {
	if s == nil || s.logger == nil {
		return
	}
	entry := audit.AdminAuditEntry{
		AdminUserID: e.ActorID,
		Action:      e.Action,
		Resource:    e.Resource,
		ResourceID:  e.ResourceID,
		Payload:     e.Payload,
		StatusCode:  http.StatusOK,
	}
	if ar, ok := contract.AuthorizedRequestFromRequestContext(ctx); ok {
		entry.AdminEmail = ar.Principal.Email
	}
	s.logger.Log(ctx, entry)
}
