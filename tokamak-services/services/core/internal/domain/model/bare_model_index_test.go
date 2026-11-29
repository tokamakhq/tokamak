package model

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func TestIndexBareIDsKeepsOneNamespaceAndFoldsCase(t *testing.T) {
	got := indexBareIDs([]string{
		"openai/gpt-6-astra", "groq/gpt-6-astra", "openai/gpt-6-astra",
		"Acme/Mixed-Case", "tokamak-1-preview", "hf/org/deep", "/no-vendor", "empty/",
	})
	want := bareIDs{
		namespaced: map[string][]string{
			"gpt-6-astra": {"openai/gpt-6-astra", "groq/gpt-6-astra"},
			"mixed-case":  {"Acme/Mixed-Case"},
		},
		unnamespaced: map[string]bool{"tokamak-1-preview": true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("index = %+v, want %+v", got, want)
	}
}

// A case variant of a catalog id of its own never reaches another vendor's
// model: the exact step matches only the stored spelling, so the bare step
// must answer nothing for it.
func TestBareIDIndexBlocksCaseVariantsOfUnnamespacedIDs(t *testing.T) {
	var x bareIDIndex
	load := func(context.Context) ([]string, error) {
		return []string{"tokamak-1-preview", "acme/tokamak-1-preview"}, nil
	}
	for _, bare := range []string{"Tokamak-1-Preview", "tokamak-1-preview", "TOKAMAK-1-PREVIEW"} {
		if ids, err := x.lookup(context.Background(), bare, time.Unix(1_000_000, 0), load); err != nil || ids != nil {
			t.Fatalf("lookup(%q) = %v, %v; want nothing", bare, ids, err)
		}
	}
}

// A request that saw a catalog write never joins a rebuild that began before
// it, and that older rebuild, finishing late, never replaces the newer index.
func TestBareIDIndexRebuildsAreKeyedByCatalogVersion(t *testing.T) {
	var x bareIDIndex
	var loads atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	load := func(context.Context) ([]string, error) {
		if loads.Add(1) == 1 {
			close(started)
			<-release
			return []string{"openai/gpt-6-astra"}, nil // read before the write
		}
		return []string{"openai/gpt-6-astra", "openai/gpt-7"}, nil
	}
	now := time.Unix(1_000_000, 0)

	older := make(chan []string, 1)
	go func() {
		ids, _ := x.lookup(context.Background(), "gpt-7", now, load)
		older <- ids
	}()
	<-started
	NoteCatalogWrite() // "openai/gpt-7" lands while the first read is in flight

	if ids, err := x.lookup(context.Background(), "gpt-7", now, load); err != nil || len(ids) != 1 {
		t.Fatalf("after the write: %v, %v; the pre-write read must not answer it", ids, err)
	}
	close(release)
	if ids := <-older; ids != nil {
		t.Fatalf("the pre-write caller saw %v", ids)
	}
	if ids, _ := x.lookup(context.Background(), "gpt-7", now, load); len(ids) != 1 || loads.Load() != 2 {
		t.Fatalf("the late pre-write rebuild replaced the newer index: %v after %d loads", ids, loads.Load())
	}
}

func TestBareIDIndexLoadsOncePerVersionAndTTL(t *testing.T) {
	var x bareIDIndex
	loads := 0
	load := func(context.Context) ([]string, error) {
		loads++
		return []string{"openai/gpt-6-astra"}, nil
	}
	now := time.Unix(1_000_000, 0)
	ctx := context.Background()

	// Namespaced and empty ids never need the index.
	for _, bare := range []string{"", "  ", "openai/gpt-6-astra"} {
		if ids, err := x.lookup(ctx, bare, now, load); err != nil || ids != nil || loads != 0 {
			t.Fatalf("lookup(%q) = %v, %v after %d loads", bare, ids, err, loads)
		}
	}
	for _, bare := range []string{"GPT-6-Astra", "made-up", "gpt-6-astra"} {
		if _, err := x.lookup(ctx, bare, now, load); err != nil {
			t.Fatal(err)
		}
	}
	if loads != 1 {
		t.Fatalf("loads = %d within one version and TTL, want 1", loads)
	}
	ids, _ := x.lookup(ctx, "gpt-6-astra", now, load)
	ids[0] = "mutated"
	if again, _ := x.lookup(ctx, "gpt-6-astra", now, load); again[0] != "openai/gpt-6-astra" {
		t.Fatalf("a caller's edit reached the index: %v", again)
	}

	if _, _ = x.lookup(ctx, "gpt-6-astra", now.Add(ResolutionCacheTTL), load); loads != 2 {
		t.Fatalf("loads = %d after the TTL, want 2", loads)
	}
	NoteCatalogWrite()
	if _, _ = x.lookup(ctx, "gpt-6-astra", now.Add(ResolutionCacheTTL), load); loads != 3 {
		t.Fatalf("loads = %d after a catalog write, want 3", loads)
	}
}

func TestBareIDIndexFailedLoadIsReturnedAndRetried(t *testing.T) {
	var x bareIDIndex
	now := time.Unix(1_000_000, 0)
	failing := func(context.Context) ([]string, error) { return nil, errors.New("down") }
	if _, err := x.lookup(context.Background(), "gpt-6-astra", now, failing); err == nil {
		t.Fatal("a failed load must be returned")
	}
	ids, err := x.lookup(context.Background(), "gpt-6-astra", now, func(context.Context) ([]string, error) {
		return []string{"openai/gpt-6-astra"}, nil
	})
	if err != nil || len(ids) != 1 {
		t.Fatalf("the next lookup must load again: %v, %v", ids, err)
	}
}

// A rebuild belongs to no single request: a waiter that gives up returns its
// own ctx error, the load carries on under its own deadline, and callers that
// arrive meanwhile share it instead of loading again.
func TestBareIDIndexRebuildIsSharedAndOutlivesACancelledWaiter(t *testing.T) {
	var x bareIDIndex
	var loads atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	loadCtxErr := make(chan error, 1)
	load := func(ctx context.Context) ([]string, error) {
		if loads.Add(1) == 1 {
			close(started)
		}
		<-release
		if _, ok := ctx.Deadline(); !ok {
			loadCtxErr <- errors.New("the load has no deadline of its own")
		} else {
			loadCtxErr <- ctx.Err()
		}
		return []string{"openai/gpt-6-astra"}, nil
	}
	now := time.Unix(1_000_000, 0)

	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := x.lookup(ctx, "gpt-6-astra", now, load)
		first <- err
	}()
	<-started
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled waiter returned %v", err)
	}

	second := make(chan []string, 1)
	go func() {
		ids, _ := x.lookup(context.Background(), "gpt-6-astra", now, load)
		second <- ids
	}()
	close(release)
	if err := <-loadCtxErr; err != nil {
		t.Fatalf("load ctx: %v", err)
	}
	if ids := <-second; len(ids) != 1 {
		t.Fatalf("second caller got %v", ids)
	}
	if ids, err := x.lookup(context.Background(), "gpt-6-astra", now, load); err != nil || len(ids) != 1 {
		t.Fatalf("after the rebuild: %v, %v", ids, err)
	}
	if n := loads.Load(); n != 1 {
		t.Fatalf("loads = %d, want 1", n)
	}
}

