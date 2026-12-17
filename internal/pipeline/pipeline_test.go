package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/cache"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/scheduler"
	"github.com/webtile-oss/search/internal/serr"
	"github.com/webtile-oss/search/internal/urlnorm"
)

type fakeEngine struct {
	id        string
	tier      engine.Tier
	verticals []engine.Vertical
	searchOK  bool
	enabled   bool
	searchFn  func(ctx context.Context, q engine.Query) engine.Response
}

func (f *fakeEngine) ID() string                   { return f.id }
func (f *fakeEngine) Tier() engine.Tier            { return f.tier }
func (f *fakeEngine) Verticals() []engine.Vertical { return f.verticals }
func (f *fakeEngine) SupportsSearch() bool         { return f.searchOK }
func (f *fakeEngine) Enabled() bool                { return f.enabled }
func (f *fakeEngine) RequiresKey() bool            { return false }
func (f *fakeEngine) KeyConfigured() bool          { return false }
func (f *fakeEngine) KeySource() string            { return "none" }
func (f *fakeEngine) DefaultLicense() string       { return "" }
func (f *fakeEngine) RateLimitDesc() string        { return "1/s" }
func (f *fakeEngine) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 2, RequestsPerSecond: 5, Burst: 5}
}
func (f *fakeEngine) Search(ctx context.Context, q engine.Query) engine.Response {
	if f.searchFn != nil {
		return f.searchFn(ctx, q)
	}
	return engine.Response{Status: engine.StatusEmpty}
}

type fakeLookupEngine struct {
	fakeEngine
	kinds    []engine.LookupKind
	lookupFn func(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error)
}

func (f *fakeLookupEngine) LookupKinds() []engine.LookupKind { return f.kinds }
func (f *fakeLookupEngine) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	return f.lookupFn(ctx, req)
}

type fakeNorm struct{}

func (fakeNorm) Normalize(raw string) (engine.NormalizedURL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return engine.NormalizedURL{}, err
	}
	h := strings.ToLower(u.Hostname())
	return engine.NormalizedURL{
		Canonical:   u.String(),
		CanonicalID: h + u.EscapedPath(),
		Domain:      h,
	}, nil
}

type cacheEntry struct {
	val any
	ttl time.Duration
}

type fakeCache struct {
	mu   sync.Mutex
	data map[string]cacheEntry
}

func newFakeCache() *fakeCache {
	return &fakeCache{data: make(map[string]cacheEntry)}
}

func (c *fakeCache) Get(key string) (any, time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.data[key]
	if !ok {
		return nil, 0, false
	}
	return e.val, 5 * time.Millisecond, true
}

func (c *fakeCache) Set(key string, val any, ttl time.Duration, _ int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data[key] = cacheEntry{val: val, ttl: ttl}
}

func (c *fakeCache) Stats() engine.CacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return engine.CacheStats{Enabled: true, Entries: len(c.data)}
}

type fakeScheduler struct {
	mu       sync.Mutex
	allowMap map[string]bool
	circuits map[string]engine.CircuitInfo
	outcomes []engine.Status
}

func newFakeScheduler() *fakeScheduler {
	return &fakeScheduler{
		allowMap: make(map[string]bool),
		circuits: make(map[string]engine.CircuitInfo),
	}
}

func (s *fakeScheduler) RegisterPolicy(string, engine.RateLimitPolicy) {}
func (s *fakeScheduler) Acquire(context.Context, string, engine.Tier) (func(), error) {
	return func() {}, nil
}
func (s *fakeScheduler) Allow(id string) (bool, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.allowMap[id]; ok && !v {
		return false, 30 * time.Second
	}
	return true, 0
}
func (s *fakeScheduler) RecordOutcome(_ string, status engine.Status, _ time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outcomes = append(s.outcomes, status)
}
func (s *fakeScheduler) Circuit(id string) engine.CircuitInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ci, ok := s.circuits[id]; ok {
		return ci
	}
	return engine.CircuitInfo{State: "closed"}
}
func (s *fakeScheduler) DoSingleflight(ctx context.Context, _ string, fn func(context.Context) (any, error)) (any, error) {
	return fn(ctx)
}

type fakeMetrics struct {
	mu       sync.Mutex
	searches int
	engines  int
	lookups  int
}

func (m *fakeMetrics) RecordSearch(engine.Vertical, engine.Verdict, time.Duration, bool) {
	m.mu.Lock()
	m.searches++
	m.mu.Unlock()
}
func (m *fakeMetrics) RecordEngine(string, engine.Tier, engine.Status, time.Duration) {
	m.mu.Lock()
	m.engines++
	m.mu.Unlock()
}
func (m *fakeMetrics) RecordLookup(engine.LookupKind, engine.LookupStatus, time.Duration, bool) {
	m.mu.Lock()
	m.lookups++
	m.mu.Unlock()
}
func (m *fakeMetrics) RecordCircuitState(string, string) {}

func TestPipelineVerdictsAndCaching(t *testing.T) {
	t.Run("cooldown-skipped replaced by substitute stays VerdictOK", func(t *testing.T) {
		sched := newFakeScheduler()
		sched.allowMap["ddg"] = false
		cache := newFakeCache()
		metrics := &fakeMetrics{}

		ddg := &fakeEngine{id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true}
		mwmbl := &fakeEngine{
			id: "mwmbl", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				return engine.Response{
					Status: engine.StatusOK,
					Hits:   []engine.RawHit{{URL: "https://example.org/ok", Title: "OK"}},
				}
			},
		}

		p := New(config.Default(), []engine.Engine{ddg, mwmbl}, fakeNorm{}, cache, sched, metrics, nil)
		res, err := p.Search(context.Background(), engine.Query{Query: "test query", Vertical: engine.VerticalWeb})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if res.Status != engine.VerdictOK {
			t.Fatalf("Status = %q, want ok (cooldown_skipped must not downgrade to partial)", res.Status)
		}
		if len(res.Results) != 1 || res.CacheHit {
			t.Fatalf("unexpected results/cacheHit: %+v", res)
		}

		// Second call hits RAM cache.
		res2, err := p.Search(context.Background(), engine.Query{Query: "test query", Vertical: engine.VerticalWeb})
		if err != nil {
			t.Fatalf("Search cached error: %v", err)
		}
		if !res2.CacheHit || res2.AgeMs == 0 {
			t.Fatalf("expected cache hit with positive AgeMs, got %+v", res2)
		}
	})

	t.Run("SingleEngineEmpty set when 1 active engine returns empty", func(t *testing.T) {
		ddg := &fakeEngine{
			id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				return engine.Response{Status: engine.StatusEmpty}
			},
		}
		p := New(config.Default(), []engine.Engine{ddg}, fakeNorm{}, newFakeCache(), newFakeScheduler(), &fakeMetrics{}, nil)
		res, err := p.Search(context.Background(), engine.Query{Query: "empty query"})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if res.Status != engine.VerdictOK || !res.SingleEngineEmpty {
			t.Fatalf("expected VerdictOK + SingleEngineEmpty=true, got %+v", res)
		}
	})

	t.Run("VerdictPartial caches <=60s; VerdictUnavailable never caches", func(t *testing.T) {
		cache := newFakeCache()
		var failAll atomic.Bool
		ddg := &fakeEngine{
			id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				if failAll.Load() {
					return engine.Response{Status: engine.StatusBlocked}
				}
				return engine.Response{Status: engine.StatusOK, Hits: []engine.RawHit{{URL: "https://a.example", Title: "A"}}}
			},
		}
		mwmbl := &fakeEngine{
			id: "mwmbl", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				return engine.Response{Status: engine.StatusTimeout}
			},
		}
		cfg := config.Default()
		cfg.CacheTTLWeb = 5 * time.Minute
		p := New(cfg, []engine.Engine{ddg, mwmbl}, fakeNorm{}, cache, newFakeScheduler(), &fakeMetrics{}, nil)

		res, err := p.Search(context.Background(), engine.Query{Query: "partial query"})
		if err != nil || res.Status != engine.VerdictPartial {
			t.Fatalf("expected VerdictPartial, got %+v err=%v", res, err)
		}
		if len(cache.data) != 1 {
			t.Fatalf("expected partial result cached")
		}
		for _, entry := range cache.data {
			if entry.ttl > 60*time.Second {
				t.Fatalf("partial cache TTL = %v, want <= 60s", entry.ttl)
			}
		}

		failAll.Store(true)
		res2, err := p.Search(context.Background(), engine.Query{Query: "unavailable query"})
		if err != nil || res2.Status != engine.VerdictUnavailable {
			t.Fatalf("expected VerdictUnavailable, got %+v err=%v", res2, err)
		}
		if len(cache.data) != 1 {
			t.Fatalf("unavailable result must NEVER be cached (cache len=%d)", len(cache.data))
		}
	})
}

