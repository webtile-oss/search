package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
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
			return "", errors.New("not found")
		}),
	)

	engRes, err := p.Engines(context.Background(), "")
	if err != nil {
		t.Fatalf("Engines error: %v", err)
	}
	if !engRes.Siblings.ScrapeDetected || engRes.Siblings.FocusDetected {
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
