package fusion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/urlnorm"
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

func TestFuseAutoTierACapBackfillWebExemptionAndMultibyteBudget(t *testing.T) {
	// 1. Trailing-dot normalization on IncludeDomains / ExcludeDomains.
	resDot, err := Fuse(context.Background(), engine.Query{
		Query:          "test",
		ExcludeDomains: []string{"evil.com."},
		MaxResults:     10,
	}, []EngineHitSet{{
		EngineID: "ddg",
		Tier:     engine.TierB,
		Hits: []engine.RawHit{
			{URL: "https://evil.com/bad", Title: "Evil"},
			{URL: "https://good.com/ok", Title: "Good"},
		},
	}}, fakeNorm{}, nil)
	if err != nil || len(resDot.Results) != 1 || resDot.Results[0].Domain != "good.com" {
		t.Fatalf("trailing-dot exclude domain failed: %+v err=%v", resDot, err)
	}

	// 2. vertical=auto caps Tier A-only hits to max(1, min(2, maxResults/2)) when web hits exist,
	// and backfills if web hits are fewer than needed.
	tierAHits := make([]engine.RawHit, 5)
	for i := range tierAHits {
		tierAHits[i] = engine.RawHit{URL: "https://github.com/org/repo" + string(rune('a'+i)), Title: "Repo"}
	}
	webHits := make([]engine.RawHit, 4)
	for i := range webHits {
		webHits[i] = engine.RawHit{URL: "https://web.example/" + string(rune('a'+i)), Title: "Web"}
	}
	resCap, err := Fuse(context.Background(), engine.Query{
		Query:      "test",
		Vertical:   engine.VerticalAuto,
		MaxResults: 4,
	}, []EngineHitSet{
		{EngineID: "github", Tier: engine.TierA, Hits: tierAHits},
		{EngineID: "ddg", Tier: engine.TierB, Hits: webHits},
	}, fakeNorm{}, nil)
	if err != nil || len(resCap.Results) != 4 {
		t.Fatalf("auto TierA cap failed: len=%d err=%v", len(resCap.Results), err)
	}
	tierACnt := 0
	for _, r := range resCap.Results {
		if r.Sources[0].Tier == engine.TierA {
			tierACnt++
		}
	}
	if tierACnt != 2 {
		t.Fatalf("expected 2 Tier A hits (cap = min(2, 4/2)), got %d", tierACnt)
	}

	// Backfill when web hits are fewer than needed (only 1 web hit for MaxResults=4 -> 3 Tier A + 1 Web).
	resBackfill, err := Fuse(context.Background(), engine.Query{
		Query:      "test",
		Vertical:   engine.VerticalAuto,
		MaxResults: 4,
	}, []EngineHitSet{
		{EngineID: "github", Tier: engine.TierA, Hits: tierAHits},
		{EngineID: "ddg", Tier: engine.TierB, Hits: webHits[:1]},
	}, fakeNorm{}, nil)
	if err != nil || len(resBackfill.Results) != 4 {
		t.Fatalf("backfill failed: len=%d err=%v", len(resBackfill.Results), err)
	}

	// 3. FuseWithOptions WebIncludeDomains filters web-lane engines only, keeping github + llms_txt.
	resWebScoped, err := FuseWithOptions(context.Background(), engine.Query{
		Query:      "zod",
		Vertical:   engine.VerticalDocs,
		MaxResults: 10,
	}, []EngineHitSet{
		{EngineID: "github", Tier: engine.TierA, Hits: []engine.RawHit{{URL: "https://github.com/colinhacks/zod", Title: "colinhacks/zod"}}},
		{EngineID: "ddg", Tier: engine.TierB, Hits: []engine.RawHit{
			{URL: "https://zod.dev/basics", Title: "Zod Docs"},
			{URL: "https://random.blog/zod", Title: "Blog"},
		}},
	}, fakeNorm{}, nil, Options{WebIncludeDomains: []string{"zod.dev"}})
	if err != nil || len(resWebScoped.Results) != 2 {
		t.Fatalf("expected github + zod.dev docs (blog filtered), got %+v err=%v", resWebScoped, err)
	}

	// 4. Tier B and Tier C default RRF weights are equal (1.0), so consensus/tie-break works symmetrically.
	resWeights, err := Fuse(context.Background(), engine.Query{Query: "unrelated", MaxResults: 10}, []EngineHitSet{
		{EngineID: "ddg", Tier: engine.TierB, Hits: []engine.RawHit{{URL: "https://a.example/item", Title: "A"}}},
		{EngineID: "kagi", Tier: engine.TierC, Hits: []engine.RawHit{{URL: "https://b.example/item", Title: "B"}}},
	}, fakeNorm{}, nil)
	if err != nil || len(resWeights.Results) != 2 {
		t.Fatalf("weights test failed: %+v err=%v", resWeights, err)
	}
	if resWeights.Results[0].Score != resWeights.Results[1].Score {
		t.Fatalf("expected equal Tier B and Tier C RRF weight (1.0): %v vs %v", resWeights.Results[0].Score, resWeights.Results[1].Score)
	}

	// 5. Multibyte UTF-8 + JSON-escaped snippet fits MaxResponseChars cleanly via binary search.
	multiSnippet := strings.Repeat("日本語<tag> ", 40)
	resBudget, err := Fuse(context.Background(), engine.Query{
		Query:            "unicode",
		MaxResults:       1,
		MaxSnippetChars:  1000,
		MaxResponseChars: 420,
	}, []EngineHitSet{
		{EngineID: "ddg", Tier: engine.TierB, Hits: []engine.RawHit{{URL: "https://example.org/u", Title: "U", Snippet: multiSnippet}}},
	}, fakeNorm{}, nil)
	if err != nil || len(resBudget.Results) != 1 || !resBudget.Truncated {
		t.Fatalf("multibyte budget failed: %+v err=%v", resBudget, err)
	}
	b, _ := json.Marshal(resBudget.Results)
	if len(b) > 420 {
		t.Fatalf("serialized multibyte result (%d bytes) exceeded 420", len(b))
	}
	if len(resBudget.Results[0].Snippet) == 0 {
		t.Fatalf("expected partial multibyte snippet preserved instead of cleared")
	}
}

