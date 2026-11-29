package auth

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"tokamak/core/internal/domain/authsync"
	"tokamak/core/internal/domain/organization"
)

type recordingOutbox struct {
	kinds    []authsync.EventKind
	payloads []json.RawMessage
}

func (r *recordingOutbox) Enqueue(_ context.Context, kind authsync.EventKind, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	r.kinds = append(r.kinds, kind)
	r.payloads = append(r.payloads, raw)
	return nil
}

func (r *recordingOutbox) ListPending(context.Context, int) ([]authsync.Event, error) { return nil, nil }
func (r *recordingOutbox) MarkDispatched(context.Context, uint, string) error         { return nil }
func (r *recordingOutbox) MarkRetry(context.Context, uint, string, time.Time) error   { return nil }
func (r *recordingOutbox) WithDispatchLock(ctx context.Context, fn func(context.Context) error) (bool, error) {
	return true, fn(ctx)
}

func newLifecycleAdapter() (*OutboxSyncAdapter, *recordingOutbox) {
	outbox := &recordingOutbox{}
	return NewOutboxSyncAdapter(authsync.NewRecorder(outbox)), outbox
}

func TestAdapterOrgArchivedCarriesTheBillingSubjectAndArchivedAt(t *testing.T) {
	adapter, outbox := newLifecycleAdapter()
	archivedAt := time.Date(2026, 8, 23, 9, 30, 0, 0, time.UTC)
	org := &organization.Organization{ID: 7, PublicID: "org_00000000000000a7", ArchivedAt: &archivedAt}

	if err := adapter.OrgArchived(context.Background(), org, "usr_9"); err != nil {
		t.Fatalf("OrgArchived: %v", err)
	}
	if len(outbox.kinds) != 1 || outbox.kinds[0] != authsync.KindOrgArchived {
		t.Fatalf("kinds = %v, want [org.archived]", outbox.kinds)
	}
	var payload authsync.OrgLifecyclePayload
	if err := json.Unmarshal(outbox.payloads[0], &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if payload.BillingSubjectID != "org_00000000000000a7" {
		t.Errorf("billing_subject_id = %q", payload.BillingSubjectID)
	}
	if !payload.OccurredAt.Equal(archivedAt) {
		t.Errorf("occurred_at = %s, want the row's archived_at %s", payload.OccurredAt, archivedAt)
	}
	if payload.Actor != "usr_9" {
		t.Errorf("actor = %q", payload.Actor)
	}
	// The version is stamped at dispatch from the outbox row id, so the
	// enqueued payload must NOT claim one.
	if payload.SubjectVersion != 0 {
		t.Errorf("subject_version = %d on the enqueued row, want 0 (stamped at dispatch)", payload.SubjectVersion)
	}
}

// TestAdapterFailsForAnOrgWithNoPublicID: an org with no public_id has no
// billing subject (BS-1), so a lifecycle fact about it is unattributable and
// can never be replayed to billing.
//
// It must FAIL, not skip. Returning nil reported success for a fact that was
// never enqueued, which is the silently-dropped lifecycle event BS-11 forbids —
// indistinguishable from one that never arrived, and reported to a caller that
// may already have mutated state.
func TestAdapterFailsForAnOrgWithNoPublicID(t *testing.T) {
	adapter, outbox := newLifecycleAdapter()
	err := adapter.OrgDeleted(context.Background(), &organization.Organization{ID: 7}, "")
	if !errors.Is(err, ErrLifecycleFactUnemittable) {
		t.Fatalf("OrgDeleted err = %v, want ErrLifecycleFactUnemittable", err)
	}
	if len(outbox.kinds) != 0 {
		t.Fatalf("emitted %v for an org with no public_id", outbox.kinds)
	}
}

// TestAdapterWithoutARecorderIsANoOp: the port is documented as optional, so an
// unwired adapter must stay silent rather than error. That is distinct from an
// org that cannot produce a fact, which errors.
func TestAdapterWithoutARecorderIsANoOp(t *testing.T) {
	adapter := NewOutboxSyncAdapter(nil)
	if err := adapter.OrgDeleted(context.Background(), &organization.Organization{ID: 7}, ""); err != nil {
		t.Fatalf("unwired adapter should be a no-op, got %v", err)
	}
}

func TestAdapterOrgMergedRequiresBothSides(t *testing.T) {
	adapter, outbox := newLifecycleAdapter()
	from := &organization.Organization{ID: 7, PublicID: "org_00000000000000a7"}
	into := &organization.Organization{ID: 8}

	err := adapter.OrgMerged(context.Background(), from, into, "")
	if !errors.Is(err, ErrLifecycleFactUnemittable) {
		t.Fatalf("OrgMerged err = %v, want ErrLifecycleFactUnemittable", err)
	}
	if len(outbox.kinds) != 0 {
		t.Fatalf("emitted a merge with an unidentifiable survivor: %v", outbox.kinds)
	}

	into.PublicID = "org_00000000000000a8"
	if err := adapter.OrgMerged(context.Background(), from, into, "usr_1"); err != nil {
		t.Fatalf("OrgMerged: %v", err)
	}
	if len(outbox.kinds) != 1 || outbox.kinds[0] != authsync.KindOrgMerged {
		t.Fatalf("kinds = %v, want [org.merged]", outbox.kinds)
	}
	var payload authsync.OrgMergedPayload
	if err := json.Unmarshal(outbox.payloads[0], &payload); err != nil {
		t.Fatalf("decode merge payload: %v", err)
	}
	if payload.FromBillingSubjectID != "org_00000000000000a7" || payload.IntoBillingSubjectID != "org_00000000000000a8" {
		t.Errorf("merge payload = %+v, want from=…a7 into=…a8", payload)
	}
}
