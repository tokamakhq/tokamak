package platformerrors

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/zerolog"
	"gorm.io/gorm"
)

// placeholderUUID is the historical sentinel value that ended up in error
// responses whenever a caller of NewError forgot to pass a UUID. AsErrorWithUUID
// still recognises it so it can be replaced when wrapping a deeper error.
const placeholderUUID = "auto-generated-uuid"

// classifyDBError translates well-known Postgres SQLSTATE codes into the
// platform's high-level ErrorType + a clean user-facing message. Used by
// AsError / AsErrorWithUUID so handlers don't have to special-case driver
// text. Returns (ErrorTypeInternal, "", false) when no specific class
// applies — caller should fall back to the generic message.
//
// Foreign-key violations (23503) cover two opposite directions:
//   - INSERT/UPDATE writes a child row pointing at a missing parent
//     (Detail: "Key (X)=(Y) is not present in table ...")
//   - DELETE/UPDATE removes/changes a parent row still referenced by
//     children (Detail: "Key (X)=(Y) is still referenced from table ...")
//
// pgErr.Detail distinguishes them, so we can return an accurate message
// instead of always blaming a "missing reference".
//
// Caveat: pgErr.Detail is localized via Postgres's lc_messages. Tokamak's
// production deployments run with the default English messages (verified
// via `SHOW lc_messages` -> 'C' or 'en_US.UTF-8'); if a future deploy
// changes that, the FK-direction split silently degrades to the
// "INSERT missing parent" fallback. The fallback is wrong for the DELETE
// case but never returns the wrong HTTP class for INSERT/UPDATE, so the
// safety floor here is "Validation 400 with a slightly off message"
// rather than a 500 leak.
func classifyDBError(err error) (ErrorType, string, bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return ErrorTypeInternal, "", false
	}
	switch pgErr.Code {
	case "22001": // string_data_right_truncation
		return ErrorTypeValidation, "value too long for the field", true
	case "23505": // unique_violation
		return ErrorTypeConflict, "value conflicts with an existing record", true
	case "23503": // foreign_key_violation
		if strings.Contains(pgErr.Detail, "is still referenced from") {
			return ErrorTypeConflict, "record is still referenced by other records", true
		}
		return ErrorTypeValidation, "referenced record does not exist", true
	case "23502": // not_null_violation
		return ErrorTypeValidation, "required field is missing", true
	case "23514": // check_violation
		return ErrorTypeValidation, "value violates a database check constraint", true
	}
	return ErrorTypeInternal, "", false
}

// getRequestIDFromContext extracts request ID from context
func getRequestIDFromContext(ctx context.Context) string {
	val := ctx.Value("requestID")
	if requestID, ok := val.(string); ok {
		return requestID
	}
	return ""
}

// ErrorType represents the category of error
type ErrorType string

const (
	ErrorTypeNotFound       ErrorType = "NOT_FOUND"
	ErrorTypeTooManyRecords ErrorType = "TOO_MANY_RECORDS"
	ErrorTypeValidation     ErrorType = "VALIDATION"
	ErrorTypeConflict       ErrorType = "CONFLICT"
	ErrorTypeUnauthorized   ErrorType = "UNAUTHORIZED"
	ErrorTypeForbidden      ErrorType = "FORBIDDEN"
	ErrorTypeInternal       ErrorType = "INTERNAL"
	ErrorTypeExternal       ErrorType = "EXTERNAL"
	ErrorTypeDatabaseError  ErrorType = "DATABASE_ERROR"
	ErrorTypeNotImplemented ErrorType = "NOT_IMPLEMENTED"
)

// Layer represents the application layer where the error occurred
type Layer string

const (
	LayerRepository     Layer = "repository"
	LayerDomain         Layer = "domain"
	LayerHandler        Layer = "handler"
	LayerRoute          Layer = "route"
	LayerInfrastructure Layer = "infrastructure"
	LayerCommon         Layer = "common"
)

// PlatformError represents an error with context and metadata
type PlatformError struct {
	UUID      string
	Type      ErrorType
	Message   string
	Err       error
	Context   map[string]any
	RequestID string
	Layer     Layer
	Timestamp time.Time
}

// Error implements the error interface
func (e *PlatformError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("[%s][%s][%s] %s: %v", e.Layer, e.Type, e.UUID, e.Message, e.Err)
	}
	return fmt.Sprintf("[%s][%s][%s] %s", e.Layer, e.Type, e.UUID, e.Message)
}

// Unwrap returns the underlying error
func (e *PlatformError) Unwrap() error {
	return e.Err
}

// GetErrorType returns the error type
func (e *PlatformError) GetErrorType() ErrorType {
	return e.Type
}

// GetRequestID returns the request ID
func (e *PlatformError) GetRequestID() string {
	return e.RequestID
}

// GetUUID returns the error UUID
func (e *PlatformError) GetUUID() string {
	return e.UUID
}