func TestPipelineDocsResolutionAndLookup(t *testing.T) {
	npmEng := &fakeLookupEngine{
		fakeEngine: fakeEngine{id: "npm", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPackages}, searchOK: true, enabled: true},
		kinds:      []engine.LookupKind{engine.LookupKindPackage},
		lookupFn: func(_ context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
			return engine.LookupResult{
				Status:       engine.LookupStatusOK,
				Kind:         engine.LookupKindPackage,
				Target:       req.Target,
				CanonicalURL: "https://www.npmjs.com/package/" + req.Target,
				Links:        []engine.LookupLink{{Label: "Documentation", URL: "https://zod.dev/docs"}},
				SourceEngine: "npm",
			}, nil
		},
	}
	llmsEng := &fakeLookupEngine{
		fakeEngine: fakeEngine{id: "llms_txt", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalDocs}, searchOK: false, enabled: true},
		kinds:      []engine.LookupKind{engine.LookupKindLLMsTxt},
		lookupFn: func(_ context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
			return engine.LookupResult{
				Status:       engine.LookupStatusOK,
				Kind:         engine.LookupKindLLMsTxt,
				Target:       req.Target,
				CanonicalURL: "https://zod.dev/llms.txt",
				Title:        "Zod llms.txt",
				Summary:      "Schema validation docs",
				SourceEngine: "llms_txt",
			}, nil
		},
	}
	var gotDomains []string
	ddg := &fakeEngine{
		id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
		searchFn: func(_ context.Context, q engine.Query) engine.Response {
			gotDomains = q.IncludeDomains
			return engine.Response{
				Status: engine.StatusOK,
				Hits: []engine.RawHit{
					{URL: "https://zod.dev/basics", Title: "Zod Basics", Snippet: "Validation"},
					{URL: "https://unrelated.example/noise", Title: "Noise"},
				},
			}
		},
	}

	p := New(config.Default(), []engine.Engine{npmEng, llmsEng, ddg}, fakeNorm{}, newFakeCache(), newFakeScheduler(), &fakeMetrics{}, nil)
	res, err := p.Search(context.Background(), engine.Query{Query: "npm:zod", Vertical: engine.VerticalDocs})
	if err != nil {
		t.Fatalf("Search docs error: %v", err)
	}
	if len(gotDomains) != 1 || gotDomains[0] != "zod.dev" {
		t.Fatalf("expected resolved doc domain zod.dev, got %v", gotDomains)
	}
	if len(res.Results) != 2 {
		t.Fatalf("expected llms.txt + zod.dev/basics (filtering noise), got %+v", res.Results)
	}

	// Lookup routing for DOI: crossref -> openalex fallback.
	crossref := &fakeLookupEngine{
		fakeEngine: fakeEngine{id: "crossref", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPapers}, enabled: true},
		kinds:      []engine.LookupKind{engine.LookupKindPaper},
		lookupFn: func(_ context.Context, _ engine.LookupRequest) (engine.LookupResult, error) {
			return engine.LookupResult{Status: engine.LookupStatusNotFound, SourceEngine: "crossref"}, nil
		},
	}
	openalex := &fakeLookupEngine{
		fakeEngine: fakeEngine{id: "openalex", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPapers}, enabled: true},
		kinds:      []engine.LookupKind{engine.LookupKindPaper},
		lookupFn: func(_ context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
			return engine.LookupResult{
				Status:       engine.LookupStatusOK,
				Kind:         req.Kind,
				Target:       req.Target,
				Title:        "Found Paper",
				SourceEngine: "openalex",
			}, nil
		},
	}
	p2 := New(config.Default(), []engine.Engine{crossref, openalex}, fakeNorm{}, newFakeCache(), newFakeScheduler(), &fakeMetrics{}, nil)
	lres, err := p2.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPaper, Target: "10.1145/12345.67890"})
	if err != nil || lres.Status != engine.LookupStatusOK || lres.SourceEngine != "openalex" {
		t.Fatalf("expected openalex fallback OK, got %+v err=%v", lres, err)
	}
}

func TestPipelineSearchBatchSpillAndSymlinkRefusal(t *testing.T) {
	ddg := &fakeEngine{
		id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
		searchFn: func(_ context.Context, q engine.Query) engine.Response {
			var hits []engine.RawHit
			for i := 0; i < 5; i++ {
				hits = append(hits, engine.RawHit{
					URL:     "https://example.org/" + q.Query + "/" + string(rune('a'+i)),
					Title:   "Result " + q.Query,
					Snippet: strings.Repeat("detailed content ", 25),
				})
			}
			return engine.Response{Status: engine.StatusOK, Hits: hits}
		},
	}

	tmp := t.TempDir()
	cfg := config.Default()
	cfg.SpillDir = filepath.Join(tmp, "spill")
	p := New(cfg, []engine.Engine{ddg}, fakeNorm{}, nil, newFakeScheduler(), &fakeMetrics{}, nil)

	spillTrue := true
	req := engine.BatchRequest{
		Queries: []engine.BatchQueryItem{
			{Query: "alpha"},
			{Query: "beta"},
			{Query: "gamma"},
		},
		MaxTotalChars: 4000,
		SpillToFiles:  &spillTrue,
	}
	res, err := p.SearchBatch(context.Background(), req)
	if err != nil {
		t.Fatalf("SearchBatch spill error: %v", err)
	}
	if !res.SpilledToFiles {
		t.Fatalf("expected SpilledToFiles=true")
	}
	if res.Succeeded != 3 {
		t.Fatalf("Succeeded = %d, want 3", res.Succeeded)
	}
	for _, it := range res.Items {
		if it.FullOutputPath == "" {
			t.Fatalf("expected FullOutputPath for item %d", it.Index)
		}
		data, err := os.ReadFile(it.FullOutputPath)
		if err != nil {
			t.Fatalf("read spill file %s: %v", it.FullOutputPath, err)
		}
		var spilledItem engine.BatchItemResult
		if err := json.Unmarshal(data, &spilledItem); err != nil {
			t.Fatalf("unmarshal spill file: %v", err)
		}
		if len(spilledItem.Results) != 5 {
			t.Fatalf("expected 5 full results in spill file, got %d", len(spilledItem.Results))
		}
	}

	// Refuse symlinked spill root.
	realTarget := filepath.Join(tmp, "real")
	if err := os.MkdirAll(realTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	symRoot := filepath.Join(tmp, "sym-spill")
	if err := os.Symlink(realTarget, symRoot); err != nil {
		t.Fatal(err)
	}
	cfgSym := config.Default()
	cfgSym.SpillDir = symRoot
	pSym := New(cfgSym, []engine.Engine{ddg}, fakeNorm{}, nil, newFakeScheduler(), &fakeMetrics{}, nil)
	if _, err := pSym.SearchBatch(context.Background(), req); err == nil {
		t.Fatalf("expected symlinked SpillDir to be refused")
	}
}

func TestPipelineEnginesAndReadiness(t *testing.T) {
	sched := newFakeScheduler()
	sched.circuits["ddg"] = engine.CircuitInfo{State: "open", CooldownRemaining: 12 * time.Second}

	ddg := &fakeEngine{id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true}
	github := &fakeEngine{id: "github", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalCode}, searchOK: true, enabled: true}

	p := New(
		config.Default(),
		[]engine.Engine{ddg, github},
		fakeNorm{},
		newFakeCache(),
		sched,
		&fakeMetrics{},
		nil,
		WithLookPath(func(bin string) (string, error) {
			if bin == "webtile-scrape" {
				return "/usr/local/bin/webtile-scrape", nil
			}
			if bin == "webtile-track" {
				return "/usr/local/bin/webtile-track", nil
			}
			return "", errors.New("not found")
		}),
	)

	engRes, err := p.Engines(context.Background(), "")
	if err != nil {
		t.Fatalf("Engines error: %v", err)
	}
	if !engRes.Siblings.ScrapeDetected || engRes.Siblings.FocusDetected || !engRes.Siblings.TrackDetected {
		t.Fatalf("unexpected siblings: %+v", engRes.Siblings)
	}
	if len(engRes.Engines) != 2 || engRes.Engines[0].ID != "github" {
		t.Fatalf("expected deterministic sort (Tier A github first), got %+v", engRes.Engines)
	}

	ready := p.Readiness(context.Background())
	if !ready.Ready || ready.HealthyTierA != 1 || ready.HealthyTierB != 0 || ready.CredentialsFingerprint == "" {
		t.Fatalf("unexpected ReadinessInfo: %+v", ready)
	}
}

