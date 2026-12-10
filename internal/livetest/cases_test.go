//go:build live

package livetest

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/engines/vertical"
)

func TestLiveTierAVerticals(t *testing.T) {
	st, cfg := newLiveStack(t, nil)

	t.Run("github/search", func(t *testing.T) {
		res, elapsed := searchOrSkip(t, st, "tier-a/github-search", "github", engine.Query{
			Query:          "spf13/cobra",
			Vertical:       engine.VerticalCode,
			IncludeEngines: []string{"github"},
			MaxResults:     5,
			TimeoutMs:      15000,
			NoCache:        true,
		})
		validateSearchResultSchema(t, "tier-a/github-search", "github", res, elapsed)
		recordCase(caseResult{
			name:    "tier-a/github-search",
			status:  "PASS",
			engine:  "github",
			verdict: string(res.Status),
			hits:    len(res.Results),
			elapsed: elapsed,
			detail:  res.Results[0].URL,
		})
	})

	t.Run("github/lookup", func(t *testing.T) {
		res, elapsed := lookupOrSkip(t, "tier-a/github-lookup", "github", false, func(ctx context.Context) (engine.LookupResult, error) {
			return st.Service.Lookup(ctx, engine.LookupRequest{
				Kind:      engine.LookupKindRepo,
				Target:    "spf13/cobra",
				TimeoutMs: 15000,
				NoCache:   true,
			})
		})
		validateLookupResultSchema(t, "tier-a/github-lookup", "github", res, elapsed)
		if !strings.Contains(strings.ToLower(res.CanonicalURL), "github.com/spf13/cobra") {
			t.Fatalf("unexpected canonicalUrl %q", res.CanonicalURL)
		}
		recordCase(caseResult{
			name:    "tier-a/github-lookup",
			status:  "PASS",
			engine:  res.SourceEngine,
			verdict: string(res.Status),
			hits:    1,
			elapsed: elapsed,
			detail:  res.CanonicalURL,
		})
	})

	t.Run("npm/search", func(t *testing.T) {
		res, elapsed := searchOrSkip(t, st, "tier-a/npm-search", "npm", engine.Query{
			Query:          "npm:zod",
			Vertical:       engine.VerticalPackages,
			IncludeEngines: []string{"npm"},
			MaxResults:     5,
			TimeoutMs:      15000,
			NoCache:        true,
		})
		validateSearchResultSchema(t, "tier-a/npm-search", "npm", res, elapsed)
		recordCase(caseResult{
			name:    "tier-a/npm-search",
			status:  "PASS",
			engine:  "npm",
			verdict: string(res.Status),
			hits:    len(res.Results),
			elapsed: elapsed,
			detail:  res.Results[0].URL,
		})
	})

	t.Run("npm/lookup", func(t *testing.T) {
		res, elapsed := lookupOrSkip(t, "tier-a/npm-lookup", "npm", false, func(ctx context.Context) (engine.LookupResult, error) {
			return st.Service.Lookup(ctx, engine.LookupRequest{
				Kind:      engine.LookupKindPackage,
				Target:    "npm:zod",
				TimeoutMs: 15000,
				NoCache:   true,
			})
		})
		validateLookupResultSchema(t, "tier-a/npm-lookup", "npm", res, elapsed)
		if !strings.Contains(res.CanonicalURL, "npmjs.com/package/zod") {
			t.Fatalf("unexpected canonicalUrl %q", res.CanonicalURL)
		}
		if ver, _ := res.Metadata["version"].(string); ver == "" {
			t.Fatalf("expected non-empty version metadata, got %+v", res.Metadata)
		}
		recordCase(caseResult{
			name:    "tier-a/npm-lookup",
			status:  "PASS",
			engine:  res.SourceEngine,
			verdict: string(res.Status),
			hits:    1,
			elapsed: elapsed,
			detail:  res.CanonicalURL,
		})
	})

	t.Run("pypi/lookup", func(t *testing.T) {
		res, elapsed := lookupOrSkip(t, "tier-a/pypi-lookup", "pypi", false, func(ctx context.Context) (engine.LookupResult, error) {
			return st.Service.Lookup(ctx, engine.LookupRequest{
				Kind:      engine.LookupKindPackage,
				Target:    "pypi:httpx",
				TimeoutMs: 15000,
				NoCache:   true,
			})
		})
		validateLookupResultSchema(t, "tier-a/pypi-lookup", "pypi", res, elapsed)
		if !strings.Contains(strings.ToLower(res.CanonicalURL), "pypi.org/project/httpx") {
			t.Fatalf("unexpected canonicalUrl %q", res.CanonicalURL)
		}
		if ver, _ := res.Metadata["version"].(string); ver == "" {
			t.Fatalf("expected non-empty version metadata, got %+v", res.Metadata)
		}
		recordCase(caseResult{
			name:    "tier-a/pypi-lookup",
			status:  "PASS",
			engine:  res.SourceEngine,
			verdict: string(res.Status),
			hits:    1,
			elapsed: elapsed,
			detail:  res.CanonicalURL,
		})
	})

	t.Run("crates/search", func(t *testing.T) {
		res, elapsed := searchOrSkip(t, st, "tier-a/crates-search", "crates", engine.Query{
			Query:          "serde",
			Vertical:       engine.VerticalPackages,
			IncludeEngines: []string{"crates"},
			MaxResults:     5,
			TimeoutMs:      15000,
			NoCache:        true,
		})
		validateSearchResultSchema(t, "tier-a/crates-search", "crates", res, elapsed)
		recordCase(caseResult{
			name:    "tier-a/crates-search",
			status:  "PASS",
			engine:  "crates",
			verdict: string(res.Status),
			hits:    len(res.Results),
			elapsed: elapsed,
			detail:  res.Results[0].URL,
		})
	})

	t.Run("crates/lookup", func(t *testing.T) {
		res, elapsed := lookupOrSkip(t, "tier-a/crates-lookup", "crates", false, func(ctx context.Context) (engine.LookupResult, error) {
			return st.Service.Lookup(ctx, engine.LookupRequest{
				Kind:      engine.LookupKindPackage,
				Ecosystem: "cargo",
				Target:    "serde",
				TimeoutMs: 15000,
				NoCache:   true,
			})
		})
		validateLookupResultSchema(t, "tier-a/crates-lookup", "crates", res, elapsed)
		if !strings.Contains(res.CanonicalURL, "crates.io/crates/serde") {
			t.Fatalf("unexpected canonicalUrl %q", res.CanonicalURL)
		}
		if ver, _ := res.Metadata["version"].(string); ver == "" {
			t.Fatalf("expected non-empty version metadata, got %+v", res.Metadata)
		}
		recordCase(caseResult{
			name:    "tier-a/crates-lookup",
			status:  "PASS",
			engine:  res.SourceEngine,
			verdict: string(res.Status),
			hits:    1,
			elapsed: elapsed,
			detail:  res.CanonicalURL,
		})
	})

	t.Run("gopkg/lookup", func(t *testing.T) {
		res, elapsed := lookupOrSkip(t, "tier-a/gopkg-lookup", "gopkg", false, func(ctx context.Context) (engine.LookupResult, error) {
			return st.Service.Lookup(ctx, engine.LookupRequest{
				Kind:      engine.LookupKindPackage,
				Ecosystem: "go",
				Target:    "golang.org/x/net",
				TimeoutMs: 15000,
				NoCache:   true,
			})
		})
		validateLookupResultSchema(t, "tier-a/gopkg-lookup", "gopkg", res, elapsed)
		if res.CanonicalURL != "https://pkg.go.dev/golang.org/x/net" {
			t.Fatalf("unexpected canonicalUrl %q", res.CanonicalURL)
		}
		if ver, _ := res.Metadata["version"].(string); ver == "" {
			t.Fatalf("expected non-empty version metadata, got %+v", res.Metadata)
		}
		recordCase(caseResult{
			name:    "tier-a/gopkg-lookup",
			status:  "PASS",
			engine:  res.SourceEngine,
			verdict: string(res.Status),
			hits:    1,
			elapsed: elapsed,
			detail:  res.CanonicalURL,
		})
	})

	t.Run("openalex/search", func(t *testing.T) {
		res, elapsed := searchOrSkip(t, st, "tier-a/openalex-search", "openalex", engine.Query{
			Query:          "attention is all you need",
			Vertical:       engine.VerticalPapers,
			IncludeEngines: []string{"openalex"},
			MaxResults:     5,
			TimeoutMs:      15000,
			NoCache:        true,
		})
		validateSearchResultSchema(t, "tier-a/openalex-search", "openalex", res, elapsed)
		recordCase(caseResult{
			name:    "tier-a/openalex-search",
			status:  "PASS",
			engine:  "openalex",
			verdict: string(res.Status),
			hits:    len(res.Results),
			elapsed: elapsed,
			detail:  res.Results[0].Title,
		})
	})

	t.Run("openalex/doi-lookup", func(t *testing.T) {
		oa := vertical.NewOpenAlex(st.HTTP, cfg)
		res, elapsed := lookupOrSkip(t, "tier-a/openalex-doi", "openalex", false, func(ctx context.Context) (engine.LookupResult, error) {
			return oa.Lookup(ctx, engine.LookupRequest{
				Kind:      engine.LookupKindPaper,
				Target:    "10.1038/nature12373",
				TimeoutMs: 15000,
				NoCache:   true,
			})
		})
		validateLookupResultSchema(t, "tier-a/openalex-doi", "openalex", res, elapsed)
		recordCase(caseResult{
			name:    "tier-a/openalex-doi",
			status:  "PASS",
			engine:  res.SourceEngine,
			verdict: string(res.Status),
			hits:    1,
			elapsed: elapsed,
			detail:  res.Title,
		})
	})

	t.Run("arxiv/lookup", func(t *testing.T) {
		res, elapsed := lookupOrSkip(t, "tier-a/arxiv-lookup", "arxiv", false, func(ctx context.Context) (engine.LookupResult, error) {
			return st.Service.Lookup(ctx, engine.LookupRequest{
				Kind:      engine.LookupKindPaper,
				Target:    "arXiv:1706.03762",
				TimeoutMs: 15000,
				NoCache:   true,
			})
		})
		validateLookupResultSchema(t, "tier-a/arxiv-lookup", "arxiv", res, elapsed)
		if !strings.Contains(strings.ToLower(res.Title), "attention") {
			t.Fatalf("unexpected arXiv title %q", res.Title)
		}
		recordCase(caseResult{
			name:    "tier-a/arxiv-lookup",
			status:  "PASS",
			engine:  res.SourceEngine,
			verdict: string(res.Status),
			hits:    1,
			elapsed: elapsed,
			detail:  res.Title,
		})
	})

	t.Run("crossref/doi-lookup", func(t *testing.T) {
		res, elapsed := lookupOrSkip(t, "tier-a/crossref-doi", "crossref", false, func(ctx context.Context) (engine.LookupResult, error) {
			return st.Service.Lookup(ctx, engine.LookupRequest{
				Kind:      engine.LookupKindPaper,
				Target:    "10.1038/nature12373",
				TimeoutMs: 15000,
				NoCache:   true,
			})
		})
		validateLookupResultSchema(t, "tier-a/crossref-doi", "crossref", res, elapsed)
		recordCase(caseResult{
			name:    "tier-a/crossref-doi",
			status:  "PASS",
			engine:  res.SourceEngine,
			verdict: string(res.Status),
			hits:    1,
			elapsed: elapsed,
			detail:  res.Title,
		})
	})

	t.Run("hn/search", func(t *testing.T) {
		res, elapsed := searchOrSkip(t, st, "tier-a/hn-search", "hn", engine.Query{
			Query:          "sqlite",
			Vertical:       engine.VerticalDiscussions,
			IncludeEngines: []string{"hn"},
			MaxResults:     5,
			TimeoutMs:      15000,
			NoCache:        true,
		})
		validateSearchResultSchema(t, "tier-a/hn-search", "hn", res, elapsed)
		recordCase(caseResult{
			name:    "tier-a/hn-search",
			status:  "PASS",
			engine:  "hn",
			verdict: string(res.Status),
			hits:    len(res.Results),
			elapsed: elapsed,
			detail:  res.Results[0].Title,
		})
	})

	t.Run("stackexchange/search", func(t *testing.T) {
		res, elapsed := searchOrSkip(t, st, "tier-a/se-search", "stackexchange", engine.Query{
			Query:          "golang context cancel",
			Vertical:       engine.VerticalDiscussions,
			IncludeEngines: []string{"stackexchange"},
			MaxResults:     5,
			TimeoutMs:      15000,
			NoCache:        true,
		})
		validateSearchResultSchema(t, "tier-a/se-search", "stackexchange", res, elapsed)
		recordCase(caseResult{
			name:    "tier-a/se-search",
			status:  "PASS",
			engine:  "stackexchange",
			verdict: string(res.Status),
			hits:    len(res.Results),
			elapsed: elapsed,
			detail:  res.Results[0].URL,
		})
	})

	t.Run("wikipedia/search", func(t *testing.T) {
		res, elapsed := searchOrSkip(t, st, "tier-a/wiki-search", "wikipedia", engine.Query{
			Query:          "HTTP/2",
			Vertical:       engine.VerticalReference,
			IncludeEngines: []string{"wikipedia"},
			MaxResults:     5,
			TimeoutMs:      15000,
			NoCache:        true,
		})
		validateSearchResultSchema(t, "tier-a/wiki-search", "wikipedia", res, elapsed)
		recordCase(caseResult{
			name:    "tier-a/wiki-search",
			status:  "PASS",
			engine:  "wikipedia",
			verdict: string(res.Status),
			hits:    len(res.Results),
			elapsed: elapsed,
			detail:  res.Results[0].URL,
		})
	})

	t.Run("llms_txt/lookup", func(t *testing.T) {
		res, elapsed := lookupOrSkip(t, "tier-a/llmstxt-lookup", "llms_txt", true, func(ctx context.Context) (engine.LookupResult, error) {
			return st.Service.Lookup(ctx, engine.LookupRequest{
				Kind:      engine.LookupKindLLMsTxt,
				Target:    "modelcontextprotocol.io",
				TimeoutMs: 15000,
				NoCache:   true,
			})
		})
		validateLookupResultSchema(t, "tier-a/llmstxt-lookup", "llms_txt", res, elapsed)
		recordCase(caseResult{
			name:    "tier-a/llmstxt-lookup",
			status:  "PASS",
			engine:  res.SourceEngine,
			verdict: string(res.Status),
			hits:    len(res.Links),
			elapsed: elapsed,
			detail:  fmt.Sprintf("%s (links=%d)", res.CanonicalURL, len(res.Links)),
		})
	})
}

