package model

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// bareIDIndex maps a bare model id ("gpt-6-astra") to the catalog ids that
// carry it under exactly one namespace ("openai/gpt-6-astra"), keyed
// case-insensitively. It is what keeps a bare-id lookup off the database: an
// id no vendor carries costs no query, and one that exists is read by its
// indexed model_public_id. Every request with an unknown id without a `/`
// reaches the bare step, so a pattern scan of provider_models there would
// be a table scan per uncached miss.
//
// It is built from every provider_models id (any state), and rebuilt after a
// catalog write in this process (CatalogVersion) or after ResolutionCacheTTL,
// the bound another replica's write already has. A stale index is never
// served: its miss would be cached as a resolution under the new version.
// The zero value is ready.
type bareIDIndex struct {
	// loads makes concurrent rebuilds one catalog read, which no single
	// request's cancellation can end. Rebuilds are keyed by the catalog
	// version their callers saw, so a request that began after a catalog
	// write never joins a read that began before it.
	loads singleflight.Group

	mu      sync.Mutex
	built   bool
	version uint64
	expires time.Time
	ids     bareIDs
}

// bareIDs is one build of the index.
type bareIDs struct {
	// namespaced maps a lowercase model name to the ids "<vendor>/<model>".
	namespaced map[string][]string
	// unnamespaced holds the lowercase form of every catalog id without a
	// namespace ("tokamak-1-preview").
	unnamespaced map[string]bool
}

// candidates returns the namespaced ids a bare `key` may resolve to. A case
// variant of a catalog id of its own ("Tokamak-1-Preview") resolves to none:
// the exact step matches the stored spelling only, and the bare step must not
// then send that id to another vendor's model.
func (b bareIDs) candidates(key string) []string {
	if b.unnamespaced[key] {
		return nil
	}
	return scopeToFamilyVendor(key, slices.Clone(b.namespaced[key]))
}

// bareIDIndexLoadTimeout bounds one rebuild. The load runs detached from the
// request that started it, so this, not that request, decides when it stops.
const bareIDIndexLoadTimeout = 5 * time.Second

// lookup returns the namespaced ids for `bare`, rebuilding the index first
// when it is missing or stale. Callers waiting on a rebuild share it and may
// stop waiting when their own ctx ends. A failed rebuild is returned to all of
// them and leaves the index as it was, so the next lookup asks again.
func (x *bareIDIndex) lookup(ctx context.Context, bare string, now time.Time, load func(context.Context) ([]string, error)) ([]string, error) {
	key := strings.ToLower(strings.TrimSpace(bare))
	if key == "" || strings.Contains(key, "/") {
		return nil, nil
	}
	x.mu.Lock()
	ids, observed := x.ids, CatalogVersion()
	fresh := x.built && x.version == observed && now.Before(x.expires)
	x.mu.Unlock()
	if !fresh {
		ch := x.loads.DoChan(strconv.FormatUint(observed, 10), func() (v any, err error) {
			// singleflight re-panics on its own goroutine, out of reach of the
			// request's recovery middleware: turn a panic into a failure.
			defer func() {
				if r := recover(); r != nil {
					v, err = nil, fmt.Errorf("bare model id index load panicked: %v", r)
				}
			}()
			// Read BEFORE the load (it is at least `observed`): a write that
			// lands during it moves the version on, and the next lookup
			// rebuilds.
			version := CatalogVersion()
			loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bareIDIndexLoadTimeout)
			defer cancel()
			loaded, err := load(loadCtx)
			if err != nil {
				return nil, err
			}
			built := indexBareIDs(loaded)
			x.mu.Lock()
			// A rebuild that began before a newer one finished never
			// replaces it.
			if !x.built || version >= x.version {
				x.ids, x.built, x.version, x.expires = built, true, version, now.Add(ResolutionCacheTTL)
			}
			x.mu.Unlock()
			return built, nil
		})
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case res := <-ch:
			if res.Err != nil {
				return nil, res.Err
			}
			ids = res.Val.(bareIDs)
		}
	}
	return ids.candidates(key), nil
}

// familyVendors are the bare-id families a dialect already pins to a vendor:
// the Messages handler retries "claude-x" as "anthropic/claude-x" and System
// One retries "jev-x" as "jev/jev-x" (handlers/modelgate pins the two lists
// together).
var familyVendors = []struct{ prefix, vendor string }{
	{"claude-", "anthropic"},
	{"jev-", "jev"},
}

// BareIDFamilyVendor returns the vendor a bare id's family pins it to, if any.
func BareIDFamilyVendor(bare string) (string, bool) {
	key := strings.ToLower(strings.TrimSpace(bare))
	for _, family := range familyVendors {
		if strings.HasPrefix(key, family.prefix) {
			return family.vendor, true
		}
	}
	return "", false
}

// scopeToFamilyVendor keeps only the family's own vendor for a pinned bare
// id. Another vendor's "acme/claude-x" never answers a bare "claude-x": the
// dialect would choose "anthropic/claude-x", and when that row is missing the
// Messages handler discovers Anthropic's models rather than serving a
// different vendor's copy.
func scopeToFamilyVendor(key string, ids []string) []string {
	vendor, pinned := BareIDFamilyVendor(key)
	if !pinned {
		return ids
	}
	return slices.DeleteFunc(ids, func(id string) bool {
		namespace, _, _ := strings.Cut(id, "/")
		return !strings.EqualFold(namespace, vendor)
	})
}

// indexBareIDs groups ids of the form "<vendor>/<model>" by lowercase model,
// and records ids without a namespace. Ids with more than one namespace
// ("hf/org/deep") or an empty segment are nobody's bare id.
func indexBareIDs(ids []string) bareIDs {
	b := bareIDs{namespaced: map[string][]string{}, unnamespaced: map[string]bool{}}
	for _, id := range ids {
		if !strings.Contains(id, "/") {
			if id != "" {
				b.unnamespaced[strings.ToLower(id)] = true
			}
			continue
		}
		vendor, model, _ := strings.Cut(id, "/")
		if vendor == "" || model == "" || strings.Contains(model, "/") {
			continue
		}
		key := strings.ToLower(model)
		if !slices.Contains(b.namespaced[key], id) {
			b.namespaced[key] = append(b.namespaced[key], id)
		}
	}
	return b
}

// SingleModelPublicID returns the model_public_id every row carries. ok is
// false for no rows and for rows of two ids.
func SingleModelPublicID(rows []*ProviderModel) (string, bool) {
	id := ""
	for _, pm := range rows {
		if pm == nil {
			continue
		}
		if id != "" && pm.ModelPublicID != id {
			return "", false
		}
		id = pm.ModelPublicID
	}
	return id, id != ""
}
