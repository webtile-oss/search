package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/mcpserver"
	"github.com/webtile-oss/search/internal/serr"
)

type fakeService struct {
	searchFn  func(context.Context, engine.Query) (engine.SearchResult, error)
	batchFn   func(context.Context, engine.BatchRequest) (engine.BatchResult, error)
	lookupFn  func(context.Context, engine.LookupRequest) (engine.LookupResult, error)
	enginesFn func(context.Context, engine.Vertical) (engine.EnginesResult, error)
	readiness engine.ReadinessInfo
}

func (f *fakeService) Search(ctx context.Context, q engine.Query) (engine.SearchResult, error) {
	if f.searchFn != nil {
		return f.searchFn(ctx, q)
	}
	return engine.SearchResult{Status: engine.VerdictOK, Query: q.Query}, nil
}

func (f *fakeService) SearchBatch(ctx context.Context, req engine.BatchRequest) (engine.BatchResult, error) {
	if f.batchFn != nil {
		return f.batchFn(ctx, req)
	}
	return engine.BatchResult{Succeeded: len(req.Queries)}, nil
}

func (f *fakeService) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	if f.lookupFn != nil {
		return f.lookupFn(ctx, req)
	}
	return engine.LookupResult{Status: engine.LookupStatusOK, Kind: req.Kind, Target: req.Target, SourceEngine: "github"}, nil
}

func (f *fakeService) Engines(ctx context.Context, v engine.Vertical) (engine.EnginesResult, error) {
	if f.enginesFn != nil {
		return f.enginesFn(ctx, v)
	}
	return engine.EnginesResult{Version: "1.0.0", EgressMode: "direct"}, nil
}

func (f *fakeService) Readiness(_ context.Context) engine.ReadinessInfo {
	return f.readiness
}

func doReq(t *testing.T, h http.Handler, method, target, host, contentType, auth, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rBody io.Reader
	if body != "" {
		rBody = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, rBody)
	if host != "" {
		req.Host = host
	}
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

func decodeErr(t *testing.T, rec *httptest.ResponseRecorder) ErrorEnvelope {
	t.Helper()
	var env ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope %q: %v", rec.Body.String(), err)
	}
	return env
}

func TestAllEndpointsAndRESTSpillDefault(t *testing.T) {
	t.Parallel()

	var batchSpill *bool
	var activityCalls atomic.Int32
	svc := &fakeService{
		readiness: engine.ReadinessInfo{Ready: true, Version: "0.2.0", EgressMode: "direct"},
		batchFn: func(_ context.Context, req engine.BatchRequest) (engine.BatchResult, error) {
			batchSpill = req.SpillToFiles
			return engine.BatchResult{Succeeded: len(req.Queries)}, nil
		},
		enginesFn: func(_ context.Context, v engine.Vertical) (engine.EnginesResult, error) {
			return engine.EnginesResult{
				Version: "0.2.0",
				Engines: []engine.Info{{ID: "github", Tier: engine.TierA, Verticals: []engine.Vertical{v}}},
			}, nil
		},
	}
	metricsHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("# HELP webtile_search_requests_total Total\n"))
	})
	mcpHandler := mcpserver.NewStreamableHTTPHandler(mcpserver.New(svc, nil))
	cfg := config.Default()
	h := NewHandler(svc, cfg, metricsHandler, mcpHandler, func() { activityCalls.Add(1) })

	// 1. Liveness: 200 {"status":"ok"}, must NOT call onActivity.
	live := doReq(t, h, http.MethodGet, "/health/liveness", "127.0.0.1:4244", "", "", "")
	if live.Code != http.StatusOK || strings.TrimSpace(live.Body.String()) != `{"status":"ok"}` {
		t.Fatalf("unexpected liveness response: %d %q", live.Code, live.Body.String())
	}
	if live.Header().Get("X-Content-Type-Options") != "nosniff" || live.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("missing security headers on liveness: %v", live.Header())
	}
	if activityCalls.Load() != 0 {
		t.Fatalf("liveness should not trigger onActivity, got %d", activityCalls.Load())
	}

	// 2. Readiness 200
	ready := doReq(t, h, http.MethodGet, "/health/readiness", "localhost:4244", "", "", "")
	if ready.Code != http.StatusOK {
		t.Fatalf("readiness code = %d, want 200", ready.Code)
	}
	var ri engine.ReadinessInfo
	if err := json.Unmarshal(ready.Body.Bytes(), &ri); err != nil || !ri.Ready || ri.Version != "0.2.0" {
		t.Fatalf("unexpected readiness body: %s (%v)", ready.Body.String(), err)
	}

	// 3. POST /v1/search
	sr := doReq(t, h, http.MethodPost, "/v1/search", "webtile-search.local", "application/json", "", `{"query":"golang"}`)
	if sr.Code != http.StatusOK {
		t.Fatalf("search code = %d, body=%s", sr.Code, sr.Body.String())
	}

	// 4. POST /v1/search/batch (REST spillToFiles defaults to false)
	br := doReq(t, h, http.MethodPost, "/v1/search/batch", "[::1]:4244", "application/json", "", `{"queries":[{"query":"go"}]}`)
	if br.Code != http.StatusOK {
		t.Fatalf("batch code = %d, body=%s", br.Code, br.Body.String())
	}
	if batchSpill == nil || *batchSpill {
		t.Fatalf("expected REST batch spillToFiles default false, got %v", batchSpill)
	}

	// 5. POST /v1/lookup
	lr := doReq(t, h, http.MethodPost, "/v1/lookup", "localhost", "application/json", "", `{"kind":"repo","target":"webtile-oss/search"}`)
	if lr.Code != http.StatusOK {
		t.Fatalf("lookup code = %d, body=%s", lr.Code, lr.Body.String())
	}

	// 6. GET /v1/engines?vertical=code
	er := doReq(t, h, http.MethodGet, "/v1/engines?vertical=code", "127.0.0.1", "", "", "")
	if er.Code != http.StatusOK {
		t.Fatalf("engines code = %d, body=%s", er.Code, er.Body.String())
	}

	// 7. GET /metrics
	mr := doReq(t, h, http.MethodGet, "/metrics", "localhost", "", "", "")
	if mr.Code != http.StatusOK || !strings.Contains(mr.Body.String(), "webtile_search_requests_total") {
		t.Fatalf("metrics code = %d, body=%s", mr.Code, mr.Body.String())
	}

	if activityCalls.Load() != 6 {
		t.Fatalf("expected 6 non-liveness activity calls, got %d", activityCalls.Load())
	}
}

