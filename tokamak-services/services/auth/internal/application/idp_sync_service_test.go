package application

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"tokamak/auth/internal/domain/idpsync"
)

const testIssuer = "https://kc.example/realms/tokamak"

type fakeSyncUser struct {
	id       int64
	issuer   string
	subject  string
	human    bool
	deleted  bool
	disabled bool
	source   string
	revoked  bool
}

// fakeSyncStore mirrors the SQL contract of the Postgres store: the same
// candidate filter and the same conditional updates.
type fakeSyncStore struct {
	mu       sync.Mutex
	users    map[int64]*fakeSyncUser
	locked   bool
	runs     []idpsync.Report
	audits   []string
	failNext map[int64]bool
	listErr  error
}

func newFakeSyncStore(users ...*fakeSyncUser) *fakeSyncStore {
	s := &fakeSyncStore{users: map[int64]*fakeSyncUser{}, failNext: map[int64]bool{}}
	for _, u := range users {
		s.users[u.id] = u
	}
	return s
}

func (s *fakeSyncStore) AcquireIdPSyncLock(context.Context) (func(), bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locked {
		return nil, false, nil
	}
	s.locked = true
	return func() { s.mu.Lock(); s.locked = false; s.mu.Unlock() }, true, nil
}

func (s *fakeSyncStore) StartIdPSyncRun(context.Context, string, time.Time) (int64, error) {
	return int64(len(s.runs) + 1), nil
}

func (s *fakeSyncStore) FinishIdPSyncRun(_ context.Context, r idpsync.Report) error {
	s.runs = append(s.runs, r)
	return nil
}

