package router

import (
	"context"
	"slices"
	"testing"

	"github.com/webtile-oss/search/internal/engine"
)

type stubEngine struct {
	id             string
	tier           engine.Tier
	verticals      []engine.Vertical
	supportsSearch bool
	enabled        bool
	requiresKey    bool
	keyConfigured  bool
}

func (s *stubEngine) ID() string                   { return s.id }
func (s *stubEngine) Tier() engine.Tier            { return s.tier }
func (s *stubEngine) Verticals() []engine.Vertical { return s.verticals }
func (s *stubEngine) SupportsSearch() bool         { return s.supportsSearch }
func (s *stubEngine) Enabled() bool                { return s.enabled }
func (s *stubEngine) RequiresKey() bool            { return s.requiresKey }
func (s *stubEngine) KeyConfigured() bool          { return s.keyConfigured }
func (s *stubEngine) KeySource() string            { return "none" }
func (s *stubEngine) DefaultLicense() string       { return "" }
func (s *stubEngine) RateLimitDesc() string        { return "" }
func (s *stubEngine) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 1, RequestsPerSecond: 1, Burst: 1}
}
func (s *stubEngine) Search(context.Context, engine.Query) engine.Response {
	return engine.Response{Status: engine.StatusEmpty}
}

func sampleEngines() []engine.Engine {
	return []engine.Engine{
		&stubEngine{id: "github", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalCode}, supportsSearch: true, enabled: true},
		&stubEngine{id: "npm", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPackages}, supportsSearch: true, enabled: true},
		&stubEngine{id: "pypi", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPackages}, supportsSearch: false, enabled: true},
		&stubEngine{id: "crates", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPackages}, supportsSearch: true, enabled: true},
		&stubEngine{id: "gopkg", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPackages}, supportsSearch: true, enabled: true},
		&stubEngine{id: "openalex", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPapers}, supportsSearch: true, enabled: true},
		&stubEngine{id: "arxiv", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPapers}, supportsSearch: true, enabled: true},
		&stubEngine{id: "crossref", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalPapers}, supportsSearch: true, enabled: true},
		&stubEngine{id: "hn", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalDiscussions}, supportsSearch: true, enabled: true},
		&stubEngine{id: "stackexchange", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalDiscussions}, supportsSearch: true, enabled: true},
		&stubEngine{id: "wikipedia", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalReference}, supportsSearch: true, enabled: true},
		&stubEngine{id: "gdelt", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalNews}, supportsSearch: true, enabled: false},
		&stubEngine{id: "llms_txt", tier: engine.TierA, verticals: []engine.Vertical{engine.VerticalDocs}, supportsSearch: false, enabled: true},
		&stubEngine{id: "ddg", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, supportsSearch: true, enabled: true},
		&stubEngine{id: "mwmbl", tier: engine.TierB, verticals: []engine.Vertical{engine.VerticalWeb}, supportsSearch: true, enabled: true},
		&stubEngine{id: "searxng", tier: engine.TierC, verticals: []engine.Vertical{engine.VerticalWeb}, supportsSearch: true, enabled: true, requiresKey: true, keyConfigured: true},
		&stubEngine{id: "kagi", tier: engine.TierC, verticals: []engine.Vertical{engine.VerticalWeb}, supportsSearch: true, enabled: false, requiresKey: true, keyConfigured: false},
	}
}