func TestReadiness503WhenNotReady(t *testing.T) {
	t.Parallel()

	svc := &fakeService{readiness: engine.ReadinessInfo{Ready: false, EgressMode: "wireguard"}}
	h := NewHandler(svc, config.Default(), nil, nil, nil)

	rec := doReq(t, h, http.MethodGet, "/health/readiness", "localhost", "", "", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readiness code = %d, want 503", rec.Code)
	}
	var ri engine.ReadinessInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &ri); err != nil || ri.Ready || ri.EgressMode != "wireguard" {
		t.Fatalf("unexpected readiness body: %s", rec.Body.String())
	}
}

func TestSecurityGuardsHostAuthMediaBodyMethod(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.AuthToken = "super-secret-token"
	cfg.AllowedHosts = []string{"custom.internal:9000"}
	h := NewHandler(&fakeService{readiness: engine.ReadinessInfo{Ready: true}}, cfg, nil, nil, nil)

	// 403 Forbidden Host
	badHost := doReq(t, h, http.MethodGet, "/health/liveness", "evil.example.com", "", "", "")
	if badHost.Code != http.StatusForbidden {
		t.Fatalf("bad host status = %d, want 403", badHost.Code)
	}
	if env := decodeErr(t, badHost); env.Error.Code != serr.CodeForbiddenHost {
		t.Fatalf("expected FORBIDDEN_HOST, got %+v", env)
	}

	// Allowed custom host (case-insensitive, port stripped)
	goodCustom := doReq(t, h, http.MethodGet, "/health/liveness", "CUSTOM.INTERNAL:4244", "", "", "")
	if goodCustom.Code != http.StatusOK {
		t.Fatalf("allowed custom host status = %d, want 200", goodCustom.Code)
	}

	// 401 Bearer auth required on non-liveness, exempt on liveness
	noAuth := doReq(t, h, http.MethodGet, "/health/readiness", "localhost", "", "", "")
	if noAuth.Code != http.StatusUnauthorized || decodeErr(t, noAuth).Error.Code != serr.CodeUnauthorized {
		t.Fatalf("expected 401 UNAUTHORIZED, got %d %s", noAuth.Code, noAuth.Body.String())
	}
	badAuth := doReq(t, h, http.MethodGet, "/health/readiness", "localhost", "", "Bearer wrong", "")
	if badAuth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on wrong token, got %d", badAuth.Code)
	}
	goodAuth := doReq(t, h, http.MethodGet, "/health/readiness", "localhost", "", "bearer super-secret-token", "")
	if goodAuth.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid Bearer token, got %d", goodAuth.Code)
	}

	// 415 Unsupported Media Type
	badCT := doReq(t, h, http.MethodPost, "/v1/search", "localhost", "text/plain", "Bearer super-secret-token", `{"query":"go"}`)
	if badCT.Code != http.StatusUnsupportedMediaType || decodeErr(t, badCT).Error.Code != serr.CodeUnsupportedMediaType {
		t.Fatalf("expected 415 UNSUPPORTED_MEDIA_TYPE, got %d %s", badCT.Code, badCT.Body.String())
	}

	// 400 Strict JSON decoding (unknown field & trailing tokens)
	unknownField := doReq(t, h, http.MethodPost, "/v1/search", "localhost", "application/json", "Bearer super-secret-token", `{"query":"go","extra":1}`)
	if unknownField.Code != http.StatusBadRequest || decodeErr(t, unknownField).Error.Code != serr.CodeInvalidRequest {
		t.Fatalf("expected 400 INVALID_REQUEST for unknown field, got %d %s", unknownField.Code, unknownField.Body.String())
	}
	trailing := doReq(t, h, http.MethodPost, "/v1/search", "localhost", "application/json", "Bearer super-secret-token", `{"query":"go"}{"query":"rust"}`)
	if trailing.Code != http.StatusBadRequest || decodeErr(t, trailing).Error.Code != serr.CodeInvalidRequest {
		t.Fatalf("expected 400 INVALID_REQUEST for trailing JSON, got %d %s", trailing.Code, trailing.Body.String())
	}

	// 413 Body Too Large (> 1 MiB)
	oversized := `{"query":"` + strings.Repeat("a", int(maxBodyBytes)+1024) + `"}`
	tooBig := doReq(t, h, http.MethodPost, "/v1/search", "localhost", "application/json", "Bearer super-secret-token", oversized)
	if tooBig.Code != http.StatusRequestEntityTooLarge || decodeErr(t, tooBig).Error.Code != serr.CodeBodyTooLarge {
		t.Fatalf("expected 413 BODY_TOO_LARGE, got %d %s", tooBig.Code, tooBig.Body.String())
	}

	// 405 Method Not Allowed + Allow header
	wrongMethod := doReq(t, h, http.MethodGet, "/v1/search", "localhost", "", "Bearer super-secret-token", "")
	if wrongMethod.Code != http.StatusMethodNotAllowed || wrongMethod.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("expected 405 with Allow: POST, got %d Allow=%q", wrongMethod.Code, wrongMethod.Header().Get("Allow"))
	}
	if decodeErr(t, wrongMethod).Error.Code != serr.CodeMethodNotAllowed {
		t.Fatalf("expected METHOD_NOT_ALLOWED code, got %s", wrongMethod.Body.String())
	}

	// 404 Not Found
	notFound := doReq(t, h, http.MethodGet, "/v1/unknown", "localhost", "", "Bearer super-secret-token", "")
	if notFound.Code != http.StatusNotFound || decodeErr(t, notFound).Error.Code != serr.CodeNotFound {
		t.Fatalf("expected 404 NOT_FOUND, got %d %s", notFound.Code, notFound.Body.String())
	}
}

