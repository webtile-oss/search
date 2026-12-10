package serr

import (
	"errors"
	"net/http"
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
