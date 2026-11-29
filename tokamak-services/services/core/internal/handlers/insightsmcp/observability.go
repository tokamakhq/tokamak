package insightsmcp

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"tokamak/contract/mcpobserve"
)

var monitoring = mcpobserve.New("core")

func PrometheusCollectors() []prometheus.Collector { return monitoring.Collectors() }
func HTTPObservability() gin.HandlerFunc           { return monitoring.HTTP() }

type protocolKey struct{}
type protocolObservation struct {
	mu                    sync.Mutex
	method, tool, outcome string
	dispatched            bool
}

func observation(ctx context.Context) *protocolObservation {
	value, _ := ctx.Value(protocolKey{}).(*protocolObservation)
	return value
}

func (o *protocolObservation) set(method, tool, outcome string, dispatched bool) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if method != "" {
		o.method = mcpobserve.Method(method)
	}
	if tool != "" {
		o.tool = mcpobserve.Tool(tool)
	}
	if outcome != "" {
		o.outcome = mcpobserve.Outcome(outcome)
	}
	o.dispatched = o.dispatched || dispatched
}

// Wrap SDK dispatch, including unknown tools and schema validation. Never emit
// SDK errors: validation errors can contain the caller's argument values.
func observeProtocol(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, request mcp.Request) (result mcp.Result, err error) {
		observed := observation(ctx)
		tool := "none"
		if params, ok := request.GetParams().(*mcp.CallToolParamsRaw); ok {
			tool = mcpobserve.Tool(params.Name)
		}
		observed.set(method, tool, "success", true)
		defer func() {
			if failure := recover(); failure != nil {
				observed.set("", "", "panic", true)
				panic(failure)
			}
			if ctx.Err() != nil {
				outcome := "cancelled"
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					outcome = "timeout"
				}
				observed.set("", "", outcome, true)
			} else if err != nil {
				observed.set("", "", "invalid", true)
			} else if call, ok := result.(*mcp.CallToolResult); ok && call.IsError {
				if observed != nil {
					observed.mu.Lock()
					if observed.outcome == "success" {
						observed.outcome = "invalid"
					}
					observed.mu.Unlock()
				}
			}
		}()
		return next(ctx, method, request)
	}
}

func recordToolError(ctx context.Context, err error) {
	if err == nil {
		return
	}
	code := toolErrorCode(err)
	outcome := "error"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		outcome = "timeout"
	case errors.Is(err, context.Canceled):
		outcome = "cancelled"
	case code == "scope_forbidden" || code == "email_mismatch" || code == "insights_disabled":
		outcome = "denied"
	case code == "not_found" || code == "summary_pending" || code == "summary_no_prompts":
		outcome = "not_found"
	case strings.HasPrefix(code, "invalid_") || strings.HasPrefix(code, "result_too_large") || code == "member_not_found":
		outcome = "invalid"
	}
	observation(ctx).set("", "", outcome, true)
}

// Exactly one protocol record for each POST reaching core, including messages
// the SDK rejects before receiving middleware runs.
func (o *protocolObservation) finish(c *gin.Context, parent context.Context, started time.Time) {
	if c.Request.Method != http.MethodPost {
		return
	}
	o.mu.Lock()
	method, tool, outcome := o.method, o.tool, o.outcome
	if !o.dispatched && c.Writer.Status() >= 400 {
		outcome = mcpobserve.HTTPOutcome(c.Writer.Status())
	} else if !o.dispatched && c.Writer.Status() == http.StatusAccepted && (method == "notifications/initialized" || method == "notifications/cancelled") {
		// Stateless transport accepts these without invoking SDK middleware.
		outcome = "success"
	}
	o.mu.Unlock()
	if outcome != "panic" && errors.Is(c.Request.Context().Err(), context.DeadlineExceeded) {
		outcome = "timeout"
	}
	if outcome != "panic" && parent.Err() != nil {
		outcome = "cancelled"
		if errors.Is(parent.Err(), context.DeadlineExceeded) {
			outcome = "timeout"
		}
	}
	monitoring.Protocol(c.Request.Context(), method, tool, outcome, time.Since(started))
}
