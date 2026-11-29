package billingoutbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/billingoutbox"
)

// ── Fakes ───────────────────────────────────────────────────────────────────

type fakeRepo struct {
	appended  []billingoutbox.Event
	appendErr error
}

func (r *fakeRepo) Append(_ context.Context, e *billingoutbox.Event) error {
	if r.appendErr != nil {
		return r.appendErr
	}
	r.appended = append(r.appended, *e)
	return nil
}

func (r *fakeRepo) ClaimBatch(context.Context, time.Time, int) ([]billingoutbox.Event, error) {
	return nil, nil
}
func (r *fakeRepo) MarkDispatched(context.Context, uuid.UUID, time.Time) error { return nil }
func (r *fakeRepo) RecordFailure(context.Context, uuid.UUID, string, time.Time) error {
	return nil
}
func (r *fakeRepo) PendingCount(context.Context) (int64, error) { return 0, nil }
func (r *fakeRepo) WithDispatchLock(ctx context.Context, fn func(context.Context) error) (bool, error) {
	return true, fn(ctx)
}

// fakeVersions models the real allocator: monotone per subject, independent
// across subjects.
type fakeVersions struct {
	next map[string]uint64
	err  error
	// fixed, when non-zero, overrides the counter — used to prove the service
	// refuses a version the consumer could never accept.
	fixed uint64
}

func (v *fakeVersions) Next(_ context.Context, subject string) (uint64, error) {
	if v.err != nil {
		return 0, v.err
	}
	if v.fixed != 0 || v.next == nil {
		return v.fixed, nil
	}
	v.next[subject]++
	return v.next[subject], nil
}

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

type seqIDs struct{ n int }

func (s *seqIDs) NewUUID() uuid.UUID {
	s.n++
	var u uuid.UUID
	u[0] = 0x5b
	u[15] = byte(s.n)
	u[6] = (u[6] & 0x0f) | 0x40
	u[8] = (u[8] & 0x3f) | 0x80
	return u
}

func newService(v *fakeVersions) (*billingoutbox.Service, *fakeRepo) {
	repo := &fakeRepo{}
	return billingoutbox.NewService(
		repo, v,
		fixedClock{t: time.Date(2026, 8, 24, 9, 0, 0, 0, time.UTC)},
		&seqIDs{},
	), repo
}

const subjA = "org_00000000000000aa"
const subjB = "org_00000000000000bb"

// ── Tests ───────────────────────────────────────────────────────────────────

// TestEmit_StampsAMonotonePerSubjectVersion is BS-11a and BS-16a together.
//
// The version is asserted on BOTH the column and the payload, because the
// consumer reads the payload and the reconciliation query reads the column. Two
// copies that could disagree would be worse than one, so the service produces
// them from a single allocation and this test pins that they match.
func TestEmit_StampsAMonotonePerSubjectVersion(t *testing.T) {
	svc, repo := newService(&fakeVersions{next: map[string]uint64{}})
	ctx := context.Background()

	for i := 1; i <= 3; i++ {
		e, err := svc.Emit(ctx, billingoutbox.OrgRenamed(subjA, "n", "s"))
		require.NoError(t, err)
		require.Equal(t, uint64(i), e.SubjectVersion)

		var payload map[string]any
		require.NoError(t, json.Unmarshal(e.Payload, &payload))
		require.EqualValues(t, i, payload[billingoutbox.SubjectVersionField],
			"the column and the payload must carry the same version: the consumer reads one and "+
				"reconciliation reads the other")
	}

	// Independent per subject. A global counter would make one org's activity
	// advance another's version, and BS-16a would then discard the second org's
	// next legitimate event.
	e, err := svc.Emit(ctx, billingoutbox.OrgCreated(subjB, time.Now(), "u1", false))
	require.NoError(t, err)
	require.Equal(t, uint64(1), e.SubjectVersion)

	require.Len(t, repo.appended, 4)
}

