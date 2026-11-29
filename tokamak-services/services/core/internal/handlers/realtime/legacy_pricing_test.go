package realtime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
	"tokamak/core/internal/handlers/creditgate"
)

// Decision D-6a2: realtime sessions and calls, their
// re-attachment and input transcription, and speech (which runs on a
// realtime session) stay on legacy pricing in every PRICE_SOURCE mode until
// realtime's own cutover. Under offerings the catalog admin mirror keeps
// provider_models.pricing at each offering's current sell price, and that
// column is what realtime admits, charges and records as its cost.

// countingPrices is an offering price store that would answer with prices
// unlike the rows' own, counting every read: realtime must read none.
type countingPrices struct {
	mu    sync.Mutex
	sell  domainmodel.Pricing
	reads int
}

func (p *countingPrices) ResolveMany(_ context.Context, rows []*domainmodel.ProviderModel) (map[uint]offeringprice.Resolved, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads++
	out := map[uint]offeringprice.Resolved{}
	for _, pm := range rows {
		sv, cv := uint(900), uint(901)
		out[pm.ID] = offeringprice.Resolved{Sell: p.sell, SellPriced: true, SellVersionID: &sv, Cost: p.sell, CostPriced: true, CostVersionID: &cv}
	}
	return out, nil
}

func (p *countingPrices) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reads
}

func voicePrice(in, out domainmodel.MicroUSD) domainmodel.Pricing {
	return domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KAudioInputTokens, Amount: in, Currency: "USD"},
		{Unit: domainmodel.Per1KAudioOutputTokens, Amount: out, Currency: "USD"},
	}}
}

