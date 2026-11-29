package media

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

type dedupRepository struct {
	existing *MediaObject
	created  *MediaObject
	scope    Scope
	hash     string
}

func (r *dedupRepository) FindByHash(_ context.Context, scope Scope, hash string) (*MediaObject, error) {
	r.scope, r.hash = scope, hash
	return r.existing, nil
}

func (r *dedupRepository) Create(_ context.Context, object *MediaObject) error {
	r.created = object
	return nil
}

func (r *dedupRepository) GetByID(context.Context, Scope, string) (*MediaObject, error) {
	return r.existing, nil
}

type dedupStorage struct {
	Storage
	keys []string
	data []byte
}

func (s *dedupStorage) Upload(_ context.Context, key string, body io.Reader, _ int64, _ string) error {
	s.keys = append(s.keys, key)
	var err error
	s.data, err = io.ReadAll(body)
	return err
}

func TestIngestDedupRequiresUsableRetentionAndOwnerScope(t *testing.T) {
	owner := Scope{OrganizationID: 9, OwnerID: 42}
	for _, test := range []struct {
		name      string
		scope     Scope
		remaining time.Duration
		deduped   bool
	}{
		{name: "fresh", scope: owner, remaining: 29 * 24 * time.Hour, deduped: true},
		{name: "over one hour", scope: owner, remaining: 61 * time.Minute, deduped: true},
		{name: "under one hour", scope: owner, remaining: 59 * time.Minute},
		{name: "near expiry", scope: owner, remaining: time.Second},
		{name: "expired", scope: owner, remaining: -time.Second},
		{name: "other owner", scope: Scope{OrganizationID: 9, OwnerID: 43}, remaining: 29 * 24 * time.Hour},
		{name: "other organization", scope: Scope{OrganizationID: 10, OwnerID: 42}, remaining: 29 * 24 * time.Hour},
		{name: "legacy unscoped", remaining: 29 * 24 * time.Hour},
	} {
		t.Run(test.name, func(t *testing.T) {
			existing := &MediaObject{
				ID: "existing", OrganizationID: test.scope.OrganizationID, OwnerID: test.scope.OwnerID,
				StorageKey: "files/existing.txt", RetentionUntil: time.Now().Add(test.remaining),
				Sha256: fmt.Sprintf("%x", sha256.Sum256([]byte("fixture"))),
			}
			original := *existing
			repo := &dedupRepository{existing: existing}
			storage := &dedupStorage{}
			service := NewService(&MediaConfig{MaxMediaBytes: 1024, RetentionDays: 30}, repo, storage, nil, zerolog.Nop())
			before := time.Now()
			object, deduped, err := service.Ingest(context.Background(), owner, IngestRequest{
				Source:   Source{Type: "data_url", DataURL: "data:text/plain;base64,Zml4dHVyZQ=="},
				Filename: "fixture.txt", UserID: "untrusted-owner",
			})
			after := time.Now()
			require.NoError(t, err)
			require.Equal(t, test.deduped, deduped)
			require.Equal(t, owner, repo.scope)
			require.Equal(t, existing.Sha256, repo.hash)
			require.Equal(t, original, *existing, "reupload must not extend or otherwise mutate the old copy")
			if test.deduped {
				require.Same(t, existing, object)
				require.Nil(t, repo.created)
				require.Empty(t, storage.keys)
				return
			}
			require.NotEqual(t, existing.ID, object.ID)
			require.NotEqual(t, existing.StorageKey, object.StorageKey)
			require.Same(t, object, repo.created)
			require.Equal(t, owner.OrganizationID, object.OrganizationID)
			require.Equal(t, owner.OwnerID, object.OwnerID)
			require.Equal(t, "42", object.CreatedBy)
			require.Equal(t, existing.Sha256, object.Sha256)
			require.Equal(t, []string{object.StorageKey}, storage.keys)
			require.Equal(t, "fixture", string(storage.data))
			require.False(t, object.RetentionUntil.Before(before.Add(30*24*time.Hour)))
			require.False(t, object.RetentionUntil.After(after.Add(30*24*time.Hour)))
		})
	}
}