func TestPipelineConcurrentSearchAndBatchTrimPreservesCache(t *testing.T) {
	realCache := cache.New(1024 * 1024)
	realSched := scheduler.New(4, 4, 2)

	ddg := &fakeEngine{
		id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
		searchFn: func(_ context.Context, q engine.Query) engine.Response {
			var hits []engine.RawHit
			for i := range 6 {
				hits = append(hits, engine.RawHit{
					URL:        "https://example.org/" + q.Query + "/" + string(rune('a'+i)),
					Title:      "Title " + q.Query,
					Snippet:    strings.Repeat("rich content ", 20),
					Structured: map[string]any{"idx": i, "nested": map[string]any{"ok": true}},
				})
			}
			return engine.Response{Status: engine.StatusOK, Hits: hits}
		},
	}

	p := New(config.Default(), []engine.Engine{ddg}, fakeNorm{}, realCache, realSched, &fakeMetrics{}, nil)

	// Warm cache via Search.
	warm, err := p.Search(context.Background(), engine.Query{Query: "alpha", MaxResults: 5, TimeoutMs: 15000})
	if err != nil || len(warm.Results) != 5 || warm.Results[0].Structured == nil {
		t.Fatalf("warm Search failed: %+v err=%v", warm, err)
	}

	// Concurrently run Search and SearchBatch(SpillToFiles=false, MaxTotalChars=4000) under -race.
	spillFalse := false
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			res, sErr := p.Search(context.Background(), engine.Query{Query: "alpha", MaxResults: 5, TimeoutMs: 15000})
			if sErr != nil {
				t.Errorf("concurrent Search failed: %v", sErr)
				return
			}
			if len(res.Results) != 5 || res.Results[0].Structured == nil {
				t.Errorf("cached Search Result corrupted: len=%d structured=%v", len(res.Results), res.Results[0].Structured)
			}
		}()
		go func() {
			defer wg.Done()
			_, bErr := p.SearchBatch(context.Background(), engine.BatchRequest{
				Queries:       []engine.BatchQueryItem{{Query: "alpha"}, {Query: "beta"}, {Query: "gamma"}},
				MaxTotalChars: 4000,
				SpillToFiles:  &spillFalse,
			})
			if bErr != nil {
				t.Errorf("concurrent SearchBatch failed: %v", bErr)
			}
		}()
	}
	wg.Wait()

	after, err := p.Search(context.Background(), engine.Query{Query: "alpha", MaxResults: 5, TimeoutMs: 15000})
	if err != nil || len(after.Results) != 5 || after.Results[0].Structured == nil {
		t.Fatalf("post-batch cached Search corrupted: %+v err=%v", after, err)
	}
}

func TestPipelineSubstitutionDocsGithubTelemetryAndRuntimeFallback(t *testing.T) {
	// 1. Cross-vertical substitution guard (P1-5).
	sched := newFakeScheduler()
	sched.allowMap["github"] = false
	sched.allowMap["arxiv"] = false

	github := &fakeEngine{id: "github", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalCode}, searchOK: true, enabled: true}
	npm := &fakeEngine{
		id: "npm", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPackages}, searchOK: true, enabled: true,
		searchFn: func(_ context.Context, _ engine.Query) engine.Response {
			return engine.Response{Status: engine.StatusOK, Hits: []engine.RawHit{{URL: "https://npmjs.com/package/x", Title: "X"}}}
		},
	}
	arxiv := &fakeEngine{id: "arxiv", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPapers}, searchOK: true, enabled: true}
	openalex := &fakeEngine{
		id: "openalex", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPapers}, searchOK: true, enabled: true,
		searchFn: func(_ context.Context, _ engine.Query) engine.Response {
			return engine.Response{Status: engine.StatusOK, Hits: []engine.RawHit{{URL: "https://openalex.org/W1", Title: "Paper"}}}
		},
	}

	pSub := New(config.Default(), []engine.Engine{github, npm, arxiv, openalex}, fakeNorm{}, nil, sched, &fakeMetrics{}, nil)
	codeRes, err := pSub.Search(context.Background(), engine.Query{Query: "go", Vertical: engine.VerticalCode})
	if err != nil {
		t.Fatal(err)
	}
	for _, tel := range codeRes.Engines {
		if tel.Engine == "npm" {
			t.Fatalf("npm must never substitute for github on vertical=code: %+v", codeRes.Engines)
		}
	}
	paperRes, err := pSub.Search(context.Background(), engine.Query{Query: "attention", Vertical: engine.VerticalPapers})
	if err != nil {
		t.Fatal(err)
	}
	foundOA := false
	for _, tel := range paperRes.Engines {
		if tel.Engine == "openalex" && tel.Status == engine.StatusOK {
			foundOA = true
		}
	}
	if !foundOA {
		t.Fatalf("expected openalex to substitute for cooldown-skipped arxiv on vertical=papers: %+v", paperRes.Engines)
	}

	// IncludeEngines must disable substitution.
	incRes, err := pSub.Search(context.Background(), engine.Query{Query: "attention", IncludeEngines: []string{"arxiv"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tel := range incRes.Engines {
		if tel.Engine == "openalex" {
			t.Fatalf("expected no substitution when IncludeEngines is set: %+v", incRes.Engines)
		}
	}

	// 2. vertical=docs preserves github hits, strips npm: prefix, and records llms_txt telemetry (P1-6).
	npmLookup := &fakeLookupEngine{
		fakeEngine: fakeEngine{
			id: "npm", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPackages}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				return engine.Response{Status: engine.StatusEmpty}
			},
		},
		kinds: []engine.LookupKind{engine.LookupKindPackage},
		lookupFn: func(_ context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
			return engine.LookupResult{
				Status: engine.LookupStatusOK, Kind: engine.LookupKindPackage, Target: req.Target,
				Links: []engine.LookupLink{{Label: "Documentation", URL: "https://zod.dev/docs"}}, SourceEngine: "npm",
			}, nil
		},
	}
	llmsEng := &fakeLookupEngine{
		fakeEngine: fakeEngine{id: "llms_txt", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalDocs}, searchOK: false, enabled: true},
		kinds:      []engine.LookupKind{engine.LookupKindLLMsTxt},
		lookupFn: func(_ context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
			return engine.LookupResult{
				Status: engine.LookupStatusOK, Kind: engine.LookupKindLLMsTxt, Target: req.Target,
				CanonicalURL: "https://zod.dev/llms.txt", Title: "Zod llms.txt", Summary: "Docs", SourceEngine: "llms_txt",
			}, nil
		},
	}
	var ddgQuerySeen, ghQuerySeen string
	var ghDomainsSeen []string
	ghDocs := &fakeEngine{
		id: "github", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalCode}, searchOK: true, enabled: true,
		searchFn: func(_ context.Context, q engine.Query) engine.Response {
			ghQuerySeen = q.Query
			ghDomainsSeen = q.IncludeDomains
			return engine.Response{Status: engine.StatusOK, Hits: []engine.RawHit{{URL: "https://github.com/colinhacks/zod", Title: "colinhacks/zod"}}}
		},
	}
	ddgDocs := &fakeEngine{
		id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
		searchFn: func(_ context.Context, q engine.Query) engine.Response {
			ddgQuerySeen = q.Query
			return engine.Response{Status: engine.StatusOK, Hits: []engine.RawHit{
				{URL: "https://zod.dev/basics", Title: "Zod Docs"},
				{URL: "https://noise.example/post", Title: "Noise"},
			}}
		},
	}
	pDocs := New(config.Default(), []engine.Engine{npmLookup, llmsEng, ghDocs, ddgDocs}, fakeNorm{}, nil, newFakeScheduler(), &fakeMetrics{}, nil)
	docsRes, err := pDocs.Search(context.Background(), engine.Query{Query: "npm:zod", Vertical: engine.VerticalDocs})
	if err != nil {
		t.Fatal(err)
	}
	if ddgQuerySeen != "zod" || ghQuerySeen != "zod" {
		t.Fatalf("expected npm: prefix stripped for ddg (%q) and github (%q)", ddgQuerySeen, ghQuerySeen)
	}
	if len(ghDomainsSeen) != 0 {
		t.Fatalf("github must not receive auto-derived docDomain IncludeDomains: %v", ghDomainsSeen)
	}
	if len(docsRes.Results) != 3 {
		t.Fatalf("expected llms_txt + zod.dev + github results (3 total), got %+v", docsRes.Results)
	}
	sawLLMsTel := false
	for _, tel := range docsRes.Engines {
		if tel.Engine == "llms_txt" && tel.Status == engine.StatusOK && tel.ResultCount == 1 {
			sawLLMsTel = true
		}
	}
	if !sawLLMsTel {
		t.Fatalf("expected llms_txt telemetry in Engines[]: %+v", docsRes.Engines)
	}

	// 3. Runtime web fallback when npm: short-circuit returns empty (P2-1).
	fbRes, err := pDocs.Search(context.Background(), engine.Query{Query: "npm:zod", Vertical: engine.VerticalAuto})
	if err != nil {
		t.Fatal(err)
	}
	if fbRes.Status != engine.VerdictOK || len(fbRes.Results) == 0 {
		t.Fatalf("expected runtime web fallback to succeed on empty npm: short-circuit, got %+v", fbRes)
	}
}

