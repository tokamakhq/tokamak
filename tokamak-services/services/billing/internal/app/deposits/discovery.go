package deposits

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// The per-provider dispute DISCOVERY pass (multi-provider plan §5.7).
//
// The dispute sweep (disputesweep.go) re-reads disputes we already have rows
// for. A dispute whose OPENING notification never arrived has no row, and its
// deposit is SUCCEEDED so no deposit sweep visits it either — so nothing local
// can find it. A provider whose adapter declares DisputeListingByTime closes the
// gap: a closed window of the provider's dispute list, by update time, every
// full sweep, under the same lease.
//
// # The window rule
//
// Progress is guaranteed by SHRINKING the window, never by paging further. A
// pass that spends its page budget before the window is complete advances
// nothing and halves the window (floor 1 h); a pass that completes a window
// advances the watermark to its end and doubles the window back toward 7 days.
// A 1 h window that still exceeds the budget is an incident — alerted, not
// looped on. Every item goes through the idempotent dispute settlement, so an
// item seen twice (inside the 24 h overlap, or on a re-run after a crash) is
// free, and the pass assumes nothing about the order items arrive in.
//
// # What prevents watermark advancement
//
// A settlement error leaves the watermark where it was but remaining items are
// still processed, so one bad item cannot starve healthy disputes. The next pass
// retries the window; repeated failure surfaces through the watermark-age alert. An item that
// resolves to NO deposit does not stop the pass: it is recorded as a failed
// inbox event (`<provider>:discovery:<id>:<ms>`, reason unattributable), where
// the ops stuck list shows it and a replay re-reads it — the same disposition
// B4a gives an unattributable withdrawal.
//
// # What it cannot promise
//
// Cursor completeness is the provider's property, UNVERIFIED for Airwallex (plan
// §10 Q11) as it is for Stripe's list endpoints. The pass is defence in depth
// behind the webhook, not a guarantee; the activation runbook requires the
// provider's own dispute e-mails routed to the operations channel as well.

const jobDisputeDiscovery = "dispute-discovery"

// DiscoveryReport is what one pass over every discovering provider did.
type DiscoveryReport struct {
	Providers      int
	Settled        int
	Unattributable int
	// Truncated counts provider windows that exhausted their listing budget.
	Truncated        int
	ItemFailures     int
	ProviderFailures int
	Advanced         int
}

// activationReader is the optional adapter surface naming when the adapter came
// up. The first watermark starts there: disputes on payments taken before the
// adapter existed cannot be ours.
type activationReader interface {
	ActivatedAt() time.Time
}

// DiscoverDisputes runs the pass for every provider that declares the
// capability. `stuckAfter` is the watermark lag that is an alert: with the
// shrinking rule it means discovery could not complete even small windows.
// Errors are joined, not first-wins, so one provider's outage does not hide
// another's settlement failure.
func (s *Service) DiscoverDisputes(ctx context.Context, stuckAfter time.Duration) (DiscoveryReport, error) {
	var rep DiscoveryReport
	if s.disputes == nil || s.providers == nil {
		return rep, nil
	}
	wmStore, ok := s.store.(billing.DisputeDiscoveryStore)
	if !ok {
		return rep, nil
	}
	var errs []error
	s.providers.Each(func(p billing.PaymentProvider) {
		if !p.Capabilities().DisputeListingByTime {
			return
		}
		disc, ok := p.(billing.DisputeDiscoverer)
		if !ok {
			log.Error().Str("provider", string(p.Name())).
				Msg("adapter declares DisputeListingByTime but implements no DiscoverDisputes; the discovery pass is skipped")
			return
		}
		rep.Providers++
		if err := s.discoverFor(ctx, p, disc, wmStore, stuckAfter, &rep); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.Name(), err))
		}
	})
	return rep, errors.Join(errs...)
}

