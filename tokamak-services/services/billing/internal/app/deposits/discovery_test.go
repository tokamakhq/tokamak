package deposits_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// discoveringStripe is the harness's Stripe adapter with plan §5.7's listing
// capability bolted on, so the discovery pass can be driven against real
// deposits without an Airwallex stand-in. What it lists is whatever the test
// hands it; the pass must treat that as an untrusted listing and settle every
// item through the ordinary path.
type discoveringStripe struct {
	billing.PaymentProvider
	mu       sync.Mutex
	items    []billing.DiscoveredDispute
	complete bool
	err      error
	windows  [][2]time.Time
}

func (d *discoveringStripe) Capabilities() billing.ProviderCapabilities {
	c := d.PaymentProvider.Capabilities()
	c.DisputeListingByTime = true
	return c
}

func (d *discoveringStripe) DiscoverDisputes(_ context.Context, from, to time.Time) (billing.DisputeDiscovery, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.windows = append(d.windows, [2]time.Time{from, to})
	if d.err != nil {
		return billing.DisputeDiscovery{}, d.err
	}
	return billing.DisputeDiscovery{Disputes: append([]billing.DiscoveredDispute(nil), d.items...), Complete: d.complete, Pages: 1}, nil
}

func (d *discoveringStripe) set(items []billing.DiscoveredDispute, complete bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.items, d.complete, d.err = items, complete, err
}

