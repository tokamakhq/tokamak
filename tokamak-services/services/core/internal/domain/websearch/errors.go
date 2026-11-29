package websearch

import (
	"errors"
	"fmt"
)

// ErrorKind classifies what went wrong, so the handler can pick the status
// and the settlement can decide whether anything is charged (nothing ever is
// for an error: every kind below is released uncharged).
type ErrorKind string

const (
	// KindInvalidRequest is a request the provider cannot honour as asked: a
	// filter it does not support, an unknown provider option, a query too long
	// for it. 400.
	KindInvalidRequest ErrorKind = "invalid_request"
	// KindRateLimited is the provider's own 429.
	KindRateLimited ErrorKind = "rate_limited"
	// KindFetchFailed is a page the provider could not fetch or extract. 422.
	KindFetchFailed ErrorKind = "fetch_failed"
	// KindUpstream is every other provider failure: unreachable, timed out,
	// 5xx, or our credentials or balance refused. 502.
	KindUpstream ErrorKind = "upstream_error"
)

// Error is a provider call that did not produce an answer.
type Error struct {
	Kind ErrorKind
	// Message is safe to show the caller: it never carries the API key or the
	// provider's raw body beyond its own error message.
	Message string
	// Status is the provider's HTTP status, 0 when none was received.
	Status int
}

func (e *Error) Error() string {
	if e.Status > 0 {
		return fmt.Sprintf("%s (provider status %d): %s", e.Kind, e.Status, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Kind, e.Message)
}

// Errorf builds an Error.
func Errorf(kind ErrorKind, status int, format string, args ...any) *Error {
	return &Error{Kind: kind, Status: status, Message: fmt.Sprintf(format, args...)}
}

// AsError returns err as an *Error, wrapping anything else as upstream.
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Kind: KindUpstream, Message: "the provider could not be reached"}
}

// Selection errors: the caller named no usable provider.
var (
	// ErrUnavailable means no provider is the default for the capability (or
	// none is active). 503.
	ErrUnavailable = errors.New("no web search provider is configured for this call")
)

// ProviderError is a `provider` value that names nothing usable. 400.
type ProviderError struct {
	Message string
}

func (e *ProviderError) Error() string { return e.Message }