func TestMCPRoutingThroughHTTPAPI(t *testing.T) {
	t.Parallel()

	svc := &fakeService{readiness: engine.ReadinessInfo{Ready: true}}
	mcpH := mcpserver.NewStreamableHTTPHandler(mcpserver.New(svc, nil))
	cfg := config.Default()
	cfg.AuthToken = "mcp-tok"

	ts := httptest.NewServer(NewHandler(svc, cfg, nil, mcpH, nil))
	defer ts.Close()

	// Without token, /mcp returns 401.
	resp, err := http.Post(ts.URL+"/mcp", "application/json", bytes.NewReader([]byte(`{}`))) //nolint:gosec,noctx // Test server URL.
	if err != nil {
		t.Fatalf("post /mcp: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /mcp, got %d", resp.StatusCode)
	}

	// With Bearer token, full MCP client connects over /mcp.
	httpClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			r := req.Clone(req.Context())
			r.Header.Set("Authorization", "Bearer mcp-tok")
			return http.DefaultTransport.RoundTrip(r)
		}),
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0"}, nil)
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp",
		HTTPClient: httpClient,
	}, nil)
	if err != nil {
		t.Fatalf("MCP Connect over /mcp: %v", err)
	}
	defer func() { _ = cs.Close() }()

	if cs.InitializeResult().ServerInfo.Name != "webtile-search" {
		t.Fatalf("unexpected ServerInfo: %+v", cs.InitializeResult().ServerInfo)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// TestForeignOriginIsRefusedWhenAllowedHostsOtherwiseAccept checks the Origin rule: a request whose Origin is not an
// http or https origin of an allowed host gets 403 FORBIDDEN_HOST, and a request without an Origin is unaffected.
func TestForeignOriginIsRefusedWhenAllowedHostsOtherwiseAccept(t *testing.T) {
	t.Parallel()

	h := NewHandler(&fakeService{readiness: engine.ReadinessInfo{Ready: true}}, config.Default(), nil, nil, nil)
	withOrigin := func(origin string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/health/liveness", nil)
		req.Host = "localhost:4242"
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for _, origin := range []string{"http://evil.example", "https://evil.example", "null", "http://localhost/path", "http://user@localhost"} {
		rec := withOrigin(origin)
		if rec.Code != http.StatusForbidden || decodeErr(t, rec).Error.Code != serr.CodeForbiddenHost {
			t.Errorf("Origin %q: status %d, want 403 FORBIDDEN_HOST; body %s", origin, rec.Code, rec.Body.String())
		}
	}
	for _, origin := range []string{"http://localhost:4242", "http://127.0.0.1:4242", "https://[::1]:4242"} {
		if rec := withOrigin(origin); rec.Code != http.StatusOK {
			t.Errorf("allowed Origin %q: status %d, want 200", origin, rec.Code)
		}
	}
	if rec := doReq(t, h, http.MethodGet, "/health/liveness", "localhost", "", "", ""); rec.Code != http.StatusOK {
		t.Errorf("request without Origin: status %d, want 200", rec.Code)
	}
}