func TestLiveTierBWeb(t *testing.T) {
	st, _ := newLiveStack(t, func(cfg *config.Config) {
		cfg.TLSProfile = config.TLSProfileChrome
		cfg.EnableMwmbl = true
	})

	cases := []struct {
		name     string
		engineID string
		query    string
	}{
		{
			name:     "tier-b/ddg",
			engineID: "ddg",
			query:    "golang net/http client",
		},
		{
			name:     "tier-b/mwmbl",
			engineID: "mwmbl",
			query:    "rust programming language",
		},
	}

	for _, tc := range cases {
		t.Run(tc.engineID, func(t *testing.T) {
			res, elapsed := searchOrSkip(t, st, tc.name, tc.engineID, engine.Query{
				Query:          tc.query,
				Vertical:       engine.VerticalWeb,
				IncludeEngines: []string{tc.engineID},
				MaxResults:     5,
				TimeoutMs:      15000,
				NoCache:        true,
			})
			validateSearchResultSchema(t, tc.name, tc.engineID, res, elapsed)
			for i, item := range res.Results {
				if strings.Contains(item.URL, "duckduckgo.com/l/") {
					msg := fmt.Sprintf("result[%d] contains non-canonical DDG redirect wrapper: %q", i, item.URL)
					recordCase(caseResult{
						name:    tc.name,
						status:  "FAIL",
						engine:  tc.engineID,
						verdict: string(res.Status),
						hits:    len(res.Results),
						elapsed: elapsed,
						detail:  msg,
					})
					t.Fatal(msg)
				}
			}
			recordCase(caseResult{
				name:    tc.name,
				status:  "PASS",
				engine:  tc.engineID,
				verdict: string(res.Status),
				hits:    len(res.Results),
				elapsed: elapsed,
				detail:  res.Results[0].URL,
			})
		})
	}
}

