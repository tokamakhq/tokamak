package airwallexgw

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type budgetTransport func(*http.Request) (*http.Response, error)

func (f budgetTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPaginatedReadsShareOneDeadline(t *testing.T) {
	reads := map[string]func(context.Context, *Gateway) error{
		"customers": func(ctx context.Context, g *Gateway) error {
			_, _, err := g.LookupCustomer(ctx, "wallet_test")
			return err
		},
		"refunds": func(ctx context.Context, g *Gateway) error { _, err := g.ReadCharge(ctx, "att_test"); return err },
		"consents": func(ctx context.Context, g *Gateway) error {
			_, err := g.ListPaymentMethods(ctx, "cus_test")
			return err
		},
		"detached-consents": func(ctx context.Context, g *Gateway) error {
			_, err := g.ChargeableHandlesForDetachedMethod(ctx, "cus_test", "mtd_test")
			return err
		},
	}
	for name, read := range reads {
		for _, shorterParent := range []bool{false, true} {
			t.Run(name+"/"+boolText(shorterParent), func(t *testing.T) {
				g := testGateway(t, newFakeAWX(t), nil)
				ctx := context.Background()
				if shorterParent {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Second)
					defer cancel()
				}
				started := time.Now()
				var deadline time.Time
				calls := 0
				pages := map[string]int{}
				g.http = &http.Client{Transport: budgetTransport(func(r *http.Request) (*http.Response, error) {
					got, ok := r.Context().Deadline()
					if !ok || got.After(started.Add(providerReadTimeout+time.Second)) {
						t.Fatalf("missing bounded deadline: %v, %v", got, ok)
					}
					if deadline.IsZero() {
						deadline = got
					} else if !got.Equal(deadline) {
						t.Fatalf("pagination renewed its budget: %v -> %v", deadline, got)
					}
					if parent, ok := ctx.Deadline(); ok && !got.Equal(parent) {
						t.Fatalf("shorter parent deadline was lost: %v -> %v", parent, got)
					}
					calls++
					pages[r.URL.Path]++
					body := `{"items":[],"has_more":false}`
					switch {
					case strings.Contains(r.URL.Path, "/payment_attempts/"):
						body = `{"id":"att_test","payment_intent_id":"int_test","currency":"USD","captured_amount":1,"refunded_amount":0}`
					case strings.Contains(r.URL.Path, "/payment_intents/"):
						body = `{"id":"int_test","currency":"USD","amount":1,"status":"SUCCEEDED"}`
					case r.URL.Path == "/api/v1/pa/payment_disputes":
						body = `{"items":[]}`
					default:
						if pages[r.URL.Path] == 1 {
							body = `{"items":[],"has_more":true}`
						}
					}
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})}
				if err := read(ctx, g); err != nil {
					t.Fatal(err)
				}
				if calls < 2 {
					t.Fatal("test did not traverse multiple pages")
				}
			})
		}
	}
}