func TestBareIDIndexLoadPanicIsAnError(t *testing.T) {
	var x bareIDIndex
	_, err := x.lookup(context.Background(), "gpt-6-astra", time.Unix(1_000_000, 0), func(context.Context) ([]string, error) {
		panic("boom")
	})
	if err == nil {
		t.Fatal("a panicking load must surface as an error")
	}
}

// The dialect families keep only their own vendor; other bare ids keep every
// vendor, and the caller decides ambiguity.
func TestBareIDIndexScopesPinnedFamiliesToTheirVendor(t *testing.T) {
	var x bareIDIndex
	load := func(context.Context) ([]string, error) {
		return []string{"anthropic/claude-x", "acme/claude-x", "acme/jev-x", "openai/gpt-x", "groq/gpt-x"}, nil
	}
	now := time.Unix(1_000_000, 0)
	for bare, want := range map[string][]string{
		"claude-x": {"anthropic/claude-x"},
		"Claude-X": {"anthropic/claude-x"},
		"jev-x":    nil,
		"gpt-x":    {"openai/gpt-x", "groq/gpt-x"},
	} {
		got, err := x.lookup(context.Background(), bare, now, load)
		if err != nil || len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
			t.Fatalf("lookup(%q) = %v, %v; want %v", bare, got, err, want)
		}
	}
}

func TestSingleModelPublicID(t *testing.T) {
	row := func(id string) *ProviderModel { return &ProviderModel{ModelPublicID: id} }
	for _, tc := range []struct {
		rows []*ProviderModel
		id   string
		ok   bool
	}{
		{nil, "", false},
		{[]*ProviderModel{nil}, "", false},
		{[]*ProviderModel{row("openai/x"), nil, row("openai/x")}, "openai/x", true},
		{[]*ProviderModel{row("openai/x"), row("groq/x")}, "", false},
	} {
		if id, ok := SingleModelPublicID(tc.rows); id != tc.id || ok != tc.ok {
			t.Fatalf("SingleModelPublicID(%v) = %q, %v", tc.rows, id, ok)
		}
	}
}
