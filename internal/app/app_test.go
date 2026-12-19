package app_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/search/cmd/webtile-search/cli"
	"github.com/webtile-oss/search/internal/app"
	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/client"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/daemon"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/httpapi"
	"github.com/webtile-oss/search/internal/mcpserver"
	"github.com/webtile-oss/search/internal/serr"
)

type stubDoer struct {
	fn func(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error)
}

func (s stubDoer) Do(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
	return s.fn(ctx, req)
}

func mockUpstreamDoer() engine.HTTPDoer {
	return stubDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
		switch {
		case strings.Contains(req.URL, "html.duckduckgo.com"):
			body := `<!doctype html><html><body>
<div class="result results_links results_links_deep web-result">
  <h2 class="result__title"><a class="result__a" href="https://duckduckgo.com/l/?uddg=https%3A%2F%2Fgo.dev%2Fdoc%2F%3Futm_source%3Dddg">Go Documentation</a></h2>
  <a class="result__snippet">Official Go documentation and standard library references.</a>
</div>
</body></html>`
			return engine.HTTPResponse{StatusCode: 200, Body: []byte(body), FinalURL: req.URL}, nil

		case strings.Contains(req.URL, "api.mwmbl.org"):
			body := `[{"url":"https://go.dev/doc/","title":[{"value":"Go Docs"}],"extract":[{"value":"Go language docs from Mwmbl."}]}]`
			return engine.HTTPResponse{StatusCode: 200, Body: []byte(body), FinalURL: req.URL}, nil

		case strings.Contains(req.URL, "api.github.com/search/repositories"):
			body := `{"total_count":1,"items":[{"full_name":"webtile-oss/search","html_url":"https://github.com/webtile-oss/search","description":"Single-binary search tool","stargazers_count":42,"updated_at":"2026-12-09T00:00:00Z","license":{"spdx_id":"MIT"}}]}`
			return engine.HTTPResponse{StatusCode: 200, Body: []byte(body), FinalURL: req.URL}, nil

		case strings.Contains(req.URL, "registry.npmjs.org/vite"):
			body := `{"name":"vite","description":"Next generation frontend tooling","dist-tags":{"latest":"6.0.0"},"license":"MIT","homepage":"https://vite.dev","repository":{"url":"git+https://github.com/vitejs/vite.git"}}`
			return engine.HTTPResponse{StatusCode: 200, Body: []byte(body), FinalURL: req.URL}, nil

		case strings.Contains(req.URL, "api.npmjs.org/downloads"):
			body := `{"downloads":12345678}`
			return engine.HTTPResponse{StatusCode: 200, Body: []byte(body), FinalURL: req.URL}, nil

		case strings.Contains(req.URL, "pypi.org/pypi/httpx/json"):
			body := `{"info":{"name":"httpx","version":"0.28.1","summary":"A next generation HTTP client for Python.","license":"BSD-3-Clause","home_page":"https://www.python-httpx.org/","project_urls":{"Documentation":"https://www.python-httpx.org/"}}}`
			return engine.HTTPResponse{StatusCode: 200, Body: []byte(body), FinalURL: req.URL}, nil

		case strings.Contains(req.URL, "/robots.txt"):
			return engine.HTTPResponse{StatusCode: 200, Body: []byte("User-agent: *\nAllow: /\n"), FinalURL: req.URL}, nil

		case strings.Contains(req.URL, "/llms.txt"):
			body := "# Example Docs\n> Clean docs summary.\n## Guides\n- [Quickstart](https://example.com/quickstart)\n"
			return engine.HTTPResponse{StatusCode: 200, Body: []byte(body), FinalURL: req.URL}, nil

		default:
			return engine.HTTPResponse{StatusCode: 404, Body: []byte(`{"error":"not found"}`), FinalURL: req.URL}, nil
		}
	}}
}

