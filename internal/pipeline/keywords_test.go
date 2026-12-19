package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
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
