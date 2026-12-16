package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/setup"
)

type fakeService struct {
	searchFn  func(ctx context.Context, q engine.Query) (engine.SearchResult, error)
	batchFn   func(ctx context.Context, req engine.BatchRequest) (engine.BatchResult, error)
	lookupFn  func(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error)
	enginesFn func(ctx context.Context, vertical engine.Vertical) (engine.EnginesResult, error)
}

func (f *fakeService) Search(ctx context.Context, q engine.Query) (engine.SearchResult, error) {
	return f.searchFn(ctx, q)
}
func (f *fakeService) SearchBatch(ctx context.Context, req engine.BatchRequest) (engine.BatchResult, error) {
	return f.batchFn(ctx, req)
}
func (f *fakeService) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	return f.lookupFn(ctx, req)
}
func (f *fakeService) Engines(ctx context.Context, v engine.Vertical) (engine.EnginesResult, error) {
	return f.enginesFn(ctx, v)
}
func (f *fakeService) Readiness(context.Context) engine.ReadinessInfo {
	return engine.ReadinessInfo{Ready: true}
}

type fakeRuntime struct {
	svc             engine.Service
	getServiceFn    func(ctx context.Context, cfg config.Config, standalone bool) (engine.Service, func(), error)
	runServeFn      func(ctx context.Context, cfg config.Config, idle time.Duration) error
	runMCPFn        func(ctx context.Context, cfg config.Config, standalone bool) error
	egressStatusFn  func(ctx context.Context, cfg config.Config) (engine.EgressStatus, error)
	dupWGKeysFn     func(configBaseDir string) ([]string, error)
	httpDoerFn      func(cfg config.Config) (engine.HTTPDoer, func(), error)
	lastStandalone  bool
	lastServeConfig config.Config
	lastMCPConfig   config.Config
}

func (f *fakeRuntime) GetService(ctx context.Context, cfg config.Config, standalone bool) (engine.Service, func(), error) {
	f.lastStandalone = standalone
	if f.getServiceFn != nil {
		return f.getServiceFn(ctx, cfg, standalone)
	}
	return f.svc, func() {}, nil
}

func (f *fakeRuntime) RunServe(ctx context.Context, cfg config.Config, idle time.Duration) error {
	f.lastServeConfig = cfg
	if f.runServeFn != nil {
		return f.runServeFn(ctx, cfg, idle)
	}
	return nil
}

func (f *fakeRuntime) RunMCP(ctx context.Context, cfg config.Config, standalone bool) error {
	f.lastMCPConfig = cfg
	f.lastStandalone = standalone
	if f.runMCPFn != nil {
		return f.runMCPFn(ctx, cfg, standalone)
	}
	return nil
}

func (f *fakeRuntime) EgressStatus(ctx context.Context, cfg config.Config) (engine.EgressStatus, error) {
	if f.egressStatusFn != nil {
		return f.egressStatusFn(ctx, cfg)
	}
	return engine.EgressStatus{Mode: string(cfg.Egress), Healthy: true}, nil
}

func (f *fakeRuntime) DuplicateWGKeys(dir string) ([]string, error) {
	if f.dupWGKeysFn != nil {
		return f.dupWGKeysFn(dir)
	}
	return nil, nil
}

func (f *fakeRuntime) HTTPDoer(cfg config.Config) (engine.HTTPDoer, func(), error) {
	if f.httpDoerFn != nil {
		return f.httpDoerFn(cfg)
	}
	return nil, nil, errors.New("no HTTPDoer")
}

type stubDoer struct {
	fn func(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error)
}

func (s stubDoer) Do(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
	return s.fn(ctx, req)
}

