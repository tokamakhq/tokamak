package pricing

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	domainmodel "tokamak/core/internal/domain/model"
)

// gatedLookup serves the current price, and on demand holds one read
// after it has taken the price: reading is closed when it has, and the
// read returns only once release is closed. The price is guarded by mu.
type gatedLookup struct {
	mu      sync.Mutex
	prompt  int64
	hold    bool
	reading chan struct{}
	release chan struct{}
}

func (g *gatedLookup) FindByModelKey(_ context.Context, model string) ([]*domainmodel.ProviderModel, error) {
	g.mu.Lock()
	row := activeRow(model, line(domainmodel.Per1KPromptTokens, g.prompt), line(domainmodel.Per1KCompletionTokens, g.prompt))
	hold := g.hold
	g.hold = false
	g.mu.Unlock()
	if hold {
		close(g.reading)
		<-g.release
	}
	return []*domainmodel.ProviderModel{row}, nil
}

func (g *gatedLookup) set(prompt int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.prompt = prompt
}

func (g *gatedLookup) holdNext() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hold = true
	g.reading = make(chan struct{})
	g.release = make(chan struct{})
}

// TestALookupReadBeforeAnInvalidationDoesNotRefillTheCache covers both caches: a lookup that read the old price, then saw an
// invalidation (a price write committed and cleared the cache) before it
// stored its result, must not store it; the next lookup reads the new
// price. The interleaving is forced with channels, bounded at 30 s.
func TestALookupReadBeforeAnInvalidationDoesNotRefillTheCache(t *testing.T) {
	for name, read := range map[string]func(*DBSource) int64{
		"admission catalog": func(d *DBSource) int64 {
			cat, ok, err := d.LookupCatalog("m")
			require.NoError(t, err)
			require.True(t, ok)
			return int64(promptOf(cat))
		},
		"analytics rate": func(d *DBSource) int64 {
			rate, ok, _ := d.LookupWithBasis("m")
			require.True(t, ok)
			return rate.PromptPrice.Shift(9).IntPart()
		},
	} {
		t.Run(name, func(t *testing.T) {
			lookup := &gatedLookup{prompt: 1000}
			src := NewDBSource(lookup, time.Hour)
			lookup.holdNext()

			got := make(chan int64, 1)
			go func() { got <- read(src) }()
			select {
			case <-lookup.reading:
			case <-time.After(30 * time.Second):
				t.Fatal("the lookup never reached its read")
			}
			// The price write commits and invalidates while the lookup holds
			// the old price.
			lookup.set(5000)
			src.Invalidate()
			close(lookup.release)
			select {
			case v := <-got:
				require.EqualValues(t, 1000, v, "the in-flight lookup answers with what it read")
			case <-time.After(30 * time.Second):
				t.Fatal("the lookup never returned")
			}
			require.EqualValues(t, 5000, read(src), "the stale read was not cached: the next lookup reads the new price")
		})
	}
}