func (s *Service) discoverFor(
	ctx context.Context, p billing.PaymentProvider, disc billing.DisputeDiscoverer,
	store billing.DisputeDiscoveryStore, stuckAfter time.Duration, rep *DiscoveryReport,
) error {
	name := string(p.Name())
	passStart := s.now()
	wm, found, err := store.ReadDisputeDiscoveryWatermark(ctx, p.Name())
	if err != nil {
		return err
	}
	if !found {
		start := passStart
		if a, ok := p.(activationReader); ok && !a.ActivatedAt().IsZero() && a.ActivatedAt().Before(start) {
			start = a.ActivatedAt()
		}
		wm = billing.DisputeDiscoveryWatermark{Provider: p.Name(), UpdatedAt: start, Window: billing.DisputeDiscoveryWindowStart}
		if err := store.PutDisputeDiscoveryWatermark(ctx, wm); err != nil {
			return err
		}
		log.Info().Str("provider", name).Time("watermark", start).
			Msg("dispute discovery watermark initialised at the adapter's activation time")
	}
	// The gauge is published whatever happens below, from the watermark as it
	// stands when the pass ends; the alert reads the lag, not the pass outcome.
	defer func() { s.publishDiscoveryAge(name, passStart, wm, stuckAfter) }()

	windowEnd := wm.UpdatedAt.Add(wm.Window)
	if windowEnd.After(passStart) {
		windowEnd = passStart
	}
	if !windowEnd.After(wm.UpdatedAt) {
		// The watermark is at (or, with a skewed clock, past) our clock: nothing
		// new to list. Not an error and not truncation.
		return nil
	}
	from := wm.UpdatedAt.Add(-billing.DisputeDiscoveryOverlap)
	res, err := disc.DiscoverDisputes(ctx, from, windowEnd)
	if err != nil {
		rep.ProviderFailures++
		s.metrics.DisputeDiscoveryTruncated.WithLabelValues(name, "provider_error").Inc()
		return err
	}
	var itemErrors []error
	recordFailure := func(id string, err error) {
		itemErrors = append(itemErrors, err)
		rep.ItemFailures++
		s.metrics.DisputeDiscoveryItems.WithLabelValues(name, "error").Inc()
		log.Error().Err(err).Str("provider", name).Str("dispute_id", id).
			Msg("a discovered dispute failed; processing remaining items without advancing the watermark")
	}
	for _, item := range res.Disputes {
		facts := item.Facts
		if facts.Provider == "" {
			facts.Provider = p.Name()
		}
		if facts.Provider != p.Name() || facts.DisputeID == "" {
			recordFailure(facts.DisputeID, &billing.ProtocolError{
				Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
				Message: "the " + name + " dispute listing returned an item for provider " + string(facts.Provider) +
					" (id " + facts.DisputeID + "); refusing this item",
				Rule: "MP-4", Alert: billingcontract.AlertPage, Terminal: true,
			})
			continue
		}
		if facts.Livemode != p.Livemode() {
			// The band guard on the authoritative object, as readDisputeFacts applies
			// it to a retrieve.
			recordFailure(facts.DisputeID, &billing.ProtocolError{
				Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
				Message: "dispute " + facts.DisputeID + " is livemode=" + boolStr(facts.Livemode) +
					" but the " + name + " adapter is livemode=" + boolStr(p.Livemode()),
				Rule: "B4a-band", Alert: billingcontract.AlertPage, Terminal: true,
			})
			continue
		}
		if facts.Source == "" {
			facts.Source = "discovery:dispute.list"
		}
		now := s.now()
		_, serr := s.settleAuthoritativeFacts(ctx, facts, &billing.DisputeOpsAuditCommand{
			Action:    "dispute_sweep_settled",
			DisputeID: facts.Key(),
			Actor:     "system:dispute-discovery",
			Reason: "the dispute discovery pass listed this dispute as updated at " +
				item.UpdatedAt.UTC().Format(time.RFC3339) + " inside the window [" +
				from.UTC().Format(time.RFC3339) + ", " + windowEnd.UTC().Format(time.RFC3339) + "]",
			Detail: map[string]any{
				"provider":   name,
				"updated_at": item.UpdatedAt,
				"read_at":    now,
				"source":     facts.Source,
			},
			Now: now,
		})
		switch {
		case serr == nil:
			rep.Settled++
			s.metrics.DisputeDiscoveryItems.WithLabelValues(name, "settled").Inc()
		case billing.AsProtocolError(serr) != nil && billing.AsProtocolError(serr).Code == billing.CodeDisputeUnattributable:
			rep.Unattributable++
			s.metrics.DisputeDiscoveryItems.WithLabelValues(name, "unattributable").Inc()
			if rerr := s.recordUnattributableDiscovery(ctx, p, item); rerr != nil {
				recordFailure(facts.DisputeID, rerr)
			}
		default:
			recordFailure(facts.DisputeID, serr)
		}
	}
	// Retry incomplete coverage on the next pass, including failed items. Healthy
	// items already committed and replay idempotently; none are starved behind a
	// malformed item. A listing budget still shrinks the window below.
	if len(itemErrors) > 0 {
		// Count a blocked pass once per reason, independently of the item count.
		s.metrics.DisputeDiscoveryTruncated.WithLabelValues(name, "settlement_error").Inc()
		if res.Complete {
			return errors.Join(itemErrors...)
		}
	}
	if !res.Complete {
		// Budget spent before the window ended. Nothing advances; the window halves.
		rep.Truncated++
		s.metrics.DisputeDiscoveryTruncated.WithLabelValues(name, "budget").Inc()
		next := wm.Window / 2
		if next < billing.DisputeDiscoveryWindowFloor {
			next = billing.DisputeDiscoveryWindowFloor
		}
		if next == billing.DisputeDiscoveryWindowFloor && wm.Window == billing.DisputeDiscoveryWindowFloor {
			log.Error().Str("provider", name).Int("pages", res.Pages).Int("items", len(res.Disputes)).
				Msg("a one-hour dispute discovery window still exceeds the page budget; this is an incident, " +
					"not a loop — discovery cannot advance until it is investigated")
		} else {
			log.Warn().Str("provider", name).Dur("window", wm.Window).Dur("next_window", next).
				Int("pages", res.Pages).Msg("dispute discovery spent its page budget; halving the window")
		}
		wm.Window = next
		return errors.Join(errors.Join(itemErrors...), store.PutDisputeDiscoveryWatermark(ctx, wm))
	}
	// The whole window was listed and every item settled: advance, once, after the
	// last settlement committed, and grow the window back.
	advanced := s.now()
	wm.UpdatedAt = windowEnd
	wm.AdvancedAt = &advanced
	if wm.Window*2 <= billing.DisputeDiscoveryWindowStart {
		wm.Window *= 2
	} else {
		wm.Window = billing.DisputeDiscoveryWindowStart
	}
	if err := store.PutDisputeDiscoveryWatermark(ctx, wm); err != nil {
		return err
	}
	rep.Advanced++
	log.Info().Str("provider", name).Time("watermark", windowEnd).Dur("window", wm.Window).
		Int("items", len(res.Disputes)).Int("pages", res.Pages).Msg("dispute discovery window completed")
	return nil
}

