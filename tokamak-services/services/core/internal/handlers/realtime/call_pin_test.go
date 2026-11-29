package realtime

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
)

// pinnedPM is a realtime offering with an id and a provider id, the kind a
// call records.
func pinnedPM(id, providerID uint) *domainmodel.ProviderModel {
	pm := realtimePM("gpt-realtime-2.1")
	pm.ID, pm.ProviderID = id, providerID
	return pm
}

// TestCalls_RecordTheOfferingAndProviderTheyWereCreatedOn: the call record names the serving offering and provider.
func TestCalls_RecordTheOfferingAndProviderTheyWereCreatedOn(t *testing.T) {
	up, url, _ := harness(t)
	up.h.resolver = fakeResolver{models: map[string]*domainmodel.ProviderModel{"gpt-realtime-2.1": pinnedPM(5, 2)}}
	up.callScript = func(send func(v any), _ int) { time.Sleep(50 * time.Millisecond) }
	resp := postCall(t, url, map[string]any{"type": "realtime", "model": "gpt-realtime-2.1"}) //nolint:bodyclose // the post helper closes the body in t.Cleanup
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	rec, found := up.h.loadCall(context.Background(), "rtc_test")
	require.True(t, found)
	require.Equal(t, uint(5), rec.ProviderModelID)
	require.Equal(t, uint(2), rec.ProviderID)
}

// TestHangup_UsesTheRecordedProviderWithoutALookup: a call recorded on its
// offering is hung up through that offering's provider, read by id, even
// when a selection by model key (which reads prices under
// PRICE_SOURCE=offerings) fails.
func TestHangup_UsesTheRecordedProviderWithoutALookup(t *testing.T) {
	up, url, _ := harness(t)
	up.h.resolver = fakeResolver{fail: true, byID: map[uint]*domainmodel.ProviderModel{5: pinnedPM(5, 2)}}
	require.NoError(t, up.h.saveCall(context.Background(), callRecord{CallID: "rtc_pin", UserID: 7, Model: "gpt-realtime-2.1",
		ProviderModelID: 5, ProviderID: 2, Started: time.Now(), Expires: time.Now().Add(time.Minute)}))
	resp, err := http.Post("http"+strings.TrimPrefix(url, "ws")+"/v1/realtime/calls/rtc_pin/hangup", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, []string{"rtc_pin"}, up.hung())
}

// TestSweep_HangsUpAPinnedCallWhoseOfferingStoppedServing: the offering the
// call was created on was paused; the sweep hangs the call up through its
// recorded provider, whatever a selection would answer.
func TestSweep_HangsUpAPinnedCallWhoseOfferingStoppedServing(t *testing.T) {
	up, _, _ := harness(t)
	paused := pinnedPM(5, 2)
	at := time.Now()
	paused.PausedAt = &at
	up.h.resolver = fakeResolver{fail: true, byID: map[uint]*domainmodel.ProviderModel{5: paused}}
	require.NoError(t, up.h.saveCall(context.Background(), callRecord{CallID: "rtc_pin", UserID: 7, Model: "gpt-realtime-2.1",
		ProviderModelID: 5, ProviderID: 2, Started: time.Now(), Expires: time.Now().Add(time.Minute)}))
	up.h.sweepOnce(context.Background())
	require.Equal(t, []string{"rtc_pin"}, up.hung())
	_, found := up.h.loadCall(context.Background(), "rtc_pin")
	require.False(t, found)
}

// TestHangup_AnOldRecordFindsItsProviderWithoutASelection: a call recorded before the offering ids were kept is hung up
// through CallProviderForModelKey, a lookup that reads no price, even when
// a selection by model key (which reads prices under shadow and offerings)
// fails.
func TestHangup_AnOldRecordFindsItsProviderWithoutASelection(t *testing.T) {
	up, url, _ := harness(t)
	up.h.resolver = fakeResolver{fail: true, inactive: map[string]*domainmodel.ProviderModel{"gpt-old": pinnedPM(5, 2)}}
	pricesource.Install(pricesource.New(pricesource.Offerings, failingPrices{}))
	t.Cleanup(func() { pricesource.Install(nil) })
	require.NoError(t, up.h.saveCall(context.Background(), callRecord{CallID: "rtc_old", UserID: 7, Model: "gpt-old",
		Started: time.Now(), Expires: time.Now().Add(time.Minute)}))
	resp, err := http.Post("http"+strings.TrimPrefix(url, "ws")+"/v1/realtime/calls/rtc_old/hangup", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, []string{"rtc_old"}, up.hung())
}

type failingPrices struct{}

func (failingPrices) ResolveMany(context.Context, []*domainmodel.ProviderModel) (map[uint]offeringprice.Resolved, error) {
	return nil, errors.New("price store down")
}

// TestReattach_UsesTheRecordedOfferingAtItsLegacyPriceInEveryMode:
// re-attaching a call resolves the offering it was created on, not what
// routing would select now (here another offering), and in
// every PRICE_SOURCE mode prices it at its own provider_models.pricing with
// no offering price read (D-6a2): an unreadable price store changes
// nothing. A re-attached offering that no longer serves (here paused) is
// still a hangup.
func TestReattach_UsesTheRecordedOfferingAtItsLegacyPriceInEveryMode(t *testing.T) {
	up, _, _ := harness(t)
	pinned := pinnedPM(5, 2)
	other := pinnedPM(9, 3)
	up.h.resolver = fakeResolver{models: map[string]*domainmodel.ProviderModel{"gpt-realtime-2.1": other},
		byID: map[uint]*domainmodel.ProviderModel{5: pinned}}
	t.Cleanup(func() { pricesource.Install(nil) })
	rec := callRecord{CallID: "rtc_pin", Model: "gpt-realtime-2.1", ProviderModelID: 5, ProviderID: 2}

	for _, mode := range []pricesource.Mode{pricesource.Legacy, pricesource.Shadow, pricesource.Offerings} {
		pricesource.Install(pricesource.New(mode, failingPrices{}))
		errs := inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageRoute, inferencemetrics.PriceResultError)
		m, status, problem := up.h.resolveCallModel(context.Background(), rec)
		require.Empty(t, problem, "%s: status %d", mode, status)
		require.Equal(t, uint(5), m.providerModel.ID, "%s: the recorded offering, not routing's pick", mode)
		require.Equal(t, uint(2), m.provider.ID)
		require.Equal(t, pinned.Pricing, m.providerModel.Pricing, "%s: at its provider_models.pricing", mode)
		require.Nil(t, m.providerModel.Offering, "%s: no offering prices", mode)
		require.Equal(t, errs, inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageRoute, inferencemetrics.PriceResultError), "%s: no price read", mode)
	}

	paused := *pinned
	at := time.Now()
	paused.PausedAt = &at
	up.h.resolver = fakeResolver{byID: map[uint]*domainmodel.ProviderModel{5: &paused}}
	_, status, problem := up.h.resolveCallModel(context.Background(), rec)
	require.NotEmpty(t, problem)
	require.Equal(t, http.StatusNotFound, status, "an offering that no longer serves is hung up")
}