func TestPipelineVerdictEmptyPlusFailLookupInvalidAndSpillParentSymlink(t *testing.T) {
	// 1. VerdictPartial when 1 engine returns StatusEmpty and 1 returns StatusError (P2-2).
	verdict, _ := computeVerdict([]engine.Telemetry{
		{Engine: "ddg", Status: engine.StatusEmpty},
		{Engine: "mwmbl", Status: engine.StatusError},
	}, 0)
	if verdict != engine.VerdictPartial {
		t.Fatalf("computeVerdict(empty + error) = %q, want partial", verdict)
	}

	// 2. Lookup returns INVALID_REQUEST directly without tripping scheduler, and Acquire timeout calls ReleaseProbe (P1-3, P2-7, P2-9).
	realSched := scheduler.New(1, 1, 1)
	now := time.Now()
	_ = now
	for range 3 {
		realSched.RecordOutcome("npm", engine.StatusError, 0)
	}
	// Create scheduler with controllable clock so we can enter half_open cleanly.
	clk := time.Unix(1_700_000_000, 0)
	s2 := scheduler.New(1, 1, 1,
		scheduler.WithNow(func() time.Time { return clk }),
		scheduler.WithJitter(func(base time.Duration) time.Duration { return base }),
	)
	for range 3 {
		s2.RecordOutcome("npm", engine.StatusError, 0)
	}
	clk = clk.Add(30 * time.Second) // now half_open

	npmInvalid := &fakeLookupEngine{
		fakeEngine: fakeEngine{id: "npm", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPackages}, enabled: true},
		kinds:      []engine.LookupKind{engine.LookupKindPackage},
		lookupFn: func(_ context.Context, _ engine.LookupRequest) (engine.LookupResult, error) {
			return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "invalid package name")
		},
	}
	pLook := New(config.Default(), []engine.Engine{npmInvalid}, fakeNorm{}, nil, s2, &fakeMetrics{}, nil)
	_, err := pLook.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPackage, Ecosystem: "npm", Target: "."})
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeInvalidRequest {
		t.Fatalf("Lookup invalid target err = %v, want INVALID_REQUEST", err)
	}
	if ci := s2.Circuit("npm"); ci.State != "half_open" {
		t.Fatalf("invalid request must not trip half_open circuit to open: %+v", ci)
	}

	// Local Acquire cancellation in Search releases half_open probe instead of tripping circuit.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	ddgEng := &fakeEngine{id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true}
	for range 3 {
		s2.RecordOutcome("ddg", engine.StatusError, 0)
	}
	clk = clk.Add(30 * time.Second) // ddg now half_open
	if ok, _ := s2.Allow("ddg"); !ok {
		t.Fatal("expected half_open probe allowed before runSingleEngine")
	}
	pCancel := New(config.Default(), []engine.Engine{ddgEng}, fakeNorm{}, nil, s2, &fakeMetrics{}, nil)
	pCancel.runSingleEngine(canceledCtx, engine.Query{Query: "test"}, ddgEng)
	if ci := s2.Circuit("ddg"); ci.State != "half_open" {
		t.Fatalf("local Acquire cancel must not trip half_open circuit: %+v", ci)
	}
	if ok, _ := s2.Allow("ddg"); !ok {
		t.Fatalf("expected half_open probe released after local Acquire error")
	}

	// 3. ensureSafeSpillRoot refuses symlinked parent directories + ReapSpillDir prunes expired dirs (P2-5).
	tmp := t.TempDir()
	realParent := filepath.Join(tmp, "real-parent")
	if err := os.MkdirAll(realParent, 0o700); err != nil {
		t.Fatal(err)
	}
	symParent := filepath.Join(tmp, "sym-parent")
	if err := os.Symlink(realParent, symParent); err != nil {
		t.Fatal(err)
	}
	if err := ensureSafeSpillRoot(filepath.Join(symParent, "nested", "spill")); err == nil {
		t.Fatalf("expected symlinked parent ancestor to be refused before MkdirAll")
	}

	reapRoot := filepath.Join(tmp, "reap-spill")
	oldBatch := filepath.Join(reapRoot, "batch-20200101T000000Z-aaaa")
	newBatch := filepath.Join(reapRoot, "batch-20990101T000000Z-bbbb")
	if err := os.MkdirAll(oldBatch, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(newBatch, 0o700); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(oldBatch, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	ReapSpillDir(reapRoot, 24*time.Hour, 256*1024*1024)
	if _, err := os.Stat(oldBatch); !os.IsNotExist(err) {
		t.Fatalf("expected expired spill dir to be reaped")
	}
	if _, err := os.Stat(newBatch); err != nil {
		t.Fatalf("expected fresh spill dir to remain: %v", err)
	}
}

func TestPipelineLookupPaperArXivVariantsAndInvalidMultiCandidate(t *testing.T) {
	t.Parallel()

	clk := time.Unix(1_700_000_000, 0)
	sched := scheduler.New(4, 4, 2,
		scheduler.WithNow(func() time.Time { return clk }),
		scheduler.WithJitter(func(base time.Duration) time.Duration { return base }),
	)

	var oaCalls, crCalls, axCalls atomic.Int32
	openalex := &fakeLookupEngine{
		fakeEngine: fakeEngine{id: "openalex", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPapers}, enabled: true},
		kinds:      []engine.LookupKind{engine.LookupKindPaper},
		lookupFn: func(_ context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
			oaCalls.Add(1)
			return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "not an openalex id or doi: "+req.Target)
		},
	}
	crossref := &fakeLookupEngine{
		fakeEngine: fakeEngine{id: "crossref", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPapers}, enabled: true},
		kinds:      []engine.LookupKind{engine.LookupKindPaper},
		lookupFn: func(_ context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
			crCalls.Add(1)
			return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "not a doi: "+req.Target)
		},
	}
	arxiv := &fakeLookupEngine{
		fakeEngine: fakeEngine{id: "arxiv", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPapers}, enabled: true},
		kinds:      []engine.LookupKind{engine.LookupKindPaper},
		lookupFn: func(_ context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
			axCalls.Add(1)
			if req.Target == "not-a-paper-id" {
				return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "invalid arXiv identifier")
			}
			return engine.LookupResult{
				Status:       engine.LookupStatusOK,
				Kind:         engine.LookupKindPaper,
				Target:       req.Target,
				Title:        "Attention Is All You Need",
				CanonicalURL: "https://arxiv.org/abs/" + req.Target,
				SourceEngine: "arxiv",
			}, nil
		},
	}

	p := New(config.Default(), []engine.Engine{openalex, crossref, arxiv}, fakeNorm{}, nil, sched, &fakeMetrics{}, nil)

	arxivTargets := []string{
		"1706.03762",
		"1706.03762v7",
		"hep-th/9901001",
		"https://arxiv.org/abs/1706.03762",
	}
	for _, target := range arxivTargets {
		res, err := p.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPaper, Target: target})
		if err != nil {
			t.Fatalf("Lookup(%q) unexpected err: %v", target, err)
		}
		if res.Status != engine.LookupStatusOK || res.SourceEngine != "arxiv" {
			t.Fatalf("Lookup(%q) = %+v, want OK from arxiv", target, res)
		}
	}
	if oaCalls.Load() != 0 || crCalls.Load() != 0 || int(axCalls.Load()) != len(arxivTargets) {
		t.Fatalf("arXiv targets should route directly to arxiv without calling openalex/crossref: oa=%d cr=%d ax=%d",
			oaCalls.Load(), crCalls.Load(), axCalls.Load())
	}

	// Malformed paper target falls through all 3 candidates and returns INVALID_REQUEST without tripping circuits.
	for range 4 {
		_, err := p.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPaper, Target: "not-a-paper-id"})
		if code, ok := serr.CodeOf(err); !ok || code != serr.CodeInvalidRequest {
			t.Fatalf("Lookup(not-a-paper-id) err = %v, want INVALID_REQUEST", err)
		}
	}
	for _, id := range []string{"openalex", "crossref", "arxiv"} {
		if ci := sched.Circuit(id); ci.State != "closed" {
			t.Fatalf("circuit %s = %+v, want closed after local INVALID_REQUEST", id, ci)
		}
	}

	// Even when lookupCandidates yields a multi-candidate list where early candidates return INVALID_REQUEST,
	// Lookup continues to later candidates instead of aborting on the first local error.
	oaCalls.Store(0)
	crCalls.Store(0)
	axCalls.Store(0)
	resFallback, err := p.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPaper, Target: "custom-arxiv-like-token"})
	if err != nil {
		t.Fatalf("Lookup(custom-arxiv-like-token) unexpected err: %v", err)
	}
	if resFallback.Status != engine.LookupStatusOK || resFallback.SourceEngine != "arxiv" {
		t.Fatalf("Lookup(custom-arxiv-like-token) = %+v, want OK from arxiv", resFallback)
	}
	if oaCalls.Load() != 1 || crCalls.Load() != 1 || axCalls.Load() != 1 {
		t.Fatalf("expected openalex->crossref->arxiv continuation on local errors, got oa=%d cr=%d ax=%d",
			oaCalls.Load(), crCalls.Load(), axCalls.Load())
	}
}

