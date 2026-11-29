package adminconfig

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"tokamak/core/internal/config"
)

// fakeRepo is an in-memory Repository for service-level tests.
type fakeRepo struct {
	rows    map[string]*AdminConfigEntry
	fp      int
	listErr error
}

func newFakeRepo() *fakeRepo { return &fakeRepo{rows: map[string]*AdminConfigEntry{}} }

func (r *fakeRepo) List(context.Context) ([]AdminConfigEntry, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	out := make([]AdminConfigEntry, 0, len(r.rows))
	for _, e := range r.rows {
		out = append(out, *e)
	}
	return out, nil
}

func (r *fakeRepo) GetByKey(_ context.Context, key string) (*AdminConfigEntry, error) {
	if e, ok := r.rows[key]; ok {
		c := *e
		return &c, nil
	}
	return nil, nil
}

func (r *fakeRepo) Upsert(_ context.Context, entry *AdminConfigEntry) (*AdminConfigEntry, error) {
	c := *entry
	r.rows[entry.ConfigKey] = &c
	r.fp++
	out := c
	return &out, nil
}

func (r *fakeRepo) BulkUpsertEnvValues(_ context.Context, entries []AdminConfigEntry) error {
	for i := range entries {
		e := entries[i]
		if existing, ok := r.rows[e.ConfigKey]; ok && existing.Source == SourceAdmin {
			existing.EnvValue = e.EnvValue
			continue
		}
		c := e
		r.rows[e.ConfigKey] = &c
	}
	r.fp++
	return nil
}

func (r *fakeRepo) ResetAllToEnv(context.Context) error {
	for _, e := range r.rows {
		e.Source = SourceEnv
		e.ConfigValue = e.EnvValue
	}
	r.fp++
	return nil
}

func (r *fakeRepo) ResetKeyToEnv(_ context.Context, key string) error {
	if e, ok := r.rows[key]; ok {
		e.Source = SourceEnv
		e.ConfigValue = e.EnvValue
	}
	r.fp++
	return nil
}

func (r *fakeRepo) RetireKeys(context.Context, []string) error { return nil }

func (r *fakeRepo) Fingerprint(context.Context) (string, error) {
	return strings.Repeat("x", r.fp+1), nil
}

func settingsFixture(t *testing.T) (*Service, *fakeRepo) {
	t.Helper()
	base := &config.Config{
		BillingMode:      config.BillingModeDisabled,
		OAuthFrontendURL: "https://app.example",
		ModelSyncEnabled: true,
		StreamTimeout:    0,
	}
	config.CapturePristine(base)
	config.PublishRuntime(base.Clone())
	repo := newFakeRepo()
	return NewService(repo), repo
}

func TestUpdateHotKeyPublishesSnapshotOnline(t *testing.T) {
	svc, _ := settingsFixture(t)

	entry, err := svc.UpdateEntry(context.Background(), "MODEL_SYNC_ENABLED", "false", "op@test")
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if entry.Reload != ReloadHot || !entry.Editable {
		t.Fatalf("expected hot editable entry, got %+v", entry)
	}
	if config.Runtime().ModelSyncEnabled {
		t.Fatal("hot override did not reach the runtime snapshot")
	}
	if entry.AppliedValue != "false" || entry.PendingRestart {
		t.Fatalf("hot entry must report applied online: %+v", entry)
	}
}

func TestRebuildSnapshotDoesNotPublishOnStoreFailure(t *testing.T) {
	svc, repo := settingsFixture(t)
	ctx := context.Background()

	if _, err := svc.UpdateEntry(ctx, "MODEL_SYNC_ENABLED", "false", "op@test"); err != nil {
		t.Fatalf("update: %v", err)
	}
	if config.Runtime().ModelSyncEnabled {
		t.Fatal("precondition: hot override applied")
	}

	repo.listErr = errors.New("connection refused")
	err := svc.RebuildSnapshot(ctx)
	if !errors.Is(err, ErrSnapshotNotPublished) {
		t.Fatalf("expected ErrSnapshotNotPublished, got %v", err)
	}
	// The last good snapshot must survive a transient store failure —
	// publishing the pristine baseline here would revert every hot override.
	if config.Runtime().ModelSyncEnabled {
		t.Fatal("store failure reverted the published snapshot to pristine")
	}
}