func (s *fakeSyncStore) ListIdPSyncCandidates(_ context.Context, issuer string, after int64, limit int) ([]idpsync.Candidate, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	ids := make([]int64, 0, len(s.users))
	for id := range s.users {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var out []idpsync.Candidate
	for _, id := range ids {
		u := s.users[id]
		if u.issuer != issuer || u.deleted || !u.human || id <= after {
			continue
		}
		if u.disabled && u.source != idpsync.SourceIdPSync {
			continue
		}
		out = append(out, idpsync.Candidate{UserID: id, Subject: u.subject, IdPSuspended: u.disabled})
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

func (s *fakeSyncStore) ApplyIdPSyncChange(_ context.Context, issuer string, _ int64, ch idpsync.Change) (bool, error) {
	if s.failNext[ch.Candidate.UserID] {
		delete(s.failNext, ch.Candidate.UserID)
		return false, errors.New("write failed")
	}
	u := s.users[ch.Candidate.UserID]
	if u == nil || u.issuer != issuer || u.deleted {
		return false, nil
	}
	switch ch.Action {
	case idpsync.ActionSuspend:
		if u.disabled {
			return false, nil
		}
		u.disabled, u.source, u.revoked = true, idpsync.SourceIdPSync, true
	case idpsync.ActionRestore:
		if !u.disabled || u.source != idpsync.SourceIdPSync {
			return false, nil
		}
		u.disabled, u.source = false, ""
	}
	s.audits = append(s.audits, fmt.Sprintf("%d:%s:%s", u.id, ch.Action, ch.Reason()))
	return true, nil
}

// fakeIdPDirectory answers per subject; unknown subjects are enabled.
type fakeIdPDirectory struct {
	states map[string]idpsync.AccountState
	errs   map[string]error
	calls  []string
}

func (d *fakeIdPDirectory) AccountState(_ context.Context, subject string) (idpsync.AccountState, error) {
	d.calls = append(d.calls, subject)
	if err, ok := d.errs[subject]; ok {
		return idpsync.AccountUnknown, err
	}
	if st, ok := d.states[subject]; ok {
		return st, nil
	}
	return idpsync.AccountEnabled, nil
}

func human(id int64, subject string) *fakeSyncUser {
	return &fakeSyncUser{id: id, issuer: testIssuer, subject: subject, human: true}
}

func newTestSync(t *testing.T, store *fakeSyncStore, dir *fakeIdPDirectory, cfg IdPSyncConfig) *IdPSyncService {
	t.Helper()
	if cfg.Issuer == "" {
		cfg.Issuer = testIssuer
	}
	svc, err := NewIdPSyncService(store, dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func runSync(t *testing.T, svc *IdPSyncService, override bool) idpsync.Report {
	t.Helper()
	r, err := svc.Run(context.Background(), idpsync.TriggerManual, override)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestIdPSyncSuspendsDisabledAndDeletedAccounts(t *testing.T) {
	store := newFakeSyncStore(human(1, "a"), human(2, "b"), human(3, "c"))
	dir := &fakeIdPDirectory{states: map[string]idpsync.AccountState{"b": idpsync.AccountDisabled, "c": idpsync.AccountMissing}}
	r := runSync(t, newTestSync(t, store, dir, IdPSyncConfig{}), false)

	if r.Outcome != idpsync.OutcomeCompleted || r.Checked != 3 || r.Suspended != 2 || r.Restored != 0 {
		t.Fatalf("report: %+v", r)
	}
	if store.users[1].disabled || !store.users[2].disabled || !store.users[3].disabled {
		t.Fatal("only the disabled and the deleted account are suspended")
	}
	for _, id := range []int64{2, 3} {
		if store.users[id].source != idpsync.SourceIdPSync || !store.users[id].revoked {
			t.Fatalf("user %d: suspension must record the sync as its source and end sessions", id)
		}
	}
	want := []string{"2:suspend:directory account disabled", "3:suspend:directory account deleted"}
	if fmt.Sprint(store.audits) != fmt.Sprint(want) {
		t.Fatalf("audits: %v", store.audits)
	}
	if len(store.runs) != 1 || store.runs[0].Outcome != idpsync.OutcomeCompleted {
		t.Fatalf("run must be recorded: %+v", store.runs)
	}
}

func TestIdPSyncRestoresOnlyItsOwnSuspensions(t *testing.T) {
	own := human(1, "a")
	own.disabled, own.source = true, idpsync.SourceIdPSync
	admin := human(2, "b")
	admin.disabled, admin.source = true, idpsync.SourceAdmin
	legacy := human(3, "c") // suspended before the source column existed
	legacy.disabled = true
	store := newFakeSyncStore(own, admin, legacy)
	dir := &fakeIdPDirectory{}
	r := runSync(t, newTestSync(t, store, dir, IdPSyncConfig{}), false)

	if r.Restored != 1 || store.users[1].disabled {
		t.Fatalf("the sync's own suspension is lifted when the account is back: %+v", r)
	}
	if !store.users[2].disabled || !store.users[3].disabled {
		t.Fatal("an operator's suspension must never be cleared by the sync")
	}
	if fmt.Sprint(dir.calls) != "[a]" {
		t.Fatalf("operator-suspended users are not even read from the directory: %v", dir.calls)
	}
}

func TestIdPSyncStillDisabledStaysSuspended(t *testing.T) {
	u := human(1, "a")
	u.disabled, u.source = true, idpsync.SourceIdPSync
	store := newFakeSyncStore(u)
	r := runSync(t, newTestSync(t, store, &fakeIdPDirectory{states: map[string]idpsync.AccountState{"a": idpsync.AccountDisabled}}, IdPSyncConfig{}), false)
	if r.Suspended != 0 || r.Restored != 0 || !store.users[1].disabled || len(store.audits) != 0 {
		t.Fatalf("a still-disabled account is a no-op: %+v %v", r, store.audits)
	}
}

func TestIdPSyncOutageChangesNothing(t *testing.T) {
	back := human(1, "a")
	back.disabled, back.source = true, idpsync.SourceIdPSync
	store := newFakeSyncStore(back, human(2, "b"), human(3, "c"), human(4, "d"))
	dir := &fakeIdPDirectory{
		states: map[string]idpsync.AccountState{"b": idpsync.AccountDisabled},
		errs:   map[string]error{"c": fmt.Errorf("%w: status 503", idpsync.ErrDirectoryUnavailable)},
	}
	r := runSync(t, newTestSync(t, store, dir, IdPSyncConfig{}), false)

	if r.Outcome != idpsync.OutcomeDirectoryUnavailable {
		t.Fatalf("outcome: %+v", r)
	}
	if len(store.audits) != 0 || store.users[2].disabled || !store.users[1].disabled {
		t.Fatalf("an outage must change nothing, including decisions made before it: %v", store.audits)
	}
	if fmt.Sprint(dir.calls) != "[a b c]" {
		t.Fatalf("the run stops at the outage: %v", dir.calls)
	}
	if len(store.runs) != 1 || store.runs[0].Outcome != idpsync.OutcomeDirectoryUnavailable {
		t.Fatalf("the outage is recorded: %+v", store.runs)
	}
}

func TestIdPSyncPerAccountErrorSkipsOnlyThatAccount(t *testing.T) {
	store := newFakeSyncStore(human(1, "a"), human(2, "b"), human(3, "c"))
	store.failNext[3] = true
	dir := &fakeIdPDirectory{
		states: map[string]idpsync.AccountState{"b": idpsync.AccountDisabled, "c": idpsync.AccountDisabled},
		errs:   map[string]error{"a": errors.New("status 418")},
	}
	r := runSync(t, newTestSync(t, store, dir, IdPSyncConfig{}), false)
	if r.Outcome != idpsync.OutcomeCompleted || r.Errors != 2 || r.Checked != 2 || r.Suspended != 1 {
		t.Fatalf("report: %+v", r)
	}
	if store.users[1].disabled || !store.users[2].disabled || store.users[3].disabled {
		t.Fatal("only the cleanly-read, cleanly-written account changes")
	}
}

func TestIdPSyncGuardWithholdsMassSuspension(t *testing.T) {
	var users []*fakeSyncUser
	states := map[string]idpsync.AccountState{}
	for i := int64(1); i <= 10; i++ {
		s := fmt.Sprintf("u%d", i)
		users = append(users, human(i, s))
		if i <= 4 {
			states[s] = idpsync.AccountMissing
		}
	}
	back := human(11, "back")
	back.disabled, back.source = true, idpsync.SourceIdPSync
	users = append(users, back)

	store := newFakeSyncStore(users...)
	dir := &fakeIdPDirectory{states: states}
	svc := newTestSync(t, store, dir, IdPSyncConfig{MaxSuspensionsPerRun: 3})
	r := runSync(t, svc, false)
	if r.Outcome != idpsync.OutcomeGuardTripped || r.PlannedSuspensions != 4 || r.Suspended != 0 {
		t.Fatalf("guard must withhold every suspension: %+v", r)
	}
	if r.Restored != 1 || store.users[11].disabled {
		t.Fatal("restorations are positive evidence and still apply while the guard holds")
	}
	for i := int64(1); i <= 4; i++ {
		if store.users[i].disabled {
			t.Fatalf("user %d suspended despite the guard", i)
		}
	}

	r = runSync(t, svc, true)
	if r.Outcome != idpsync.OutcomeCompleted || r.Suspended != 4 || r.Detail == "" {
		t.Fatalf("the override applies the run and says so: %+v", r)
	}
}

func TestIdPSyncPercentageGuard(t *testing.T) {
	store := newFakeSyncStore(human(1, "a"), human(2, "b"), human(3, "c"), human(4, "d"))
	dir := &fakeIdPDirectory{states: map[string]idpsync.AccountState{"a": idpsync.AccountDisabled, "b": idpsync.AccountDisabled}}
	r := runSync(t, newTestSync(t, store, dir, IdPSyncConfig{MaxSuspensionPercent: 25}), false)
	if r.Outcome != idpsync.OutcomeGuardTripped || r.Suspended != 0 {
		t.Fatalf("2 of 4 is over 25%%: %+v", r)
	}

	// One suspension is always allowed by the percentage, so a small
	// deployment can still lose one person.
	store = newFakeSyncStore(human(1, "a"), human(2, "b"))
	dir = &fakeIdPDirectory{states: map[string]idpsync.AccountState{"a": idpsync.AccountDisabled}}
	r = runSync(t, newTestSync(t, store, dir, IdPSyncConfig{MaxSuspensionPercent: 10}), false)
	if r.Outcome != idpsync.OutcomeCompleted || r.Suspended != 1 {
		t.Fatalf("a single suspension passes the percentage guard: %+v", r)
	}
}

func TestIdPSyncSkipsOtherIssuersServicePrincipalsAndDeletedUsers(t *testing.T) {
	google := &fakeSyncUser{id: 1, issuer: "https://accounts.google.com", subject: "g", human: true}
	preview := &fakeSyncUser{id: 2, issuer: "preview_local", subject: "p", human: true}
	service := &fakeSyncUser{id: 3, issuer: testIssuer, subject: "svc", human: false}
	deleted := human(4, "del")
	deleted.deleted = true
	store := newFakeSyncStore(google, preview, service, deleted, human(5, "kc"))
	dir := &fakeIdPDirectory{states: map[string]idpsync.AccountState{
		"g": idpsync.AccountMissing, "p": idpsync.AccountMissing, "svc": idpsync.AccountMissing, "del": idpsync.AccountMissing, "kc": idpsync.AccountMissing,
	}}
	r := runSync(t, newTestSync(t, store, dir, IdPSyncConfig{}), false)
	if fmt.Sprint(dir.calls) != "[kc]" || r.Suspended != 1 || !store.users[5].disabled {
		t.Fatalf("only the issuer's live humans are read: %v %+v", dir.calls, r)
	}
	for _, id := range []int64{1, 2, 3} {
		if store.users[id].disabled {
			t.Fatalf("user %d is outside the sync's reach", id)
		}
	}
}

func TestIdPSyncPagesThroughBatches(t *testing.T) {
	var users []*fakeSyncUser
	for i := int64(1); i <= 7; i++ {
		users = append(users, human(i, fmt.Sprintf("u%d", i)))
	}
	store := newFakeSyncStore(users...)
	dir := &fakeIdPDirectory{states: map[string]idpsync.AccountState{"u7": idpsync.AccountDisabled}}
	r := runSync(t, newTestSync(t, store, dir, IdPSyncConfig{BatchSize: 3}), false)
	if r.Checked != 7 || len(dir.calls) != 7 || !store.users[7].disabled {
		t.Fatalf("every page is read: %+v %v", r, dir.calls)
	}
}

func TestIdPSyncSecondReplicaSkips(t *testing.T) {
	store := newFakeSyncStore(human(1, "a"))
	store.locked = true
	dir := &fakeIdPDirectory{}
	r := runSync(t, newTestSync(t, store, dir, IdPSyncConfig{}), false)
	if r.Outcome != idpsync.OutcomeSkipped || len(dir.calls) != 0 || len(store.runs) != 0 {
		t.Fatalf("a replica without the lock does nothing and records nothing: %+v", r)
	}
}

func TestIdPSyncListFailureIsRecorded(t *testing.T) {
	store := newFakeSyncStore(human(1, "a"))
	store.listErr = errors.New("db down")
	r := runSync(t, newTestSync(t, store, &fakeIdPDirectory{}, IdPSyncConfig{}), false)
	if r.Outcome != idpsync.OutcomeFailed || len(store.runs) != 1 {
		t.Fatalf("report: %+v", r)
	}
}

func TestIdPSyncObserverAndConfigValidation(t *testing.T) {
	store := newFakeSyncStore(human(1, "a"))
	svc := newTestSync(t, store, &fakeIdPDirectory{}, IdPSyncConfig{})
	var seen []idpsync.Outcome
	svc.SetObserver(func(r idpsync.Report) { seen = append(seen, r.Outcome) })
	runSync(t, svc, false)
	if fmt.Sprint(seen) != "[completed]" {
		t.Fatalf("observer: %v", seen)
	}
	if svc.Config().BatchSize != defaultIdPSyncBatchSize {
		t.Fatalf("default batch size: %d", svc.Config().BatchSize)
	}
	for _, cfg := range []IdPSyncConfig{
		{Issuer: ""},
		{Issuer: testIssuer, MaxSuspensionPercent: 101},
		{Issuer: testIssuer, RequestsPerSecond: -1},
	} {
		if _, err := NewIdPSyncService(store, &fakeIdPDirectory{}, cfg); err == nil {
			t.Errorf("config %+v must be refused", cfg)
		}
	}
}

func TestIdPSyncPacerHonoursCancellation(t *testing.T) {
	pace := pacer(1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := pace(ctx); err == nil {
		t.Fatal("a cancelled run stops pacing")
	}
	if err := pacer(0)(context.Background()); err != nil {
		t.Fatal(err)
	}
}
