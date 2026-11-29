package mcpactivity

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeRepository struct {
	query Query
	count int
	live  bool
}

type cleanupRepository struct {
	fakeRepository
	started chan time.Time
	stopped chan struct{}
}

func (f *cleanupRepository) Cleanup(ctx context.Context, before time.Time) error {
	f.started <- before
	<-ctx.Done()
	close(f.stopped)
	return ctx.Err()
}

func TestCleanupStartsOnceAndStopsWithServer(t *testing.T) {
	repo := &cleanupRepository{started: make(chan time.Time, 2), stopped: make(chan struct{})}
	service := NewService(repo)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	service.StartCleanup(ctx)
	service.StartCleanup(ctx)
	select {
	case before := <-repo.started:
		if age := time.Since(before); age < 30*24*time.Hour || age > 30*24*time.Hour+time.Second {
			t.Fatal("unexpected retention cutoff")
		}
	case <-time.After(time.Second):
		t.Fatal("idle server never started retention")
	}
	cancel()
	select {
	case <-repo.stopped:
	case <-time.After(time.Second):
		t.Fatal("retention ignored shutdown")
	}
	if len(repo.started) != 0 {
		t.Fatal("duplicate cleanup worker")
	}
}

func (f *fakeRepository) Append(ctx context.Context, _ Record) error {
	f.count++
	f.live = ctx.Err() == nil
	return errors.New("synthetic storage unavailable")
}
func (*fakeRepository) Cleanup(context.Context, time.Time) error { return nil }
func (f *fakeRepository) Read(_ context.Context, query Query) (Page, error) {
	f.query = query
	return Page{}, nil
}

func TestReadBoundsRetentionAndRejectsMissingOrganization(t *testing.T) {
	repo := &fakeRepository{}
	service := NewService(repo)
	if _, err := service.Read(context.Background(), Query{Limit: 25}); err == nil {
		t.Fatal("missing organization admitted")
	}
	page, err := service.Read(context.Background(), Query{OrganizationID: 42, ActorID: 7, Since: time.Now().Add(-90 * 24 * time.Hour), Limit: 25})
	if err != nil || page.Scope != "self" || page.OrganizationID != 42 || time.Since(repo.query.Since) > 30*24*time.Hour+time.Second {
		t.Fatalf("unbounded query: %+v %v", page, err)
	}
}

func TestRecordRemainsBestEffortAndSurvivesClientCancellation(t *testing.T) {
	repo := &fakeRepository{}
	service := NewService(repo)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	service.Record(ctx, Record{OrganizationID: 42, ActorID: 7})
	if repo.count != 1 || !repo.live {
		t.Fatal("cancelled client suppressed history attempt")
	}
	service.Record(ctx, Record{OrganizationID: 42})
	if repo.count != 1 {
		t.Fatal("unverified actor was stored")
	}
}
