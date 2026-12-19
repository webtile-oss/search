package pipeline

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/fusion"
)

func TestCoreKeywords(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"liquid fill scroll animation react component mobile", "liquid fill scroll", true},
		{"golang errgroup context cancel example", "golang errgroup context", true},
		{"How do I use the Go errgroup with context?", "Go errgroup context", true},
		{"rust tokio select", "", false},              // already short
		{"golang errgroup", "", false},                // already short
		{`"exact phrase" with more words`, "", false}, // quoted phrase
		{"site:example.com long query words here", "", false},
		{"repo:owner/name issue about the crash", "", false},
		{"react hooks -class components tutorial", "", false}, // exclusion operator
		{"the of and for to", "", false},                      // nothing but filler
	}
	for _, tc := range cases {
		got, ok := coreKeywords(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("coreKeywords(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

type conjunctiveFake struct{ fakeEngine }

func (*conjunctiveFake) ConjunctiveMatch() bool { return true }

func TestRetryCoreKeywords(t *testing.T) {
	const long = "liquid fill scroll animation react component mobile"
	var seen []string
	search := func(_ context.Context, q engine.Query) engine.Response {
		seen = append(seen, q.Query)
		if strings.Fields(q.Query)[0] == "liquid" && len(strings.Fields(q.Query)) == 3 {
			return engine.Response{Status: engine.StatusOK, Hits: []engine.RawHit{{URL: "https://example.org/fill", Title: "Fill"}}}
		}
		return engine.Response{Status: engine.StatusEmpty}
	}
	p := New(config.Default(), nil, fakeNorm{}, nil, newFakeScheduler(), &fakeMetrics{}, nil)

	t.Run("conjunctive empty retries once with core keywords", func(t *testing.T) {
		seen = nil
		e := &conjunctiveFake{fakeEngine{id: "github", tier: engine.TierA, searchOK: true, enabled: true, searchFn: search}}
		q := engine.Query{Query: long}
		resp := p.retryCoreKeywords(t.Context(), q, e, e.Search(t.Context(), q))
		if resp.Status != engine.StatusOK || len(resp.Hits) != 1 {
			t.Fatalf("resp = %+v, want OK with 1 hit", resp)
		}
		if !strings.Contains(resp.Reason, `core keywords "liquid fill scroll"`) {
			t.Fatalf("reason %q does not disclose the retry", resp.Reason)
		}
		if len(seen) != 2 || seen[1] != "liquid fill scroll" {
			t.Fatalf("queries = %q, want original then core", seen)
		}
	})

	t.Run("non-conjunctive engine is not retried", func(t *testing.T) {
		seen = nil
		e := &fakeEngine{id: "wikipedia", tier: engine.TierA, searchOK: true, enabled: true, searchFn: search}
		q := engine.Query{Query: long}
		resp := p.retryCoreKeywords(t.Context(), q, e, e.Search(t.Context(), q))
		if resp.Status != engine.StatusEmpty || len(seen) != 1 {
			t.Fatalf("resp = %+v after %d calls, want one empty call", resp, len(seen))
		}
	})

	t.Run("still empty keeps empty and says so", func(t *testing.T) {
		seen = nil
		empty := func(_ context.Context, q engine.Query) engine.Response {
			seen = append(seen, q.Query)
			return engine.Response{Status: engine.StatusEmpty, Reason: "no results"}
		}
		e := &conjunctiveFake{fakeEngine{id: "hn", tier: engine.TierA, searchOK: true, enabled: true, searchFn: empty}}
		q := engine.Query{Query: long}
		resp := p.retryCoreKeywords(t.Context(), q, e, e.Search(t.Context(), q))
		if resp.Status != engine.StatusEmpty || len(seen) != 2 || !strings.Contains(resp.Reason, "also empty") {
			t.Fatalf("resp = %+v after %q", resp, seen)
		}
	})

	t.Run("errors and canceled contexts are not retried", func(t *testing.T) {
		seen = nil
		e := &conjunctiveFake{fakeEngine{id: "github", tier: engine.TierA, searchOK: true, enabled: true, searchFn: search}}
		q := engine.Query{Query: long}
		if resp := p.retryCoreKeywords(t.Context(), q, e, engine.Response{Status: engine.StatusRateLimited}); resp.Status != engine.StatusRateLimited {
			t.Fatalf("rate-limited response changed: %+v", resp)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if resp := p.retryCoreKeywords(ctx, q, e, engine.Response{Status: engine.StatusEmpty}); resp.Status != engine.StatusEmpty {
			t.Fatalf("canceled ctx response changed: %+v", resp)
		}
		if len(seen) != 0 {
			t.Fatalf("unexpected upstream calls %q", seen)
		}
	})
}

type focusedFake struct{ fakeEngine }

func (*focusedFake) PrefersCoreKeywords() bool { return true }

func TestFocusQuery(t *testing.T) {
	const long = "liquid fill scroll animation react component mobile"
	conj := &conjunctiveFake{fakeEngine{id: "github"}}
	wiki := &focusedFake{fakeEngine{id: "wikipedia"}}
	plain := &fakeEngine{id: "ddg"}

	q, note, words := focusQuery(engine.Query{Query: long}, conj)
	if q.Query != "liquid fill scroll" || !strings.Contains(note, `core keywords "liquid fill scroll"`) || words != nil {
		t.Fatalf("conjunctive long = %q %q %v", q.Query, note, words)
	}
	q, _, words = focusQuery(engine.Query{Query: long}, wiki)
	if q.Query != "liquid fill scroll" || len(words) != 7 {
		t.Fatalf("focused long = %q %v", q.Query, words)
	}
	if q, note, _ := focusQuery(engine.Query{Query: long}, plain); q.Query != long || note != "" {
		t.Fatalf("plain engine rewritten: %q %q", q.Query, note)
	}
	// 4-6 words keep the full query (retryCoreKeywords handles empties).
	if q, note, _ := focusQuery(engine.Query{Query: "golang errgroup context cancel example"}, conj); q.Query != "golang errgroup context cancel example" || note != "" {
		t.Fatalf("short query rewritten: %q %q", q.Query, note)
	}
}

func TestFilterByTitleWords(t *testing.T) {
	hits := []engine.RawHit{{Title: "Sculpture"}, {Title: "3D film"}, {Title: "Liquid-fill gauge"}, {Title: "React (software)"}}
	kept, dropped := filterByTitleWords(hits, contentWords("liquid fill scroll animation react component mobile"))
	if dropped != 2 || len(kept) != 2 || kept[0].Title != "Liquid-fill gauge" || kept[1].Title != "React (software)" {
		t.Fatalf("kept %+v dropped %d", kept, dropped)
	}
}

type slowFallback struct {
	fakeEngine
	delay time.Duration
}

func (*slowFallback) FallbackFor() string { return "ddg" }

func (f *slowFallback) Search(ctx context.Context, _ engine.Query) engine.Response {
	select {
	case <-time.After(f.delay):
		return engine.Response{Status: engine.StatusOK, Hits: []engine.RawHit{{URL: "https://fallback.example/a", Title: "A"}, {URL: "https://fallback.example/b", Title: "B"}}}
	case <-ctx.Done():
		return engine.Response{Status: engine.StatusTimeout, Reason: ctx.Err().Error()}
	}
}

func TestSoftTailSparesFallbackUntilEnoughHits(t *testing.T) {
	fast := func(n int) *fakeEngine {
		return &fakeEngine{id: "mwmbl", tier: engine.TierB, searchOK: true, enabled: true, searchFn: func(context.Context, engine.Query) engine.Response {
			hits := make([]engine.RawHit, n)
			for i := range hits {
				hits[i] = engine.RawHit{URL: fmt.Sprintf("https://fast.example/%d", i), Title: "F"}
			}
			return engine.Response{Status: engine.StatusOK, Hits: hits}
		}}
	}
	run := func(fastHits int) []fusion.EngineHitSet {
		fb := &slowFallback{fakeEngine: fakeEngine{id: "ddg_browser", tier: engine.TierB, searchOK: true, enabled: true}, delay: 300 * time.Millisecond}
		p := New(config.Default(), nil, fakeNorm{}, nil, newFakeScheduler(), &fakeMetrics{}, nil)
		p.tailCfg.softAfterHit = 20 * time.Millisecond
		p.tailCfg.softMaxStart = 20 * time.Millisecond
		_, sets := p.dispatchEngines(t.Context(), t.Context(), engine.Query{Query: "q"}, []engine.Engine{fast(fastHits), fb}, nil, false, false)
		return sets
	}
	has := func(sets []fusion.EngineHitSet, id string) bool {
		for _, s := range sets {
			if s.EngineID == id {
				return true
			}
		}
		return false
	}
	if sets := run(1); !has(sets, "ddg_browser") {
		t.Fatalf("with 1 fast hit the fallback must finish; sets = %+v", sets)
	}
	if sets := run(6); has(sets, "ddg_browser") {
		t.Fatalf("with 6 fast hits the fallback should be soft-cut; sets = %+v", sets)
	}
}