// publishDiscoveryAge writes the watermark-lag gauge and fires the stuck alert.
func (s *Service) publishDiscoveryAge(provider string, passStart time.Time, wm billing.DisputeDiscoveryWatermark, stuckAfter time.Duration) {
	age := passStart.Sub(wm.UpdatedAt)
	if age < 0 {
		age = 0
	}
	s.metrics.DisputeDiscoveryWatermarkAge.WithLabelValues(provider).Set(age.Seconds())
	if stuckAfter > 0 && age > stuckAfter {
		log.Error().Str("provider", provider).Dur("watermark_age", age).Dur("threshold", stuckAfter).
			Dur("window", wm.Window).
			Msg("the dispute discovery watermark is stuck: discovery cannot complete even small windows")
	}
}

// recordUnattributableDiscovery files a discovered dispute that resolves to no
// deposit as a FAILED inbox event, replayable from the ops surface.
//
// The row is inserted through the ordinary inbox and then processed by the
// ordinary drain, which re-reads the dispute through the event's adapter,
// attributes it, and fails it with `dispute_unattributable` — so a replay does
// exactly what a replay of a real webhook does. The event type is Tokamak's own
// ([billing.EventTypeDisputeDiscovered]) and the drain classifies it itself, so
// no adapter has to recognise a shape it never emits; nothing in the payload is
// trusted, because the drain re-reads before it does anything.
func (s *Service) recordUnattributableDiscovery(ctx context.Context, p billing.PaymentProvider, item billing.DiscoveredDispute) error {
	facts := item.Facts
	eventID := billing.DisputeDiscoveryEventID(p.Name(), facts.DisputeID, item.UpdatedAt)
	raw, err := json.Marshal(billing.DisputeDiscoveredPayload{
		DisputeID: facts.DisputeID, PaymentIntentID: facts.IntentID, ChargeID: facts.ChargeID,
		Status: facts.Status, UpdatedAt: item.UpdatedAt.UTC(), Source: "discovery:dispute.list",
	})
	if err != nil {
		return billing.ErrInternal("encode the discovery event", err)
	}
	payload, err := billing.MarshalInboxPayload(raw)
	if err != nil {
		return err
	}
	duplicate, err := s.store.InsertInboxEvent(ctx, billing.PaymentEvent{
		ProviderEventID: eventID,
		Provider:        string(p.Name()),
		EventType:       billing.EventTypeDisputeDiscovered,
		Livemode:        p.Livemode(),
		Payload:         payload,
		ReceivedAt:      s.now(),
	})
	if err != nil {
		return err
	}
	// Every occurrence is logged — a re-listing inside the overlap window or after
	// a crash is a repeat signal an operator tailing logs needs, not silence. The
	// first sighting is the error; a repeat says it is one.
	entry := log.Error()
	if duplicate {
		entry = log.Warn().Bool("duplicate", true)
	}
	entry.Str("provider", string(p.Name())).Str("dispute_id", facts.DisputeID).
		Str("payment_intent_id", facts.IntentID).Str("event_id", eventID).
		Msg("a discovered dispute resolves to no deposit; recorded as a failed inbox event for the ops queue")
	return nil
}
