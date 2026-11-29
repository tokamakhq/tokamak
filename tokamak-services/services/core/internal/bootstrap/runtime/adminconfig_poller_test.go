package runtime

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"tokamak/core/internal/domain/adminconfig"
)

type stubRebuilder struct {
	fp         string
	fpErr      error
	rebuildErr error
	rebuilds   int
}

func (s *stubRebuilder) Fingerprint(context.Context) (string, error) { return s.fp, s.fpErr }
func (s *stubRebuilder) RebuildSnapshot(context.Context) error {
	s.rebuilds++
	return s.rebuildErr
}

func TestAdminConfigPollTick(t *testing.T) {
	ctx := context.Background()

	t.Run("unchanged fingerprint does not rebuild", func(t *testing.T) {
		s := &stubRebuilder{fp: "a"}
		if got := adminConfigPollTick(ctx, s, "a"); got != "a" || s.rebuilds != 0 {
			t.Fatalf("got fp %q rebuilds %d", got, s.rebuilds)
		}
	})

	t.Run("fingerprint error keeps last and does not rebuild", func(t *testing.T) {
		s := &stubRebuilder{fpErr: errors.New("db down")}
		if got := adminConfigPollTick(ctx, s, "a"); got != "a" || s.rebuilds != 0 {
			t.Fatalf("got fp %q rebuilds %d", got, s.rebuilds)
		}
	})

	t.Run("successful rebuild advances the fingerprint", func(t *testing.T) {
		s := &stubRebuilder{fp: "b"}
		if got := adminConfigPollTick(ctx, s, "a"); got != "b" || s.rebuilds != 1 {
			t.Fatalf("got fp %q rebuilds %d", got, s.rebuilds)
		}
	})

	t.Run("not-published rebuild keeps last so the change is retried", func(t *testing.T) {
		s := &stubRebuilder{fp: "b", rebuildErr: fmt.Errorf("%w: list failed", adminconfig.ErrSnapshotNotPublished)}
		if got := adminConfigPollTick(ctx, s, "a"); got != "a" {
			t.Fatalf("fingerprint advanced past a change no snapshot was published for: %q", got)
		}
		// The failure clears: the SAME change must be picked up again.
		s.rebuildErr = nil
		if got := adminConfigPollTick(ctx, s, "a"); got != "b" || s.rebuilds != 2 {
			t.Fatalf("retry did not happen: fp %q rebuilds %d", got, s.rebuilds)
		}
	})

	t.Run("rejection report advances: the snapshot was published", func(t *testing.T) {
		s := &stubRebuilder{fp: "b", rebuildErr: errors.New("admin override X rejected")}
		if got := adminConfigPollTick(ctx, s, "a"); got != "b" || s.rebuilds != 1 {
			t.Fatalf("got fp %q rebuilds %d", got, s.rebuilds)
		}
	})
}
