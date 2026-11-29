// Package idpsync holds the vocabulary of the identity-provider lifecycle
// sync: the job that reads the directory (Keycloak) for every Tokamak user it
// issued and mirrors "account disabled or deleted" onto users.disabled_at.
//
// The rules that make it safe live in the application service; this package
// only names the states, decisions and the run report so the store, the
// directory adapter and the HTTP status surface agree on them without
// importing each other.
package idpsync

import (
	"errors"
	"time"
)

// AccountState is what the directory says about one account.
type AccountState int

const (
	// AccountUnknown is never a basis for a change.
	AccountUnknown AccountState = iota
	// AccountEnabled: the account exists and may sign in.
	AccountEnabled
	// AccountDisabled: the account exists and is switched off.
	AccountDisabled
	// AccountMissing: the directory answered "no such account" (404).
	AccountMissing
)

func (s AccountState) String() string {
	switch s {
	case AccountEnabled:
		return "enabled"
	case AccountDisabled:
		return "disabled"
	case AccountMissing:
		return "missing"
	default:
		return "unknown"
	}
}

// ErrDirectoryUnavailable marks a failure that says nothing about one account
// and everything about the directory: a transport error, a 5xx, a throttle or
// a rejected service credential. A run that sees one stops and changes
// nothing, so an outage can never read as "everyone was disabled".
var ErrDirectoryUnavailable = errors.New("identity directory unavailable")

// SuspensionSource values stored in users.disabled_source.
const (
	// SourceAdmin is an operator's suspension. The sync never clears it.
	SourceAdmin = "admin"
	// SourceIdPSync is a suspension the sync made, and the only kind it may
	// lift.
	SourceIdPSync = "idp_sync"
)

// Candidate is one user the sync may have to act on: a live human whose
// identity was issued by the configured directory, either active or
// suspended by an earlier sync run. Operator suspensions are not candidates.
type Candidate struct {
	UserID       int64
	Subject      string
	Email        string
	IdPSuspended bool
}

// Action is the change a run decided for one candidate.
type Action string

const (
	ActionSuspend Action = "suspend"
	ActionRestore Action = "restore"
)

// Change is one decided action with the directory evidence behind it.
type Change struct {
	Candidate Candidate
	Action    Action
	State     AccountState
}

// Reason is the audit sentence for the change.
func (c Change) Reason() string {
	switch {
	case c.Action == ActionRestore:
		return "directory account re-enabled"
	case c.State == AccountMissing:
		return "directory account deleted"
	default:
		return "directory account disabled"
	}
}

// Outcome classifies a finished run.
type Outcome string

const (
	OutcomeRunning   Outcome = "running"
	OutcomeCompleted Outcome = "completed"
	// OutcomeDirectoryUnavailable: the run stopped on a directory outage and
	// changed nothing.
	OutcomeDirectoryUnavailable Outcome = "directory_unavailable"
	// OutcomeGuardTripped: more suspensions were due than the guard allows;
	// none were applied (restorations were).
	OutcomeGuardTripped Outcome = "guard_tripped"
	// OutcomeFailed: the run could not read its own candidates or was cut
	// short; whatever it had already applied stands.
	OutcomeFailed Outcome = "failed"
	// OutcomeSkipped: another replica holds the sweep lock. Not recorded.
	OutcomeSkipped Outcome = "skipped"
)

// Trigger records why a run started.
const (
	TriggerSchedule = "schedule"
	TriggerManual   = "manual"
)

// Report summarizes one run. Counts are of users.
type Report struct {
	RunID      int64
	Trigger    string
	StartedAt  time.Time
	FinishedAt time.Time
	Outcome    Outcome
	// Checked counts candidates the directory answered for definitively.
	Checked int
	// Planned counts suspensions the directory evidence called for, whether
	// or not the guard let them through.
	PlannedSuspensions int
	Suspended          int
	Restored           int
	// Errors counts per-user failures (an unexpected directory answer for
	// one account, or a failed write). They never abort the run.
	Errors int
	Detail string
}
