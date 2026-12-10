package client

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/httpapi"
	"github.com/webtile-oss/search/internal/serr"
)

type fakeService struct {
	readiness engine.ReadinessInfo
	searchErr error
}

func (f *fakeService) Search(_ context.Context, q engine.Query) (engine.SearchResult, error) {
	if f.searchErr != nil {
		return engine.SearchResult{}, f.searchErr
	}
	return engine.SearchResult{
		Status:  engine.VerdictOK,
		Query:   q.Query,
		Results: []engine.ResultItem{{Rank: 1, URL: "https://go.dev", Title: "Go", Domain: "go.dev"}},
	}, nil
}

func (f *fakeService) SearchBatch(_ context.Context, req engine.BatchRequest) (engine.BatchResult, error) {
	return engine.BatchResult{
		Items:     []engine.BatchItemResult{{Index: 0, Query: req.Queries[0].Query, Status: engine.VerdictOK, TotalResults: 1}},
		Succeeded: 1,
	}, nil
}

func (f *fakeService) Lookup(_ context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	return engine.LookupResult{
		Status:       engine.LookupStatusOK,
		Kind:         req.Kind,
		Target:       req.Target,
		SourceEngine: "npm",
		Title:        req.Target,
	}, nil
}

func (f *fakeService) Engines(_ context.Context, vertical engine.Vertical) (engine.EnginesResult, error) {
	return engine.EnginesResult{
		Version: "0.2.0",
		Engines: []engine.Info{{ID: "npm", Tier: engine.TierA, Verticals: []engine.Vertical{vertical}}},
	}, nil
}

func (f *fakeService) Readiness(_ context.Context) engine.ReadinessInfo {
	return f.readiness
}