// TestDisputeDiscoveryPassFollowsTheWindowRule pins plan §5.7 end to end: the
// first pass only plants the watermark; a complete window settles its items
// (a dispute we never had a row for is opened through the ordinary settlement)
// and advances the watermark once; an unattributable item is recorded as a
// failed, replayable inbox event and does not stop the pass; a pass that could
// not finish its window advances nothing and halves the window; a settlement
// error or a listing error leaves the watermark where it was.
func TestDisputeDiscoveryPassFollowsTheWindowRule(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	stripe, err := h.registry.Get(billing.ProviderStripe)
	if err != nil {
		t.Fatal(err)
	}
	disc := &discoveringStripe{PaymentProvider: stripe, complete: true}
	registry, err := billing.NewProviderRegistry(billing.ProviderStripe, disc)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := deposits.New(h.store, registry, h.depositConfig(), deposits.NewMetrics(), h.clock)
	if err != nil {
		t.Fatal(err)
	}
	subject := h.subject(t, 1)
	_, sess := h.creditedDeposit(t, subject, "disc", "30.00")
	h.stripe.openDispute(sess.ID, "du_discovered", "needs_response", sess.AmountTotal)
	facts, err := stripe.ReadDispute(ctx, "du_discovered")
	if err != nil {
		t.Fatal(err)
	}
	disc.set([]billing.DiscoveredDispute{{Facts: facts, UpdatedAt: h.now}}, true, nil)

	// Pass 1: no watermark yet. It is planted at "now" and nothing is listed —
	// the window [watermark, now] is empty.
	rep, err := svc.DiscoverDisputes(ctx, 0)
	if err != nil || rep.Providers != 1 || rep.Settled != 0 || len(disc.windows) != 0 {
		t.Fatalf("first pass: rep=%+v err=%v windows=%d", rep, err, len(disc.windows))
	}
	wm, found, err := h.store.ReadDisputeDiscoveryWatermark(ctx, billing.ProviderStripe)
	if err != nil || !found || !wm.UpdatedAt.Equal(h.now) || wm.Window != billing.DisputeDiscoveryWindowStart || wm.AdvancedAt != nil {
		t.Fatalf("planted watermark = %+v (found=%v err=%v)", wm, found, err)
	}
	planted := wm.UpdatedAt

	// Pass 2, two hours later: the window [planted − 24h, now] lists the dispute
	// we never had a row for; it is opened through the ordinary settlement and the
	// watermark advances to the window's end.
	h.advance(2 * time.Hour)
	rep, err = svc.DiscoverDisputes(ctx, 0)
	if err != nil || rep.Settled != 1 || rep.Advanced != 1 || rep.Unattributable != 0 {
		t.Fatalf("second pass: rep=%+v err=%v", rep, err)
	}
	if len(disc.windows) != 1 || !disc.windows[0][0].Equal(planted.Add(-billing.DisputeDiscoveryOverlap)) || !disc.windows[0][1].Equal(h.now) {
		t.Fatalf("listed windows = %v, want [planted−24h, now]", disc.windows)
	}
	row := h.disputeRow(t, "du_discovered")
	if row.State != billing.DisputeNeedsResponse || row.Provider != billing.ProviderStripe {
		t.Fatalf("discovered dispute row = %+v", row)
	}
	if holds := h.freezeHolds(t, subject); len(holds) == 0 {
		t.Fatal("a discovered open dispute must freeze the wallet exactly as a webhook would")
	}
	wm, _, _ = h.store.ReadDisputeDiscoveryWatermark(ctx, billing.ProviderStripe)
	if !wm.UpdatedAt.Equal(h.now) || wm.AdvancedAt == nil || wm.Window != billing.DisputeDiscoveryWindowStart {
		t.Fatalf("advanced watermark = %+v", wm)
	}

	// Pass 3: an item that resolves to no deposit is RECORDED and the pass goes
	// on to advance; a second listing of the settled dispute is a free no-op.
	h.stripe.plantForeignDispute("du_foreign", "ch_foreign", 1000, nil)
	foreign, err := stripe.ReadDispute(ctx, "du_foreign")
	if err != nil {
		t.Fatal(err)
	}
	h.advance(time.Hour)
	seenAt := h.now.Add(-time.Minute)
	disc.set([]billing.DiscoveredDispute{{Facts: foreign, UpdatedAt: seenAt}, {Facts: facts, UpdatedAt: seenAt}}, true, nil)
	rep, err = svc.DiscoverDisputes(ctx, 0)
	if err != nil || rep.Unattributable != 1 || rep.Settled != 1 || rep.Advanced != 1 {
		t.Fatalf("third pass: rep=%+v err=%v", rep, err)
	}
	eventID := billing.DisputeDiscoveryEventID(billing.ProviderStripe, "du_foreign", seenAt)
	var state string
	if err := h.pool(t).QueryRow(ctx, `SELECT state FROM payment_events WHERE provider_event_id = $1`, eventID).Scan(&state); err != nil {
		t.Fatalf("the unattributable dispute must be recorded as an inbox event %s: %v", eventID, err)
	}
	// The drain processes it like any event: re-read, attribute, FAIL with the
	// unattributable code — so it sits in the ops stuck list, replayable.
	h.drain(t)
	if err := h.pool(t).QueryRow(ctx, `SELECT state FROM payment_events WHERE provider_event_id = $1`, eventID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "failed" {
		t.Fatalf("discovery event state = %s, want failed", state)
	}
	var lastError string
	if err := h.pool(t).QueryRow(ctx, `SELECT coalesce(last_error,'') FROM payment_events WHERE provider_event_id = $1`, eventID).Scan(&lastError); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lastError, "unattributable") && !strings.Contains(lastError, "matches it") {
		t.Fatalf("discovery event last_error = %q, want the unattributable refusal", lastError)
	}
	// Idempotent re-run: the same item on the next pass inserts no second event.
	h.advance(time.Hour)
	if rep, err = svc.DiscoverDisputes(ctx, 0); err != nil || rep.Unattributable != 1 {
		t.Fatalf("re-run: rep=%+v err=%v", rep, err)
	}
	var events int
	if err := h.pool(t).QueryRow(ctx, `SELECT count(*) FROM payment_events WHERE provider_event_id LIKE 'discovery:du_foreign:%'`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Fatalf("discovery events for du_foreign = %d, want exactly 1", events)
	}
	wm, _, _ = h.store.ReadDisputeDiscoveryWatermark(ctx, billing.ProviderStripe)
	advancedTo := wm.UpdatedAt

	// Pass 4: budget spent before the window ended. Nothing advances; the window
	// halves; the pass is not an error.
	disc.set(nil, false, nil)
	h.advance(time.Hour)
	rep, err = svc.DiscoverDisputes(ctx, 0)
	if err != nil || rep.Truncated != 1 || rep.Advanced != 0 {
		t.Fatalf("truncated pass: rep=%+v err=%v", rep, err)
	}
	wm, _, _ = h.store.ReadDisputeDiscoveryWatermark(ctx, billing.ProviderStripe)
	if !wm.UpdatedAt.Equal(advancedTo) || wm.Window != billing.DisputeDiscoveryWindowStart/2 {
		t.Fatalf("after a truncated pass the watermark must stand and the window halve: %+v", wm)
	}

	// Pass 5: a complete window grows the window back (doubling, capped).
	disc.set(nil, true, nil)
	h.advance(time.Hour)
	if _, err = svc.DiscoverDisputes(ctx, 0); err != nil {
		t.Fatal(err)
	}
	wm, _, _ = h.store.ReadDisputeDiscoveryWatermark(ctx, billing.ProviderStripe)
	if !wm.UpdatedAt.Equal(h.now) || wm.Window != billing.DisputeDiscoveryWindowStart {
		t.Fatalf("after a complete pass: %+v", wm)
	}
	advancedTo = wm.UpdatedAt

	// Pass 6: an item from ANOTHER provider in this provider's listing is a
	// settlement error — the watermark stands.
	wrong := facts
	wrong.Provider = billing.ProviderAirwallex
	disc.set([]billing.DiscoveredDispute{{Facts: wrong, UpdatedAt: h.now}}, true, nil)
	h.advance(time.Hour)
	rep, err = svc.DiscoverDisputes(ctx, 0)
	if err == nil || rep.ItemFailures != 1 || rep.Truncated != 0 {
		t.Fatalf("a foreign-provider item must prevent advancement: rep=%+v err=%v", rep, err)
	}
	// Pass 7: the listing itself failing is an error and advances nothing.
	disc.set(nil, true, errors.New("airwallex is down"))
	rep, err = svc.DiscoverDisputes(ctx, 0)
	if err == nil || rep.ProviderFailures != 1 || rep.Truncated != 0 {
		t.Fatalf("a listing failure must be an error: rep=%+v err=%v", rep, err)
	}
	wm, _, _ = h.store.ReadDisputeDiscoveryWatermark(ctx, billing.ProviderStripe)
	if !wm.UpdatedAt.Equal(advancedTo) {
		t.Fatalf("watermark moved on a failed pass: %+v", wm)
	}
}

