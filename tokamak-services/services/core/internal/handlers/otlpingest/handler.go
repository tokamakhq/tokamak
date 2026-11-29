package otlpingest

import (
	"bytes"
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	metrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	traces "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"tokamak/contract"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/clienttelemetry"
	"tokamak/core/internal/handlers/usagemeta"
	middlewares "tokamak/core/internal/middleware"
)

const maxBodySize = 10 * 1024 * 1024

type Handler struct {
	service *clienttelemetry.Service
	logger  zerolog.Logger
}

func NewHandler(service *clienttelemetry.Service, _ *config.Config, logger zerolog.Logger) *Handler {
	return &Handler{service: service, logger: logger.With().Str("component", "client-telemetry").Logger()}
}
func (h *Handler) HandleLogs(c *gin.Context)     { h.handle(c, "logs", "taskId") }
func (h *Handler) HandleUserLogs(c *gin.Context) { h.handle(c, "logs", "userId") }
func (h *Handler) HandleMetrics(c *gin.Context)  { h.handle(c, "metrics", "") }
func (h *Handler) HandleTraces(c *gin.Context)   { h.handle(c, "traces", "") }

func (h *Handler) handle(c *gin.Context, signal, param string) {
	if param != "" && strings.TrimSpace(c.Param(param)) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"message": "Missing telemetry routing scope"})
		return
	}
	principalID, ok := middlewares.OTLPPrincipalIDFromContext(c)
	if !ok || principalID == 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"message": "Missing authenticated principal"})
		return
	}
	scope := authenticatedScope(c)
	scope.UserID = principalID
	scope.APIKeyID = middlewares.OTLPAPIKeyIDFromContext(c)
	if scope.OrganizationID == nil {
		// Logged with the client so the rejection rate can be split by
		// exporter (Claude Code and Cowork share one OTel SDK User-Agent).
		h.logger.Warn().Str("signal", signal).Str("client", middlewares.OTLPClientLabel(c)).Msg("telemetry export from a credential with no organization")
		c.JSON(http.StatusForbidden, gin.H{"message": "An organization-bound credential is required"})
		return
	}
	mediaType, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if c.GetHeader("Content-Type") == "" {
		mediaType = "application/json"
		err = nil
	}
	if err != nil || (mediaType != "application/json" && mediaType != "application/x-protobuf") {
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"message": "Use OTLP JSON or protobuf"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxBodySize+1))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": "Invalid OTLP export"})
		return
	}
	if len(body) > maxBodySize {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"message": "OTLP export too large"})
		return
	}
	switch c.GetHeader("Content-Encoding") {
	case "", "identity":
	case "gzip":
		reader, e := gzip.NewReader(bytes.NewReader(body))
		if e != nil {
			c.JSON(http.StatusBadRequest, gin.H{"message": "Invalid compressed OTLP export"})
			return
		}
		body, err = io.ReadAll(io.LimitReader(reader, maxBodySize+1))
		_ = reader.Close()
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"message": "Invalid compressed OTLP export"})
			return
		}
		if len(body) > maxBodySize {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"message": "OTLP export too large"})
			return
		}
	default:
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"message": "Unsupported content encoding"})
		return
	}
	binary := mediaType == "application/x-protobuf"
	// The launch id header is the join key the launcher put on BOTH this
	// export and the agent's inference requests (usagemeta.LaunchHeader).
	result, err := clienttelemetry.ParseExport(signal, body, binary, clienttelemetry.ExportContext{
		Client:   c.GetHeader("X-Client-Name"),
		LaunchID: c.GetHeader(usagemeta.LaunchHeader),
	}, time.Now().UTC())
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": err.Error()})
		return
	}
	rejected := result.Rejected
	if err = h.service.IngestExport(c.Request.Context(), scope, result); err != nil {
		h.logger.Error().Err(err).Msg("Client telemetry persistence failed")
		c.Header("Retry-After", "5")
		c.JSON(http.StatusServiceUnavailable, gin.H{"message": "Telemetry persistence unavailable; retry this export"})
		return
	}
	acknowledge(c, signal, binary, rejected)
}

func authenticatedScope(c *gin.Context) clienttelemetry.Scope {
	var scope clienttelemetry.Scope
	if auth, ok := contract.AuthorizedRequestFromContext(c); ok {
		if auth.Principal.OrgID > 0 {
			id := uint(auth.Principal.OrgID)
			scope.OrganizationID = &id
		}
		if auth.Principal.TeamID > 0 {
			id := uint(auth.Principal.TeamID)
			scope.TeamID = &id
		}
	}
	return scope
}
func acknowledge(c *gin.Context, signal string, binary bool, rejected int64) {
	message := "Rejected records outside the retention window or metadata limits"
	var response proto.Message
	switch signal {
	case "logs":
		r := &logs.ExportLogsServiceResponse{}
		if rejected > 0 {
			r.PartialSuccess = &logs.ExportLogsPartialSuccess{RejectedLogRecords: rejected, ErrorMessage: message}
		}
		response = r
	case "metrics":
		r := &metrics.ExportMetricsServiceResponse{}
		if rejected > 0 {
			r.PartialSuccess = &metrics.ExportMetricsPartialSuccess{RejectedDataPoints: rejected, ErrorMessage: message}
		}
		response = r
	case "traces":
		r := &traces.ExportTraceServiceResponse{}
		if rejected > 0 {
			r.PartialSuccess = &traces.ExportTracePartialSuccess{RejectedSpans: rejected, ErrorMessage: message}
		}
		response = r
	}
	if binary {
		body, _ := proto.Marshal(response)
		c.Data(http.StatusOK, "application/x-protobuf", body)
	} else {
		body, _ := protojson.Marshal(response)
		c.Data(http.StatusOK, "application/json", body)
	}
}
