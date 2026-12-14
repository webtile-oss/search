package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
)

func TestDaemonShutdownRoute(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.AuthToken = "tok"
	var calls atomic.Int32
	h := NewHandler(&fakeService{readiness: engine.ReadinessInfo{Ready: true}}, cfg, nil, nil, nil,
		WithShutdown(func() { calls.Add(1) }))

	post := func(contentType, auth, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://localhost"+pathDaemonShutdown, strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := post("application/json", "", "{}"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated shutdown = %d, want 401", rec.Code)
	}
	// A browser form post cannot set a JSON content type without a CORS preflight.
	if rec := post("application/x-www-form-urlencoded", "Bearer tok", "a=b"); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("form-encoded shutdown = %d, want 415", rec.Code)
	}
	if calls.Load() != 0 {
		t.Fatalf("refused requests must not shut down the daemon")
	}
	if rec := post("application/json", "Bearer tok", "{}"); rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), "stopping") {
		t.Fatalf("shutdown = %d %s, want 202", rec.Code, rec.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("shutdown callback calls = %d, want 1", calls.Load())
	}

	without := NewHandler(&fakeService{}, config.Default(), nil, nil, nil)
	req := httptest.NewRequest(http.MethodPost, "http://localhost"+pathDaemonShutdown, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	without.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("shutdown without WithShutdown = %d, want 404", rec.Code)
	}
}
