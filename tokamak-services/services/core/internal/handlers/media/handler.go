package media

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/media"
	"tokamak/core/internal/middleware"
	"tokamak/core/internal/responses"
)

type MediaHandler struct {
	cfg     *config.Config
	service *media.Service
	log     zerolog.Logger
}

func NewMediaHandler(cfg *config.Config, service *media.Service, log zerolog.Logger) *MediaHandler {
	return &MediaHandler{cfg: cfg, service: service, log: log.With().Str("component", "media-handler").Logger()}
}

type ingestResponse struct {
	ID      string `json:"id"`
	Mime    string `json:"mime"`
	Bytes   int64  `json:"bytes"`
	Deduped bool   `json:"deduped"`
	URL     string `json:"url"`
}

func mediaScope(context *gin.Context) (media.Scope, bool) {
	authorized, present := contract.AuthorizedRequestFromContext(context)
	scope := media.Scope{OrganizationID: authorized.Principal.OrgID, OwnerID: authorized.Principal.ID}
	if !present || !scope.Valid() || (authorized.Principal.Type != contract.PrincipalUser && authorized.Principal.Type != contract.PrincipalAPIKey) {
		context.JSON(http.StatusForbidden, gin.H{"error": "media requires an authenticated owner and organization"})
		return media.Scope{}, false
	}
	return scope, true
}

func (handler *MediaHandler) Ingest(context *gin.Context) {
	scope, ok := mediaScope(context)
	if !ok {
		return
	}
	context.Request.Body = http.MaxBytesReader(context.Writer, context.Request.Body, handler.cfg.MediaMaxBytes*4/3+8192)
	var request media.IngestRequest
	if err := context.ShouldBindJSON(&request); err != nil {
		context.JSON(http.StatusBadRequest, gin.H{"error": "invalid or oversized request body"})
		return
	}
	handler.ingest(context, scope, request)
}

func (handler *MediaHandler) ingest(context *gin.Context, scope media.Scope, request media.IngestRequest) {
	object, deduplicated, err := handler.service.Ingest(context.Request.Context(), scope, request)
	if err != nil {
		handler.ingestFailure(context, err)
		return
	}
	context.JSON(http.StatusOK, ingestResponse{ID: object.ID, Mime: object.MimeType, Bytes: object.Bytes, Deduped: deduplicated, URL: handler.buildMediaURL(object)})
}

func (handler *MediaHandler) ingestFailure(context *gin.Context, err error) {
	kind, operation, id := platformerrors.ErrorTypeInternal, "ingest", ""
	var failure *platformerrors.PlatformError
	if errors.As(err, &failure) {
		id = failure.UUID
		switch failure.Type {
		case platformerrors.ErrorTypeValidation, platformerrors.ErrorTypeForbidden, platformerrors.ErrorTypeDatabaseError, platformerrors.ErrorTypeExternal:
			kind = failure.Type
		default:
			// everything else is reported as an internal failure
		}
		switch failure.Context["operation"] {
		case "validate", "lookup", "upload", "create", "remote_fetch":
			operation = failure.Context["operation"].(string)
		}
	}
	// Neither the shared response helper nor structured logging may receive raw
	// dependency messages/causes: they can contain URLs, credentials or bodies.
	safe := platformerrors.NewError(context.Request.Context(), platformerrors.LayerHandler, kind, "failed to ingest media", nil, id)
	safe.RequestID = middlewares.RequestIDFromContext(context)
	level := zerolog.WarnLevel
	if platformerrors.ErrorTypeToHTTPStatus(kind) >= http.StatusInternalServerError {
		level = zerolog.ErrorLevel
	}
	handler.log.WithLevel(level).Str("operation", operation).Str("error_type", string(kind)).Str("error_uuid", safe.UUID).Str("request_id", safe.RequestID).Msg("media ingest failed")
	responses.HandleError(context, safe, "failed to ingest media")
}

func (handler *MediaHandler) Proxy(context *gin.Context) {
	if !handler.cfg.MediaProxyDownload {
		scope, ok := mediaScope(context)
		if !ok {
			return
		}
		object, err := handler.service.Get(context.Request.Context(), scope, context.Param("mediaId"))
		if err != nil {
			context.JSON(http.StatusNotFound, gin.H{"error": "media not found"})
			return
		}
		context.Header("Cache-Control", "private, no-store")
		context.JSON(http.StatusOK, gin.H{"url": handler.buildMediaURL(object)})
		return
	}
	handler.download(context)
}

func (handler *MediaHandler) download(context *gin.Context) {
	scope, ok := mediaScope(context)
	if !ok {
		return
	}
	reader, mime, err := handler.service.Download(context.Request.Context(), scope, context.Param("mediaId"))
	if err != nil {
		context.JSON(http.StatusNotFound, gin.H{"error": "media not found"})
		return
	}
	defer reader.Close()
	if mime == "" {
		mime = "application/octet-stream"
	}
	context.Header("Cache-Control", "private, no-store")
	context.Header("X-Content-Type-Options", "nosniff")
	context.Header("Content-Security-Policy", "sandbox; default-src 'none'")
	context.Header("Content-Disposition", "attachment")
	context.Header("Content-Type", mime)
	context.Status(http.StatusOK)
	if _, err := io.Copy(context.Writer, reader); err != nil {
		handler.log.Error().Err(err).Msg("media stream failed")
	}
}

func (handler *MediaHandler) DirectUpload(context *gin.Context) {
	scope, ok := mediaScope(context)
	if !ok {
		return
	}
	context.Request.Body = http.MaxBytesReader(context.Writer, context.Request.Body, handler.cfg.MediaMaxBytes+8192)
	file, header, err := context.Request.FormFile("file")
	if context.Request.MultipartForm != nil {
		defer func() { _ = context.Request.MultipartForm.RemoveAll() }()
	}
	if err != nil {
		context.JSON(http.StatusBadRequest, gin.H{"error": "invalid or oversized upload"})
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, handler.cfg.MediaMaxBytes+1))
	if err != nil || int64(len(data)) > handler.cfg.MediaMaxBytes {
		context.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "file exceeds media size limit"})
		return
	}
	handler.ingest(context, scope, media.IngestRequest{
		Source:   media.Source{Type: "data_url", DataURL: "data:application/octet-stream;base64," + base64.StdEncoding.EncodeToString(data)},
		Filename: header.Filename,
	})
}

func (handler *MediaHandler) PublicServe(context *gin.Context) {
	handler.download(context)
}

func (handler *MediaHandler) GetMetadata(context *gin.Context) {
	scope, ok := mediaScope(context)
	if !ok {
		return
	}
	object, err := handler.service.Get(context.Request.Context(), scope, context.Param("mediaId"))
	if err != nil {
		context.JSON(http.StatusNotFound, gin.H{"error": "media not found"})
		return
	}
	context.Header("Cache-Control", "private, no-store")
	context.JSON(http.StatusOK, gin.H{"id": object.ID, "url": handler.buildMediaURL(object), "content_type": object.MimeType, "size": object.Bytes})
}

func (handler *MediaHandler) buildMediaURL(object *media.MediaObject) string {
	return fmt.Sprintf("%s/v1/media/public/%s", strings.TrimSuffix(handler.cfg.MediaPublicURL, "/"), object.ID)
}