func TestPipelineBlacksmithRunnerLabelsOfflineFixture(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

	ddg := &fakeEngine{
		id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
		searchFn: func(_ context.Context, _ engine.Query) engine.Response {
			return engine.Response{
				Status: engine.StatusOK,
				Hits: []engine.RawHit{
					{
						URL:      "https://www.devopsschool.com/tutorials/github-actions-complete-tutorial-production-handbook/",
						Title:    "GitHub Actions — Complete Tutorial & Production Handbook – Tutorials",
						Snippet:  "2026 note Current GitHub-hosted runner labels include modern images such as ubuntu-26.04.",
						Vertical: engine.VerticalWeb,
					},
					{
						URL:      "https://docs.blacksmith.sh/blacksmith-runners/overview",
						Title:    "Instance Types - Blacksmith",
						Snippet:  "Configure runs-on runner labels for Blacksmith GitHub Actions runners such as blacksmith-4vcpu-ubuntu-2404.",
						Vertical: engine.VerticalWeb,
					},
				},
			}
		},
	}
	mwmbl := &fakeEngine{
		id: "mwmbl", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
		searchFn: func(_ context.Context, _ engine.Query) engine.Response {
			return engine.Response{
				Status: engine.StatusOK,
				Hits: []engine.RawHit{
					{
						URL:      "https://github.blog/changelog/2021-11-24-api-support-for-managing-labels-of-actions-self-hosted-runners",
						Title:    "API support for managing labels of Actions self-hosted runners - The GitHub Blog",
						Snippet:  "It is now possible to list, add, and remove runner labels for Actions self-hosted runners via API.",
						Vertical: engine.VerticalWeb,
					},
					{
						URL:      "http://github.com/Shinobi881/Spec_runner/labels",
						Title:    "Labels · Shinobi881/Spec_runner · GitHub",
						Snippet:  "Saved searches Use saved searches to filter your results more quickly You signed in with another tab or window. Reload to refresh your session.",
						Vertical: engine.VerticalWeb,
					},
					{
						URL:      "https://www.devopsschool.com/tutorials/github-actions-complete-tutorial-production-handbook/",
						Title:    "GitHub Actions — Complete Tutorial & Production Handbook – Tutorials",
						Snippet:  "2026 note Current GitHub-hosted runner labels include modern images such as ubuntu-26.04.",
						Vertical: engine.VerticalWeb,
					},
					{
						URL:      "https://github.blog/changelog/2021-11-30-configure-email-notifications-for-new-deploy-keys",
						Title:    "Configure email notifications for new deploy keys - The GitHub Blog",
						Snippet:  "It is now possible to list, add, and remove runner labels for Actions self-hosted runners via API.",
						Vertical: engine.VerticalWeb,
					},
					{
						URL:      "https://docs.github.com/billing/reference/actions-runner-pricing",
						Title:    "Actions runner pricing - GitHub Docs",
						Snippet:  "Reference information for calculating the cost of using different GitHub-hosted runners.",
						Vertical: engine.VerticalWeb,
					},
				},
			}
		},
	}
	github := &fakeEngine{
		id: "github", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalCode}, searchOK: true, enabled: true,
		searchFn: func(_ context.Context, _ engine.Query) engine.Response {
			return engine.Response{Status: engine.StatusEmpty}
		},
	}
	se := &fakeEngine{
		id: "stackexchange", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalDiscussions}, searchOK: true, enabled: true,
		searchFn: func(_ context.Context, _ engine.Query) engine.Response {
			return engine.Response{Status: engine.StatusEmpty}
		},
	}

	p := New(
		config.Default(),
		[]engine.Engine{ddg, mwmbl, github, se},
		urlnorm.New(),
		newFakeCache(),
		newFakeScheduler(),
		&fakeMetrics{},
		nil,
		WithClock(func() time.Time { return fixedNow }),
	)
	res, err := p.Search(context.Background(), engine.Query{
		Query:      "Blacksmith GitHub Actions runner labels",
		Vertical:   engine.VerticalAuto,
		MaxResults: 10,
	})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if res.Status != engine.VerdictOK {
		t.Fatalf("Status = %q, want ok", res.Status)
	}
	if len(res.Results) < 3 {
		t.Fatalf("expected >=3 results, got %d", len(res.Results))
	}
	if res.Results[0].URL != "https://docs.blacksmith.sh/blacksmith-runners/overview" {
		t.Fatalf("rank #1 = %q, want https://docs.blacksmith.sh/blacksmith-runners/overview (results=%+v)",
			res.Results[0].URL, res.Results)
	}
}