func TestSearchAndExitCodes(t *testing.T) {
	t.Parallel()
	var gotQuery engine.Query
	rt := &fakeRuntime{
		svc: &fakeService{
			searchFn: func(_ context.Context, q engine.Query) (engine.SearchResult, error) {
				gotQuery = q
				if q.Query == "unavailable" {
					return engine.SearchResult{Status: engine.VerdictUnavailable, Query: q.Query}, nil
				}
				return engine.SearchResult{
					Status: engine.VerdictPartial,
					Query:  q.Query,
					Routing: engine.RoutingInfo{
						RequestedVertical: q.Vertical,
						ResolvedVertical:  q.Vertical,
					},
					Results: []engine.ResultItem{
						{
							Rank:    1,
							Title:   "Go Specs",
							URL:     "https://go.dev/ref/spec",
							Snippet: "Language spec",
							Sources: []engine.SourceAttribution{{Engine: "gopkg", Tier: engine.TierA, Rank: 1}},
						},
					},
				}, nil
			},
		},
	}

	var out, errOut bytes.Buffer
	code := Run(context.Background(), []string{
		"search",
		"--vertical", "code",
		"--max-results", "5",
		"--include-domain", "go.dev,pkg.go.dev",
		"--exclude-engine", "gdelt",
		"--timeout", "5s",
		"--standalone",
		"--json",
		"golang generics",
	}, nil, &out, &errOut, rt)
	if code != ExitOK {
		t.Fatalf("search partial = %d, stderr=%s", code, errOut.String())
	}
	if !rt.lastStandalone || gotQuery.Vertical != engine.VerticalCode || gotQuery.MaxResults != 5 || gotQuery.TimeoutMs != 5000 {
		t.Fatalf("unexpected query/standalone: standalone=%v q=%+v", rt.lastStandalone, gotQuery)
	}
	if len(gotQuery.IncludeDomains) != 2 || len(gotQuery.ExcludeEngines) != 1 {
		t.Fatalf("unexpected filters: %+v", gotQuery)
	}

	// Stdin query with "-".
	out.Reset()
	code = Run(context.Background(), []string{"search", "-"}, strings.NewReader("stdin query\n"), &out, &errOut, rt)
	if code != ExitOK || gotQuery.Query != "stdin query" {
		t.Fatalf("stdin search = %d q=%q", code, gotQuery.Query)
	}

	// Unavailable returns exit 1.
	out.Reset()
	code = Run(context.Background(), []string{"search", "--json", "unavailable"}, nil, &out, &errOut, rt)
	if code != ExitFailure {
		t.Fatalf("unavailable search = %d, want 1", code)
	}

	// Validation error returns exit 2.
	code = Run(context.Background(), []string{"search", "--vertical", "bogus", "hi"}, nil, &out, &errOut, rt)
	if code != ExitUsage {
		t.Fatalf("invalid vertical = %d, want 2", code)
	}
	code = Run(context.Background(), []string{"search", "--engine", "ddg", "--exclude-engine", "ddg", "hi"}, nil, &out, &errOut, rt)
	if code != ExitUsage {
		t.Fatalf("contradictory engine lists = %d, want 2", code)
	}
	code = Run(context.Background(), []string{"search"}, nil, &out, &errOut, rt)
	if code != ExitUsage {
		t.Fatalf("missing query = %d, want 2", code)
	}
}

