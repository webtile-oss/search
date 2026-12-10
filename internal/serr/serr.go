// Package serr defines typed wire error codes shared by every webtile-search package.
//
// Error codes and HTTP status mappings are aligned with webtile-scrape and webtile-focus
// so agents handle consistent error semantics across the Webtile suite.
package serr

import (
	"errors"
	"net/http"
)

// Code is a stable, machine-readable wire error identifier.
type Code string

// Wire error codes. Each string value equals its upper-case constant name.
const (
	CodeInvalidRequest       Code = "INVALID_REQUEST"
	CodeInvalidFilter        Code = "INVALID_FILTER"
	CodeInvalidURL           Code = "INVALID_URL"
	CodeUnauthorized         Code = "UNAUTHORIZED"
	CodeForbiddenHost        Code = "FORBIDDEN_HOST"
	CodeSSRFBlocked          Code = "SSRF_BLOCKED"
	CodeNotFound             Code = "NOT_FOUND"
	CodeMethodNotAllowed     Code = "METHOD_NOT_ALLOWED"
	CodeBodyTooLarge         Code = "BODY_TOO_LARGE"
	CodeUnsupportedMediaType Code = "UNSUPPORTED_MEDIA_TYPE"
	CodeQueueTimeout         Code = "QUEUE_TIMEOUT"
	CodeRateLimited          Code = "RATE_LIMITED"
	CodeEgressUnavailable    Code = "EGRESS_UNAVAILABLE"
	CodeDaemonUnavailable    Code = "DAEMON_UNAVAILABLE"
	CodeUpstreamTimeout      Code = "UPSTREAM_TIMEOUT"
	CodeFetchFailed          Code = "FETCH_FAILED"
	CodeInternal             Code = "INTERNAL_ERROR"
)

// Error is a typed webtile-search error carrying a Code, a message, and an optional wrapped cause.
type Error struct {
	Code    Code
	Message string
	Err     error
}

// New constructs an Error with the given code and message.
func New(code Code, msg string) *Error {
	return &Error{Code: code, Message: msg}
}

// Wrap constructs an Error with the given code, message, and underlying cause.
func Wrap(code Code, msg string, err error) *Error {
	return &Error{Code: code, Message: msg, Err: err}
}

// Error formats the error as "CODE: Message" (plus ": cause" if set).
func (e *Error) Error() string {
	if e.Err != nil {
		return string(e.Code) + ": " + e.Message + ": " + e.Err.Error()
	}
	return string(e.Code) + ": " + e.Message
}

// Unwrap returns the wrapped error, or nil.
func (e *Error) Unwrap() error {
	return e.Err
}

// CodeOf extracts the first *Error code in err's chain.
func CodeOf(err error) (Code, bool) {
	var se *Error
	if errors.As(err, &se) {
		return se.Code, true
	}
	return "", false
}

// HTTPStatus returns the canonical HTTP status code for a wire error code (aligned with webtile-scrape).
func HTTPStatus(code Code) int {
	switch code {
	case CodeInvalidRequest, CodeInvalidFilter, CodeInvalidURL:
		return http.StatusBadRequest
	case CodeUnauthorized:
		return http.StatusUnauthorized
	case CodeForbiddenHost, CodeSSRFBlocked:
		return http.StatusForbidden
	case CodeNotFound:
		return http.StatusNotFound
	case CodeMethodNotAllowed:
		return http.StatusMethodNotAllowed
	case CodeBodyTooLarge:
		return http.StatusRequestEntityTooLarge
	case CodeUnsupportedMediaType:
		return http.StatusUnsupportedMediaType
	case CodeQueueTimeout, CodeRateLimited:
		return http.StatusTooManyRequests
	case CodeEgressUnavailable, CodeDaemonUnavailable:
		return http.StatusServiceUnavailable
	case CodeUpstreamTimeout:
		return http.StatusGatewayTimeout
	case CodeFetchFailed:
		return http.StatusBadGateway
	default:
		return http.StatusInternalServerError
	}
}
