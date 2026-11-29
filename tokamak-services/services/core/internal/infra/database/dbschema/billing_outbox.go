package dbschema

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"

	"tokamak/core/internal/domain/billingoutbox"
)

// BillingOutbox maps billing_outbox (A0 BS-16 lifecycle facts).
//
// As with the attempt tables, this is deliberately NOT registered for
// AutoMigrate: the schema owns the kind CHECK, the per-subject version
// uniqueness constraint and the monotonicity trigger, none of which a GORM tag
// can express.
type BillingOutbox struct {
	ID      uint      `gorm:"column:id;primarykey"`
	EventID uuid.UUID `gorm:"column:event_id;type:uuid;not null"`

	Kind             string `gorm:"column:kind;size:40;not null"`
	BillingSubjectID string `gorm:"column:billing_subject_id;size:64;not null"`
	SubjectVersion   uint64 `gorm:"column:subject_version;not null"`

	Payload datatypes.JSON `gorm:"column:payload;type:jsonb;not null"`

	Attempts      int        `gorm:"column:attempts;not null"`
	NextAttemptAt time.Time  `gorm:"column:next_attempt_at;not null"`
	LastError     string     `gorm:"column:last_error;type:text;not null"`
	CreatedAt     time.Time  `gorm:"column:created_at;not null"`
	DispatchedAt  *time.Time `gorm:"column:dispatched_at"`
}

// TableName returns the table name for BillingOutbox.
func (BillingOutbox) TableName() string { return "billing_outbox" }

// EtoD converts the row to the domain event.
func (e *BillingOutbox) EtoD() billingoutbox.Event {
	return billingoutbox.Event{
		EventID:          e.EventID,
		Kind:             billingoutbox.EventKind(e.Kind),
		BillingSubjectID: e.BillingSubjectID,
		SubjectVersion:   e.SubjectVersion,
		Payload:          json.RawMessage(e.Payload),
		Attempts:         e.Attempts,
		NextAttemptAt:    e.NextAttemptAt,
		LastError:        e.LastError,
		CreatedAt:        e.CreatedAt,
		DispatchedAt:     e.DispatchedAt,
	}
}

// BillingSubjectVersion maps billing_subject_versions, the BS-11a allocator.
type BillingSubjectVersion struct {
	BillingSubjectID string    `gorm:"column:billing_subject_id;size:64;primaryKey"`
	Version          uint64    `gorm:"column:version;not null"`
	UpdatedAt        time.Time `gorm:"column:updated_at;not null"`
}

// TableName returns the table name for BillingSubjectVersion.
func (BillingSubjectVersion) TableName() string { return "billing_subject_versions" }