func TestSearchBatchAndLookupAndEngines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	batchFile := filepath.Join(dir, "queries.json")
	if err := os.WriteFile(batchFile, []byte(`{"queries":[{"query":"first"},{"query":"second"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotBatch engine.BatchRequest
	var gotLookup engine.LookupRequest
	rt := &fakeRuntime{
		svc: &fakeService{
			batchFn: func(_ context.Context, req engine.BatchRequest) (engine.BatchResult, error) {
				gotBatch = req
				return engine.BatchResult{Succeeded: 2}, nil
			},
			lookupFn: func(_ context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
				gotLookup = req
				if req.Target == "missing-pkg" {
					return engine.LookupResult{Status: engine.LookupStatusUnavailable, Kind: req.Kind, Target: req.Target}, nil
				}
				return engine.LookupResult{Status: engine.LookupStatusOK, Kind: req.Kind, Target: req.Target, Title: req.Target}, nil
			},
			enginesFn: func(_ context.Context, v engine.Vertical) (engine.EnginesResult, error) {
				return engine.EnginesResult{
					Version:  "v0.1.0",
					Siblings: engine.SiblingStatus{ScrapeDetected: true, TrackDetected: true},
					Engines: []engine.Info{
						{ID: "github", Tier: engine.TierA, Verticals: []engine.Vertical{v}, Enabled: true, CircuitState: "closed"},
					},
				}, nil
			},
		},
	}

	var out, errOut bytes.Buffer
	code := Run(context.Background(), []string{"search", "--batch", batchFile, "--spill", "--json"}, nil, &out, &errOut, rt)
	if code != ExitOK || len(gotBatch.Queries) != 2 || gotBatch.SpillToFiles == nil || !*gotBatch.SpillToFiles {
		t.Fatalf("batch search = %d req=%+v err=%s", code, gotBatch, errOut.String())
	}

	out.Reset()
	code = Run(context.Background(), []string{"lookup", "--ecosystem", "npm", "package", "zod"}, nil, &out, &errOut, rt)
	if code != ExitOK || gotLookup.Ecosystem != "npm" || gotLookup.Target != "zod" {
		t.Fatalf("lookup = %d req=%+v err=%s", code, gotLookup, errOut.String())
	}

	code = Run(context.Background(), []string{"lookup", "--ecosystem", "npm", "package", "missing-pkg"}, nil, &out, &errOut, rt)
	if code != ExitFailure {
		t.Fatalf("lookup unavailable = %d, want 1", code)
	}

	code = Run(context.Background(), []string{"lookup", "--ecosystem", "npm", "package", "pypi:requests"}, nil, &out, &errOut, rt)
	if code != ExitUsage {
		t.Fatalf("lookup conflicting ecosystem = %d, want 2", code)
	}

	out.Reset()
	code = Run(context.Background(), []string{"engines", "--vertical", "code", "--json"}, nil, &out, &errOut, rt)
	if code != ExitOK || !strings.Contains(out.String(), `"github"`) || !strings.Contains(out.String(), `"trackDetected": true`) {
		t.Fatalf("engines = %d out=%s err=%s", code, out.String(), errOut.String())
	}
	out.Reset()
	code = Run(context.Background(), []string{"engines", "--vertical", "code"}, nil, &out, &errOut, rt)
	if code != ExitOK || !strings.Contains(out.String(), "siblings: scrape=true focus=false track=true") {
		t.Fatalf("engines text = %d out=%s err=%s", code, out.String(), errOut.String())
	}

	// Single-dash -standalone flag must work cleanly on engines and surface cooldowns + DDG hint.
	rtCooled := &fakeRuntime{
		svc: &fakeService{
			enginesFn: func(_ context.Context, _ engine.Vertical) (engine.EnginesResult, error) {
				return engine.EnginesResult{
					Version: "0.1.2",
					Engines: []engine.Info{
						{ID: "ddg", Tier: engine.TierB, Verticals: []engine.Vertical{engine.VerticalWeb}, Enabled: true, CircuitState: "open", CooldownRemainingMs: 180_000},
						{ID: "searxng", Tier: engine.TierC, Verticals: []engine.Vertical{engine.VerticalWeb}, Enabled: false, CircuitState: "closed"},
					},
				}, nil
			},
		},
	}
	out.Reset()
	errOut.Reset()
	code = Run(context.Background(), []string{"engines", "-standalone"}, nil, &out, &errOut, rtCooled)
	if code != ExitOK || !rtCooled.lastStandalone {
		t.Fatalf("engines -standalone = %d standalone=%v err=%s", code, rtCooled.lastStandalone, errOut.String())
	}
	if !strings.Contains(out.String(), "cooldown=3m0s") || !strings.Contains(out.String(), "webtile-search searxng init") || !strings.Contains(out.String(), "WEBTILE_SEARCH_SEARXNG_URL") {
		t.Fatalf("engines text missing cooldown or searxng hint:\n%s", out.String())
	}
}

func TestServeMCPVersionAndEgress(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	wgPath := filepath.Join(dir, "wg.conf")
	rt := &fakeRuntime{}
	var out, errOut bytes.Buffer

	if code := Run(context.Background(), []string{"serve", "--listen", "127.0.0.1:4244", "--cache-mb", "32"}, nil, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("serve = %d: %s", code, errOut.String())
	}
	if rt.lastServeConfig.CacheMB != 32 {
		t.Fatalf("serve CacheMB = %d", rt.lastServeConfig.CacheMB)
	}

	// Non-loopback without auth-token fails with ExitUsage.
	if code := Run(context.Background(), []string{"serve", "--listen", "0.0.0.0:4244"}, nil, &out, &errOut, rt); code != ExitUsage {
		t.Fatalf("non-loopback serve without auth = %d, want 2", code)
	}

	if code := Run(context.Background(), []string{"mcp", "--standalone"}, nil, &out, &errOut, rt); code != ExitOK || !rt.lastStandalone {
		t.Fatalf("mcp = %d standalone=%v: %s", code, rt.lastStandalone, errOut.String())
	}

	if code := Run(context.Background(), []string{"egress", "init", "--wg-config", wgPath}, nil, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("egress init = %d: %s", code, errOut.String())
	}
	if _, err := os.Stat(wgPath); err != nil {
		t.Fatalf("egress init missing wg.conf: %v", err)
	}

	if code := Run(context.Background(), []string{"egress", "status", "--json"}, nil, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("egress status = %d: %s", code, errOut.String())
	}

	if code := Run(context.Background(), []string{"egress", "test"}, nil, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("egress test = %d: %s", code, errOut.String())
	}

	out.Reset()
	if code := Run(context.Background(), []string{"version", "--json"}, nil, &out, &errOut, rt); code != ExitOK || !strings.Contains(out.String(), `"goVersion"`) {
		t.Fatalf("version --json = %d out=%s", code, out.String())
	}
}

func TestDoctorDuplicateWGKeysNoSecretsAndFreeOnlyHints_M7_D1(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cfgBase := filepath.Join(root, "cfg")
	searchDir := filepath.Join(cfgBase, "webtile", "search")
	scrapeDir := filepath.Join(cfgBase, "webtile", "scrape")
	for _, d := range []string{searchDir, scrapeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	sharedKey := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	wgContent := "[Interface]\nPrivateKey = " + sharedKey + "\n"
	if err := os.WriteFile(filepath.Join(searchDir, "wg.conf"), []byte(wgContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scrapeDir, "wg.conf"), []byte(wgContent), 0o600); err != nil {
		t.Fatal(err)
	}

	const secretCred = "sample-test-pat-12345" //nolint:gosec // intentional test sentinel to assert no leakage
	credPath := filepath.Join(searchDir, "credentials.toml")
	if err := os.WriteFile(credPath, []byte("github_token = \""+secretCred+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	host := doctorHost{
		userConfigDir: func() (string, error) { return cfgBase, nil },
		lookPath: func(bin string) (string, error) {
			if bin == "webtile-scrape" {
				return "/usr/local/bin/webtile-scrape", nil
			}
			if bin == "webtile-track" {
				return "/usr/local/bin/webtile-track", nil
			}
			return "", exec.ErrNotFound
		},
		setupEnv: func() setup.Env {
			return setup.Env{
				Home:          filepath.Join(root, "home"),
				UserConfigDir: func() (string, error) { return cfgBase, nil },
				UserCacheDir:  func() (string, error) { return filepath.Join(root, "cache"), nil },
				LookPath:      func(string) (string, error) { return "", exec.ErrNotFound },
				Executable:    func() (string, error) { return "/usr/local/bin/webtile-search", nil },
			}
		},
		loadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.CredentialsPath = credPath
			creds, err := config.LoadCredentialsFile(credPath)
			if err != nil {
				return cfg, err
			}
			cfg.Credentials = creds
			return cfg, nil
		},
	}

	var out, errOut bytes.Buffer
	code := executeDoctor(context.Background(), []string{"--json"}, host, &out, &errOut, &fakeRuntime{})
	if code != ExitOK {
		t.Fatalf("doctor = %d: %s\n%s", code, errOut.String(), out.String())
	}

	body := out.String()
	// Must NEVER print secret values!
	if strings.Contains(body, secretCred) || strings.Contains(body, sharedKey) {
		t.Fatalf("doctor leaked secret material in output:\n%s", body)
	}
	// Must NEVER contain paid API hints (D1)!
	for _, paid := range []string{"kagi", "exa", "tavily", "serper", "brave_api", "parallel"} {
		if strings.Contains(strings.ToLower(body), paid) {
			t.Fatalf("doctor output contains paid API hint %q (violates D1):\n%s", paid, body)
		}
	}

	var rep doctorReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal doctor JSON: %v", err)
	}
	if !rep.Siblings.ScrapeFound || rep.Siblings.FocusFound || !rep.Siblings.TrackFound || rep.Siblings.TrackPath != "/usr/local/bin/webtile-track" {
		t.Fatalf("unexpected siblings: %+v", rep.Siblings)
	}
	if len(rep.Egress.DuplicateKeyPaths) != 2 || rep.Egress.DuplicateWarning == "" {
		t.Fatalf("expected M7 duplicate WG key warning, got %+v", rep.Egress)
	}
	if len(rep.Credentials.Keys) != 1 || rep.Credentials.Keys[0] != "github" {
		t.Fatalf("expected credentials key name github, got %+v", rep.Credentials)
	}
	if len(rep.Hints) == 0 || !strings.Contains(strings.Join(rep.Hints, " "), "SearXNG") {
		t.Fatalf("expected D1 free-only SearXNG/Marginalia hints, got %v", rep.Hints)
	}

	// Bad permissions on credentials.toml fails doctor on Unix.
	if runtime.GOOS != "windows" {
		if err := os.Chmod(credPath, 0o644); err != nil { //nolint:gosec // intentional test permission check
			t.Fatal(err)
		}
		out.Reset()
		code = executeDoctor(context.Background(), nil, host, &out, &errOut, &fakeRuntime{})
		if code != ExitFailure {
			t.Fatalf("doctor with 0644 credentials = %d, want ExitFailure", code)
		}
	}
}

func TestUpdateCheckAndDryRun(t *testing.T) {
	t.Parallel()
	relJSON := `{"tag_name":"v0.2.0","assets":[{"name":"webtile-search_0.2.0_` + runtime.GOOS + `_` + runtime.GOARCH + `.tar.gz","browser_download_url":"https://github.com/webtile-oss/search/releases/download/v0.2.0/a.tar.gz"},{"name":"checksums.txt","browser_download_url":"https://github.com/webtile-oss/search/releases/download/v0.2.0/checksums.txt"}]}`
	if runtime.GOOS == "windows" {
		relJSON = `{"tag_name":"v0.2.0","assets":[{"name":"webtile-search_0.2.0_windows_` + runtime.GOARCH + `.zip","browser_download_url":"https://github.com/webtile-oss/search/releases/download/v0.2.0/a.zip"},{"name":"checksums.txt","browser_download_url":"https://github.com/webtile-oss/search/releases/download/v0.2.0/checksums.txt"}]}`
	}
	rt := &fakeRuntime{
		httpDoerFn: func(config.Config) (engine.HTTPDoer, func(), error) {
			return stubDoer{fn: func(_ context.Context, _ engine.HTTPRequest) (engine.HTTPResponse, error) {
				return engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(relJSON)}, nil
			}}, func() {}, nil
		},
	}

	var out, errOut bytes.Buffer
	if code := Run(context.Background(), []string{"update", "--check", "--json"}, nil, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("update --check = %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), `"v0.2.0"`) {
		t.Fatalf("update --check output missing v0.2.0: %s", out.String())
	}

	out.Reset()
	if code := Run(context.Background(), []string{"update", "--dry-run"}, nil, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("update --dry-run = %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "dry run:") {
		t.Fatalf("update --dry-run output unexpected: %s", out.String())
	}
}

func TestPaidBYOKAllowsNonTCPCommandsAndDoctorWarns(t *testing.T) {
	dir := t.TempDir()
	cfgBase := filepath.Join(dir, "cfg")
	searchDir := filepath.Join(cfgBase, "webtile", "search")
	if err := os.MkdirAll(searchDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", cfgBase)
	t.Setenv("WEBTILE_SEARCH_EXA_API_KEY", "dummy-exa-key")
	t.Setenv("WEBTILE_SEARCH_AUTH_TOKEN", "")

	rt := &fakeRuntime{
		svc: &fakeService{
			searchFn: func(_ context.Context, q engine.Query) (engine.SearchResult, error) {
				return engine.SearchResult{Status: engine.VerdictOK, Query: q.Query}, nil
			},
			lookupFn: func(_ context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
				return engine.LookupResult{Status: engine.LookupStatusOK, Kind: req.Kind, Target: req.Target}, nil
			},
			enginesFn: func(_ context.Context, _ engine.Vertical) (engine.EnginesResult, error) {
				return engine.EnginesResult{Version: "0.2.0"}, nil
			},
		},
	}

	var out, errOut bytes.Buffer
	if code := Run(t.Context(), []string{"engines", "--standalone", "--json"}, nil, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("engines --standalone = %d: %s", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := Run(t.Context(), []string{"search", "--standalone", "--json", "golang"}, nil, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("search --standalone = %d: %s", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := Run(t.Context(), []string{"lookup", "--standalone", "--ecosystem", "npm", "package", "vite"}, nil, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("lookup --standalone = %d: %s", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := Run(t.Context(), []string{"egress", "status", "--json"}, nil, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("egress status = %d: %s", code, errOut.String())
	}

	host := doctorHost{
		userConfigDir: func() (string, error) { return cfgBase, nil },
		lookPath:      func(string) (string, error) { return "", exec.ErrNotFound },
		setupEnv: func() setup.Env {
			return setup.Env{
				Home:          filepath.Join(dir, "home"),
				UserConfigDir: func() (string, error) { return cfgBase, nil },
				UserCacheDir:  func() (string, error) { return filepath.Join(dir, "cache"), nil },
				LookPath:      func(string) (string, error) { return "", exec.ErrNotFound },
				Executable:    func() (string, error) { return "/usr/local/bin/webtile-search", nil },
			}
		},
		loadConfig: config.LoadFromEnv,
	}
	out.Reset()
	errOut.Reset()
	if code := executeDoctor(t.Context(), nil, host, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("doctor with paid BYOK = %d, want 0; out=%s err=%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "WARN config: TCP serve requires --auth-token") {
		t.Fatalf("expected WARN config in doctor output, got:\n%s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if code := Run(t.Context(), []string{"serve", "--listen", "127.0.0.1:4244"}, nil, &out, &errOut, rt); code != ExitUsage {
		t.Fatalf("serve without auth token = %d, want ExitUsage (2); err=%s", code, errOut.String())
	}
}

func TestDoctorDistinctWGPrivateKeysSharedPeerNoWarningAndSearXNGPinnedIP(t *testing.T) {
	root := t.TempDir()
	cfgBase := filepath.Join(root, "cfg")
	searchDir := filepath.Join(cfgBase, "webtile", "search")
	scrapeDir := filepath.Join(cfgBase, "webtile", "scrape")
	for _, d := range []string{searchDir, scrapeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	privA := base64.StdEncoding.EncodeToString([]byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	privB := base64.StdEncoding.EncodeToString([]byte("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"))
	sharedPeerPub := base64.StdEncoding.EncodeToString([]byte("pppppppppppppppppppppppppppppppp"))

	for path, priv := range map[string]string{
		filepath.Join(searchDir, "wg.conf"): privA,
		filepath.Join(scrapeDir, "wg.conf"): privB,
	} {
		content := "[Interface]\nPrivateKey = " + priv + "\nAddress = 10.0.0.2/32\nDNS = 1.1.1.1\n\n[Peer]\nPublicKey = " + sharedPeerPub + "\nEndpoint = 198.51.100.1:51820\nAllowedIPs = 0.0.0.0/0\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("WEBTILE_SEARCH_SEARXNG_URL", "http://127.0.0.1:8888")
	t.Setenv("WEBTILE_SEARCH_CREDENTIALS_FILE", filepath.Join(searchDir, "missing-credentials.toml"))

	host := doctorHost{
		userConfigDir: func() (string, error) { return cfgBase, nil },
		lookPath:      func(string) (string, error) { return "", exec.ErrNotFound },
		setupEnv: func() setup.Env {
			return setup.Env{
				Home:          filepath.Join(root, "home"),
				UserConfigDir: func() (string, error) { return cfgBase, nil },
				UserCacheDir:  func() (string, error) { return filepath.Join(root, "cache"), nil },
				LookPath:      func(string) (string, error) { return "", exec.ErrNotFound },
				Executable:    func() (string, error) { return "/usr/local/bin/webtile-search", nil },
			}
		},
		loadConfig: config.LoadFromEnv,
	}

	var out, errOut bytes.Buffer
	code := executeDoctor(t.Context(), nil, host, &out, &errOut, &fakeRuntime{})
	if code != ExitOK {
		t.Fatalf("doctor text = %d: %s\n%s", code, errOut.String(), out.String())
	}
	if strings.Contains(out.String(), "WARN wireguard") {
		t.Fatalf("unexpected false-positive duplicate WG warning when only Peer PublicKey is shared:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "searxng: host=127.0.0.1 pinned_ips=127.0.0.1") {
		t.Fatalf("expected SearXNG host and pinned IP in doctor text output:\n%s", out.String())
	}

	out.Reset()
	code = executeDoctor(t.Context(), []string{"--json"}, host, &out, &errOut, &fakeRuntime{})
	if code != ExitOK {
		t.Fatalf("doctor json = %d: %s", code, errOut.String())
	}
	var rep doctorReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal doctor JSON: %v", err)
	}
	if len(rep.Egress.DuplicateKeyPaths) != 0 || rep.Egress.DuplicateWarning != "" {
		t.Fatalf("expected 0 duplicate WG keys, got %+v", rep.Egress)
	}
	if rep.SearXNG == nil || !rep.SearXNG.Configured || rep.SearXNG.Host != "127.0.0.1" || len(rep.SearXNG.PinnedIPs) != 1 || rep.SearXNG.PinnedIPs[0] != "127.0.0.1" {
		t.Fatalf("unexpected doctor SearXNG info: %+v", rep.SearXNG)
	}
}

func TestSearchStrictPartialBatchAndInterruptedExitCodes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	batchFile := filepath.Join(dir, "q.json")
	if err := os.WriteFile(batchFile, []byte(`{"queries":[{"query":"one"},{"query":"two"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var batchResp engine.BatchResult
	rt := &fakeRuntime{
		svc: &fakeService{
			searchFn: func(ctx context.Context, q engine.Query) (engine.SearchResult, error) {
				if err := ctx.Err(); err != nil {
					return engine.SearchResult{}, err
				}
				return engine.SearchResult{Status: engine.VerdictPartial, Query: q.Query}, nil
			},
			batchFn: func(_ context.Context, _ engine.BatchRequest) (engine.BatchResult, error) {
				return batchResp, nil
			},
		},
	}

	var out, errOut bytes.Buffer
	// Non-strict partial -> ExitOK (0)
	if code := Run(t.Context(), []string{"search", "hello"}, nil, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("non-strict partial = %d, want 0", code)
	}
	// --strict partial -> ExitPartial (3)
	if code := Run(t.Context(), []string{"search", "--strict", "hello"}, nil, &out, &errOut, rt); code != ExitPartial {
		t.Fatalf("strict partial = %d, want 3", code)
	}

	// Partial batch (some succeeded, some failed) -> ExitPartial (3)
	batchResp = engine.BatchResult{Succeeded: 1, Failed: 1}
	if code := Run(t.Context(), []string{"search", "--batch", batchFile}, nil, &out, &errOut, rt); code != ExitPartial {
		t.Fatalf("partial batch = %d, want 3", code)
	}
	// All-failed batch -> ExitFailure (1)
	batchResp = engine.BatchResult{Failed: 2}
	if code := Run(t.Context(), []string{"search", "--batch", batchFile}, nil, &out, &errOut, rt); code != ExitFailure {
		t.Fatalf("all-failed batch = %d, want 1", code)
	}
	// --strict batch with Partial > 0 -> ExitPartial (3)
	batchResp = engine.BatchResult{Succeeded: 1, Partial: 1}
	if code := Run(t.Context(), []string{"search", "--strict", "--batch", batchFile}, nil, &out, &errOut, rt); code != ExitPartial {
		t.Fatalf("strict partial batch = %d, want 3", code)
	}

	// Signal/context cancellation -> ExitInterrupted (130)
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if code := Run(canceledCtx, []string{"search", "hello"}, nil, &out, &errOut, rt); code != ExitInterrupted {
		t.Fatalf("canceled search = %d, want 130", code)
	}
}

func TestEgressDirectAndWireGuardSubcommands(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	wgPath := filepath.Join(dir, "wg.conf")
	t.Setenv("WEBTILE_SEARCH_CONFIG_FILE", cfgPath)
	t.Setenv("WEBTILE_SEARCH_WG_CONFIG", wgPath)

	var out, errOut bytes.Buffer
	rt := &fakeRuntime{}

	// egress direct writes config.toml
	if code := Run(t.Context(), []string{"egress", "direct"}, nil, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("egress direct = %d: %s", code, errOut.String())
	}
	rawCfg, err := os.ReadFile(cfgPath) //nolint:gosec // test file
	if err != nil || !strings.Contains(string(rawCfg), `egress = "direct"`) {
		t.Fatalf("expected egress = direct in %s, err=%v content=%q", cfgPath, err, string(rawCfg))
	}

	// egress wireguard rejects missing wg.conf
	errOut.Reset()
	if code := Run(t.Context(), []string{"egress", "wireguard"}, nil, &out, &errOut, rt); code != ExitFailure {
		t.Fatalf("egress wireguard missing wg.conf = %d, want ExitFailure (1)", code)
	}

	// egress wireguard rejects bad wg.conf
	if err := os.WriteFile(wgPath, []byte("[Interface]\nPrivateKey = bad\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := Run(t.Context(), []string{"egress", "wireguard"}, nil, &out, &errOut, rt); code != ExitFailure {
		t.Fatalf("egress wireguard bad wg.conf = %d, want ExitFailure (1)", code)
	}

	// Valid 0600 wg.conf succeeds and writes egress = "wireguard"
	priv := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	pub := base64.StdEncoding.EncodeToString([]byte("fedcba9876543210fedcba9876543210"))
	validWG := "[Interface]\nPrivateKey = " + priv + "\nAddress = 10.66.66.2/32\nDNS = 1.1.1.1\n\n[Peer]\nPublicKey = " + pub + "\nEndpoint = 198.51.100.1:51820\nAllowedIPs = 0.0.0.0/0\n"
	if err := os.WriteFile(wgPath, []byte(validWG), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := Run(t.Context(), []string{"egress", "wireguard"}, nil, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("egress wireguard valid = %d: %s", code, errOut.String())
	}
	rawCfg, err = os.ReadFile(cfgPath) //nolint:gosec // test file
	if err != nil || !strings.Contains(string(rawCfg), `egress = "wireguard"`) {
		t.Fatalf("expected egress = wireguard in %s, err=%v content=%q", cfgPath, err, string(rawCfg))
	}
}

func TestBatchInputTrailingJSONOversizedAndEngineValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	trailingObj := filepath.Join(dir, "trailing_obj.json")
	if err := os.WriteFile(trailingObj, []byte(`{"queries":[{"query":"go"}]}{"extra":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readBatchInput(trailingObj, nil); err == nil {
		t.Fatal("expected readBatchInput to reject trailing JSON object")
	}

	trailingArr := filepath.Join(dir, "trailing_arr.json")
	if err := os.WriteFile(trailingArr, []byte(`[{"query":"go"}]["extra"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readBatchInput(trailingArr, nil); err == nil {
		t.Fatal("expected readBatchInput to reject trailing JSON array")
	}

	oversized := filepath.Join(dir, "oversized.txt")
	if err := os.WriteFile(oversized, bytes.Repeat([]byte("a"), maxBatchInputBytes+10), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readBatchInput(oversized, nil); err == nil {
		t.Fatal("expected readBatchInput to reject >1 MiB file")
	}

	badEngines := filepath.Join(dir, "bad_engines.json")
	if err := os.WriteFile(badEngines, []byte(`{"queries":[{"query":"go","includeEngines":["ddg"],"excludeEngines":["ddg"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := Run(t.Context(), []string{"search", "--batch", badEngines}, nil, &out, &errOut, &fakeRuntime{}); code != ExitUsage {
		t.Fatalf("contradictory batch item engines = %d, want ExitUsage (2)", code)
	}
}

type failOnLookupResolver struct {
	t *testing.T
}

func (f failOnLookupResolver) LookupNetIP(_ context.Context, _ string, host string) ([]netip.Addr, error) {
	f.t.Errorf("host resolver must not be called for %q under WireGuard egress", host)
	return nil, errors.New("unexpected host DNS lookup")
}

func TestDoctorWireGuardSearXNGDefersHostnameResolution(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cfgBase := filepath.Join(root, "cfg")
	host := doctorHost{
		userConfigDir: func() (string, error) { return cfgBase, nil },
		lookPath:      func(string) (string, error) { return "", exec.ErrNotFound },
		setupEnv: func() setup.Env {
			return setup.Env{
				Home:          filepath.Join(root, "home"),
				UserConfigDir: func() (string, error) { return cfgBase, nil },
				UserCacheDir:  func() (string, error) { return filepath.Join(root, "cache"), nil },
				LookPath:      func(string) (string, error) { return "", exec.ErrNotFound },
				Executable:    func() (string, error) { return "/usr/local/bin/webtile-search", nil },
			}
		},
		loadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Egress = config.EgressWireGuard
			cfg.Credentials.SearXNGURL = "https://searx.internal.example"
			cfg.Credentials.Sources = map[string]string{"searxng": "env"}
			return cfg, nil
		},
		resolver: failOnLookupResolver{t: t},
	}

	var out, errOut bytes.Buffer
	code := executeDoctor(t.Context(), nil, host, &out, &errOut, &fakeRuntime{})
	if code != ExitOK {
		t.Fatalf("doctor = %d: %s\n%s", code, errOut.String(), out.String())
	}
	want := "OK searxng: host=searx.internal.example pinned_ips=deferred (resolved via WireGuard tunnel at runtime)"
	if !strings.Contains(out.String(), want) {
		t.Fatalf("expected %q in doctor output, got:\n%s", want, out.String())
	}
}

func TestSearchStdinRespectsContextCancellation(t *testing.T) {
	t.Parallel()
	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
		_ = pr.Close()
	})

	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(25*time.Millisecond, cancel)

	rt := &fakeRuntime{
		svc: &fakeService{
			searchFn: func(_ context.Context, q engine.Query) (engine.SearchResult, error) {
				t.Errorf("service.Search should not be called on canceled stdin read: %+v", q)
				return engine.SearchResult{}, nil
			},
		},
	}

	var out, errOut bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, []string{"search", "-"}, pr, &out, &errOut, rt)
	}()

	select {
	case code := <-done:
		if code != ExitInterrupted {
			t.Fatalf("canceled stdin search = %d, want ExitInterrupted (130); stderr=%s", code, errOut.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("search - hung instead of returning ExitInterrupted on canceled context")
	}
}