// TestDisputeDiscoveryIsSkippedWithoutTheCapability: the harness's plain Stripe
// adapter declares no listing, so the pass has no provider to run for.
func TestDisputeDiscoveryIsSkippedWithoutTheCapability(t *testing.T) {
	h := newHarness(t)
	rep, err := h.svc.DiscoverDisputes(context.Background(), 0)
	if err != nil || rep.Providers != 0 {
		t.Fatalf("rep=%+v err=%v", rep, err)
	}
	if _, found, _ := h.store.ReadDisputeDiscoveryWatermark(context.Background(), billing.ProviderStripe); found {
		t.Fatal("no watermark is planted for a provider that cannot list")
	}
}

func TestDisputeDiscoveryContinuesAfterBadItemsWithoutAdvancing(t *testing.T) {
	for _, failure := range []string{"wrong_provider", "missing_id", "wrong_band", "unknown_status"} {
		t.Run(failure, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			stripe, err := h.registry.Get(billing.ProviderStripe)
			if err != nil {
				t.Fatal(err)
			}
			disc := &discoveringStripe{PaymentProvider: stripe, complete: true}
			registry, err := billing.NewProviderRegistry(billing.ProviderStripe, disc)
			if err != nil {
				t.Fatal(err)
			}
			svc, err := deposits.New(h.store, registry, h.depositConfig(), deposits.NewMetrics(), h.clock)
			if err != nil {
				t.Fatal(err)
			}
			subject := h.subject(t, 1)
			_, sess := h.creditedDeposit(t, subject, "isolated-discovery", "30.00")
			h.stripe.openDispute(sess.ID, "du_after_bad", "needs_response", sess.AmountTotal)
			good, err := stripe.ReadDispute(ctx, "du_after_bad")
			if err != nil {
				t.Fatal(err)
			}
			bad := good
			bad.DisputeID = "du_bad"
			switch failure {
			case "wrong_provider":
				bad.Provider = billing.ProviderAirwallex
			case "missing_id":
				bad.DisputeID = ""
			case "wrong_band":
				bad.Livemode = !stripe.Livemode()
			case "unknown_status":
				bad.Status = "unrecognized_dispute_status"
				bad.State = ""
			}
			if _, err := svc.DiscoverDisputes(ctx, 0); err != nil {
				t.Fatal(err)
			}
			planted, _, _ := h.store.ReadDisputeDiscoveryWatermark(ctx, billing.ProviderStripe)
			h.advance(time.Hour)
			disc.set([]billing.DiscoveredDispute{{Facts: bad, UpdatedAt: h.now}, {Facts: good, UpdatedAt: h.now}}, true, nil)
			for pass := 0; pass < 2; pass++ {
				rep, err := svc.DiscoverDisputes(ctx, 0)
				if err == nil || rep.ItemFailures != 1 || rep.Truncated != 0 || rep.Settled != 1 || rep.Advanced != 0 {
					t.Fatalf("pass %d: healthy item must settle while coverage remains incomplete: rep=%+v err=%v", pass, rep, err)
				}
				wm, _, _ := h.store.ReadDisputeDiscoveryWatermark(ctx, billing.ProviderStripe)
				if !wm.UpdatedAt.Equal(planted.UpdatedAt) || wm.AdvancedAt != nil {
					t.Fatal("watermark advanced past a failed item")
				}
			}
			if row := h.disputeRow(t, "du_after_bad"); row.State != billing.DisputeNeedsResponse {
				t.Fatalf("healthy dispute was not processed: %+v", row)
			}
			if holds := h.freezeHolds(t, subject); len(holds) != 1 {
				t.Fatalf("replay created duplicate holds: %d", len(holds))
			}
			// Item failures and an exhausted listing budget are independent.
			disc.set([]billing.DiscoveredDispute{{Facts: bad}, {Facts: bad}, {Facts: good}}, false, nil)
			rep, err := svc.DiscoverDisputes(ctx, 0)
			if err == nil || rep.ItemFailures != 2 || rep.Truncated != 1 || rep.ProviderFailures != 0 || rep.Settled != 1 {
				t.Fatalf("item failures conflated with budget truncation: %+v, %v", rep, err)
			}
			wm, _, _ := h.store.ReadDisputeDiscoveryWatermark(ctx, billing.ProviderStripe)
			if !wm.UpdatedAt.Equal(planted.UpdatedAt) || wm.Window != planted.Window/2 {
				t.Fatalf("failed items must not prevent budget window shrinking: %+v", wm)
			}
		})
	}
}

// TestReconcileRefusesACandidateOfTheWrongShape: a hosted-session deposit takes
// no payment intent, and offering both candidates is refused.
func TestReconcileRefusesACandidateOfTheWrongShape(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 1)
	res := h.create(t, subject, "shape-key", "30.00")
	_, err := h.svc.ReconcileNow(ctx, res.DepositID, billing.ReconcileCandidate{PaymentIntentID: "int_x"})
	if pe := billing.AsProtocolError(err); pe == nil || pe.Status != 422 {
		t.Fatalf("a candidate intent for a session deposit = %v, want 422", err)
	}
	_, err = h.svc.ReconcileNow(ctx, res.DepositID, billing.ReconcileCandidate{SessionID: "cs_x", PaymentIntentID: "int_x"})
	if pe := billing.AsProtocolError(err); pe == nil || pe.Status != 422 {
		t.Fatalf("both candidates = %v, want 422", err)
	}
}