func TestClientHTTPRoundTripAndErrorDecoding(t *testing.T) {
	t.Parallel()

	svc := &fakeService{
		readiness: engine.ReadinessInfo{
			Ready:                  true,
			Version:                "0.2.0",
			EgressMode:             "direct",
			CredentialsFingerprint: "fp123",
		},
	}
	cfg := config.Default()
	cfg.AuthToken = "tok-123"
	ts := httptest.NewServer(httpapi.NewHandler(svc, cfg, nil, nil, nil))
	defer ts.Close()

	c, err := NewHTTP(ts.URL, "tok-123")
	if err != nil {
		t.Fatalf("NewHTTP: %v", err)
	}
	defer c.CloseIdleConnections()

	if err := c.Liveness(t.Context()); err != nil {
		t.Fatalf("Liveness: %v", err)
	}

	ri := c.Readiness(t.Context())
	if !ri.Ready || ri.Version != "0.2.0" || ri.CredentialsFingerprint != "fp123" {
		t.Fatalf("unexpected Readiness: %+v", ri)
	}

	sr, err := c.Search(t.Context(), engine.Query{Query: "golang"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if sr.Status != engine.VerdictOK || len(sr.Results) != 1 {
		t.Fatalf("unexpected SearchResult: %+v", sr)
	}

	br, err := c.SearchBatch(t.Context(), engine.BatchRequest{Queries: []engine.BatchQueryItem{{Query: "go"}}})
	if err != nil {
		t.Fatalf("SearchBatch: %v", err)
	}
	if br.Succeeded != 1 {
		t.Fatalf("unexpected BatchResult: %+v", br)
	}

	lr, err := c.Lookup(t.Context(), engine.LookupRequest{Kind: engine.LookupKindPackage, Target: "npm:vite"})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if lr.Title != "vite" || lr.SourceEngine != "npm" {
		t.Fatalf("unexpected LookupResult: %+v", lr)
	}

	er, err := c.Engines(t.Context(), engine.VerticalPackages)
	if err != nil {
		t.Fatalf("Engines: %v", err)
	}
	if len(er.Engines) != 1 || er.Engines[0].ID != "npm" {
		t.Fatalf("unexpected EnginesResult: %+v", er)
	}

	// Verify *serr.Error decoding on 401 unauthorized.
	badAuth, err := NewHTTP(ts.URL, "wrong")
	if err != nil {
		t.Fatalf("NewHTTP badAuth: %v", err)
	}
	_, err = badAuth.Search(t.Context(), engine.Query{Query: "go"})
	var se *serr.Error
	if !errors.As(err, &se) || se.Code != serr.CodeUnauthorized {
		t.Fatalf("expected *serr.Error UNAUTHORIZED, got %v", err)
	}

	// Verify *serr.Error decoding on service error.
	svc.searchErr = serr.New(serr.CodeQueueTimeout, "busy")
	_, err = c.Search(t.Context(), engine.Query{Query: "go"})
	if !errors.As(err, &se) || se.Code != serr.CodeQueueTimeout || se.Message != "busy" {
		t.Fatalf("expected *serr.Error QUEUE_TIMEOUT, got %v", err)
	}
}

func TestClientReadiness503StillDecodesInfo(t *testing.T) {
	t.Parallel()

	svc := &fakeService{
		readiness: engine.ReadinessInfo{
			Ready:      false,
			Version:    "0.2.0",
			EgressMode: "wireguard",
		},
	}
	ts := httptest.NewServer(httpapi.NewHandler(svc, config.Default(), nil, nil, nil))
	defer ts.Close()

	c, err := NewHTTP(ts.URL, "")
	if err != nil {
		t.Fatalf("NewHTTP: %v", err)
	}
	info, err := c.ProbeReadiness(t.Context())
	if err != nil {
		t.Fatalf("ProbeReadiness should decode 503 ReadinessInfo without error, got %v", err)
	}
	if info.Ready || info.EgressMode != "wireguard" {
		t.Fatalf("unexpected ReadinessInfo: %+v", info)
	}
}

func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ws")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // Socket directory must be 0700.
		_ = os.RemoveAll(dir)
		t.Fatalf("Chmod %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestClientUnixSocketRoundTrip(t *testing.T) {
	t.Parallel()

	sockPath := filepath.Join(shortSocketDir(t), "daemon.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen unix: %v", err)
	}
	defer func() { _ = ln.Close() }()
	if err := os.Chmod(sockPath, 0o600); err != nil { //nolint:gosec // Socket file must be 0600 for VerifyUnixSocket.
		t.Fatalf("Chmod %s: %v", sockPath, err)
	}

	svc := &fakeService{readiness: engine.ReadinessInfo{Ready: true, Version: "0.2.0"}}
	srv := &http.Server{Handler: httpapi.NewHandler(svc, config.Default(), nil, nil, nil)} //nolint:gosec // Test server.
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	c, err := NewUnix(sockPath, "")
	if err != nil {
		t.Fatalf("NewUnix: %v", err)
	}
	defer c.CloseIdleConnections()

	sr, err := c.Search(t.Context(), engine.Query{Query: "unix socket test"})
	if err != nil {
		t.Fatalf("Unix Search: %v", err)
	}
	if sr.Query != "unix socket test" || sr.Status != engine.VerdictOK {
		t.Fatalf("unexpected Unix SearchResult: %+v", sr)
	}
}

func TestClientValidationAndUnreachable(t *testing.T) {
	t.Parallel()

	if _, err := NewUnix("", ""); err == nil {
		t.Fatal("expected error for empty socket path")
	}
	if _, err := NewHTTP("not-a-url", ""); err == nil {
		t.Fatal("expected error for invalid base URL")
	}

	c, err := NewUnix(filepath.Join(shortSocketDir(t), "missing.sock"), "")
	if err != nil {
		t.Fatalf("NewUnix: %v", err)
	}
	_, err = c.Search(t.Context(), engine.Query{Query: "go"})
	if !IsUnreachable(err) {
		t.Fatalf("expected unreachable error, got %v", err)
	}
}

func TestClientUnixRefusesPermissiveSocketAndSendsZeroBytes(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket permissions test is Unix-only")
	}

	dir := shortSocketDir(t)
	if err := os.Chmod(dir, 0o777); err != nil { //nolint:gosec // Intentionally testing 0777 untrusted dir rejection.
		t.Fatalf("Chmod dir: %v", err)
	}
	sockPath := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen unix: %v", err)
	}
	defer func() { _ = ln.Close() }()
	if err := os.Chmod(sockPath, 0o666); err != nil { //nolint:gosec // Intentionally testing 0666 untrusted socket rejection.
		t.Fatalf("Chmod sock: %v", err)
	}

	var received atomic.Int64
	accepted := make(chan struct{})
	go func() {
		defer close(accepted)
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			buf, _ := io.ReadAll(conn)
			received.Add(int64(len(buf)))
			_ = conn.Close()
		}
	}()

	c, err := NewUnix(sockPath, "super-secret-bearer-token")
	if err != nil {
		t.Fatalf("NewUnix: %v", err)
	}
	defer c.CloseIdleConnections()

	_, err = c.Search(t.Context(), engine.Query{Query: "should not send"})
	if err == nil {
		t.Fatal("expected NewUnix to refuse 0777 dir / 0666 socket")
	}
	if !IsUnreachable(err) {
		t.Fatalf("expected CodeDaemonUnavailable, got %v", err)
	}

	_ = ln.Close()
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("listener accept loop did not exit")
	}
	if n := received.Load(); n != 0 {
		t.Fatalf("untrusted socket listener received %d bytes (Bearer token leak!), want 0", n)
	}
}
