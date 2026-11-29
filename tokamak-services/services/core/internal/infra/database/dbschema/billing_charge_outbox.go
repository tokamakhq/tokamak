package dbschema

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingcharge"
)

// BillingChargeOutbox maps billing_charge_outbox (ADR-0002 AT-19).
//
// It is NOT registered for AutoMigrate, for the reason billing_attempt.go gives:
// the schema carries the envelope-immutability trigger, the
// delivered-XOR-dead-lettered CHECK and the claim-pair CHECK, none of which a
// GORM tag can express. The migration is the schema; this is the reader.
type BillingChargeOutbox struct {
	ExecutionID      uuid.UUID `gorm:"column:execution_id;type:uuid;primaryKey"`
	ChargeEventID    uuid.UUID `gorm:"column:charge_event_id;type:uuid;not null"`
	BillingSubjectID string    `gorm:"column:billing_subject_id;size:64;not null"`

	Resolution string `gorm:"column:resolution;size:24;not null"`

	// Envelope is the AT-19c payload, stored whole. jsonb rather than a column per
	// field because the wire shape is the unit of immutability (AT-I11a): a column
	// set invites a later migration to add a field, and a field added after the
	// envelope was written is a field the delivered message did not carry.
	Envelope datatypes.JSON `gorm:"column:envelope;type:jsonb;not null"`

	FenceToken int64 `gorm:"column:fence_token;not null"`

	Attempts      int       `gorm:"column:attempts;not null"`
	NextAttemptAt time.Time `gorm:"column:next_attempt_at;not null"`
	LastError     string    `gorm:"column:last_error;type:text;not null"`

	DispatchedAt *time.Time `gorm:"column:dispatched_at"`

	ClaimedBy       *string    `gorm:"column:claimed_by;size:128"`
	ClaimUntil      *time.Time `gorm:"column:claim_until"`
	ClaimGeneration int64      `gorm:"column:claim_generation;not null"`

	DeadLetteredAt   *time.Time `gorm:"column:dead_lettered_at"`
	DeadLetterReason string     `gorm:"column:dead_letter_reason;type:text;not null"`

	CreatedAt time.Time `gorm:"column:created_at;not null"`
}

// TableName returns the table name.
func (BillingChargeOutbox) TableName() string { return "billing_charge_outbox" }

// EtoD converts the row to the domain entity.
//
// A STORED ENVELOPE THAT WILL NOT DECODE IS AN ERROR, not an empty payload. The
// dispatcher validates what it is about to send and dead-letters a malformed row
// (which is right — the row is immutable, so every retry produces the identical
// refusal), and an empty envelope would reach that check as a DIFFERENT fault:
// "this envelope is missing every field" rather than "this envelope cannot be
// read". The first sends an operator looking for a settlement bug; the second
// tells them the row is corrupt.
func (e *BillingChargeOutbox) EtoD() (billingcharge.Row, error) {
	env, err := billingcharge.DecodeEnvelope(e.Envelope)
	if err != nil {
		return billingcharge.Row{}, err
	}
	return billingcharge.Row{
		ExecutionID:      e.ExecutionID,
		ChargeEventID:    e.ChargeEventID,
		BillingSubjectID: e.BillingSubjectID,
		Resolution:       billingcontract.SettlementResolution(e.Resolution),
		FenceToken:       e.FenceToken,
		Envelope:         env,
		Attempts:         e.Attempts,
		NextAttemptAt:    e.NextAttemptAt,
		LastError:        e.LastError,
		DispatchedAt:     e.DispatchedAt,
		DeadLetteredAt:   e.DeadLetteredAt,
		DeadLetterReason: e.DeadLetterReason,
		ClaimedBy:        e.ClaimedBy,
		ClaimUntil:       e.ClaimUntil,
		ClaimGeneration:  e.ClaimGeneration,
		CreatedAt:        e.CreatedAt,
	}, nil
}
