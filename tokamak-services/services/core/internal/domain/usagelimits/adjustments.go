package usagelimits

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"
)

// Window adjustments: a budget administrator helping one
// member (or a shared budget) through a busy period, without editing the
// budget for everyone.
//
//   - extend adds USD to the window that is open now. Admission, the remaining
//     headroom and threshold alerts compare against limit_usd + extra for that
//     window only; the next window starts from the plain limit.
//   - reset ends the window now, so the next request opens a fresh one.
//
// Every adjustment is logged with its author. A budget caps spend; neither
// action moves money or touches the ledger.

type AdjustmentKind string

const (
	AdjustmentExtend AdjustmentKind = "extend"
	AdjustmentReset  AdjustmentKind = "reset"
)

// MaxAdjustmentNoteRunes bounds the free-text reason (varchar(500)).
const MaxAdjustmentNoteRunes = 500

// WindowAdjustment is one logged extend or reset.
type WindowAdjustment struct {
	ID          int64           `json:"id" gorm:"primaryKey;autoIncrement"`
	PolicyID    int64           `json:"policy_id" gorm:"column:policy_id;not null"`
	WindowID    int64           `json:"window_id" gorm:"column:window_id;not null"`
	SubjectKey  string          `json:"subject_key" gorm:"column:subject_key;size:255;not null"`
	Kind        AdjustmentKind  `json:"kind" gorm:"column:kind;size:16;not null"`
	AmountUSD   decimal.Decimal `json:"amount_usd" gorm:"column:amount_usd;type:decimal(24,12);not null;default:0"`
	Note        *string         `json:"note,omitempty" gorm:"column:note;size:500"`
	ActorUserID *uint           `json:"actor_user_id,omitempty" gorm:"column:actor_user_id"`
	// ActorName is read-only: the author's display name, joined on read.
	ActorName string    `json:"actor_name,omitempty" gorm:"->;column:actor_name"`
	CreatedAt time.Time `json:"created_at" gorm:"column:created_at;autoCreateTime"`
}

func (WindowAdjustment) TableName() string { return "usage_limit_window_adjustments" }

// Errors an extend can meet that the caller caused; handlers answer 409/400.
var (
	ErrWindowNotOpen        = errors.New("this window has already closed; the member's next request starts a new one")
	ErrWindowNotExtendable  = errors.New("only a USD budget with a fixed, calendar or date-range period can be extended; reset a rolling budget instead")
	ErrExtensionTooLarge    = errors.New("the extended limit must stay below the largest budget a policy may hold")
	ErrAdjustmentNoteLength = errors.New("the note must be at most 500 characters")
)

// WithWindowExtra is the policy as one window enforces it: limit_usd raised by
// the window's administrator extension. Rolling budgets are never extended, so
// they come back unchanged, as does a policy without a USD limit.
func WithWindowExtra(policy Policy, window Window) Policy {
	if policy.LimitUSD == nil || !window.ExtraCostUSD.IsPositive() || NormalizedWindowKind(policy.WindowKind) == WindowRolling {
		return policy
	}
	limit := policy.LimitUSD.Add(window.ExtraCostUSD)
	policy.LimitUSD = &limit
	return policy
}

// CanExtend reports whether a policy's windows accept an extension.
func CanExtend(policy Policy) bool {
	return policy.LimitUSD != nil && NormalizedWindowKind(policy.WindowKind) != WindowRolling
}

// ValidateExtension checks an extension amount against the policy, given what
// the window already carries.
func ValidateExtension(policy Policy, current, amount decimal.Decimal) error {
	if !CanExtend(policy) {
		return ErrWindowNotExtendable
	}
	if !amount.IsPositive() {
		return NewValidationError("amount_usd must be greater than zero")
	}
	if amount.Exponent() < -limitUSDScale {
		return NewValidationError("amount_usd may have at most %d decimal places", limitUSDScale)
	}
	if policy.LimitUSD.Add(current).Add(amount).GreaterThanOrEqual(MaxLimitUSDExclusive) {
		return ErrExtensionTooLarge
	}
	return nil
}

func normalizeNote(note *string) (*string, error) {
	if note == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*note)
	if trimmed == "" {
		return nil, nil
	}
	if utf8.RuneCountInString(trimmed) > MaxAdjustmentNoteRunes {
		return nil, ErrAdjustmentNoteLength
	}
	return &trimmed, nil
}

// ExtendWindow adds amount to the open window id, logged under actor.
func (s *Service) ExtendWindow(ctx context.Context, id int64, amount decimal.Decimal, note *string, actor *uint) (*Window, error) {
	if s == nil || s.repo == nil {
		return nil, nil
	}
	cleaned, err := normalizeNote(note)
	if err != nil {
		return nil, err
	}
	return s.repo.ExtendWindow(ctx, id, time.Now(), WindowAdjustment{Kind: AdjustmentExtend, AmountUSD: amount, Note: cleaned, ActorUserID: actor})
}

// ResetWindowBy is ResetWindow with the reset logged under actor.
func (s *Service) ResetWindowBy(ctx context.Context, id int64, note *string, actor *uint) (*Window, error) {
	if s == nil || s.repo == nil {
		return nil, nil
	}
	cleaned, err := normalizeNote(note)
	if err != nil {
		return nil, err
	}
	return s.repo.ResetWindow(ctx, id, time.Now(), &WindowAdjustment{Kind: AdjustmentReset, AmountUSD: decimal.Zero, Note: cleaned, ActorUserID: actor})
}

// MaxAdjustmentsListed bounds one adjustment log read.
const MaxAdjustmentsListed = 200

func (s *Service) ListWindowAdjustments(ctx context.Context, policyID int64) ([]WindowAdjustment, error) {
	if s == nil || s.repo == nil {
		return []WindowAdjustment{}, nil
	}
	return s.repo.ListWindowAdjustments(ctx, policyID, MaxAdjustmentsListed)
}