func TestLiveRoutingAndDocs(t *testing.T) {
	st, _ := newLiveStack(t, nil)

	t.Run("routing/auto", func(t *testing.T) {
		res, elapsed := searchOrSkip(t, st, "routing/auto", "", engine.Query{
			Query:      "golang http client timeout",
			Vertical:   engine.VerticalAuto,
			MaxResults: 5,
			TimeoutMs:  15000,
			NoCache:    true,
		})
		if res.Routing.RequestedVertical != engine.VerticalAuto {
			t.Fatalf("requestedVertical = %q, want auto", res.Routing.RequestedVertical)
		}
		if len(res.Routing.SelectedEngines) == 0 {
			t.Fatal("expected non-empty selectedEngines for auto routing")
		}
		validateSearchResultSchema(t, "routing/auto", "", res, elapsed)
		recordCase(caseResult{
			name:    "routing/auto",
			status:  "PASS",
			engine:  strings.Join(res.Routing.SelectedEngines, ","),
			verdict: string(res.Status),
			hits:    len(res.Results),
			elapsed: elapsed,
			detail:  fmt.Sprintf("resolved=%s", res.Routing.ResolvedVertical),
		})
	})

	t.Run("routing/docs-npm-zod", func(t *testing.T) {
		res, elapsed := searchOrSkip(t, st, "routing/docs", "", engine.Query{
			Query:      "npm:zod",
			Vertical:   engine.VerticalDocs,
			MaxResults: 5,
			TimeoutMs:  15000,
			NoCache:    true,
		})
		if res.Routing.RequestedVertical != engine.VerticalDocs {
			t.Fatalf("requestedVertical = %q, want docs", res.Routing.RequestedVertical)
		}
		if res.Routing.ResolvedVertical != engine.VerticalDocs {
			t.Fatalf("resolvedVertical = %q, want docs", res.Routing.ResolvedVertical)
		}
		validateSearchResultSchema(t, "routing/docs", "", res, elapsed)
		recordCase(caseResult{
			name:    "routing/docs",
			status:  "PASS",
			engine:  strings.Join(res.Routing.SelectedEngines, ","),
			verdict: string(res.Status),
			hits:    len(res.Results),
			elapsed: elapsed,
			detail:  res.Results[0].URL,
		})
	})
}

