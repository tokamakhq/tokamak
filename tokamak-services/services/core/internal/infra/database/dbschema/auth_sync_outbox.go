package dbschema

import (
	"encoding/json"
	"time"

	"gorm.io/datatypes"

	"tokamak/core/internal/domain/authsync"
	"tokamak/core/internal/infra/database"
)

func init() {
	database.RegisterSchemaForAutoMigrate(AuthSyncOutbox{})
}

// AuthSyncOutbox is the durable queue of membership/tenancy facts core must
// deliver to the auth service (the single RBAC writer). Rows are appended by
// business flows and drained oldest-first by the dispatcher job; dispatched
// rows keep last_error when auth permanently rejected the event.
type AuthSyncOutbox struct {
	ID            uint           `gorm:"primarykey"`
	Kind          string         `gorm:"size:40;not null"`
	Payload       datatypes.JSON `gorm:"type:jsonb;not null;default:'{}'::jsonb"`
	Attempts      int            `gorm:"not null;default:0"`
	NextAttemptAt time.Time      `gorm:"not null;default:now();index:idx_auth_sync_outbox_pending,where:dispatched_at IS NULL"`
	LastError     string         `gorm:"type:text;not null;default:''"`
	CreatedAt     time.Time      `gorm:"not null;default:now()"`
	DispatchedAt  *time.Time
}

// TableName returns the table name for AuthSyncOutbox.
func (AuthSyncOutbox) TableName() string {
	return "auth_sync_outbox"
}

// EtoD converts database schema to domain Event (Entity to Domain).
func (e *AuthSyncOutbox) EtoD() authsync.Event {
	return authsync.Event{
		ID:            e.ID,
		Kind:          authsync.EventKind(e.Kind),
		Payload:       json.RawMessage(e.Payload),
		Attempts:      e.Attempts,
		NextAttemptAt: e.NextAttemptAt,
		LastError:     e.LastError,
		CreatedAt:     e.CreatedAt,
		DispatchedAt:  e.DispatchedAt,
	}
}