// TestSession_RealtimeIsPricedFromTheLegacyPathInEveryMode: under
// PRICE_SOURCE=offerings and shadow, every admission of a realtime session
// (the probe, each turn, a transcribed item) is asked at the row's
// provider_models.pricing with no offering prices, settles on a row that
// carries none, and no offering price is ever read, even when another
// replica publishes a sell version mid-session. Under shadow each admission
// is counted realtime_legacy, never a match.
func TestSession_RealtimeIsPricedFromTheLegacyPathInEveryMode(t *testing.T) {
	for _, mode := range []pricesource.Mode{pricesource.Offerings, pricesource.Shadow} {
		t.Run(string(mode), func(t *testing.T) {
			up, url, settlements := harness(t)
			rt, tr := pinnedPM(5, 2), transcribePM("gpt-transcribe")
			tr.ID, tr.ProviderID = 6, 2
			up.h.resolver = fakeResolver{models: map[string]*domainmodel.ProviderModel{"gpt-realtime-2.1": rt, "gpt-transcribe": tr}}
			prices := &countingPrices{sell: voicePrice(77000, 99000)}
			pricesource.Install(pricesource.New(mode, prices))
			t.Cleanup(func() { pricesource.Install(nil) })
			legacyCounted := inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageHold, inferencemetrics.PriceResultRealtimeLegacy)
			holdMatches := inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageHold, inferencemetrics.PriceResultMatch)

			var mu sync.Mutex
			var admitted []creditgate.Request
			var settledRows []*domainmodel.ProviderModel
			up.h.refuse = func(req creditgate.Request) error {
				mu.Lock()
				defer mu.Unlock()
				admitted = append(admitted, req)
				return nil
			}
			observe := up.h.observe
			up.h.observe = func(tk *ticket, u settledUsage) {
				mu.Lock()
				settledRows = append(settledRows, tk.model.providerModel)
				mu.Unlock()
				observe(tk, u)
			}

			conn, _, err := websocket.Dial(context.Background(), url+"/v1/realtime?model=gpt-realtime-2.1", //nolint:bodyclose // websocket.Dial owns the handshake body
				&websocket.DialOptions{Subprotocols: []string{"realtime"}})
			require.NoError(t, err)
			defer conn.CloseNow()
			readUntil(t, conn, "session.created")
			write(t, conn, map[string]any{"type": "session.update", "session": map[string]any{"type": "realtime", "audio": map[string]any{
				"input": map[string]any{"transcription": map[string]any{"model": "gpt-transcribe"}}}}})
			readUntil(t, conn, "session.updated")

			write(t, conn, map[string]any{"type": "response.create"})
			readUntil(t, conn, "response.done")
			// Another replica publishes a new sell price: realtime does not
			// read it.
			prices.mu.Lock()
			prices.sell = voicePrice(123000, 456000)
			prices.mu.Unlock()
			write(t, conn, map[string]any{"type": "response.create"})
			readUntil(t, conn, "response.done")
			write(t, conn, map[string]any{"type": "input_audio_buffer.append", "audio": strings.Repeat("A", 64000)})
			write(t, conn, map[string]any{"type": "input_audio_buffer.commit"})
			readUntil(t, conn, "conversation.item.input_audio_transcription.completed")
			eventually(t, func() bool { return len(settlements()) == 4 })
			_ = conn.Close(websocket.StatusNormalClosure, "")

			mu.Lock()
			defer mu.Unlock()
			require.GreaterOrEqual(t, len(admitted), 5, "the probe, three turns and the transcribed item")
			for _, req := range admitted {
				require.Nil(t, req.Prices, "%s: a realtime admission carries no offering prices", req.ModelKey)
				require.NotNil(t, req.Catalog)
				want := rt.Pricing.Lines
				if req.ModelKey == "gpt-transcribe" {
					want = tr.Pricing.Lines
				}
				require.Equal(t, want, req.Catalog.Lines, "%s: admitted at provider_models.pricing", req.ModelKey)
			}
			require.Len(t, settledRows, 4)
			for _, pm := range settledRows {
				require.Nil(t, pm.Offering, "a realtime settlement and cost row carry no offering prices")
			}
			require.Zero(t, prices.count(), "realtime reads no offering price")
			if mode == pricesource.Shadow {
				require.Equal(t, legacyCounted+float64(len(admitted)), inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageHold, inferencemetrics.PriceResultRealtimeLegacy),
					"every realtime admission is counted realtime_legacy")
				require.Equal(t, holdMatches, inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageHold, inferencemetrics.PriceResultMatch), "never a match")
			} else {
				require.Equal(t, legacyCounted, inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageHold, inferencemetrics.PriceResultRealtimeLegacy),
					"only shadow counts")
			}
		})
	}
}

// TestRealtimeCostToServeIsTheLegacyPrice: a realtime turn's usage row
// records its estimate and its cost to serve at provider_models.pricing
// under PRICE_SOURCE=offerings, as under legacy (D-6a2).
func TestRealtimeCostToServeIsTheLegacyPrice(t *testing.T) {
	pricesource.Install(pricesource.New(pricesource.Offerings, &countingPrices{sell: voicePrice(77000, 99000)}))
	t.Cleanup(func() { pricesource.Install(nil) })
	pm := &domainmodel.ProviderModel{ID: 3, ModelPublicID: "openai/rt", Pricing: voicePrice(40000, 80000)}
	model := pricedModel{key: "openai/rt", upstream: "rt", providerModel: pm, provider: &domainmodel.Provider{ID: 1, DisplayName: "OpenAI", Kind: domainmodel.ProviderOpenAI}}
	tk := &ticket{m: &meter{c: testGinContext()}, model: model, source: sourceTurn, opened: time.Now()}
	e := tk.event(settledUsage{known: true, turn: turnUsage{AudioInput: 1000, AudioOutput: 1000}})
	// 1000*40000/1e9 + 1000*80000/1e9 = 0.12.
	require.Equal(t, "0.12", e.CostUSD.String())
	require.NotNil(t, e.ProviderCostUSD)
	require.Equal(t, "0.12", e.ProviderCostUSD.String())
}

func testGinContext() *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/realtime/calls", nil)
	return c
}
