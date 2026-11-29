package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"tokamak/contract/serviceaccount"
	"tokamak/core/internal/domain/user"
)

type nameRefreshDirectory func(context.Context, uint) ([]serviceaccount.PrincipalName, error)

func (directory nameRefreshDirectory) ServicePrincipalNames(ctx context.Context, after uint) ([]serviceaccount.PrincipalName, error) {
	return directory(ctx, after)
}

func TestServicePrincipalNamesJobRetriesAndCancels(t *testing.T) {
	calls := make(chan struct{}, 2)
	directory := nameRefreshDirectory(func(ctx context.Context, after uint) ([]serviceaccount.PrincipalName, error) {
		if after != 0 {
			t.Error("each sweep must start from the beginning")
		}
		calls <- struct{}{}
		if len(calls) == 1 {
			return nil, errors.New("temporary auth outage")
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	job := NewServicePrincipalNamesJob(user.NewService(nil), directory, zerolog.Nop())
	job.interval = time.Millisecond
	job.Start()
	defer job.Stop()
	deadline := time.After(time.Second)
	for len(calls) < 2 {
		select {
		case <-deadline:
			t.Fatal("startup refresh was not retried")
		case <-time.After(time.Millisecond):
		}
	}
	stopped := make(chan struct{})
	go func() { job.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop did not cancel the in-flight refresh")
	}
}
