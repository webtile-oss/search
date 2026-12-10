package fusion

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/engine"
)

type fakeNorm struct{}

func (fakeNorm) Normalize(raw string) (engine.NormalizedURL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return engine.NormalizedURL{}, err
	}
	cloaked := false
	if strings.Contains(u.Host, "duckduckgo.com") && u.Path == "/l/" {
		if target := u.Query().Get("uddg"); target != "" {
			u2, err := url.Parse(target)
			if err == nil {
				u = u2
				cloaked = true
			}
		}
	}
	if strings.Contains(u.Path, "/go/v1/") {
		cloaked = true
	}
	host := strings.ToLower(u.Hostname())
	cid := host + strings.TrimSuffix(u.EscapedPath(), "/")
	return engine.NormalizedURL{
		Canonical:   u.String(),
		CanonicalID: cid,
		Domain:      host,
		Cloaked:     cloaked,
	}, nil
}

type fakeReranker struct {
	scores []float64
	err    error
}

func (f fakeReranker) Rerank(_ context.Context, _ string, _ []engine.ResultItem) ([]float64, error) {
	return f.scores, f.err
}

func TestFuseDomainFilterSubdomainAware(t *testing.T) {
	sets := []EngineHitSet{
		{
			EngineID: "ddg",
			Tier:     engine.TierB,
			Hits: []engine.RawHit{
				{URL: "https://docs.python.org/3/", Title: "Python Docs"},
				{URL: "https://notpython.org/fake", Title: "Not Python"},
				{URL: "https://sub.docs.python.org/guide", Title: "Sub Python"},
			},
		},
	}
	q := engine.Query{
		Query:          "python",
		IncludeDomains: []string{"python.org"},
		ExcludeDomains: []string{"sub.docs.python.org"},
		MaxResults:     10,
	}
	res, err := Fuse(context.Background(), q, sets, fakeNorm{}, nil)
	if err != nil {
		t.Fatalf("Fuse error: %v", err)
	}
	if len(res.Results) != 1 || res.Results[0].Domain != "docs.python.org" {
		t.Fatalf("unexpected domain filter results: %+v", res.Results)
	}
	if res.TotalCandidates != 1 {
		t.Fatalf("TotalCandidates = %d, want 1 (filtered before scoring/slicing)", res.TotalCandidates)
	}
}

func TestFuseDedupConsensusAndTierAPreference(t *testing.T) {
	sets := []EngineHitSet{
		{
			EngineID: "ddg",
			Tier:     engine.TierB,
			Hits: []engine.RawHit{
				{URL: "https://example.org/a", Title: "A", Snippet: "short"},
				{URL: "https://example.org/b", Title: "B", Snippet: "only in ddg"},
			},
		},
		{
			EngineID: "github",
			Tier:     engine.TierA,
			Hits: []engine.RawHit{
				{
					URL:         "https://example.org/a/",
					Title:       "A Rich",
					Snippet:     "much richer Tier A description for A",
					License:     "MIT",
					Attribution: "GitHub",
					Structured:  map[string]any{"stars": 42},
				},
			},
		},
	}

	res, err := Fuse(context.Background(), engine.Query{Query: "a", Vertical: engine.VerticalCode, MaxResults: 10}, sets, fakeNorm{}, nil)
	if err != nil {
		t.Fatalf("Fuse error: %v", err)
	}
	if len(res.Results) != 2 {
		t.Fatalf("len(Results) = %d, want 2", len(res.Results))
	}
	top := res.Results[0]
	if top.CanonicalID != "example.org/a" || len(top.Sources) != 2 {
		t.Fatalf("expected consensus item first with 2 sources, got %+v", top)
	}
	if top.Title != "A Rich" || top.License != "MIT" || top.Structured["stars"] != 42 {
		t.Fatalf("expected Tier A metadata preference, got %+v", top)
	}
}

func TestFuseCloakedDownrankAndRerankerFallback(t *testing.T) {
	sets := []EngineHitSet{
		{
			EngineID: "ddg",
			Tier:     engine.TierB,
			Hits: []engine.RawHit{
				{URL: "https://search.brave.com/go/v1/abc", Title: "Cloaked", Snippet: "test"},
				{URL: "https://clean.example/page", Title: "Clean", Snippet: "test"},
			},
		},
	}

	// Reranker error must fall back cleanly without failing Fuse.
	res, err := Fuse(context.Background(), engine.Query{Query: "test", MaxResults: 10}, sets, fakeNorm{}, fakeReranker{err: errors.New("boom")})
	if err != nil {
		t.Fatalf("Fuse error: %v", err)
	}
	if res.Results[0].Domain != "clean.example" || !res.Results[1].Cloaked {
		t.Fatalf("expected clean.example first and cloaked second: %+v", res.Results)
	}

	// Reranker success flips order cleanly.
	res2, err := Fuse(context.Background(), engine.Query{Query: "test", MaxResults: 10}, sets, fakeNorm{}, fakeReranker{scores: []float64{10.0, 0.1}})
	if err != nil {
		t.Fatalf("Fuse error: %v", err)
	}
	if res2.Results[0].Domain != "search.brave.com" {
		t.Fatalf("expected reranker to promote item 0, got %+v", res2.Results)
	}
}

func TestFuseDeterministicTieBreakAndBudgets(t *testing.T) {
	sets := []EngineHitSet{
		{
			EngineID: "ddg",
			Tier:     engine.TierB,
			Hits: []engine.RawHit{
				{URL: "https://z.example/1", Title: "Z", Snippet: strings.Repeat("word ", 80)},
			},
		},
		{
			EngineID: "mwmbl",
			Tier:     engine.TierB,
			Hits: []engine.RawHit{
				{URL: "https://a.example/1", Title: "A", Snippet: strings.Repeat("word ", 80)},
			},
		},
	}

	res, err := Fuse(context.Background(), engine.Query{
		Query:            "unrelated",
		MaxResults:       10,
		MaxSnippetChars:  80,
		MaxResponseChars: 500,
	}, sets, fakeNorm{}, nil)
	if err != nil {
		t.Fatalf("Fuse error: %v", err)
	}
	if !res.Truncated {
		t.Fatalf("expected Truncated=true due to MaxResponseChars budget")
	}
	if len(res.Results) != 1 || res.Results[0].CanonicalID != "a.example/1" {
		t.Fatalf("expected lexical tie-break to pick a.example/1 and budget cap to 1 item, got %+v", res.Results)
	}
	if len([]rune(res.Results[0].Snippet)) > 80 {
		t.Fatalf("snippet exceeds MaxSnippetChars: %d", len([]rune(res.Results[0].Snippet)))
	}
	b, _ := json.Marshal(res.Results)
	if len(b) > 500 {
		t.Fatalf("serialized results (%d bytes) exceed MaxResponseChars 500", len(b))
	}
}