func TestEndToEndSearchCacheLookupAndMCP(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	cfg := config.Default()
	cfg.SpillDir = filepath.Join(dir, "spill")
	cfg.UpdateCheckEnv = "off"
	cfg.MarginaliaPublic = false // the mock upstream does not serve Marginalia
	cfg.ListenAddr = "off"
	cfg.SocketPath = filepath.Join(dir, "daemon.sock")

	var logBuf bytes.Buffer
	st, err := app.BuildLocalStack(
		context.Background(),
		cfg,
		app.WithHTTPDoer(mockUpstreamDoer()),
		app.WithLogWriter(&logBuf),
		app.WithUpdateStatePath(filepath.Join(dir, "update-check.json")),
		app.WithLookPath(func(name string) (string, error) {
			if name == brand.ProductScrape.Binary {
				return "/usr/local/bin/webtile-scrape", nil
			}
			return "", http.ErrMissingFile
		}),
	)
	if err != nil {
		t.Fatalf("BuildLocalStack: %v", err)
	}
	defer st.Close()

	// 1. Search fuses DDG + Mwmbl, unwraps /l/?uddg= + utm_source, deduplicates go.dev/doc/.
	res, err := st.Service.Search(context.Background(), engine.Query{
		Query:    "golang documentation secret-token-xyz",
		Vertical: engine.VerticalWeb,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if res.Status != engine.VerdictOK {
		t.Fatalf("expected VerdictOK, got %s (engines=%+v)", res.Status, res.Engines)
	}
	if len(res.Results) != 1 {
		t.Fatalf("expected 1 deduplicated result, got %d (%+v)", len(res.Results), res.Results)
	}
	if res.Results[0].URL != "https://go.dev/doc/" || len(res.Results[0].Sources) != 2 {
		t.Fatalf("expected de-cloaked canonical URL with 2 sources, got %+v", res.Results[0])
	}
	// M11 privacy check: raw query must NEVER appear in default logs.
	if strings.Contains(logBuf.String(), "secret-token-xyz") {
		t.Fatalf("raw query leaked into default logs: %s", logBuf.String())
	}

	// 2. Second identical search hits RAM cache.
	res2, err := st.Service.Search(context.Background(), engine.Query{
		Query:    "golang documentation secret-token-xyz",
		Vertical: engine.VerticalWeb,
	})
	if err != nil || !res2.CacheHit {
		t.Fatalf("expected cache hit on repeat search, err=%v hit=%t", err, res2.CacheHit)
	}

	// 3. Direct primary-source lookups: npm, pypi, llms_txt.
	npmRes, err := st.Service.Lookup(context.Background(), engine.LookupRequest{
		Kind:   engine.LookupKindPackage,
		Target: "npm:vite",
	})
	if err != nil || npmRes.Status != engine.LookupStatusOK || npmRes.SourceEngine != "npm" {
		t.Fatalf("npm lookup failed: %+v err=%v", npmRes, err)
	}
	pypiRes, err := st.Service.Lookup(context.Background(), engine.LookupRequest{
		Kind:      engine.LookupKindPackage,
		Ecosystem: "pypi",
		Target:    "httpx",
	})
	if err != nil || pypiRes.Status != engine.LookupStatusOK || pypiRes.SourceEngine != "pypi" {
		t.Fatalf("pypi lookup failed: %+v err=%v", pypiRes, err)
	}
	llmsRes, err := st.Service.Lookup(context.Background(), engine.LookupRequest{
		Kind:   engine.LookupKindLLMsTxt,
		Target: "example.com",
	})
	if err != nil || llmsRes.Status != engine.LookupStatusOK || len(llmsRes.Links) != 1 {
		t.Fatalf("llms_txt lookup failed: %+v err=%v", llmsRes, err)
	}

	// 3b. SearchBatch paces smoothly through scheduler rate limits and spills cleanly when exceeding MaxTotalChars.
	spillTrue := true
	batchRes, err := st.Service.SearchBatch(context.Background(), engine.BatchRequest{
		Queries: []engine.BatchQueryItem{
			{Query: "golang documentation alpha", Vertical: engine.VerticalWeb},
			{Query: "golang documentation beta", Vertical: engine.VerticalWeb},
			{Query: "golang documentation gamma", Vertical: engine.VerticalWeb},
		},
		MaxTotalChars: 4000,
		SpillToFiles:  &spillTrue,
	})
	if err != nil {
		t.Fatalf("SearchBatch: %v", err)
	}
	if batchRes.Succeeded != 3 {
		t.Fatalf("expected 3 succeeded batch items, got %+v", batchRes)
	}

	// 4. Engines listing reports Scrape detected, Focus and Track absent, and pypi SupportsSearch == false.
	engRes, err := st.Service.Engines(context.Background(), "")
	if err != nil {
		t.Fatalf("Engines: %v", err)
	}
	if !engRes.Siblings.ScrapeDetected || engRes.Siblings.FocusDetected || engRes.Siblings.TrackDetected {
		t.Fatalf("unexpected sibling status: %+v", engRes.Siblings)
	}
	foundPyPI := false
	for _, info := range engRes.Engines {
		if info.ID == "pypi" {
			foundPyPI = true
			if info.SupportsSearch || !info.SupportsLookup {
				t.Fatalf("M1 violation: pypi must be lookup-only, got %+v", info)
			}
		}
	}
	if !foundPyPI {
		t.Fatalf("pypi engine missing from Engines()")
	}

	// 5. Native MCP server round-trip over in-memory transport.
	mcpSrv := mcpserver.New(st.Service, st.Notifier)
	ct, stTransport := mcp.NewInMemoryTransports()
	srvCtx, cancelSrv := context.WithCancel(context.Background())
	defer cancelSrv()
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- mcpSrv.Run(srvCtx, stTransport)
	}()

	mc := mcp.NewClient(&mcp.Implementation{Name: "e2e-test-client", Version: "0.1"}, nil)
	session, err := mc.Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatalf("mcp Connect: %v", err)
	}
	defer func() { _ = session.Close() }()

	toolsRes, err := session.ListTools(context.Background(), nil)
	if err != nil || len(toolsRes.Tools) != 4 {
		t.Fatalf("expected 4 MCP tools, got %d err=%v", len(toolsRes.Tools), err)
	}
	callRes, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "search",
		Arguments: map[string]any{
			"query":    "webtile",
			"vertical": "code",
		},
	})
	if err != nil || callRes.IsError {
		t.Fatalf("MCP search tool failed: err=%v isError=%t", err, callRes.IsError)
	}
	if callRes.StructuredContent == nil {
		t.Fatalf("expected StructuredContent in MCP search result")
	}
	cancelSrv()
	<-srvDone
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