// NewError creates a new PlatformError with the specified parameters
func NewError(ctx context.Context, layer Layer, errorType ErrorType, message string, err error, customUUID string) *PlatformError {
	return NewErrorWithContext(ctx, layer, errorType, message, err, customUUID, nil)
}

// NewErrorWithContext creates a new PlatformError with additional context fields
func NewErrorWithContext(ctx context.Context, layer Layer, errorType ErrorType, message string, err error, customUUID string, contextFields map[string]any) *PlatformError {
	requestID := getRequestIDFromContext(ctx)

	errorUUID := customUUID
	if errorUUID == "" || errorUUID == placeholderUUID {
		errorUUID = uuid.NewString()
	}

	errorContext := make(map[string]any)
	for k, v := range contextFields {
		errorContext[k] = v
	}

	platformError := &PlatformError{
		UUID:      errorUUID,
		Type:      errorType,
		Message:   message,
		Err:       err,
		RequestID: requestID,
		Layer:     layer,
		Timestamp: time.Now().UTC(),
		Context:   errorContext,
	}

	return platformError
}

// AsError wraps an error with layer context
func AsError(ctx context.Context, layer Layer, err error, message string) *PlatformError {
	if err == nil {
		return nil
	}

	var platformErr *PlatformError
	if errors.As(err, &platformErr) {
		return NewError(ctx, layer, platformErr.Type, fmt.Sprintf("%s: %s", message, platformErr.Message), platformErr, platformErr.UUID)
	}

	errorType := ErrorTypeInternal
	if errors.Is(err, gorm.ErrRecordNotFound) {
		errorType = ErrorTypeNotFound
	} else if t, msg, ok := classifyDBError(err); ok {
		errorType = t
		message = fmt.Sprintf("%s: %s", message, msg)
	}

	return NewError(ctx, layer, errorType, message, err, "")
}

// AsErrorWithUUID wraps an error with layer context and a specific UUID for traceability
func AsErrorWithUUID(ctx context.Context, layer Layer, err error, message string, uuid string) *PlatformError {
	if err == nil {
		return nil
	}

	var platformErr *PlatformError
	if errors.As(err, &platformErr) {
		// If the wrapped error already has a UUID, use it; otherwise use the provided one
		existingUUID := platformErr.UUID
		if existingUUID == "" || existingUUID == placeholderUUID {
			existingUUID = uuid
		}
		return NewError(ctx, layer, platformErr.Type, fmt.Sprintf("%s: %s", message, platformErr.Message), platformErr, existingUUID)
	}

	errorType := ErrorTypeInternal
	if errors.Is(err, gorm.ErrRecordNotFound) {
		errorType = ErrorTypeNotFound
	} else if t, msg, ok := classifyDBError(err); ok {
		errorType = t
		message = fmt.Sprintf("%s: %s", message, msg)
	}

	return NewError(ctx, layer, errorType, message, err, uuid)
}

// ErrorTypeToHTTPStatus maps error types to HTTP status codes
func ErrorTypeToHTTPStatus(errorType ErrorType) int {
	switch errorType {
	case ErrorTypeNotFound:
		return http.StatusNotFound
	case ErrorTypeValidation:
		return http.StatusBadRequest
	case ErrorTypeConflict:
		return http.StatusConflict
	case ErrorTypeUnauthorized:
		return http.StatusUnauthorized
	case ErrorTypeForbidden:
		return http.StatusForbidden
	case ErrorTypeNotImplemented:
		return http.StatusNotImplemented
	case ErrorTypeTooManyRecords:
		return http.StatusInternalServerError
	case ErrorTypeDatabaseError:
		return http.StatusInternalServerError
	case ErrorTypeExternal:
		return http.StatusBadGateway
	case ErrorTypeInternal:
		fallthrough
	default:
		return http.StatusInternalServerError
	}
}

// IsErrorType checks if an error is a PlatformError with the specified type
func IsErrorType(err error, errorType ErrorType) bool {
	if err == nil {
		return false
	}

	var platformErr *PlatformError
	if errors.As(err, &platformErr) {
		return platformErr.Type == errorType
	}

	return false
}

// IsValidationError checks if an error is a validation error
func IsValidationError(err error) bool {
	return IsErrorType(err, ErrorTypeValidation)
}

// LogError logs a platform error with proper structure
func LogError(logger zerolog.Logger, err *PlatformError) {
	if err == nil {
		return
	}

	event := logger.Error().
		Str("error_uuid", err.UUID).
		Str("error_type", string(err.Type)).
		Str("layer", string(err.Layer)).
		Time("timestamp_utc", err.Timestamp)

	if err.RequestID != "" {
		event = event.Str("request_id", err.RequestID)
	}

	for k, v := range err.Context {
		event = event.Interface(k, v)
	}

	if err.Err != nil {
		event = event.Err(err.Err)
	}

	event.Msg(err.Message)
}
