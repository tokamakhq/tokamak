package orgdomain

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

type memStore struct {
	rows   map[uint]*Domain
	nextID uint
	locks  int
}

func (m *memStore) WithOrganizationDomainLock(ctx context.Context, _ uint, fn func(context.Context) error) error {
	m.locks++
	return fn(ctx)
}

func newMemStore() *memStore { return &memStore{rows: map[uint]*Domain{}} }

func (m *memStore) ListDomains(_ context.Context, org uint) ([]Domain, error) {
	var out []Domain
	for _, d := range m.rows {
		if d.OrganizationID == org {
			out = append(out, *d)
		}
	}
	return out, nil
}

func (m *memStore) GetDomain(_ context.Context, org uint, publicID string) (*Domain, error) {
	for _, d := range m.rows {
		if d.OrganizationID == org && d.PublicID == publicID {
			c := *d
			return &c, nil
		}
	}
	return nil, ErrNotFound
}

func (m *memStore) CreateDomain(_ context.Context, d *Domain) error {
	for _, r := range m.rows {
		if r.OrganizationID == d.OrganizationID && r.Domain == d.Domain {
			return ErrExists
		}
	}
	m.nextID++
	d.ID = m.nextID
	c := *d
	m.rows[d.ID] = &c
	return nil
}

func (m *memStore) DomainVerifiedElsewhere(_ context.Context, domain string, org uint) (bool, error) {
	for _, r := range m.rows {
		if r.Domain == domain && r.OrganizationID != org && r.Status == StatusVerified {
			return true, nil
		}
	}
	return false, nil
}

func (m *memStore) MarkDomainVerified(_ context.Context, id uint, method string, at time.Time) error {
	d := m.rows[id]
	for _, r := range m.rows {
		if r.ID != id && r.Domain == d.Domain && r.Status == StatusVerified {
			return ErrClaimed
		}
	}
	d.Status, d.Method, d.VerifiedAt, d.LastCheckedAt, d.LastCheckError, d.FailingSince = StatusVerified, method, &at, &at, "", nil
	return nil
}

func sameTime(a, b *time.Time) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && a.Equal(*b))
}

func (m *memStore) RecordDomainCheck(_ context.Context, id uint, observed *time.Time, at time.Time, checkErr string, failingSince *time.Time) (bool, error) {
	d := m.rows[id]
	if !sameTime(d.LastCheckedAt, observed) {
		return false, nil
	}
	d.LastCheckedAt, d.LastCheckError, d.FailingSince = &at, checkErr, failingSince
	return true, nil
}

func (m *memStore) UnverifyDomain(_ context.Context, id uint, observed *time.Time, at time.Time, reason string) (bool, error) {
	d := m.rows[id]
	if d.Status != StatusVerified || !sameTime(d.LastCheckedAt, observed) {
		return false, nil
	}
	d.Status, d.AutoJoin, d.VerifiedAt, d.LastCheckedAt, d.LastCheckError, d.FailingSince = StatusPending, false, nil, &at, reason, nil
	return true, nil
}

func (m *memStore) SetDomainAutoJoin(_ context.Context, id uint, on bool) error {
	m.rows[id].AutoJoin = on
	return nil
}

func (m *memStore) DeleteDomain(_ context.Context, id uint) error {
	delete(m.rows, id)
	return nil
}

func (m *memStore) ListDomainsDueForRecheck(_ context.Context, before time.Time, limit int) ([]Domain, error) {
	var out []Domain
	for _, d := range m.rows {
		if d.Status == StatusVerified && d.Method == MethodDNSTXT && (d.LastCheckedAt == nil || d.LastCheckedAt.Before(before)) {
			out = append(out, *d)
		}
	}
	return out, nil
}

type orgs map[uint]bool

func (o orgs) DomainClaimEligible(_ context.Context, id uint) (bool, error) { return o[id], nil }

type fakeDNS struct {
	records map[string][]string
	fail    error
}