func TestE2EDaemon(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	cfg := config.Default()
	cfg.SpillDir = filepath.Join(dir, "spill")
	cfg.UpdateCheckEnv = "off"
	cfg.MarginaliaPublic = false // the mock upstream does not serve Marginalia
	cfg.AuthToken = "test-secret-token"
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.SocketPath = filepath.Join(shortSocketDir(t), "s.sock")

	st, err := app.BuildLocalStack(
		context.Background(),
		cfg,
		app.WithHTTPDoer(mockUpstreamDoer()),
		app.WithUpdateStatePath(filepath.Join(dir, "update-check.json")),
	)
	if err != nil {
		t.Fatalf("BuildLocalStack: %v", err)
	}
	defer st.Close()

	mcpSrv := mcpserver.New(st.Service, st.Notifier)
	handler := httpapi.NewHandler(st.Service, cfg, st.Metrics.Handler(), mcpserver.NewStreamableHTTPHandler(mcpSrv), nil)

	// Test HTTP REST API with auth + client round-trip.
	ts := httptest.NewServer(handler)
	defer ts.Close()

	c, err := client.NewHTTP(ts.URL, cfg.AuthToken)
	if err != nil {
		t.Fatalf("client.NewHTTP: %v", err)
	}
	res, err := c.Search(context.Background(), engine.Query{Query: "go doc", Vertical: engine.VerticalWeb})
	if err != nil || res.Status != engine.VerdictOK {
		t.Fatalf("HTTP client Search failed: res=%+v err=%v", res, err)
	}
	info, err := c.ProbeReadiness(context.Background())
	if err != nil || !info.Ready {
		t.Fatalf("ProbeReadiness failed: info=%+v err=%v", info, err)
	}

	// M5: security mismatch guard refuses client with different AllowPrivate.
	mismatchCfg := cfg
	mismatchCfg.AllowPrivate = !cfg.AllowPrivate
	if err := daemon.CheckCompatibility(mismatchCfg, info); err == nil {
		t.Fatalf("expected M5 compatibility check to reject AllowPrivate mismatch")
	} else if code, ok := serr.CodeOf(err); !ok || code != serr.CodeDaemonUnavailable {
		t.Fatalf("expected DAEMON_UNAVAILABLE, got %v", err)
	}

	// Unix socket daemon round-trip (Linux/macOS).
	if runtime.GOOS != "windows" {
		uCfg := cfg
		uCfg.ListenAddr = "off"
		uCfg.AuthToken = ""
		uCfg.DaemonIdle = 5 * time.Second
		uHandler := httpapi.NewHandler(st.Service, uCfg, st.Metrics.Handler(), mcpserver.NewStreamableHTTPHandler(mcpSrv), nil)

		dCtx, cancelDaemon := context.WithCancel(context.Background())
		readyCh := make(chan struct{})
		doneCh := make(chan error, 1)
		go func() {
			doneCh <- daemon.Run(dCtx, uCfg, uHandler, func(_ func()) {
				close(readyCh)
			})
		}()
		select {
		case <-readyCh:
		case err := <-doneCh:
			t.Fatalf("daemon exited early: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for Unix daemon")
		}

		uc, err := client.NewUnix(uCfg.SocketPath, "")
		if err != nil {
			t.Fatalf("client.NewUnix: %v", err)
		}
		uEng, err := uc.Engines(context.Background(), engine.VerticalCode)
		if err != nil || len(uEng.Engines) == 0 {
			t.Fatalf("Unix daemon Engines failed: %+v err=%v", uEng, err)
		}
		cancelDaemon()
		if err := <-doneCh; err != nil {
			t.Fatalf("daemon shutdown error: %v", err)
		}
	}
}