func TestPipelineDegradedWebTierARescue(t *testing.T) {
	t.Parallel()

	t.Run("rescues degraded Tier B empty web query with hn, wikipedia, and github", func(t *testing.T) {
		ddg := &fakeEngine{
			id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				return engine.Response{Status: engine.StatusBlocked, Reason: "HTTP 202 anomaly/block from DuckDuckGo"}
			},
		}
		mwmbl := &fakeEngine{
			id: "mwmbl", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				return engine.Response{Status: engine.StatusEmpty, Reason: "no results"}
			},
		}
		hn := &fakeEngine{
			id: "hn", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalDiscussions}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				return engine.Response{
					Status: engine.StatusOK,
					Hits:   []engine.RawHit{{URL: "https://docs.blacksmith.sh/overview", Title: "Blacksmith CI/CD Runners", Vertical: engine.VerticalDiscussions}},
				}
			},
		}
		wiki := &fakeEngine{
			id: "wikipedia", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalReference}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				return engine.Response{Status: engine.StatusEmpty}
			},
		}
		gh := &fakeEngine{
			id: "github", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalCode}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				return engine.Response{
					Status: engine.StatusOK,
					Hits:   []engine.RawHit{{URL: "https://github.com/useblacksmith/setup-docker-builder", Title: "useblacksmith/setup-docker-builder", Vertical: engine.VerticalCode}},
				}
			},
		}

		p := New(config.Default(), []engine.Engine{ddg, mwmbl, hn, wiki, gh}, fakeNorm{}, nil, newFakeScheduler(), &fakeMetrics{}, nil)
		res, err := p.Search(context.Background(), engine.Query{Query: "blacksmith cicd", Vertical: engine.VerticalAuto})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if res.Status != engine.VerdictPartial {
			t.Fatalf("Status = %q, want partial", res.Status)
		}
		if len(res.Results) != 2 {
			t.Fatalf("len(Results) = %d, want 2 rescued hits (%+v)", len(res.Results), res.Results)
		}
		if !strings.Contains(res.Routing.Reason, "degraded Tier-A rescue") {
			t.Fatalf("Routing.Reason = %q, want degraded Tier-A rescue suffix", res.Routing.Reason)
		}
		selSet := make(map[string]bool)
		for _, id := range res.Routing.SelectedEngines {
			selSet[id] = true
		}
		for _, want := range []string{"ddg", "mwmbl", "hn", "wikipedia", "github"} {
			if !selSet[want] {
				t.Fatalf("Routing.SelectedEngines = %v, missing %q", res.Routing.SelectedEngines, want)
			}
		}
	})

	t.Run("cooldown_skipped Tier B rescue still reports VerdictPartial and respects ExcludeEngines and cooldowns", func(t *testing.T) {
		sched := newFakeScheduler()
		sched.allowMap["ddg"] = false
		sched.circuits["ddg"] = engine.CircuitInfo{State: "open", CooldownRemaining: 3 * time.Minute}
		sched.circuits["github"] = engine.CircuitInfo{State: "open", CooldownRemaining: 60 * time.Second}

		var ghCalls, wikiCalls atomic.Int32
		ddg := &fakeEngine{id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true}
		mwmbl := &fakeEngine{
			id: "mwmbl", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				return engine.Response{Status: engine.StatusEmpty}
			},
		}
		hn := &fakeEngine{
			id: "hn", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalDiscussions}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				return engine.Response{
					Status: engine.StatusOK,
					Hits:   []engine.RawHit{{URL: "https://example.org/hn-hit", Title: "HN Hit"}},
				}
			},
		}
		wiki := &fakeEngine{
			id: "wikipedia", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalReference}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				wikiCalls.Add(1)
				return engine.Response{Status: engine.StatusEmpty}
			},
		}
		gh := &fakeEngine{
			id: "github", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalCode}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				ghCalls.Add(1)
				return engine.Response{Status: engine.StatusEmpty}
			},
		}

		p := New(config.Default(), []engine.Engine{ddg, mwmbl, hn, wiki, gh}, fakeNorm{}, nil, sched, &fakeMetrics{}, nil)
		res, err := p.Search(context.Background(), engine.Query{
			Query:          "blacksmith cicd",
			Vertical:       engine.VerticalWeb,
			ExcludeEngines: []string{"wikipedia"},
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if res.Status != engine.VerdictPartial {
			t.Fatalf("Status = %q, want partial when ddg cooldown_skipped and Tier A rescued", res.Status)
		}
		if len(res.Results) != 1 || wikiCalls.Load() != 0 || ghCalls.Load() != 0 {
			t.Fatalf("unexpected rescue calls/results: results=%d wiki=%d gh=%d", len(res.Results), wikiCalls.Load(), ghCalls.Load())
		}
	})

	t.Run("skips rescue when IncludeEngines set or Tier C supplies >=5 candidates", func(t *testing.T) {
		var hnCalls atomic.Int32
		ddg := &fakeEngine{
			id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				return engine.Response{Status: engine.StatusBlocked}
			},
		}
		searx := &fakeEngine{
			id: "searxng", tier: engine.TierC, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				hits := make([]engine.RawHit, 5)
				for i := range hits {
					hits[i] = engine.RawHit{URL: "https://docs.example.org/p/" + string(rune('a'+i)), Title: "Doc"}
				}
				return engine.Response{Status: engine.StatusOK, Hits: hits}
			},
		}
		hn := &fakeEngine{
			id: "hn", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalDiscussions}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				hnCalls.Add(1)
				return engine.Response{Status: engine.StatusOK, Hits: []engine.RawHit{{URL: "https://hn.example/1", Title: "HN"}}}
			},
		}

		p := New(config.Default(), []engine.Engine{ddg, searx, hn}, fakeNorm{}, nil, newFakeScheduler(), &fakeMetrics{}, nil)
		res, err := p.Search(context.Background(), engine.Query{Query: "blacksmith cicd", Vertical: engine.VerticalAuto})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if hnCalls.Load() != 0 || strings.Contains(res.Routing.Reason, "rescue") {
			t.Fatalf("rescue should not run when SearXNG supplied >=5 candidates: hnCalls=%d reason=%q", hnCalls.Load(), res.Routing.Reason)
		}

		// Explicit IncludeEngines must also suppress rescue.
		res2, err := p.Search(context.Background(), engine.Query{Query: "blacksmith cicd", IncludeEngines: []string{"ddg"}})
		if err != nil {
			t.Fatalf("Search IncludeEngines error: %v", err)
		}
		if hnCalls.Load() != 0 || res2.Status != engine.VerdictUnavailable {
			t.Fatalf("IncludeEngines must not trigger rescue: hnCalls=%d status=%q", hnCalls.Load(), res2.Status)
		}
	})
}

func TestPipelineSoftTailCutoffCapsHangingBestEffortEngines(t *testing.T) {
	t.Parallel()

	realSched := scheduler.New(10, 10, 2)
	hn := &fakeEngine{
		id: "hn", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalNews}, searchOK: true, enabled: true,
		searchFn: func(_ context.Context, _ engine.Query) engine.Response {
			return engine.Response{
				Status: engine.StatusOK,
				Hits:   []engine.RawHit{{URL: "https://news.example.org/fast", Title: "Fast News", Vertical: engine.VerticalNews}},
			}
		},
	}
	ddgSlow := &fakeEngine{
		id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
		searchFn: func(ctx context.Context, _ engine.Query) engine.Response {
			select {
			case <-ctx.Done():
				return engine.Response{Status: engine.StatusTimeout, Reason: ctx.Err().Error()}
			case <-time.After(2 * time.Second):
				return engine.Response{Status: engine.StatusOK}
			}
		},
	}
	gdeltHang := &fakeEngine{
		id: "gdelt", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalNews}, searchOK: true, enabled: true,
		searchFn: func(ctx context.Context, _ engine.Query) engine.Response {
			select {
			case <-ctx.Done():
				return engine.Response{Status: engine.StatusTimeout, Reason: ctx.Err().Error()}
			case <-time.After(2 * time.Second):
				return engine.Response{Status: engine.StatusOK}
			}
		},
	}
	p := New(config.Default(), []engine.Engine{hn, ddgSlow, gdeltHang}, fakeNorm{}, nil, realSched, &fakeMetrics{}, nil)
	realSched.RegisterPolicy("gdelt", engine.RateLimitPolicy{
		MaxConcurrency:      1,
		RequestsPerSecond:   10,
		Burst:               5,
		FailureThreshold:    2,
		TimeoutOpenCooldown: 5 * time.Minute,
	})
	p.tailCfg.softAfterHit = 40 * time.Millisecond
	p.tailCfg.softMaxStart = 80 * time.Millisecond

	start := time.Now()
	res, err := p.Search(context.Background(), engine.Query{
		Query:     "breaking release",
		Vertical:  engine.VerticalNews,
		TimeoutMs: 5000,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("soft tail cutoff took %v, expected <500ms instead of 2s stall", elapsed)
	}
	if res.Status != engine.VerdictPartial || len(res.Results) != 1 {
		t.Fatalf("unexpected result: status=%q len=%d", res.Status, len(res.Results))
	}
	sawDDGCut, sawGDELTCut := false, false
	for _, tel := range res.Engines {
		if tel.Engine == "ddg" && tel.Status == engine.StatusTimeout && tel.Reason == "soft tail cutoff" {
			sawDDGCut = true
		}
		if tel.Engine == "gdelt" && tel.Status == engine.StatusTimeout && tel.Reason == "soft tail cutoff" {
			sawGDELTCut = true
		}
	}
	if !sawDDGCut || !sawGDELTCut {
		t.Fatalf("expected soft tail cutoff telemetry on ddg and gdelt, got %+v", res.Engines)
	}

	// Repeated soft tail cutoffs must NOT trip healthy Tier B breaker (ddg stays closed),
	// while hanging gdelt trips its fast 2-timeout breaker to open!
	for range 3 {
		if _, err := p.Search(context.Background(), engine.Query{Query: "breaking release", Vertical: engine.VerticalNews, TimeoutMs: 5000}); err != nil {
			t.Fatalf("repeat Search error: %v", err)
		}
	}
	if ci := realSched.Circuit("ddg"); ci.State != "closed" {
		t.Fatalf("ddg circuit after soft tail cutoffs = %+v, want closed", ci)
	}
	if ci := realSched.Circuit("gdelt"); ci.State != "open" {
		t.Fatalf("gdelt circuit after consecutive soft tail cutoffs = %+v, want open", ci)
	}
}

