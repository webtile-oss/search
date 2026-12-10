package serr

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestErrorAndHTTPStatus(t *testing.T) {
	t.Parallel()
	cause := errors.New("boom")
	e := Wrap(CodeSSRFBlocked, "blocked loopback", cause)
	if !errors.Is(e, cause) {
		t.Fatalf("expected wrapped cause")
	}
	if code, ok := CodeOf(e); !ok || code != CodeSSRFBlocked {
		t.Fatalf("CodeOf = (%q, %v)", code, ok)
	}
	if got := e.Error(); got != "SSRF_BLOCKED: blocked loopback: boom" {
		t.Fatalf("Error = %q", got)
	}

	cases := map[Code]int{
		CodeInvalidRequest:       http.StatusBadRequest,
		CodeInvalidFilter:        http.StatusBadRequest,
		CodeInvalidURL:           http.StatusBadRequest,
		CodeUnauthorized:         http.StatusUnauthorized,
		CodeForbiddenHost:        http.StatusForbidden,
		CodeSSRFBlocked:          http.StatusForbidden,
		CodeNotFound:             http.StatusNotFound,
		CodeMethodNotAllowed:     http.StatusMethodNotAllowed,
		CodeBodyTooLarge:         http.StatusRequestEntityTooLarge,
		CodeUnsupportedMediaType: http.StatusUnsupportedMediaType,
		CodeQueueTimeout:         http.StatusTooManyRequests,
		CodeRateLimited:          http.StatusTooManyRequests,
		CodeEgressUnavailable:    http.StatusServiceUnavailable,
		CodeDaemonUnavailable:    http.StatusServiceUnavailable,
		CodeUpstreamTimeout:      http.StatusGatewayTimeout,
		CodeFetchFailed:          http.StatusBadGateway,
		CodeInternal:             http.StatusInternalServerError,
	}
	for code, want := range cases {
		if got := HTTPStatus(code); got != want {
			t.Errorf("HTTPStatus(%s) = %d, want %d", code, got, want)
		}
	}
}

func TestSanitizeErrorStripsSecrets(t *testing.T) {
	t.Parallel()
	rawErr := &url.Error{
		Op:  "Get",
		URL: "https://api.mojeek.com/search?api_key=super-secret-123&q=golang",
		Err: Wrap(CodeSSRFBlocked, "blocked host", errors.New("dial failed for api_key=super-secret-123")),
	}
	sanitized := SanitizeError(rawErr)
	msg := sanitized.Error()
	if strings.Contains(msg, "super-secret-123") {
		t.Fatalf("SanitizeError leaked secret: %q", msg)
	}
	if !strings.Contains(msg, "https://api.mojeek.com/search") {
		t.Fatalf("expected sanitized URL scheme/host/path to remain: %q", msg)
	}
	if code, ok := CodeOf(sanitized); !ok || code != CodeSSRFBlocked {
		t.Fatalf("expected wrapped CodeSSRFBlocked to survive sanitization, got (%q, %v)", code, ok)
	}
}