func TestParseMemLimitAndCLIWiring(t *testing.T) {
	t.Parallel()
	if got, ok := app.ParseMemLimitForTest("256MiB"); !ok || got != 256<<20 {
		t.Fatalf("expected 256MiB, got %d ok=%t", got, ok)
	}
	if _, ok := app.ParseMemLimitForTest("not-a-size"); ok {
		t.Fatalf("expected invalid mem limit to fail")
	}

	var out, errBuf bytes.Buffer
	code := cli.Run(context.Background(), []string{"version", "--json"}, strings.NewReader(""), &out, &errBuf, app.NewRuntime())
	if code != cli.ExitOK || !strings.Contains(out.String(), `"version"`) {
		t.Fatalf("cli version --json failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
}

func TestBuildLocalStackAllowsPaidBYOKWithoutAuthToken(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.ListenAddr = "127.0.0.1:4244"
	cfg.AuthToken = ""
	cfg.Credentials.ExaAPIKey = "exa-dummy"
	cfg.Credentials.Sources = map[string]string{"exa": "env"}

	st, err := app.BuildLocalStack(t.Context(), cfg, app.WithHTTPDoer(mockUpstreamDoer()))
	if err != nil {
		t.Fatalf("BuildLocalStack should allow paid BYOK without TCP auth token: %v", err)
	}
	st.Close()

	rt := app.NewRuntime()
	if err := rt.RunServe(t.Context(), cfg, 0); err == nil {
		t.Fatal("RunServe should still reject paid BYOK on TCP without auth token")
	}
}

func TestRunServeReapsExpiredSpillDirOnStartup(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket RunServe test")
	}

	dir := t.TempDir()
	spillRoot := filepath.Join(dir, "spill")
	oldBatch := filepath.Join(spillRoot, "batch-20200101T000000Z-deadbeef")
	freshBatch := filepath.Join(spillRoot, "batch-20990101T000000Z-cafebabe")
	for _, d := range []string{oldBatch, freshBatch} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "001-q.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	expiredTime := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(oldBatch, expiredTime, expiredTime); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.ListenAddr = "off"
	cfg.SocketPath = filepath.Join(shortSocketDir(t), "reap.sock")
	cfg.SpillDir = spillRoot
	cfg.SpillRetention = 24 * time.Hour
	cfg.UpdateCheckEnv = "off"
	cfg.MarginaliaPublic = false // the mock upstream does not serve Marginalia

	rt := &app.Runtime{LogOut: &bytes.Buffer{}}
	errCh := make(chan error, 1)
	go func() {
		errCh <- rt.RunServe(t.Context(), cfg, 80*time.Millisecond)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("RunServe error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunServe did not exit after idle timeout")
	}

	if _, err := os.Stat(oldBatch); !os.IsNotExist(err) {
		t.Fatalf("expected expired spill dir %s to be reaped, stat err=%v", oldBatch, err)
	}
	if _, err := os.Stat(freshBatch); err != nil {
		t.Fatalf("expected fresh spill dir %s to be preserved: %v", freshBatch, err)
	}
}

type cancelRecordingDoer struct {
	startedOnce   sync.Once
	startedCh     chan struct{}
	calls         atomic.Int32
	canceled      atomic.Bool
	completedNano atomic.Int64
	closed        atomic.Bool
	closedNano    atomic.Int64
	ctxErr        atomic.Value
}

func (d *cancelRecordingDoer) Do(ctx context.Context, _ engine.HTTPRequest) (engine.HTTPResponse, error) {
	d.calls.Add(1)
	d.startedOnce.Do(func() { close(d.startedCh) })
	<-ctx.Done()
	if errors.Is(ctx.Err(), context.Canceled) {
		d.canceled.Store(true)
	}
	d.ctxErr.Store(ctx.Err())
	d.completedNano.Store(time.Now().UnixNano())
	return engine.HTTPResponse{}, ctx.Err()
}

func (d *cancelRecordingDoer) Close() error {
	d.closed.Store(true)
	d.closedNano.Store(time.Now().UnixNano())
	return nil
}

func TestRunMCPStandaloneCleansUpOnImmediateEOF(t *testing.T) {
	dir := t.TempDir()
	cfgHome := filepath.Join(dir, "cfg")
	if err := os.MkdirAll(filepath.Join(cfgHome, "webtile", "search"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("WEBTILE_SEARCH_UPDATE_CHECK", "on")

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()

	origStdin := os.Stdin
	origStdout := os.Stdout
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		_ = pr.Close()
		t.Fatal(err)
	}
	os.Stdin = pr
	os.Stdout = devNull
	defer func() {
		os.Stdin = origStdin
		os.Stdout = origStdout
		_ = pr.Close()
		_ = devNull.Close()
	}()

	cfg := config.Default()
	cfg.ListenAddr = "off"
	cfg.UpdateCheckEnv = "on"
	cfg.SpillDir = filepath.Join(dir, "spill")

	stub := &cancelRecordingDoer{startedCh: make(chan struct{})}
	var logBuf bytes.Buffer
	rt := app.NewRuntimeWithOptions(
		app.WithRuntimeHTTPDoer(stub),
		app.WithRuntimeUpdateStatePath(filepath.Join(cfgHome, "webtile", "search", "update-check.json")),
	)
	rt.LogOut = &logBuf

	runErr := rt.RunMCP(t.Context(), cfg, true)
	returnedNano := time.Now().UnixNano()
	if runErr != nil {
		t.Fatalf("RunMCP returned unexpected error on immediate EOF: %v", runErr)
	}
	if stub.calls.Load() < 1 {
		t.Fatalf("expected injected HTTPDoer to be invoked by Notifier.Check, got %d calls", stub.calls.Load())
	}
	if !stub.canceled.Load() {
		t.Fatalf("expected Notifier.Check context to be canceled (ctx.Err=%v)", stub.ctxErr.Load())
	}
	completed := stub.completedNano.Load()
	if completed == 0 || completed > returnedNano {
		t.Fatalf("expected Notifier.Check to complete before RunMCP returned (completed=%d returned=%d)", completed, returnedNano)
	}
	if !stub.closed.Load() {
		t.Fatalf("expected st.Close() to run before RunMCP returned")
	}
	closed := stub.closedNano.Load()
	if closed < completed || closed > returnedNano {
		t.Fatalf("expected st.Close() to run after Notifier.Check completed and before RunMCP returned (completed=%d closed=%d returned=%d)",
			completed, closed, returnedNano)
	}
}