func TestPipelineStormHitsBlockedDDGOnceAndRescues(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	realSched := scheduler.New(12, 16, 2,
		scheduler.WithNow(func() time.Time { return now }),
		scheduler.WithJitter(func(base time.Duration) time.Duration { return base }),
	)

	var ddgHits atomic.Int32
	ddg := &fakeEngine{
		id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
		searchFn: func(_ context.Context, _ engine.Query) engine.Response {
			ddgHits.Add(1)
			time.Sleep(25 * time.Millisecond)
			return engine.Response{Status: engine.StatusBlocked, Reason: "HTTP 202 anomaly/block from DuckDuckGo"}
		},
	}
	mwmbl := &fakeEngine{
		id: "mwmbl", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
		searchFn: func(_ context.Context, _ engine.Query) engine.Response {
			return engine.Response{Status: engine.StatusEmpty}
		},
	}
	hn := &fakeEngine{
		id: "hn", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalDiscussions}, searchOK: true, enabled: true,
		searchFn: func(_ context.Context, q engine.Query) engine.Response {
			return engine.Response{
				Status: engine.StatusOK,
				Hits:   []engine.RawHit{{URL: "https://news.ycombinator.com/item?id=" + url.QueryEscape(q.Query), Title: q.Query}},
			}
		},
	}

	p := New(config.Default(), []engine.Engine{ddg, mwmbl, hn}, fakeNorm{}, nil, realSched, &fakeMetrics{}, nil)
	// Enforce DDG's tightened 1-concurrent storm policy.
	realSched.RegisterPolicy("ddg", engine.RateLimitPolicy{MaxConcurrency: 1, RequestsPerSecond: 0.5, Burst: 1})

	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := range 10 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := p.Search(context.Background(), engine.Query{
				Query:    fmt.Sprintf("storm query %d", idx),
				Vertical: engine.VerticalAuto,
			})
			if err != nil {
				errs <- err
				return
			}
			if res.Status != engine.VerdictPartial || len(res.Results) == 0 {
				errs <- errors.New("expected partial rescued results for storm query")
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("storm search failed: %v", err)
	}

	if got := ddgHits.Load(); got != 1 {
		t.Fatalf("ddg upstream calls during 10-query storm = %d, want 1", got)
	}
	if ci := realSched.Circuit("ddg"); ci.State != "open" || ci.CooldownRemaining != 3*time.Minute {
		t.Fatalf("ddg circuit after storm = %+v, want open 3m", ci)
	}

	// Engines() must surface the actionable SearXNG hint when DDG is in cooldown and SearXNG is absent.
	engRes, err := p.Engines(context.Background(), "")
	if err != nil {
		t.Fatalf("Engines error: %v", err)
	}
	if len(engRes.Hints) == 0 || !strings.Contains(engRes.Hints[0], "webtile-search searxng init") || !strings.Contains(engRes.Hints[0], "WEBTILE_SEARCH_SEARXNG_URL") {
		t.Fatalf("expected actionable SearXNG hint in Engines(), got %+v", engRes.Hints)
	}
}

func TestPipelineBackedUpSoloTierBReservesRescueBudget(t *testing.T) {
	t.Parallel()

	t.Run("solo backed-up mwmbl with ddg in cooldown reserves rescueCap and shields mwmbl breaker", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		realSched := scheduler.New(12, 16, 2,
			scheduler.WithNow(func() time.Time { return now }),
			scheduler.WithJitter(func(base time.Duration) time.Duration { return base }),
		)
		realSched.RecordOutcome("ddg", engine.StatusBlocked, 0)

		ddg := &fakeEngine{id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true}
		mwmbl := &fakeEngine{
			id: "mwmbl", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
			searchFn: func(ctx context.Context, _ engine.Query) engine.Response {
				select {
				case <-ctx.Done():
					return engine.Response{Status: engine.StatusTimeout, Reason: ctx.Err().Error()}
				case <-time.After(2 * time.Second):
					return engine.Response{Status: engine.StatusEmpty}
				}
			},
		}
		hn := &fakeEngine{
			id: "hn", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalDiscussions}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, q engine.Query) engine.Response {
				return engine.Response{
					Status: engine.StatusOK,
					Hits:   []engine.RawHit{{URL: "https://news.ycombinator.com/item?id=123", Title: "HN " + q.Query}},
				}
			},
		}
		gh := &fakeEngine{
			id: "github", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalCode}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, q engine.Query) engine.Response {
				return engine.Response{
					Status: engine.StatusOK,
					Hits:   []engine.RawHit{{URL: "https://github.com/example/" + url.PathEscape(q.Query), Title: "Repo " + q.Query}},
				}
			},
		}

		p := New(config.Default(), []engine.Engine{ddg, mwmbl, hn, gh}, fakeNorm{}, nil, realSched, &fakeMetrics{}, nil)
		realSched.RegisterPolicy("mwmbl", engine.RateLimitPolicy{MaxConcurrency: 1, RequestsPerSecond: 1, Burst: 1})
		p.tailCfg.rescueCap = 300 * time.Millisecond

		// TimeoutMs=1000 reserves 300ms for rescue -> primaryCtx expires at ~700ms, leaving 300ms for hn+github!
		res, err := p.Search(context.Background(), engine.Query{
			Query:     "pi-mcp-adapter",
			Vertical:  engine.VerticalAuto,
			TimeoutMs: 1000,
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if res.Status != engine.VerdictPartial || len(res.Results) < 2 {
			t.Fatalf("expected partial rescued results, got status=%q results=%d engines=%+v", res.Status, len(res.Results), res.Engines)
		}
		if !strings.Contains(res.Routing.Reason, "degraded Tier-A rescue") {
			t.Fatalf("Routing.Reason = %q, want degraded Tier-A rescue", res.Routing.Reason)
		}
		// Repeated primaryCtx headroom cutoffs must not unfairly open mwmbl's breaker.
		if ci := realSched.Circuit("mwmbl"); ci.State != "closed" {
			t.Fatalf("mwmbl circuit after primary headroom cutoff = %+v, want closed", ci)
		}
	})

	t.Run("bounded rescueCtx timeout never trips healthy Tier-A circuit breaker", func(t *testing.T) {
		realSched := scheduler.New(12, 16, 2)
		realSched.RecordOutcome("ddg", engine.StatusBlocked, 0)

		ddg := &fakeEngine{id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true}
		mwmbl := &fakeEngine{
			id: "mwmbl", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				return engine.Response{Status: engine.StatusEmpty}
			},
		}
		hnSlow := &fakeEngine{
			id: "hn", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalDiscussions}, searchOK: true, enabled: true,
			searchFn: func(ctx context.Context, _ engine.Query) engine.Response {
				select {
				case <-ctx.Done():
					return engine.Response{Status: engine.StatusTimeout, Reason: ctx.Err().Error()}
				case <-time.After(2 * time.Second):
					return engine.Response{Status: engine.StatusOK}
				}
			},
		}

		p := New(config.Default(), []engine.Engine{ddg, mwmbl, hnSlow}, fakeNorm{}, nil, realSched, &fakeMetrics{}, nil)
		p.tailCfg.rescueCap = 30 * time.Millisecond

		for i := range 4 {
			if _, err := p.Search(context.Background(), engine.Query{
				Query:     fmt.Sprintf("rescue slow query %d", i),
				Vertical:  engine.VerticalAuto,
				TimeoutMs: 2000,
			}); err != nil {
				t.Fatalf("Search %d error: %v", i, err)
			}
		}
		if ci := realSched.Circuit("hn"); ci.State != "closed" {
			t.Fatalf("hn circuit after bounded rescueCtx timeouts = %+v, want closed", ci)
		}
	})

	t.Run("10-query concurrent storm behind serialized mwmbl never starves Tier-A rescue", func(t *testing.T) {
		realSched := scheduler.New(12, 16, 2,
			scheduler.WithJitter(func(base time.Duration) time.Duration { return base }),
		)

		var ddgHits atomic.Int32
		ddg := &fakeEngine{
			id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, _ engine.Query) engine.Response {
				ddgHits.Add(1)
				time.Sleep(15 * time.Millisecond)
				return engine.Response{Status: engine.StatusBlocked, Reason: "HTTP 202 anomaly/block from DuckDuckGo"}
			},
		}
		mwmbl := &fakeEngine{
			id: "mwmbl", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
			searchFn: func(ctx context.Context, _ engine.Query) engine.Response {
				select {
				case <-ctx.Done():
					return engine.Response{Status: engine.StatusTimeout, Reason: ctx.Err().Error()}
				case <-time.After(90 * time.Millisecond):
					return engine.Response{Status: engine.StatusEmpty}
				}
			},
		}
		hn := &fakeEngine{
			id: "hn", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalDiscussions}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, q engine.Query) engine.Response {
				return engine.Response{
					Status: engine.StatusOK,
					Hits:   []engine.RawHit{{URL: "https://news.ycombinator.com/item?id=" + url.QueryEscape(q.Query), Title: q.Query}},
				}
			},
		}
		gh := &fakeEngine{
			id: "github", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalCode}, searchOK: true, enabled: true,
			searchFn: func(_ context.Context, q engine.Query) engine.Response {
				return engine.Response{
					Status: engine.StatusOK,
					Hits:   []engine.RawHit{{URL: "https://github.com/example/" + url.PathEscape(q.Query), Title: q.Query}},
				}
			},
		}

		p := New(config.Default(), []engine.Engine{ddg, mwmbl, hn, gh}, fakeNorm{}, nil, realSched, &fakeMetrics{}, nil)
		realSched.RegisterPolicy("ddg", engine.RateLimitPolicy{MaxConcurrency: 1, RequestsPerSecond: 0.5, Burst: 1})
		// Serialized mwmbl queue (10 queries * 90ms = 900ms > 700ms primaryCtx) forces tail queries to cut over cleanly to reserved 300ms rescue budget.
		realSched.RegisterPolicy("mwmbl", engine.RateLimitPolicy{MaxConcurrency: 1, RequestsPerSecond: 100, Burst: 10})
		realSched.RegisterPolicy("hn", engine.RateLimitPolicy{MaxConcurrency: 3, RequestsPerSecond: 50, Burst: 5})
		p.tailCfg.rescueCap = 300 * time.Millisecond

		var wg sync.WaitGroup
		errs := make(chan error, 10)
		for i := range 10 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				res, err := p.Search(context.Background(), engine.Query{
					Query:     fmt.Sprintf("pi-mcp-adapter-%d", idx),
					Vertical:  engine.VerticalAuto,
					TimeoutMs: 1000,
				})
				if err != nil {
					errs <- err
					return
				}
				if res.Status != engine.VerdictPartial || len(res.Results) == 0 {
					errs <- fmt.Errorf("query %d starved rescue: status=%q results=%d engines=%+v", idx, res.Status, len(res.Results), res.Engines)
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("serialized mwmbl storm failed: %v", err)
		}
		if got := ddgHits.Load(); got != 1 {
			t.Fatalf("ddg upstream calls = %d, want 1", got)
		}
		if ci := realSched.Circuit("mwmbl"); ci.State != "closed" {
			t.Fatalf("mwmbl circuit after storm = %+v, want closed", ci)
		}
		if ci := realSched.Circuit("hn"); ci.State != "closed" {
			t.Fatalf("hn circuit after storm = %+v, want closed", ci)
		}
	})
}