// TestEmit_RefusesVersionZero: version 0 is the allocator's pre-first-event
// resting value, so an event carrying it can never satisfy BS-16a's "must
// exceed the recorded version" and would be silently discarded forever.
func TestEmit_RefusesVersionZero(t *testing.T) {
	svc, repo := newService(&fakeVersions{fixed: 0})

	_, err := svc.Emit(context.Background(), billingoutbox.OrgArchived(subjA, time.Now(), "admin"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "BS-16a")
	require.Empty(t, repo.appended, "an event that can never be accepted must not be enqueued")
}

// TestEmit_AllocationFailureEnqueuesNothing: the version comes first, so a
// failure there leaves no row. The reverse order would append an event with no
// ordering key.
func TestEmit_AllocationFailureEnqueuesNothing(t *testing.T) {
	svc, repo := newService(&fakeVersions{err: errors.New("db down")})

	_, err := svc.Emit(context.Background(), billingoutbox.OrgDeleted(subjA, time.Now(), "admin"))
	require.Error(t, err)
	require.Empty(t, repo.appended)
}

// TestEmit_RejectsABadSubject covers BS-2 and BS-3. The numeric-id case is the
// one that matters: the translation from numeric org id to public_id happens in
// core, so core is where the mistake would be made, and BS-3 forbids the result
// from ever reaching a financial row.
func TestEmit_RejectsABadSubject(t *testing.T) {
	svc, repo := newService(&fakeVersions{next: map[string]uint64{}})

	for _, bad := range []string{"", "42", "org_XYZ", "org_0123456789ABCDEF", "organization_1"} {
		_, err := svc.Emit(context.Background(),
			billingoutbox.EmitRequest{Kind: billingoutbox.KindOrgCreated, BillingSubjectID: bad})
		require.Error(t, err, "subject %q must be refused", bad)
		require.Contains(t, err.Error(), "BS-3")
	}
	require.Empty(t, repo.appended)
}

// TestEmit_RejectsAnUnknownKind: BS-18 forbids a financial consumer from
// inferring a lifecycle fact, which only holds if the producer cannot invent one.
func TestEmit_RejectsAnUnknownKind(t *testing.T) {
	svc, _ := newService(&fakeVersions{next: map[string]uint64{}})

	_, err := svc.Emit(context.Background(), billingoutbox.EmitRequest{
		Kind:             "org.upsert", // auth's kind, meaningless to billing
		BillingSubjectID: subjA,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "BS-16")
}

// TestEmit_RefusesACallerSuppliedVersion: a caller-chosen version is not
// monotone, and one that collided would make two facts unorderable.
func TestEmit_RefusesACallerSuppliedVersion(t *testing.T) {
	svc, _ := newService(&fakeVersions{next: map[string]uint64{}})

	_, err := svc.Emit(context.Background(), billingoutbox.EmitRequest{
		Kind:             billingoutbox.KindOrgCreated,
		BillingSubjectID: subjA,
		Fields:           map[string]any{billingoutbox.SubjectVersionField: uint64(99)},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "BS-11a")
}

// TestConstructors_CarryTheBS16Payloads pins each constructor against the A0
// §1.5 table. A field billing needs but core never sends is a fact it cannot
// act on, and the failure would appear as a subject stuck in the wrong state
// rather than as an error.
func TestConstructors_CarryTheBS16Payloads(t *testing.T) {
	at := time.Date(2026, 8, 24, 10, 30, 0, 0, time.UTC)
	svc, _ := newService(&fakeVersions{next: map[string]uint64{}})
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		req    billingoutbox.EmitRequest
		kind   billingoutbox.EventKind
		fields []string
	}{
		{
			"created", billingoutbox.OrgCreated(subjA, at, "user_1", true),
			billingoutbox.KindOrgCreated,
			[]string{"billing_subject_id", "created_at", "created_by", "is_personal"},
		},
		{
			"renamed", billingoutbox.OrgRenamed(subjA, "Acme", "acme"),
			billingoutbox.KindOrgRenamed,
			[]string{"billing_subject_id", "name", "slug"},
		},
		{
			"archived", billingoutbox.OrgArchived(subjA, at, "admin"),
			billingoutbox.KindOrgArchived,
			[]string{"billing_subject_id", "archived_at", "actor"},
		},
		{
			"unarchived", billingoutbox.OrgUnarchived(subjA, "admin"),
			billingoutbox.KindOrgUnarchived,
			[]string{"billing_subject_id", "actor"},
		},
		{
			"delete_requested", billingoutbox.OrgDeleteRequested(subjA, at, "admin", at.Add(720*time.Hour)),
			billingoutbox.KindOrgDeleteRequested,
			[]string{"billing_subject_id", "requested_at", "actor", "grace_until"},
		},
		{
			"delete_cancelled", billingoutbox.OrgDeleteCancelled(subjA, "admin"),
			billingoutbox.KindOrgDeleteCancelled,
			[]string{"billing_subject_id", "actor"},
		},
		{
			"deleted", billingoutbox.OrgDeleted(subjA, at, "admin"),
			billingoutbox.KindOrgDeleted,
			[]string{"billing_subject_id", "deleted_at", "actor"},
		},
		{
			"merged", billingoutbox.OrgMerged(subjA, subjB, at, "admin"),
			billingoutbox.KindOrgMerged,
			[]string{"from_subject_id", "into_subject_id", "merged_at", "actor"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, err := svc.Emit(ctx, tc.req)
			require.NoError(t, err)
			require.Equal(t, tc.kind, e.Kind)

			var payload map[string]any
			require.NoError(t, json.Unmarshal(e.Payload, &payload))
			for _, f := range tc.fields {
				require.Contains(t, payload, f, "BS-16 lists %s as a minimum payload field for %s", f, tc.kind)
			}
			require.Contains(t, payload, billingoutbox.SubjectVersionField)
		})
	}
}

// TestOrgMerged_IsScopedToTheFromSubject: BS-11a scopes the version to one
// subject, and the merge is what changes the FROM subject's state (to
// MERGED_AWAY). Emitting it against the INTO subject would advance the wrong
// counter and leave the tombstoned subject's history without its final event.
func TestOrgMerged_IsScopedToTheFromSubject(t *testing.T) {
	svc, _ := newService(&fakeVersions{next: map[string]uint64{}})

	e, err := svc.Emit(context.Background(), billingoutbox.OrgMerged(subjA, subjB, time.Now(), "admin"))
	require.NoError(t, err)
	require.Equal(t, subjA, e.BillingSubjectID)

	var payload map[string]any
	require.NoError(t, json.Unmarshal(e.Payload, &payload))
	require.Equal(t, subjA, payload["from_subject_id"])
	require.Equal(t, subjB, payload["into_subject_id"],
		"the INTO subject travels in the payload; it gets its own events for its own changes, and "+
			"BS-9 forbids rekeying either side's financial rows")
}

// TestAllEventKinds_CoversTheBS16Table is the enumeration guard. A constant
// declared without being listed here would be invisible to the migration pin and
// to any exhaustiveness check built on the list.
func TestAllEventKinds_CoversTheBS16Table(t *testing.T) {
	want := []billingoutbox.EventKind{
		"org.created", "org.renamed", "org.archived", "org.unarchived",
		"org.delete_requested", "org.delete_cancelled", "org.deleted", "org.merged",
	}
	require.ElementsMatch(t, want, billingoutbox.AllEventKinds())

	for _, k := range want {
		require.True(t, k.Valid(), "%s must be recognised", k)
	}
	require.False(t, billingoutbox.EventKind("org.member.upsert").Valid(),
		"auth's member events must not be emittable on the billing outbox")
	require.False(t, billingoutbox.EventKind("scope.purge").Valid(),
		"BS-18: scope.purge is an RBAC-cleanup instruction with no ordering guarantee relative "+
			"to the org row, so it is not a lifecycle fact a financial consumer may act on")
}

// TestEmitAll_StopsAtTheFirstFailure: a partially-emitted merge is a fact
// billing sees half of. The caller's transaction rolls back on the error, which
// is what makes stopping safe.
func TestEmitAll_StopsAtTheFirstFailure(t *testing.T) {
	svc, repo := newService(&fakeVersions{next: map[string]uint64{}})
	repo.appendErr = errors.New("append failed")

	_, err := svc.EmitAll(context.Background(),
		billingoutbox.OrgMerged(subjA, subjB, time.Now(), "admin"),
		billingoutbox.OrgRenamed(subjB, "Acme", "acme"),
	)
	require.Error(t, err)
	require.Empty(t, repo.appended)
}
