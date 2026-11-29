package catalogadmin

import (
	"testing"

	"tokamak/core/internal/domain/offeringprice"
)

// Two core replicas share one database but each keeps its own offering price
// resolver, and a price write invalidates only the writer's. The admin model
// detail is what a stale price editor reloads, so it must show the version
// the writer just published, not the one the reader cached.
func TestModelDetailShowsAPriceVersionAnotherReplicaPublished(t *testing.T) {
	h := newHarness(t)
	writer := h.svc
	// The reader replica's inference-path resolver: warmed below and never
	// invalidated, as another replica's cache is after a write here.
	readerCache := offeringprice.NewResolver(reposOf(h.s).Prices)
	reader := NewService(Deps{
		Repos: reposOf(h.s), UnitOfWork: fakeUoW{h.s}, Audit: fakeAudit{h.events},
		Providers: writer.providers,
	})

	if _, err := writer.AppendSellPrice(ctx(), "5", 1, nil, prompt(100), "launch"); err != nil {
		t.Fatal(err)
	}
	first, err := writer.AppendSellPrice(ctx(), "5", 1, uptr(11), prompt(300), "premium")
	if err != nil {
		t.Fatal(err)
	}
	warm, err := reader.GetModel(ctx(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := overrideVersion(t, warm, 11); got != first.ID {
		t.Fatalf("the warm read shows override version %d; want %d", got, first.ID)
	}
	pm := h.s.offerings[11]
	if r, err := readerCache.Resolve(ctx(), &pm); err != nil || r.SellVersionID == nil || *r.SellVersionID != first.ID {
		t.Fatalf("warming the reader's cache: %+v, %v", r, err)
	}

	next, err := writer.AppendSellPriceIfOpen(ctx(), "5", 1, uptr(11), uptr(first.ID), nil, prompt(310), "premium, revised")
	if err != nil {
		t.Fatal(err)
	}
	// The reader replica's inference resolver keeps no cache either: it resolves the version just published.
	if r, _ := readerCache.Resolve(ctx(), &pm); r.SellVersionID == nil || *r.SellVersionID != next.ID {
		t.Fatalf("the reader's resolver serves %+v; want version %d, the one just published", r, next.ID)
	}
	got, err := reader.GetModel(ctx(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if v := overrideVersion(t, got, 11); v != next.ID {
		t.Fatalf("the other replica's detail shows override version %d; want %d, the one just published", v, next.ID)
	}
	for _, o := range got.Offerings {
		if o.Offering.ID == 11 && o.Price.Sell.Lines[0].Amount != 310 {
			t.Fatalf("the other replica's detail shows sell %d; want 310", o.Price.Sell.Lines[0].Amount)
		}
	}
}

func overrideVersion(t *testing.T, v *ModelView, offeringID uint) uint {
	t.Helper()
	for _, o := range v.Offerings {
		if o.Offering.ID == offeringID {
			if !o.Price.SellOverride || o.Price.SellVersionID == nil {
				t.Fatalf("offering %d has no open override: %+v", offeringID, o.Price)
			}
			return *o.Price.SellVersionID
		}
	}
	t.Fatalf("offering %d is not on the model", offeringID)
	return 0
}