func BenchmarkFuse(b *testing.B) {
	norm := urlnorm.New()
	q := engine.Query{
		Query:            "golang generics type constraints",
		Vertical:         engine.VerticalAuto,
		MaxResults:       10,
		MaxSnippetChars:  320,
		MaxResponseChars: 24000,
	}
	makeHits := func(prefix string, count int, wrapDDG bool) []engine.RawHit {
		hits := make([]engine.RawHit, 0, count)
		for i := range count {
			rawURL := fmt.Sprintf("https://docs.example.org/go/generics/item-%d?utm_source=%s&ref_src=test", i%12, prefix)
			if wrapDDG {
				rawURL = "https://duckduckgo.com/l/?uddg=" + url.QueryEscape(rawURL)
			}
			hits = append(hits, engine.RawHit{
				URL:      rawURL,
				Title:    fmt.Sprintf("Go generics guide %d (%s)", i, prefix),
				Snippet:  fmt.Sprintf("Detailed reference for golang generics and type constraints example %d from %s.", i, prefix),
				Vertical: engine.VerticalWeb,
			})
		}
		return hits
	}
	sets := []EngineHitSet{
		{EngineID: "ddg", Tier: engine.TierB, Hits: makeHits("ddg", 15, true)},
		{EngineID: "mwmbl", Tier: engine.TierB, Hits: makeHits("mwmbl", 15, false)},
		{EngineID: "github", Tier: engine.TierA, Hits: makeHits("github", 15, false)},
		{EngineID: "hn", Tier: engine.TierA, Hits: makeHits("hn", 15, false)},
	}
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		res, err := Fuse(ctx, q, sets, norm, nil)
		if err != nil || len(res.Results) != 10 {
			b.Fatalf("Fuse failed: len=%d err=%v", len(res.Results), err)
		}
	}
}
