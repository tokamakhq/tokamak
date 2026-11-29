package rbac

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// AuditContext is metadata attached to RBAC write transactions so the
// database trigger can append a complete audit row.
type AuditContext struct {
	ActorKind string
	ActorID   *uint
	Reason    string
	IPAddress string
	RequestID string
}

// AuditLogQuery is the read-side filter for RBAC audit evidence.
type AuditLogQuery struct {
	ActorKind  string
	ActorID    *uint
	Action     string
	TargetKind string
	TargetID   *uint
	From       *time.Time
	To         *time.Time
	Page       int
	PageSize   int
}

// AuditLogEntry is one append-only row from rbac_audit_log.
type AuditLogEntry struct {
	ID         uint
	OccurredAt time.Time
	ActorKind  string
	ActorID    *uint
	Action     string
	TargetKind string
	TargetID   uint
	Before     json.RawMessage
	After      json.RawMessage
	Reason     *string
	IPAddress  *string
	RequestID  *string
}

// AuditLogPage is a single page of audit rows plus pagination metadata.
type AuditLogPage struct {
	Rows     []AuditLogEntry
	Page     int
	PageSize int
	Total    int64
}

type auditContextKey struct{}

// ContextWithAudit stores RBAC audit metadata on ctx.
func ContextWithAudit(ctx context.Context, audit AuditContext) context.Context {
	return context.WithValue(ctx, auditContextKey{}, audit)
}

// AuditFromContext returns RBAC audit metadata from ctx, defaulting to
// a system actor when none has been supplied.
func AuditFromContext(ctx context.Context) AuditContext {
	if ctx != nil {
		if audit, ok := ctx.Value(auditContextKey{}).(AuditContext); ok {
			audit.ActorKind = normalizeAuditActorKind(audit.ActorKind)
			audit.Reason = strings.TrimSpace(audit.Reason)
			audit.IPAddress = strings.TrimSpace(audit.IPAddress)
			audit.RequestID = strings.TrimSpace(audit.RequestID)
			return audit
		}
	}
	return AuditContext{ActorKind: "system"}
}

func normalizeAuditActorKind(kind string) string {
	switch strings.TrimSpace(kind) {
	case "user", "api_key", "system":
		return strings.TrimSpace(kind)
	default:
		return "system"
	}
}