func TestLiveBYOKOptional(t *testing.T) {
	cases := []struct {
		envVar   string
		engineID string
		setCred  func(*config.Config, string)
	}{
		{
			envVar:   "WEBTILE_SEARCH_KAGI_API_KEY",
			engineID: "kagi",
			setCred: func(c *config.Config, v string) {
				c.Credentials.KagiAPIKey = v
			},
		},
		{
			envVar:   "WEBTILE_SEARCH_EXA_API_KEY",
			engineID: "exa",
			setCred: func(c *config.Config, v string) {
				c.Credentials.ExaAPIKey = v
			},
		},
		{
			envVar:   "WEBTILE_SEARCH_TAVILY_API_KEY",
			engineID: "tavily",
			setCred: func(c *config.Config, v string) {
				c.Credentials.TavilyAPIKey = v
			},
		},
		{
			envVar:   "WEBTILE_SEARCH_BRAVE_API_KEY",
			engineID: "brave_api",
			setCred: func(c *config.Config, v string) {
				c.Credentials.BraveAPIKey = v
			},
		},
		{
			envVar:   "WEBTILE_SEARCH_SERPER_API_KEY",
			engineID: "serper",
			setCred: func(c *config.Config, v string) {
				c.Credentials.SerperAPIKey = v
			},
		},
		{
			envVar:   "WEBTILE_SEARCH_PARALLEL_API_KEY",
			engineID: "parallel",
			setCred: func(c *config.Config, v string) {
				c.Credentials.ParallelAPIKey = v
			},
		},
		{
			envVar:   "WEBTILE_SEARCH_MOJEEK_API_KEY",
			engineID: "mojeek_api",
			setCred: func(c *config.Config, v string) {
				c.Credentials.MojeekAPIKey = v
			},
		},
		{
			envVar:   "WEBTILE_SEARCH_SEARXNG_URL",
			engineID: "searxng",
			setCred: func(c *config.Config, v string) {
				c.Credentials.SearXNGURL = v
			},
		},
	}

	for _, tc := range cases {
		caseName := "byok/" + tc.engineID
		t.Run(tc.engineID, func(t *testing.T) {
			val := strings.TrimSpace(os.Getenv(tc.envVar))
			if val == "" {
				recordCase(caseResult{
					name:   caseName,
					status: "SKIP",
					engine: tc.engineID,
					detail: tc.envVar + " unset",
				})
				t.Skipf("%s not set", tc.envVar)
			}

			st, _ := newLiveStack(t, func(cfg *config.Config) {
				tc.setCred(cfg, val)
			})
			res, elapsed := searchOrSkip(t, st, caseName, tc.engineID, engine.Query{
				Query:          "golang http client",
				Vertical:       engine.VerticalWeb,
				IncludeEngines: []string{tc.engineID},
				MaxResults:     3,
				TimeoutMs:      15000,
				NoCache:        true,
			})
			validateSearchResultSchema(t, caseName, tc.engineID, res, elapsed)
			recordCase(caseResult{
				name:    caseName,
				status:  "PASS",
				engine:  tc.engineID,
				verdict: string(res.Status),
				hits:    len(res.Results),
				elapsed: elapsed,
				detail:  res.Results[0].URL,
			})
		})
	}
}