func (f *fakeDNS) LookupTXT(_ context.Context, name string) ([]string, error) {
	if !strings.HasSuffix(name, ".") {
		return nil, errors.New("lookup must use a fully qualified name")
	}
	name = strings.TrimSuffix(name, ".")
	if f.fail != nil {
		return nil, f.fail
	}
	if r, ok := f.records[name]; ok {
		return r, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

func TestNormalize(t *testing.T) {
	good := map[string]string{"Acme.COM": "acme.com", " ops@acme.com ": "acme.com", "sub.acme.co.uk.": "sub.acme.co.uk", "xn--bcher-kva.example": "xn--bcher-kva.example"}
	for in, want := range good {
		got, err := Normalize(in)
		if err != nil || got != want {
			t.Errorf("Normalize(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "acme", "10.0.0.1", "-acme.com", "acme-.com", "ac me.com", "acme..com", "https://acme.com", "acme_corp.com"} {
		if _, err := Normalize(in); !errors.Is(err, ErrInvalid) {
			t.Errorf("Normalize(%q) err = %v; want ErrInvalid", in, err)
		}
	}
}

func newTestService() (*Service, *memStore, *fakeDNS) {
	store := newMemStore()
	dns := &fakeDNS{records: map[string][]string{}}
	svc := NewService(store, orgs{1: true, 2: true, 3: false}, dns, time.Hour)
	return svc, store, dns
}

func TestAddRefusesPublicIneligibleAndClaimed(t *testing.T) {
	svc, store, dns := newTestService()
	ctx := context.Background()
	if _, err := svc.Add(ctx, 1, 7, "GMAIL.com"); !errors.Is(err, ErrPublic) {
		t.Fatalf("public provider: %v", err)
	}
	if _, err := svc.Add(ctx, 3, 7, "acme.com"); !errors.Is(err, ErrNotEligible) {
		t.Fatalf("personal org: %v", err)
	}
	d, err := svc.Add(ctx, 1, 7, "acme.com")
	if err != nil || d.Status != StatusPending || d.Token == "" || d.CreatedByUserID == nil || *d.CreatedByUserID != 7 {
		t.Fatalf("add: %+v %v", d, err)
	}
	if _, err := svc.Add(ctx, 1, 7, "acme.com"); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate: %v", err)
	}
	dns.records[d.RecordName()] = []string{d.RecordValue()}
	if _, err := svc.Verify(ctx, 1, d.PublicID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Add(ctx, 2, 8, "acme.com"); !errors.Is(err, ErrClaimed) {
		t.Fatalf("claimed elsewhere: %v", err)
	}
	if len(store.rows) != 1 {
		t.Fatalf("rows = %d", len(store.rows))
	}
}

func TestVerifyRequiresExactRecordAndAcceptsApex(t *testing.T) {
	svc, _, dns := newTestService()
	ctx := context.Background()
	d, _ := svc.Add(ctx, 1, 0, "acme.com")

	dns.records[d.RecordName()] = []string{"tokamak-domain-verification=wrong", "v=spf1 -all"}
	got, err := svc.Verify(ctx, 1, d.PublicID)
	if !errors.Is(err, ErrDNSMismatch) || got.Status != StatusPending || got.LastCheckError == "" {
		t.Fatalf("mismatch: %+v %v", got, err)
	}
	if _, err := svc.SetAutoJoin(ctx, 1, d.PublicID, true); !errors.Is(err, ErrNotVerified) {
		t.Fatalf("auto-join before verify: %v", err)
	}

	delete(dns.records, d.RecordName())
	dns.records["acme.com"] = []string{" " + d.RecordValue() + " "}
	got, err = svc.Verify(ctx, 1, d.PublicID)
	if err != nil || !got.Verified() || got.Method != MethodDNSTXT || got.VerifiedAt == nil {
		t.Fatalf("apex verify: %+v %v", got, err)
	}
	got, err = svc.SetAutoJoin(ctx, 1, d.PublicID, true)
	if err != nil || !got.AutoJoin {
		t.Fatalf("auto-join: %+v %v", got, err)
	}
	if _, err := svc.Verify(ctx, 2, d.PublicID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other org must not see the claim: %v", err)
	}
}

func TestVerifyOutageIsNotAMismatch(t *testing.T) {
	svc, _, dns := newTestService()
	ctx := context.Background()
	d, _ := svc.Add(ctx, 1, 0, "acme.com")
	dns.fail = &net.DNSError{Err: "i/o timeout", Name: d.RecordName(), IsTimeout: true}
	if _, err := svc.Verify(ctx, 1, d.PublicID); !errors.Is(err, ErrDNSUnavailable) {
		t.Fatalf("outage: %v", err)
	}
}

func TestVerifyLosesRaceToAnotherOrg(t *testing.T) {
	svc, _, dns := newTestService()
	ctx := context.Background()
	a, _ := svc.Add(ctx, 1, 0, "acme.com")
	b, _ := svc.Add(ctx, 2, 0, "acme.com")
	dns.records[a.RecordName()] = []string{a.RecordValue(), b.RecordValue()}
	if _, err := svc.Verify(ctx, 1, a.PublicID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Verify(ctx, 2, b.PublicID); !errors.Is(err, ErrClaimed) {
		t.Fatalf("second verify: %v", err)
	}
}

func TestRecheckGraceThenUnverify(t *testing.T) {
	svc, store, dns := newTestService()
	ctx := context.Background()
	clock := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return clock }
	d, _ := svc.Add(ctx, 1, 0, "acme.com")
	dns.records[d.RecordName()] = []string{d.RecordValue()}
	if _, err := svc.Verify(ctx, 1, d.PublicID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetAutoJoin(ctx, 1, d.PublicID, true); err != nil {
		t.Fatal(err)
	}

	clock = clock.Add(2 * time.Hour)
	stats, err := svc.RecheckDue(ctx, time.Hour, 10)
	if err != nil || stats.Passed != 1 {
		t.Fatalf("healthy recheck: %+v %v", stats, err)
	}

	delete(dns.records, d.RecordName())
	clock = clock.Add(2 * time.Hour)
	stats, _ = svc.RecheckDue(ctx, time.Hour, 10)
	row := store.rows[d.ID]
	if stats.Failing != 1 || row.Status != StatusVerified || row.FailingSince == nil || !row.AutoJoin {
		t.Fatalf("first failure keeps the claim: %+v %+v", stats, row)
	}

	clock = clock.Add(2 * time.Hour)
	stats, _ = svc.RecheckDue(ctx, time.Hour, 10)
	row = store.rows[d.ID]
	if stats.Unverified != 1 || row.Status != StatusPending || row.AutoJoin {
		t.Fatalf("grace expired: %+v %+v", stats, row)
	}
}

func TestRecheckSkipsLegacyClaims(t *testing.T) {
	svc, store, _ := newTestService()
	now := time.Now()
	store.rows[1] = &Domain{ID: 1, PublicID: "odom_legacy", OrganizationID: 1, Domain: "corp.test", Status: StatusVerified, Method: MethodLegacy, AutoJoin: true, VerifiedAt: &now}
	stats, err := svc.RecheckDue(context.Background(), time.Hour, 10)
	if err != nil || stats.Checked != 0 || !store.rows[1].Verified() {
		t.Fatalf("legacy claim must not be rechecked: %+v %v", stats, err)
	}
}

func TestRemoveIsScopedToOrganization(t *testing.T) {
	svc, store, _ := newTestService()
	ctx := context.Background()
	d, _ := svc.Add(ctx, 1, 0, "acme.com")
	if err := svc.Remove(ctx, 2, d.PublicID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-org remove: %v", err)
	}
	if err := svc.Remove(ctx, 1, d.PublicID); err != nil || len(store.rows) != 0 {
		t.Fatalf("remove: %v", err)
	}
}

func TestManualChecksCannotPostponeRevocation(t *testing.T) {
	svc, store, dns := newTestService()
	ctx := context.Background()
	clock := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return clock }
	d, _ := svc.Add(ctx, 1, 0, "acme.com")
	dns.records[d.RecordName()] = []string{d.RecordValue()}
	if _, err := svc.Verify(ctx, 1, d.PublicID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetAutoJoin(ctx, 1, d.PublicID, true); err != nil {
		t.Fatal(err)
	}
	delete(dns.records, d.RecordName())
	// Checked by hand more often than the scheduled interval: the grace
	// clock still runs, and the check past the grace revokes.
	for i := 0; i < 3; i++ {
		clock = clock.Add(30 * time.Minute)
		if _, err := svc.Verify(ctx, 1, d.PublicID); !errors.Is(err, ErrDNSMismatch) {
			t.Fatalf("manual check %d: %v", i, err)
		}
	}
	row := store.rows[d.ID]
	if row.Status != StatusPending || row.AutoJoin {
		t.Fatalf("manual checks postponed revocation: %+v", row)
	}
}

func TestStaleRecheckDoesNotUndoAFreshVerification(t *testing.T) {
	svc, store, dns := newTestService()
	ctx := context.Background()
	clock := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return clock }
	d, _ := svc.Add(ctx, 1, 0, "acme.com")
	dns.records[d.RecordName()] = []string{d.RecordValue()}
	svc.Verify(ctx, 1, d.PublicID)
	svc.SetAutoJoin(ctx, 1, d.PublicID, true)
	since := clock.Add(-10 * time.Hour)
	store.rows[d.ID].FailingSince = &since

	// The re-check read the row, then a manual verification succeeded while
	// its lookup was in flight.
	stale := *store.rows[d.ID]
	clock = clock.Add(2 * time.Hour)
	if _, err := svc.Verify(ctx, 1, d.PublicID); err != nil {
		t.Fatal(err)
	}
	delete(dns.records, d.RecordName())
	outcome, err := svc.applyFailure(ctx, &stale, clock, ErrDNSMismatch)
	if err != nil || outcome != failureStale {
		t.Fatalf("stale failure applied: %v %v", outcome, err)
	}
	if row := store.rows[d.ID]; !row.Verified() || !row.AutoJoin || row.FailingSince != nil {
		t.Fatalf("fresh verification undone: %+v", row)
	}
}

type releaser struct {
	released []string
	fail     error
}

func (r *releaser) ReleaseDomain(_ context.Context, _ uint, domain string) error {
	if r.fail != nil {
		return r.fail
	}
	r.released = append(r.released, domain)
	return nil
}

func TestRemoveAndUnverifyReleaseFromSSOFirst(t *testing.T) {
	svc, store, dns := newTestService()
	rel := &releaser{fail: errors.New("auth unavailable")}
	svc.SetDomainReleaser(rel)
	ctx := context.Background()
	clock := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return clock }
	d, _ := svc.Add(ctx, 1, 0, "acme.com")
	dns.records[d.RecordName()] = []string{d.RecordValue()}
	if _, err := svc.Verify(ctx, 1, d.PublicID); err != nil {
		t.Fatal(err)
	}

	if err := svc.Remove(ctx, 1, d.PublicID); err == nil || len(store.rows) != 1 {
		t.Fatalf("remove must fail while SSO cannot release: %v", err)
	}

	// Past the grace with SSO unreachable: stays verified, retried later.
	delete(dns.records, d.RecordName())
	clock = clock.Add(2 * time.Hour)
	svc.RecheckDue(ctx, time.Hour, 10)
	clock = clock.Add(2 * time.Hour)
	stats, _ := svc.RecheckDue(ctx, time.Hour, 10)
	if stats.Unverified != 0 || !store.rows[d.ID].Verified() {
		t.Fatalf("unverified without SSO release: %+v", stats)
	}

	rel.fail = nil
	clock = clock.Add(2 * time.Hour)
	stats, _ = svc.RecheckDue(ctx, time.Hour, 10)
	if stats.Unverified != 1 || store.rows[d.ID].Verified() || len(rel.released) != 1 {
		t.Fatalf("after release: %+v released=%v", stats, rel.released)
	}
	if store.locks == 0 {
		t.Fatal("revocation did not take the organization's domain lock")
	}
	if err := svc.Remove(ctx, 1, d.PublicID); err != nil || len(rel.released) != 2 {
		t.Fatalf("remove: %v released=%v", err, rel.released)
	}
}