func TestPipelineTierCPrimaryDeferTierBAndFailover(t *testing.T) {
	t.Parallel()

	var tierBCalls atomic.Int32
	var tierCEmpty atomic.Bool
	searx := &fakeEngine{
		id: "searxng", tier: engine.TierC, verticals: []engine.Vertical{engine.VerticalWeb, engine.VerticalNews, engine.VerticalDocs, engine.VerticalCode, engine.VerticalPapers},
		searchOK: true, enabled: true,
		searchFn: func(_ context.Context, _ engine.Query) engine.Response {
			if tierCEmpty.Load() {
				return engine.Response{Status: engine.StatusEmpty}
			}
			return engine.Response{
				Status: engine.StatusOK,
				Hits: []engine.RawHit{
					{URL: "https://example.org/searx-hit", Title: "SearXNG Hit", Snippet: "Served by Tier C"},
				},
			}
		},
	}
	ddg := &fakeEngine{
		id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, searchOK: true, enabled: true,
		searchFn: func(_ context.Context, _ engine.Query) engine.Response {
			tierBCalls.Add(1)
			return engine.Response{
				Status: engine.StatusOK,
				Hits:   []engine.RawHit{{URL: "https://example.org/ddg-fallback", Title: "DDG Failover"}},
			}
		},
	}

	p := New(config.Default(), []engine.Engine{searx, ddg}, fakeNorm{}, nil, scheduler.New(12, 16, 4), &fakeMetrics{}, nil)

	// Healthy Tier C primary returns VerdictOK without calling Tier B.
	res, err := p.Search(context.Background(), engine.Query{Query: "blacksmith cicd", Vertical: engine.VerticalAuto})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if res.Status != engine.VerdictOK || len(res.Results) != 1 || tierBCalls.Load() != 0 {
		t.Fatalf("expected healthy Tier C primary to skip Tier B: status=%q results=%d tierBCalls=%d", res.Status, len(res.Results), tierBCalls.Load())
	}

	// When Tier C returns empty, Tier B failover runs automatically.
	tierCEmpty.Store(true)
	resFB, err := p.Search(context.Background(), engine.Query{Query: "blacksmith cicd", Vertical: engine.VerticalAuto})
	if err != nil {
		t.Fatalf("Search failover failed: %v", err)
	}
	if len(resFB.Results) != 1 || resFB.Results[0].URL != "https://example.org/ddg-fallback" || tierBCalls.Load() != 1 {
		t.Fatalf("expected Tier B failover on empty Tier C: results=%+v tierBCalls=%d", resFB.Results, tierBCalls.Load())
	}
}

func TestPipelineUnprefixedDocsSoftBoostPreservesWebHits(t *testing.T) {
	t.Parallel()

	npmLookup := &fakeLookupEngine{
		fakeEngine: fakeEngine{id: "npm", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPackages}, searchOK: true, enabled: true},
		kinds:      []engine.LookupKind{engine.LookupKindPackage},
		lookupFn: func(_ context.Context, _ engine.LookupRequest) (engine.LookupResult, error) {
			return engine.LookupResult{
				Status: engine.LookupStatusOK, Kind: engine.LookupKindPackage, Target: "sqlite",
				Links: []engine.LookupLink{{Label: "Homepage", URL: "https://wrapper.example.com"}},
			}, nil
		},
	}
	searx := &fakeEngine{
		id: "searxng", tier: engine.TierC, verticals: []engine.Vertical{engine.VerticalWeb, engine.VerticalDocs},
		searchOK: true, enabled: true,
		searchFn: func(_ context.Context, _ engine.Query) engine.Response {
			return engine.Response{
				Status: engine.StatusOK,
				Hits: []engine.RawHit{
					{URL: "https://www.sqlite.org/fts5.html", Title: "SQLite FTS5 Extension", Snippet: "BM25 ranking"},
				},
			}
		},
	}

	p := New(config.Default(), []engine.Engine{npmLookup, searx}, fakeNorm{}, nil, scheduler.New(12, 16, 4), &fakeMetrics{}, nil)
	res, err := p.Search(context.Background(), engine.Query{Query: "SQLite FTS5 bm25 ranking syntax", Vertical: engine.VerticalDocs})
	if err != nil {
		t.Fatalf("Search unprefixed docs failed: %v", err)
	}
	if len(res.Results) == 0 || res.Results[0].URL != "https://www.sqlite.org/fts5.html" {
		t.Fatalf("unprefixed docs must not hard-drop sqlite.org hits, got %+v", res.Results)
	}
}
