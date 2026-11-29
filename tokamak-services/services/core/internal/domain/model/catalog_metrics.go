package model

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"
)

// Prometheus series for inbox-mode provider sync. Registered
// explicitly by bootstrap/runtime/metrics.go, like every other domain
// collector.
var (
	// catalogOfferingPaused counts automatic pauses, by reason.
	catalogOfferingPaused = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_catalog_offering_paused_total",
		Help: "Offerings a provider sync paused, by reason (missed_syncs: the provider stopped listing the model).",
	}, []string{"reason"})

	// catalogOfferingResumed counts automatic resumes of missed-sync pauses.
	catalogOfferingResumed = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "tokamak_catalog_offering_resumed_total",
		Help: "Offerings a provider sync resumed because the provider listed the model again.",
	})

	// catalogLastOfferingGone is the alert signal: sync would have paused an
	// offering the provider stopped listing, or resumed one it lists again,
	// and left it as it was because routing would then select a missing or
	// unbillable offering for its model key.
	catalogLastOfferingGone = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "tokamak_catalog_last_offering_gone_total",
		Help: "Syncs that left an offering running although its provider stopped listing the model, or paused although it is listed again, because routing would otherwise select a missing or unbillable offering for its model key.",
	})

	// catalogLastOfferingAtRisk is the alertable state: per provider, the
	// offerings its most recent miss-counting sync left running although the
	// provider no longer lists them, or paused although it lists them again,
	// to keep their model key routed to a billable offering.
	catalogLastOfferingAtRisk = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tokamak_catalog_last_offering_at_risk",
		Help: "Per provider, the offerings its latest miss-counting sync left running although missing for two or more syncs, or left paused although listed again, because routing would otherwise select a missing or unbillable offering for their model key.",
	}, []string{"provider"})

	// catalogInboxRows is the size of each Discovery inbox view.
	catalogInboxRows = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tokamak_catalog_inbox_rows",
		Help: "Rows in each Discovery inbox view (new, price_changed, gone), refreshed after each inbox-mode sync.",
	}, []string{"view"})
)

// CatalogPrometheusCollectors returns the catalog sync collectors for
// explicit registration by bootstrap.
func CatalogPrometheusCollectors() []prometheus.Collector {
	return []prometheus.Collector{catalogOfferingPaused, catalogOfferingResumed, catalogLastOfferingGone, catalogLastOfferingAtRisk, catalogInboxRows}
}

// refreshInboxGauge recounts the three inbox views. It is best-effort: a
// failed read is logged and leaves that view's gauge as it was.
func refreshInboxGauge(ctx context.Context, repo DiscoveryRepository) {
	if repo == nil {
		return
	}
	for _, view := range []InboxView{InboxViewNew, InboxViewPriceChanged, InboxViewGone} {
		rows, err := repo.ListView(ctx, view, nil)
		if err != nil {
			log.Warn().Err(err).Str("view", string(view)).Msg("model discovery: could not count the inbox view")
			continue
		}
		catalogInboxRows.WithLabelValues(string(view)).Set(float64(len(rows)))
	}
}