func TestRoute(t *testing.T) {
	all := sampleEngines()

	t.Run("exact DOI short-circuits to papers", func(t *testing.T) {
		info, sel := Route(engine.Query{Query: "10.1145/3290605.3300233", Vertical: engine.VerticalAuto}, all)
		if info.ResolvedVertical != engine.VerticalPapers {
			t.Fatalf("ResolvedVertical = %q, want papers", info.ResolvedVertical)
		}
		if !slices.Contains(info.SelectedEngines, "crossref") || !slices.Contains(info.SelectedEngines, "openalex") {
			t.Fatalf("expected paper engines, got %v", info.SelectedEngines)
		}
		if slices.Contains(info.SelectedEngines, "ddg") {
			t.Fatalf("unexpected web engine on exact DOI short-circuit: %v", info.SelectedEngines)
		}
		if len(sel) != len(info.SelectedEngines) {
			t.Fatalf("mismatch between SelectedEngines and returned slice")
		}
	})

	t.Run("exact arXiv short-circuits to papers", func(t *testing.T) {
		info, _ := Route(engine.Query{Query: "arXiv:2401.12345", Vertical: engine.VerticalAuto}, all)
		if info.ResolvedVertical != engine.VerticalPapers {
			t.Fatalf("ResolvedVertical = %q, want papers", info.ResolvedVertical)
		}
	})

	t.Run("ecosystem prefix npm: routes to npm", func(t *testing.T) {
		info, _ := Route(engine.Query{Query: "npm:zod", Vertical: engine.VerticalAuto}, all)
		if info.ResolvedVertical != engine.VerticalPackages {
			t.Fatalf("ResolvedVertical = %q, want packages", info.ResolvedVertical)
		}
		if !slices.Equal(info.SelectedEngines, []string{"npm"}) {
			t.Fatalf("SelectedEngines = %v, want [npm]", info.SelectedEngines)
		}
	})

	t.Run("ecosystem prefix pypi: falls back to web because pypi has SupportsSearch=false", func(t *testing.T) {
		info, _ := Route(engine.Query{Query: "pypi:fastapi", Vertical: engine.VerticalAuto}, all)
		if info.ResolvedVertical != engine.VerticalPackages {
			t.Fatalf("ResolvedVertical = %q, want packages", info.ResolvedVertical)
		}
		if !slices.Contains(info.SelectedEngines, "ddg") {
			t.Fatalf("expected web fallback for pypi:, got %v", info.SelectedEngines)
		}
		if slices.Contains(info.SelectedEngines, "pypi") {
			t.Fatalf("pypi does not support search, must be skipped")
		}
	})

	t.Run("Q4 auto general and domain-scoped always include Tier B + Tier C web engines", func(t *testing.T) {
		info, sel := Route(engine.Query{
			Query:          "golang panic nil pointer dereference",
			Vertical:       engine.VerticalAuto,
			IncludeDomains: []string{"go.dev"},
		}, all)
		if info.ResolvedVertical != engine.VerticalCode {
			t.Fatalf("ResolvedVertical = %q, want code", info.ResolvedVertical)
		}
		if !slices.Contains(info.SelectedEngines, "ddg") || !slices.Contains(info.SelectedEngines, "mwmbl") || !slices.Contains(info.SelectedEngines, "searxng") {
			t.Fatalf("missing web/BYOK engines in auto route: %v", info.SelectedEngines)
		}
		tierACount := 0
		for _, e := range sel {
			if e.Tier() == engine.TierA {
				tierACount++
			}
		}
		if tierACount < 1 || tierACount > 2 {
			t.Fatalf("expected 1..2 Tier A enrichment engines, got %d (%v)", tierACount, info.SelectedEngines)
		}
	})

	t.Run("IncludeEngines overrides default and allows opt-in gdelt unless key-missing", func(t *testing.T) {
		info, _ := Route(engine.Query{
			Query:          "semiconductor supply chain",
			Vertical:       engine.VerticalAuto,
			IncludeEngines: []string{"gdelt", "kagi", "ddg"},
			ExcludeEngines: []string{"ddg"},
		}, all)
		if !slices.Contains(info.SelectedEngines, "gdelt") {
			t.Fatalf("expected opt-in gdelt to be allowed when explicitly included: %v", info.SelectedEngines)
		}
		if slices.Contains(info.SelectedEngines, "kagi") {
			t.Fatalf("kagi requires missing key and must not be selected: %v", info.SelectedEngines)
		}
		if slices.Contains(info.SelectedEngines, "ddg") {
			t.Fatalf("ddg was excluded and must not be selected: %v", info.SelectedEngines)
		}
	})

	t.Run("explicit docs vertical selects web/BYOK + github", func(t *testing.T) {
		info, _ := Route(engine.Query{Query: "tokio async runtime", Vertical: engine.VerticalDocs}, all)
		if info.ResolvedVertical != engine.VerticalDocs {
			t.Fatalf("ResolvedVertical = %q, want docs", info.ResolvedVertical)
		}
		if !slices.Contains(info.SelectedEngines, "ddg") || !slices.Contains(info.SelectedEngines, "github") {
			t.Fatalf("docs vertical missing ddg or github: %v", info.SelectedEngines)
		}
	})

	t.Run("explicit news vertical omits default-disabled gdelt unless explicitly enabled or included", func(t *testing.T) {
		info, _ := Route(engine.Query{Query: "semiconductor news", Vertical: engine.VerticalNews}, all)
		if slices.Contains(info.SelectedEngines, "gdelt") {
			t.Fatalf("expected disabled gdelt omitted on explicit vertical=news, got %v", info.SelectedEngines)
		}
		infoIncl, _ := Route(engine.Query{Query: "semiconductor news", Vertical: engine.VerticalNews, IncludeEngines: []string{"gdelt"}}, all)
		if !slices.Contains(infoIncl.SelectedEngines, "gdelt") {
			t.Fatalf("expected explicitly included gdelt on vertical=news, got %v", infoIncl.SelectedEngines)
		}
	})

	t.Run("RoutePlan records short-circuit metadata and strips ecosystem prefixes", func(t *testing.T) {
		rr := RoutePlan(engine.Query{Query: "npm:zod schema", Vertical: engine.VerticalAuto}, all)
		if !rr.ShortCircuit || rr.ShortCircuitEco != "npm" || rr.NormalizedQuery != "zod schema" {
			t.Fatalf("unexpected RoutePlan for npm:zod: %+v", rr)
		}
		if len(rr.WebFallback) == 0 {
			t.Fatalf("expected WebFallback engines for npm: short-circuit")
		}
		rrPy := RoutePlan(engine.Query{Query: "pypi:httpx", Vertical: engine.VerticalAuto}, all)
		if !rrPy.ShortCircuit || rrPy.ShortCircuitEco != "pypi" || !slices.Equal(rrPy.WebFallbackDomains, []string{"pypi.org"}) {
			t.Fatalf("unexpected RoutePlan for pypi:httpx: %+v", rrPy)
		}
	})

	t.Run("Go compiler directives are not hijacked as go: package short-circuits", func(t *testing.T) {
		for _, q := range []string{
			"what does go:embed do in golang",
			"go:embed tutorial",
			"go:generate example",
			"go:build linux",
			"go:cgo_import_dynamic usage",
		} {
			rr := RoutePlan(engine.Query{Query: q, Vertical: engine.VerticalAuto}, all)
			if rr.ShortCircuit || rr.ShortCircuitEco != "" {
				t.Fatalf("query %q unexpectedly short-circuited: %+v", q, rr)
			}
			if rr.NormalizedQuery != q {
				t.Fatalf("query %q unexpectedly stripped to %q", q, rr.NormalizedQuery)
			}
			if !slices.Contains(rr.Info.SelectedEngines, "ddg") {
				t.Fatalf("query %q should route to web/code engines, got %v", q, rr.Info.SelectedEngines)
			}
		}
	})
}