func TestDurableWritesSucceedWhenRebuildCannotPublish(t *testing.T) {
	svc, repo := settingsFixture(t)
	ctx := context.Background()
	if err := svc.SyncFromConfig(ctx); err != nil {
		t.Fatalf("sync: %v", err)
	}

	repo.listErr = errors.New("connection refused")

	entry, err := svc.UpdateEntry(ctx, "OAUTH_FRONTEND_URL", "https://other.example", "op@test")
	if err != nil {
		t.Fatalf("a durable write must not fail because the rebuild could not publish: %v", err)
	}
	if entry.ConfigValue != "https://other.example" || entry.Source != SourceAdmin {
		t.Fatalf("unexpected entry after write: %+v", entry)
	}
	if repo.rows["OAUTH_FRONTEND_URL"].ConfigValue != "https://other.example" {
		t.Fatal("write was not persisted")
	}

	if _, err := svc.ResetEntry(ctx, "OAUTH_FRONTEND_URL"); err != nil {
		t.Fatalf("a durable reset must not fail because the rebuild could not publish: %v", err)
	}
	if err := svc.ReloadFromEnv(ctx); err != nil {
		t.Fatalf("a durable reload must not fail because the rebuild could not publish: %v", err)
	}
}

func TestEmptyStoredAdminOverrideIsReportedNotSilentlyDropped(t *testing.T) {
	// Reachable only via a direct DB edit or legacy data — the API refuses
	// empty values — but such a row must land in the rejection report, not
	// vanish while the UI still shows an "override" badge.
	cfg := &config.Config{OAuthFrontendURL: "https://app.example"}
	s := NewService(overrideFixture{entries: []AdminConfigEntry{
		{ConfigKey: "OAUTH_FRONTEND_URL", ConfigValue: "", Source: SourceAdmin},
	}})
	err := s.ApplyOverrides(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "OAUTH_FRONTEND_URL") {
		t.Fatalf("empty stored override must be reported with its key, got %v", err)
	}
	if cfg.OAuthFrontendURL != "https://app.example" {
		t.Fatal("empty override must not clobber the environment value")
	}
}

func TestResetEntryWithoutRowFailsBeforeWriting(t *testing.T) {
	svc, repo := settingsFixture(t)
	fpBefore := repo.fp
	if _, err := svc.ResetEntry(context.Background(), "LOG_FORMAT"); err == nil {
		t.Fatal("resetting a key with no stored row must fail")
	}
	if repo.fp != fpBefore {
		t.Fatal("missing-row reset must not perform writes")
	}
}

func TestUpdateEntryCanonicalizesWhitespace(t *testing.T) {
	svc, repo := settingsFixture(t)
	ctx := context.Background()

	entry, err := svc.UpdateEntry(ctx, "LOG_FORMAT", "  json\t", "op@test")
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if entry.ConfigValue != "json" {
		t.Fatalf("stored value not canonicalized: %q", entry.ConfigValue)
	}
	if repo.rows["LOG_FORMAT"].ConfigValue != "json" {
		t.Fatalf("persisted value not canonicalized: %q", repo.rows["LOG_FORMAT"].ConfigValue)
	}
	if got := config.Runtime().LogFormat; got != "json" {
		t.Fatalf("applied value not canonicalized: %q", got)
	}
}

func TestUpdateEntryRejectsEmptyValues(t *testing.T) {
	svc, _ := settingsFixture(t)
	ctx := context.Background()
	for _, v := range []string{"", "   ", "\t"} {
		if _, err := svc.UpdateEntry(ctx, "LOG_FORMAT", v, "op@test"); err == nil {
			t.Errorf("empty value %q must be refused (reset is the clear path)", v)
		}
	}
}

func TestPendingRestartUsesTypedValueEquivalence(t *testing.T) {
	for _, tc := range []struct {
		valueType, stored, applied string
		equivalent                 bool
	}{
		{"duration", "300s", "5m0s", true},
		{"duration", "300s", "6m0s", false},
		{"bool", "TRUE", "true", true},
		{"int", "0300", "300", true},
		{"float", "0.90", "0.9", true},
		{"string", "a", "A", false},
	} {
		if got := valuesEquivalent(tc.valueType, tc.stored, tc.applied); got != tc.equivalent {
			t.Errorf("valuesEquivalent(%s, %q, %q) = %v, want %v",
				tc.valueType, tc.stored, tc.applied, got, tc.equivalent)
		}
	}
}

func TestUpdateRestartKeyReportsPendingRestart(t *testing.T) {
	svc, _ := settingsFixture(t)

	entry, err := svc.UpdateEntry(context.Background(), "STREAM_TIMEOUT", "300s", "op@test")
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if entry.Reload != ReloadRestart {
		t.Fatalf("expected restart class, got %q", entry.Reload)
	}
	if !entry.PendingRestart {
		t.Fatal("restart-class override with a different applied value must report pending_restart")
	}
	// The boot config is untouched by an online write.
	if got := config.GetGlobal(); got != nil && got.StreamTimeout.String() == "300s" {
		t.Fatal("restart-class write must not mutate the boot config")
	}
}

