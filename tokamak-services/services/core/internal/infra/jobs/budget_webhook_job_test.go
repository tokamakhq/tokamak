package jobs

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"tokamak/core/internal/domain/budgetalerts"
	"tokamak/core/internal/domain/notificationwebhook"
)

type emailSweepProbe struct {
	budgetalerts.Repository
	claimed chan struct{}
	once    sync.Once
}

func (probe *emailSweepProbe) ClaimDue(context.Context, time.Time, time.Time, int) ([]budgetalerts.Pending, error) {
	probe.once.Do(func() { close(probe.claimed) })
	return nil, nil
}

type webhookSweepProbe struct {
	notificationwebhook.Repository
	claims   atomic.Int32
	finished chan struct{}
}

func (*webhookSweepProbe) ListForRekey(context.Context, string) ([]notificationwebhook.Settings, error) {
	return nil, nil
}
func (probe *webhookSweepProbe) Claim(context.Context, time.Time) ([]notificationwebhook.Job, error) {
	count := probe.claims.Add(1)
	if count > 2 {
		return nil, nil
	}
	return []notificationwebhook.Job{{ID: int64(count), Revision: "revision", Settings: notificationwebhook.Settings{Revision: "revision", Enabled: true}}}, nil
}
func (probe *webhookSweepProbe) Finish(context.Context, notificationwebhook.Job, string, string, time.Time) error {
	probe.finished <- struct{}{}
	return nil
}

type webhookCipherProbe struct{}

func (webhookCipherProbe) CurrentKeyID() string { return "test" }
func (webhookCipherProbe) Encrypt(string, string) (string, string, error) {
	return "cipher", "test", nil
}
func (webhookCipherProbe) Decrypt(string, string, string) (string, error) { return "synthetic", nil }

type webhookSenderProbe struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (*webhookSenderProbe) Validate(string) error { return nil }
func (sender *webhookSenderProbe) Send(ctx context.Context, _, _, _ string, _ []byte, _ time.Time) error {
	sender.once.Do(func() { close(sender.started) })
	select {
	case <-sender.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestWebhookWorkerCannotBlockEmailAndDrainsWithoutEmail(t *testing.T) {
	email := &emailSweepProbe{claimed: make(chan struct{})}
	webhooks := &webhookSweepProbe{finished: make(chan struct{}, 2)}
	sender := &webhookSenderProbe{started: make(chan struct{}), release: make(chan struct{})}
	service := budgetalerts.NewService(email, nil, "", zerolog.Nop())
	service.Webhooks = notificationwebhook.New(webhooks, webhookCipherProbe{}, sender)
	job := NewBudgetAlertJob(service, time.Hour, zerolog.Nop())
	var release sync.Once
	job.Start()
	t.Cleanup(func() { release.Do(func() { close(sender.release) }); job.Stop() })
	select {
	case <-sender.started:
	case <-time.After(time.Second):
		t.Fatal("webhook never started")
	}
	select {
	case <-email.claimed:
	case <-time.After(time.Second):
		t.Fatal("slow webhook blocked email")
	}
	release.Do(func() { close(sender.release) })
	for range 2 {
		select {
		case <-webhooks.finished:
		case <-time.After(time.Second):
			t.Fatal("webhook backlog was not drained")
		}
	}
	require.Eventually(t, func() bool { return webhooks.claims.Load() >= 3 }, time.Second, time.Millisecond)
}
