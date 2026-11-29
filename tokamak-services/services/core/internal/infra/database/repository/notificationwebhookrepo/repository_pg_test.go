package notificationwebhookrepo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"tokamak/contract/dbutil"
	"tokamak/core/internal/domain/notificationwebhook"
	"tokamak/core/internal/infra/claudepool"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/notifywebhook"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type recordingSender struct {
	calls    []string
	payloads [][]byte
	fail     bool
}

func (sender *recordingSender) Validate(raw string) error { return notifywebhook.New().Validate(raw) }
func (sender *recordingSender) Send(_ context.Context, _, _, id string, payload []byte, _ time.Time) error {
	sender.calls = append(sender.calls, id)
	sender.payloads = append(sender.payloads, append([]byte(nil), payload...))
	if sender.fail {
		return errors.New("synthetic receiver unavailable")
	}
	return nil
}

func TestWebhookPostgresLifecycle(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set")
	}
	schema := "webhooks_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	dsn, err := dbutil.WithSearchPath(dsn, schema)
	require.NoError(t, err)
	db, err := database.Connect(database.Config{DatabaseURL: dsn, MaxOpen: 2, MaxIdle: 1})
	require.NoError(t, err)
	t.Cleanup(func() {
		db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema))
		if raw, err := db.DB(); err == nil {
			_ = raw.Close()
		}
	})
	require.NoError(t, database.AutoMigrate(db, schema))
	require.NoError(t, db.Exec(`INSERT INTO organizations(id,public_id,name,slug) VALUES (801,'org_webhook_a','Synthetic A','webhook-a'),(802,'org_webhook_b','Synthetic B','webhook-b')`).Error)
	require.NoError(t, db.Exec(`INSERT INTO usage_limit_policies(id,scope_kind,scope_id,limit_usd) VALUES (801,'organization',801,1),(802,'organization',802,1)`).Error)
	repo := New(db)
	cipher, err := claudepool.NewCipher(claudepool.KeyConfig{Current: strings.Repeat("synthetic-cipher-key", 3), CurrentID: "test"})
	require.NoError(t, err)
	sender := &recordingSender{}
	service := notificationwebhook.New(repo, cipher, sender)
	ctx := context.Background()
	input := notificationwebhook.Input{URL: "https://webhook.example.com/budgets", Secret: strings.Repeat("synthetic-secret", 3), Enabled: true}
	settings, err := service.Save(ctx, 801, input)
	require.NoError(t, err)
	encoded, err := json.Marshal(settings)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), input.Secret)
	require.NotContains(t, string(encoded), "cipher")
	var ciphertext string
	require.NoError(t, db.Raw(`SELECT secret_ciphertext FROM notification_webhooks WHERE organization_id=801`).Scan(&ciphertext).Error)
	require.NotEqual(t, input.Secret, ciphertext)
	_, err = cipher.Decrypt("test", ciphertext, "notification-webhook:802:"+settings.Revision)
	require.Error(t, err)
	other, err := service.Get(ctx, 802)
	require.NoError(t, err)
	require.False(t, other.Configured)
	read, err := service.Get(ctx, 801)
	require.NoError(t, err)
	require.True(t, read.Configured)
	require.Empty(t, read.Ciphertext)
	rotatingCipher, err := claudepool.NewCipher(claudepool.KeyConfig{Current: strings.Repeat("next-key", 8), CurrentID: "next", Previous: strings.Repeat("synthetic-cipher-key", 3), PreviousID: "test"})
	require.NoError(t, err)
	require.NoError(t, notificationwebhook.New(repo, rotatingCipher, sender).Rekey(ctx))
	currentOnly, err := claudepool.NewCipher(claudepool.KeyConfig{Current: strings.Repeat("next-key", 8), CurrentID: "next"})
	require.NoError(t, err)
	service = notificationwebhook.New(repo, currentOnly, sender)
	var keyID string
	require.NoError(t, db.Raw(`SELECT secret_key_id FROM notification_webhooks WHERE organization_id=801`).Scan(&keyID).Error)
	require.Equal(t, "next", keyID)
	read, err = service.Get(ctx, 801)
	require.NoError(t, err)
	require.Equal(t, settings.Revision, read.Revision)

	enqueue := func(eventID, orgID int64) {
		t.Helper()
		require.NoError(t, db.Exec(`INSERT INTO budget_events(id,policy_id,organization_id,subject_key,period_start,period_end,kind,threshold,dimension,used,limit_value)
 VALUES (?,?,?,'organization', now()+make_interval(secs=>?::int), now()+interval '1 day','threshold',80,'usd',0.123456789012,1)`, eventID, orgID, orgID, eventID).Error)
		require.NoError(t, db.Exec(`INSERT INTO notification_outbox(kind,organization_id,budget_event_id) VALUES ('budget.threshold',?,?)`, orgID, eventID).Error)
	}
	enqueue(1, 801)
	enqueue(2, 802)
	require.NoError(t, db.Exec(`INSERT INTO notification_outbox(kind,organization_id,budget_event_id) VALUES ('budget.threshold',801,1)`).Error)
	var count int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM notification_outbox WHERE kind='budget.threshold.webhook'`).Scan(&count).Error)
	require.EqualValues(t, 1, count)
	_, err = service.DispatchOnce(ctx)
	require.NoError(t, err)
	require.Len(t, sender.calls, 1)
	require.Contains(t, string(sender.payloads[0]), `"used": "0.123456789012"`)
	_, err = service.DispatchOnce(ctx)
	require.NoError(t, err)
	require.Len(t, sender.calls, 1)

	enqueue(3, 801)
	sender.fail = true
	for range 6 {
		require.NoError(t, db.Exec(`UPDATE notification_outbox SET next_attempt_at=now() WHERE kind='budget.threshold.webhook' AND status='pending'`).Error)
		_, err = service.DispatchOnce(ctx)
		require.NoError(t, err)
	}
	require.Len(t, sender.calls, 7)
	for index := 2; index < len(sender.calls); index++ {
		require.Equal(t, sender.calls[1], sender.calls[index])
		require.Equal(t, sender.payloads[1], sender.payloads[index])
	}
	var status string
	require.NoError(t, db.Raw(`SELECT status FROM notification_outbox WHERE kind='budget.threshold.webhook' AND budget_event_id=3`).Scan(&status).Error)
	require.Equal(t, "failed", status)
	require.NoError(t, db.Raw(`SELECT count(*) FROM notification_deliveries WHERE channel='webhook'`).Scan(&count).Error)
	require.EqualValues(t, 7, count)

	enqueue(4, 801)
	stale, err := repo.Claim(ctx, time.Now())
	require.NoError(t, err)
	require.Len(t, stale, 1)
	current, err := repo.Claim(ctx, time.Now().Add(6*time.Minute))
	require.NoError(t, err)
	require.Len(t, current, 1)
	require.NoError(t, repo.Finish(ctx, stale[0], "sent", "", time.Now()))
	require.NoError(t, db.Raw(`SELECT status FROM notification_outbox WHERE kind='budget.threshold.webhook' AND budget_event_id=4`).Scan(&status).Error)
	require.Equal(t, "pending", status)
	require.NoError(t, repo.Finish(ctx, current[0], "sent", "", time.Now().Add(6*time.Minute)))

	enqueue(5, 801)
	staleSecrets, err := repo.ListForRekey(ctx, "future")
	require.NoError(t, err)
	require.Len(t, staleSecrets, 1)
	input.Enabled = false
	_, err = service.Save(ctx, 801, input)
	require.NoError(t, err)
	require.NoError(t, repo.Rekey(ctx, staleSecrets[0], "stale-ciphertext", "old"))
	require.NoError(t, db.Raw(`SELECT secret_key_id FROM notification_webhooks WHERE organization_id=801`).Scan(&keyID).Error)
	require.Equal(t, "next", keyID)
	sender.fail = false
	_, err = service.DispatchOnce(ctx)
	require.NoError(t, err)
	require.Len(t, sender.calls, 7)
	require.NoError(t, db.Raw(`SELECT count(*) FROM notification_deliveries WHERE channel='webhook' AND status='skipped'`).Scan(&count).Error)
	require.EqualValues(t, 1, count)
	rollback := errors.New("rollback fixture")
	input.Enabled = true
	_, err = service.Save(ctx, 801, input)
	require.NoError(t, err)
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO budget_events(id,policy_id,organization_id,subject_key,period_start,period_end,kind,threshold,dimension,used,limit_value)
 VALUES (6,801,801,'organization',now()+interval '6 seconds',now()+interval '1 day','threshold',80,'usd',0.1,1)`).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO notification_outbox(kind,organization_id,budget_event_id) VALUES ('budget.threshold',801,6)`).Error; err != nil {
			return err
		}
		var queued int64
		if err := tx.Raw(`SELECT count(*) FROM notification_outbox WHERE budget_event_id=6`).Scan(&queued).Error; err != nil {
			return err
		}
		require.EqualValues(t, 2, queued)
		return rollback
	}), rollback)
	require.NoError(t, db.Raw(`SELECT count(*) FROM notification_outbox WHERE budget_event_id=6`).Scan(&count).Error)
	require.Zero(t, count)
}
