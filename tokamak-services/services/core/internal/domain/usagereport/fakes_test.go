package usagereport

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/routinginsights"
	"tokamak/core/internal/domain/tokenusage"
)

func usd(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// monthData is one month of fake usage.
type monthData struct {
	totals   Totals
	daily    []DayRow
	teams    []TeamUsage
	models   []ModelUsage
	members  []MemberUsage
	sessions SessionTotals
}

type fakeData struct {
	org    OrgInfo
	roster []TeamRoster
	months map[string]monthData
}

func (f *fakeData) month(start time.Time) monthData { return f.months[MonthOf(start).String()] }

func (f *fakeData) Organization(context.Context, uint) (OrgInfo, error) { return f.org, nil }
func (f *fakeData) Totals(_ context.Context, _ uint, s, _ time.Time) (Totals, error) {
	return f.month(s).totals, nil
}
func (f *fakeData) Daily(_ context.Context, _ uint, s, _ time.Time) ([]DayRow, error) {
	return f.month(s).daily, nil
}
func (f *fakeData) Teams(_ context.Context, _ uint, s, _ time.Time) ([]TeamUsage, error) {
	return f.month(s).teams, nil
}
func (f *fakeData) TeamRoster(context.Context, uint) ([]TeamRoster, error) { return f.roster, nil }
func (f *fakeData) Models(_ context.Context, _ uint, s, _ time.Time) ([]ModelUsage, error) {
	return f.month(s).models, nil
}
func (f *fakeData) Members(_ context.Context, _ uint, s, _ time.Time) ([]MemberUsage, error) {
	return f.month(s).members, nil
}
func (f *fakeData) Sessions(_ context.Context, _ uint, s, _ time.Time) (SessionTotals, error) {
	return f.month(s).sessions, nil
}

type fakeReliability struct {
	byMonth map[string]tokenusage.AnalyticsReliability
}

func (f fakeReliability) GetAnalyticsReliability(_ context.Context, q tokenusage.AnalyticsQuery) (*tokenusage.AnalyticsReliability, error) {
	r := f.byMonth[MonthOf(q.StartDate).String()]
	if r.RequestCount > 0 {
		r.ErrorRate = float64(r.ErrorCount) / float64(r.RequestCount)
	}
	return &r, nil
}

type fakeRouting struct{ rep *routinginsights.Report }

func (f fakeRouting) Report(context.Context, tokenusage.AnalyticsQuery, routinginsights.Granularity, routinginsights.Options) (*routinginsights.Report, error) {
	return f.rep, nil
}

type fakeFeatures map[string]bool

func (f fakeFeatures) FeatureEnabled(_ context.Context, _ uint, key string) (bool, error) {
	return f[key], nil
}

// fakeStore is an in-memory Store.
type fakeStore struct {
	mu         sync.Mutex
	reports    map[string]*Report
	settings   map[uint]Settings
	candidates []uint
	recipients []string
	// delivered and notifyLease model the announcement claim. The fake does
	// not model lease expiry; the PostgreSQL tests do.
	delivered   map[string][]string
	notifyLease map[string]time.Time
}

func newFakeStore() *fakeStore {
	return &fakeStore{reports: map[string]*Report{}, settings: map[uint]Settings{}, delivered: map[string][]string{},
		notifyLease: map[string]time.Time{}}
}

func (s *fakeStore) Create(_ context.Context, r Report) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.reports {
		if x.OrganizationID == r.OrganizationID && x.Month == r.Month && !x.Partial && !r.Partial &&
			(x.State == StateQueued || x.State == StateRunning) {
			return ErrExists
		}
		// One scheduled report per organization and month, in any state.
		if x.OrganizationID == r.OrganizationID && x.Month == r.Month && x.Trigger == TriggerSchedule && r.Trigger == TriggerSchedule {
			return ErrExists
		}
	}
	cp := r
	s.reports[r.ID] = &cp
	return nil
}

func (s *fakeStore) LatestComplete(_ context.Context, orgID uint, m Month) (*Report, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.reports {
		if x.OrganizationID == orgID && x.Month == m && !x.Partial && x.State != StateFailed {
			cp := *x
			return &cp, nil
		}
	}
	return nil, nil
}

