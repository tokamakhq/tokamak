package httpclients

import (
	"context"
	"net/http"
	"time"

	"tokamak/core/internal/infra/logger"

	"resty.dev/v3"
)

type RequestID struct{}
type HTTPClientStartsAt struct{}
type HTTPClientRequestBody struct{}

func NewClient(clientName string) *resty.Client {
	// Route resty through the process default transport. When OTEL_ENABLED
	// is on, runtime.startTracerProvider has replaced http.DefaultTransport
	// with an otelhttp-wrapped one, so resty calls get client spans +
	// traceparent injection too (resty builds its own transport otherwise,
	// which would bypass the global wrap).
	client := resty.New().SetTimeout(30 * time.Second).SetTransport(http.DefaultTransport)
	// Provider credentials must stay at the selected endpoint. Keep the original
	// response available to callers without replaying the request at Location.
	client.SetRedirectPolicy(resty.RedirectNoPolicy())
	client.AddRequestMiddleware(func(c *resty.Client, r *resty.Request) error {
		start := time.Now()
		ctx := context.WithValue(r.Context(), HTTPClientStartsAt{}, start)
		ctx = context.WithValue(ctx, HTTPClientRequestBody{}, r.Body)
		r.SetContext(ctx)
		return nil
	})
	client.AddResponseMiddleware(func(c *resty.Client, r *resty.Response) error {
		log := logger.GetLogger()
		requestID := r.Request.Context().Value(RequestID{})
		startTime, _ := r.Request.Context().Value(HTTPClientStartsAt{}).(time.Time)
		requestBody := r.Request.Context().Value(HTTPClientRequestBody{})
		latency := time.Since(startTime)
		var responseBody any
		if !r.Request.IsResponseDoNotParse {
			responseBody = r.Result()
		}

		requestIDStr := ""
		if reqID, ok := requestID.(string); ok {
			requestIDStr = reqID
		}

		log.Debug().
			Str("request_id", requestIDStr).
			Str("client", clientName).
			Int("status", r.StatusCode()).
			Str("method", r.Request.RawRequest.Method).
			Str("path", r.Request.RawRequest.URL.Path).
			Str("query", r.Request.RawRequest.URL.RawQuery).
			Interface("req_body", requestBody).
			Interface("resp_body", responseBody).
			Dur("latency", latency).
			Msg("HTTP client request")
		return nil
	})
	return client
}