func TestUnsafeStreamOverrideIsRejectedBeforePersistence(t *testing.T) {
	for _, mode := range []string{config.BillingModeShadow, config.BillingModeAuthority} {
		t.Run(mode, func(t *testing.T) {
			service, repository := settingsFixture(t)
			base := config.Pristine()
			base.BillingMode = mode
			base.BillingMaxRequestDuration = time.Hour
			base.StreamTimeout = time.Hour
			config.CapturePristine(base)
			config.PublishRuntime(base.Clone())
			for _, value := range []string{"2h", "30m"} {
				_, err := service.UpdateEntry(context.Background(), "STREAM_TIMEOUT", value, "op@test")
				if value == "2h" {
					if err == nil || !strings.Contains(err.Error(), "must cover STREAM_TIMEOUT") || repository.rows["STREAM_TIMEOUT"] != nil {
						t.Fatalf("unsafe override persisted: %v", err)
					}
				} else if err != nil {
					t.Fatalf("safe shorter override rejected: %v", err)
				}
			}
		})
	}
}

func TestResetEntryRevertsHotKeyOnline(t *testing.T) {
	svc, _ := settingsFixture(t)
	ctx := context.Background()

	if _, err := svc.UpdateEntry(ctx, "MODEL_SYNC_ENABLED", "false", "op@test"); err != nil {
		t.Fatalf("update: %v", err)
	}
	if config.Runtime().ModelSyncEnabled {
		t.Fatal("precondition: override applied")
	}
	entry, err := svc.ResetEntry(ctx, "MODEL_SYNC_ENABLED")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if entry.Source != SourceEnv {
		t.Fatalf("reset entry must be source=env, got %q", entry.Source)
	}
	if !config.Runtime().ModelSyncEnabled {
		t.Fatal("reset did not revert the runtime snapshot online")
	}
}

func TestUpdateRejectsNonEditableAndUnknownKeys(t *testing.T) {
	svc, _ := settingsFixture(t)
	ctx := context.Background()

	for _, key := range []string{
		"HTTP_PORT",            // read-only
		"TOKAMAK_BILLING_MODE", // hidden (financial policy)
		"JWT_SIGNING_SECRET",   // forbidden
		"NOT_A_REAL_KEY",       // unknown
	} {
		if _, err := svc.UpdateEntry(ctx, key, "anything", "op@test"); err == nil {
			t.Errorf("expected refusal for %s", key)
		}
	}
}

func TestListMergesEditableAndReadOnlyEntries(t *testing.T) {
	svc, _ := settingsFixture(t)
	ctx := context.Background()
	if err := svc.SyncFromConfig(ctx); err != nil {
		t.Fatalf("sync: %v", err)
	}

	entries, err := svc.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}

	var editable, readonly, foreign, editablePeer int
	for _, e := range entries {
		if e.Service != "core" && e.EnvValue != "" {
			// Core cannot read another binary's environment, so no peer row —
			// editable or not — may present an env value as if it had.
			t.Fatalf("peer-service entry claims an env value: %+v", e)
		}
		if e.Editable {
			editable++
			if e.Service != "core" {
				if !PeerServices[e.Service] {
					t.Fatalf("editable entry for a service with no peer allowlist: %+v", e)
				}
				editablePeer++
				if e.AppliedValue != "" {
					t.Fatalf("peer-service entry with no override must not claim an applied value: %+v", e)
				}
			}
			if e.ValueType == "" || e.RuntimeName == "" {
				t.Fatalf("editable entry missing metadata: %+v", e)
			}
			continue
		}
		readonly++
		if e.Service != "core" {
			foreign++
			if e.AppliedValue != "" {
				t.Fatalf("peer-service entry must not claim live values: %+v", e)
			}
		}
	}
	if editablePeer == 0 {
		t.Fatal("expected editable peer-service entries in the listing")
	}
	if editable != len(Registry) {
		t.Fatalf("expected %d editable entries, got %d", len(Registry), editable)
	}
	if readonly != len(ReadOnlyRegistry) {
		t.Fatalf("expected %d read-only entries, got %d", len(ReadOnlyRegistry), readonly)
	}
	if foreign == 0 {
		t.Fatal("expected peer-service read-only entries in the listing")
	}
}

func TestReloadFromEnvRevertsHotKeysOnline(t *testing.T) {
	svc, _ := settingsFixture(t)
	ctx := context.Background()
	if err := svc.SyncFromConfig(ctx); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if _, err := svc.UpdateEntry(ctx, "MODEL_SYNC_ENABLED", "false", "op@test"); err != nil {
		t.Fatalf("update: %v", err)
	}
	if config.Runtime().ModelSyncEnabled {
		t.Fatal("precondition: hot override applied")
	}
	if err := svc.ReloadFromEnv(ctx); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !config.Runtime().ModelSyncEnabled {
		t.Fatal("reload-from-env did not revert the hot key online")
	}
}