func (s *fakeStore) List(_ context.Context, orgID uint, _ int) ([]Report, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Report
	for _, x := range s.reports {
		if x.OrganizationID == orgID {
			out = append(out, *x)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (s *fakeStore) Get(_ context.Context, orgID uint, id string) (*Report, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x, ok := s.reports[id]
	if !ok || x.OrganizationID != orgID {
		return nil, ErrNotFound
	}
	cp := *x
	return &cp, nil
}

func (s *fakeStore) Claim(_ context.Context, now, lease time.Time, maxAttempts int) (*Report, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.reports {
		if x.State == StateQueued || (x.State == StateRunning && x.LeaseUntil != nil && x.LeaseUntil.Before(now)) {
			if x.GenerateAttempts >= maxAttempts {
				x.State, x.LeaseUntil, x.FinishedAt, x.Error = StateFailed, nil, &now, "abandoned"
			} else {
				x.State, x.LeaseUntil = StateRunning, &lease
				x.GenerateAttempts++
			}
			cp := *x
			return &cp, nil
		}
	}
	return nil, nil
}

func (s *fakeStore) Finish(_ context.Context, id string, held time.Time, snap []byte, partial bool, at time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.reports[id]
	if x == nil || x.State != StateRunning || x.LeaseUntil == nil || !x.LeaseUntil.Equal(held) {
		return false, nil
	}
	x.State, x.Snapshot, x.Partial, x.FinishedAt, x.LeaseUntil = StateDone, snap, partial, &at, nil
	return true, nil
}

func (s *fakeStore) Fail(_ context.Context, id string, _ time.Time, msg string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.reports[id]
	x.State, x.Error, x.FinishedAt = StateFailed, msg, &at
	return nil
}

func (s *fakeStore) Settings(_ context.Context, orgID uint) (Settings, error) {
	if st, ok := s.settings[orgID]; ok {
		return st, nil
	}
	return DefaultSettings(orgID), nil
}

func (s *fakeStore) SaveSettings(_ context.Context, st Settings) error {
	s.settings[st.OrganizationID] = st
	return nil
}

func (s *fakeStore) ScheduleCandidates(context.Context, Month, int) ([]uint, error) {
	return s.candidates, nil
}

func (s *fakeStore) PendingNotifications(_ context.Context, _ time.Time, maxAttempts, _ int) ([]Report, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Report
	for _, x := range s.reports {
		if x.Trigger == TriggerSchedule && x.State == StateDone && x.NotifiedAt == nil && x.NotifyAttempts < maxAttempts &&
			s.settings[x.OrganizationID].EmailAdmins {
			out = append(out, *x)
		}
	}
	return out, nil
}

func (s *fakeStore) ClaimNotification(_ context.Context, id string, _, _, lease time.Time, maxAttempts int) (*NotificationClaim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.reports[id]
	if x == nil || x.Trigger != TriggerSchedule || x.State != StateDone || x.NotifiedAt != nil || x.NotifyAttempts >= maxAttempts ||
		!s.settings[x.OrganizationID].EmailAdmins {
		return nil, nil
	}
	x.NotifyAttempts++
	s.notifyLease[id] = lease
	return &NotificationClaim{Attempt: x.NotifyAttempts, Delivered: append([]string(nil), s.delivered[id]...)}, nil
}

func (s *fakeStore) MarkNotified(_ context.Context, id string, held time.Time, at *time.Time, errMsg string, delivered []string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.reports[id]
	lease, ok := s.notifyLease[id]
	if x == nil || !ok || !lease.Equal(held) || x.NotifiedAt != nil {
		return false, nil
	}
	delete(s.notifyLease, id)
	x.NotifiedAt, x.NotifyError = at, errMsg
	s.delivered[id] = append(s.delivered[id], delivered...)
	return true, nil
}

func (s *fakeStore) Recipients(context.Context, uint) ([]string, error) { return s.recipients, nil }

type sentMail struct{ to, subject, body string }

type fakeNotifier struct {
	sent []sentMail
	err  error
}

func (n *fakeNotifier) Notify(_ context.Context, to, subject, body string) error {
	if n.err != nil {
		return n.err
	}
	n.sent = append(n.sent, sentMail{to, subject, body})
	return nil
}