func TestExtractDocsPackageHint(t *testing.T) {
	tests := []struct {
		query   string
		wantEco string
		wantPkg string
		wantOK  bool
	}{
		{"npm:zod validation", "npm", "zod", true},
		{"pypi:fastapi", "pypi", "fastapi", true},
		{"cargo:tokio", "cargo", "tokio", true},
		{"go:github.com/gin-gonic/gin", "go", "github.com/gin-gonic/gin", true},
		{"rust serde docs", "cargo", "serde", true},
		{"python httpx documentation", "pypi", "httpx", true},
		{"cobra api reference", "", "cobra", true},
		{"docs documentation guide", "", "", false},
	}

	for _, tc := range tests {
		eco, pkg, ok := ExtractDocsPackageHint(tc.query)
		if eco != tc.wantEco || pkg != tc.wantPkg || ok != tc.wantOK {
			t.Errorf("ExtractDocsPackageHint(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.query, eco, pkg, ok, tc.wantEco, tc.wantPkg, tc.wantOK)
		}
	}
}

func TestSelectTierARescue(t *testing.T) {
	all := sampleEngines()

	t.Run("dev and tool queries include hn, wikipedia, and github", func(t *testing.T) {
		for _, q := range []string{
			"blacksmith cicd",
			"pi-mcp-adapter",
			"google antigravity ide",
			"go 1.27 release notes",
			"devpost hackathons devnetwork",
			"webtile-oss/search",
		} {
			sel := SelectTierARescue(engine.Query{Query: q}, all, []string{"ddg", "mwmbl"})
			got := make([]string, len(sel))
			for i, e := range sel {
				got[i] = e.ID()
			}
			if !slices.Equal(got, []string{"hn", "wikipedia", "github"}) {
				t.Errorf("SelectTierARescue(%q) = %v, want [hn wikipedia github]", q, got)
			}
		}
	})

	t.Run("general queries include hn and wikipedia without consuming github quota", func(t *testing.T) {
		for _, q := range []string{
			"claude mythos",
			"astra gpt",
			"french revolution timeline",
			"2026-12-16 weather forecast",
		} {
			sel := SelectTierARescue(engine.Query{Query: q}, all, []string{"ddg", "mwmbl"})
			got := make([]string, len(sel))
			for i, e := range sel {
				got[i] = e.ID()
			}
			if !slices.Equal(got, []string{"hn", "wikipedia"}) {
				t.Errorf("SelectTierARescue(%q) = %v, want [hn wikipedia]", q, got)
			}
		}
	})

	t.Run("respects ExcludeEngines and skips already-selected engines", func(t *testing.T) {
		sel := SelectTierARescue(
			engine.Query{Query: "blacksmith cicd", ExcludeEngines: []string{"wikipedia"}},
			all,
			[]string{"ddg", "github"},
		)
		got := make([]string, len(sel))
		for i, e := range sel {
			got[i] = e.ID()
		}
		if !slices.Equal(got, []string{"hn"}) {
			t.Fatalf("SelectTierARescue with exclude+alreadySelected = %v, want [hn]", got)
		}
	})
}

func TestRecencyPhrasesRouteToNews(t *testing.T) {
	for _, q := range []string{"kubernetes outage today", "rust compiler latest changes", "postgres 18 recently announced features"} {
		if !hasRecencyIntent(q) {
			t.Errorf("hasRecencyIntent(%q) = false", q)
		}
	}
	for _, q := range []string{"golang errgroup cancel", "latestness of caches"} {
		if hasRecencyIntent(q) {
			t.Errorf("hasRecencyIntent(%q) = true", q)
		}
	}
	if got := detectHeuristicVertical("anything new from the team announced"); got != engine.VerticalNews {
		t.Errorf("plain recency query = %s, want news", got)
	}
}
