package auth

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/core/internal/domain/authsync"
	"tokamak/core/internal/domain/organization"
)

// MemberFactOutbox is the part of the auth-sync outbox MemberFactSync needs:
// an enqueue that returns the row id, the state of one row, and the per-user
// state of the latest membership facts. Implemented by
// authsyncoutboxrepo.PostgresRepository.
type MemberFactOutbox interface {
	EnqueueID(ctx context.Context, kind authsync.EventKind, payload any) (uint, error)
	FactState(ctx context.Context, id uint) (dispatched bool, lastError string, err error)
	MemberFactStates(ctx context.Context, orgID uint, userIDs []uint) (map[uint]string, error)
	LatestMemberStateFact(ctx context.Context, orgID, userID uint, disabled bool) (uint, error)
	OrgTeamIDs(ctx context.Context, orgID uint) ([]uint, error)
}

// FactDrainer drains the outbox once (authsync.Dispatcher).
type FactDrainer interface {
	DispatchPending(ctx context.Context) (authsync.DispatchResult, error)
}

// DefaultMemberFactBound is how long a People action waits for auth to
// acknowledge its fact before answering 202 pending.
const DefaultMemberFactBound = 5 * time.Second

// MemberFactSync is organization.MemberSync over the auth-sync outbox. The
// facts are appended inside the People action's transaction; after commit,
// AwaitApplied drains the queue itself (the same dispatcher, under the same
// cluster-wide advisory lock as the background job, so there is still one
// sender at a time and the head-of-line order holds) until the fact is
// delivered or refused, or the bound passes.
type MemberFactSync struct {
	outbox  MemberFactOutbox
	drainer FactDrainer
	bound   time.Duration
	poll    time.Duration
}

var _ organization.MemberSync = (*MemberFactSync)(nil)

// NewMemberFactSync builds the adapter; bound <= 0 means DefaultMemberFactBound.
func NewMemberFactSync(outbox MemberFactOutbox, drainer FactDrainer, bound time.Duration) *MemberFactSync {
	if bound <= 0 {
		bound = DefaultMemberFactBound
	}
	return &MemberFactSync{outbox: outbox, drainer: drainer, bound: bound, poll: 50 * time.Millisecond}
}

func (m *MemberFactSync) RecordMemberRole(ctx context.Context, orgID, userID uint, role string) (uint, error) {
	return m.outbox.EnqueueID(ctx, authsync.KindOrgMemberUpsert,
		authsync.OrgMemberUpsertPayload{OrgID: orgID, UserID: userID, Role: role})
}

// RecordMemberState records a STATE fact carrying the organization's team ids
// (read in the People action's transaction), so auth can give those teams'
// grants the organization id its disabled-membership checks read.
func (m *MemberFactSync) RecordMemberState(ctx context.Context, orgID, userID uint, disabled bool) (uint, error) {
	teamIDs, err := m.outbox.OrgTeamIDs(ctx, orgID)
	if err != nil {
		return 0, err
	}
	payload := authsync.OrgMemberStatePayload(orgID, userID, disabled)
	payload.TeamIDs = teamIDs
	return m.outbox.EnqueueID(ctx, authsync.KindOrgMemberUpsert, payload)
}

func (m *MemberFactSync) RecordMemberRemoval(ctx context.Context, orgID, userID uint) (uint, error) {
	return m.outbox.EnqueueID(ctx, authsync.KindOrgMemberRemove,
		authsync.OrgMemberRemovePayload{OrgID: orgID, UserID: userID})
}

func (m *MemberFactSync) MemberSyncStates(ctx context.Context, orgID uint, userIDs []uint) (map[uint]string, error) {
	return m.outbox.MemberFactStates(ctx, orgID, userIDs)
}

func (m *MemberFactSync) LatestMemberStateFact(ctx context.Context, orgID, userID uint, disabled bool) (uint, error) {
	return m.outbox.LatestMemberStateFact(ctx, orgID, userID, disabled)
}

// AwaitApplied returns applied once the fact is dispatched without an error,
// rejected (with auth's code) once it is dispatched with one, and pending
// when the bound passes first. The bound is total: a head event backed off
// for minutes, an auth that does not answer, or another replica holding the
// dispatch lock all end in pending at the bound, never later. The drain runs
// under a context with that deadline, so a send in flight is cut off too
// (its transaction rolls back and the fact is re-delivered later).
func (m *MemberFactSync) AwaitApplied(ctx context.Context, factID uint) (organization.FactOutcome, error) {
	deadline := time.Now().Add(m.bound)
	drainCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for {
		dispatched, lastError, err := m.outbox.FactState(ctx, factID)
		if err != nil {
			return organization.FactOutcome{}, fmt.Errorf("read membership fact %d: %w", factID, err)
		}
		if dispatched {
			if lastError == "" {
				return organization.FactOutcome{State: organization.FactApplied}, nil
			}
			return organization.FactOutcome{State: organization.FactRejected, Code: refusalCode(lastError), Detail: lastError}, nil
		}
		if !time.Now().Before(deadline) {
			return organization.FactOutcome{State: organization.FactPending}, nil
		}
		res, derr := m.drainer.DispatchPending(drainCtx)
		if derr != nil && drainCtx.Err() == nil {
			log.Warn().Err(derr).Uint("fact_id", factID).Msg("[member-sync] drain failed; the background dispatcher retries")
		}
		if res.Ran && res.Stalled == nil && res.Sent+res.Rejected > 0 {
			continue // progress: re-read the fact at once
		}
		select {
		case <-drainCtx.Done():
		case <-time.After(m.poll):
		}
	}
}

var refusalCodePattern = regexp.MustCompile(`"code"\s*:\s*"([a-z_]+)"`)

// refusalCode extracts auth's stable code ("last_team_owner", "owner_floor",
// "unknown_principal") from the recorded refusal body.
func refusalCode(lastError string) string {
	if m := refusalCodePattern.FindStringSubmatch(lastError); len(m) == 2 {
		return m[1]
	}
	return ""
}
