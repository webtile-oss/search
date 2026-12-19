package fusion

import (
	"context"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/urlnorm"
)

func blacksmithNoisyMwmblHits() []engine.RawHit {
	return []engine.RawHit{
		{
			URL:      "https://github.com/early-in-career/Spec_runner/labels/enhancement",
			Title:    "Issues · early-in-career/Spec_runner · GitHub",
			Snippet:  "Saved searches Use saved searches to filter your results more quickly You signed in with another tab or window. Reload to refresh your session.",
			Vertical: engine.VerticalWeb,
		},
		{
			URL:      "https://github.com/actions/runner/issues/418",
			Title:    "Folded chomping block parse error · Issue #418 · actions/runner · GitHub",
			Snippet:  "This introduces two workflows: one for basic CI and one for security audits.",
			Vertical: engine.VerticalWeb,
		},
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
			Snippet:  "2026 note Current GitHub-hosted runner labels include modern images such as ubuntu-26.04 and newer macOS/Windows images.",
			Vertical: engine.VerticalWeb,
		},
		{
			URL:      "http://github.org/actions/runner/labels/bug",
			Title:    "Issues · actions/runner · GitHub",
			Snippet:  "Saved searches Use saved searches to filter your results more quickly You signed in with another tab or window. Reload to refresh your session.",
			Vertical: engine.VerticalWeb,
		},
		{
			URL:      "https://github.blog/changelog/2026-10-01-actions-runner-controller-release-0-15-0/",
			Title:    "Actions Runner Controller release 0.15.0",
			Snippet:  "GitHub Actions Runner Controller 0.15.0 includes reliability, scalability, and observability improvements for runner scale sets.",
			Vertical: engine.VerticalWeb,
		},
		{
			URL:      "https://github.com/actions/runner",
			Title:    "GitHub - actions/runner: The Runner for GitHub Actions",
			Snippet:  "You signed in with another tab or window. Reload to refresh your session. You signed out in another tab or window.",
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
		{
			URL:      "https://docs.github.com/en/actions/using-github-hosted-runners/about-github-hosted-runners",
			Title:    "About GitHub-hosted runners - GitHub Docs",
			Snippet:  "Use standard runner labels in GitHub Actions workflows to select machine images.",
			Vertical: engine.VerticalWeb,
		},
		{
			URL:      "https://flyci.net/docs/github-runners/hardware",
			Title:    "Hardware | FlyCI",
			Snippet:  "Runner hardware and labels for GitHub Actions workflows on FlyCI.",
			Vertical: engine.VerticalWeb,
		},
	}
}

func TestFuseBlacksmithRunnerLabelsRelevance(t *testing.T) {
	norm := urlnorm.New()
	opts := Options{ReferenceYear: 2026}

	t.Run("official docs ranks first over tutorials, stale changelogs, and unrelated repo labels", func(t *testing.T) {
		sets := []EngineHitSet{
			{
				EngineID: "mwmbl",
				Tier:     engine.TierB,
				Hits:     blacksmithNoisyMwmblHits(),
			},
			{
				EngineID: "ddg",
				Tier:     engine.TierB,
				Hits: []engine.RawHit{
					{
						URL:      "https://docs.blacksmith.sh/blacksmith-runners/overview",
						Title:    "Instance Types - Blacksmith",
						Snippet:  "Configure runs-on runner labels for Blacksmith GitHub Actions runners such as blacksmith-4vcpu-ubuntu-2404.",
						Vertical: engine.VerticalWeb,
					},
					{
						URL:      "https://www.blacksmith.sh/",
						Title:    "Blacksmith — Faster GitHub Actions Runners",
						Snippet:  "Drop-in GitHub Actions runners with faster CPUs and caching.",
						Vertical: engine.VerticalWeb,
					},
					{
						URL:      "https://docs.blacksmith.sh/introduction/quickstart",
						Title:    "Quickstart - Blacksmith",
						Snippet:  "Switch your GitHub Actions runs-on runner labels to Blacksmith in minutes.",
						Vertical: engine.VerticalWeb,
					},
				},
			},
		}

		res, err := FuseWithOptions(context.Background(), engine.Query{
			Query:      "Blacksmith GitHub Actions runner labels",
			Vertical:   engine.VerticalAuto,
			MaxResults: 10,
		}, sets, norm, nil, opts)
		if err != nil {
			t.Fatalf("FuseWithOptions error: %v", err)
		}
		if len(res.Results) < 3 {
			t.Fatalf("expected at least 3 results, got %d", len(res.Results))
		}
		if res.Results[0].URL != "https://docs.blacksmith.sh/blacksmith-runners/overview" {
			t.Fatalf("rank #1 = %q (score=%.5f), want docs.blacksmith.sh/blacksmith-runners/overview; top 5: %+v",
				res.Results[0].URL, res.Results[0].Score, topURLs(res.Results, 5))
		}
		for i, r := range res.Results[:3] {
			if r.Domain == "www.devopsschool.com" || r.Domain == "github.blog" || r.URL == "http://github.com/Shinobi881/Spec_runner/labels" {
				t.Errorf("noisy page %q leaked into top 3 at rank %d: %v", r.URL, i+1, topURLs(res.Results, 5))
			}
		}
	})

	t.Run("official docs still beats a tutorial even with two-engine consensus", func(t *testing.T) {
		sets := []EngineHitSet{
			{
				EngineID: "mwmbl",
				Tier:     engine.TierB,
				Hits:     blacksmithNoisyMwmblHits(),
			},
			{
				EngineID: "ddg",
				Tier:     engine.TierB,
				Hits: []engine.RawHit{
					{
						URL:      "https://www.devopsschool.com/tutorials/github-actions-complete-tutorial-production-handbook/",
						Title:    "GitHub Actions — Complete Tutorial & Production Handbook",
						Snippet:  "Current GitHub-hosted runner labels include ubuntu-24.04.",
						Vertical: engine.VerticalWeb,
					},
					{
						URL:      "https://docs.blacksmith.sh/blacksmith-runners/overview",
						Title:    "Instance Types - Blacksmith",
						Snippet:  "Configure runs-on runner labels for Blacksmith GitHub Actions runners such as blacksmith-4vcpu-ubuntu-2404.",
						Vertical: engine.VerticalWeb,
					},
				},
			},
		}

		res, err := FuseWithOptions(context.Background(), engine.Query{
			Query:      "Blacksmith GitHub Actions runner labels",
			Vertical:   engine.VerticalAuto,
			MaxResults: 10,
		}, sets, norm, nil, opts)
		if err != nil {
			t.Fatalf("FuseWithOptions error: %v", err)
		}
		if res.Results[0].URL != "https://docs.blacksmith.sh/blacksmith-runners/overview" {
			t.Fatalf("rank #1 = %q, want docs.blacksmith.sh/blacksmith-runners/overview; top 5: %v",
				res.Results[0].URL, topURLs(res.Results, 5))
		}
	})

	t.Run("official docs with sparse snippet and lower upstream rank still ranks first", func(t *testing.T) {
		ddgHits := []engine.RawHit{
			{URL: "https://example.org/p1", Title: "GitHub Actions Guide", Snippet: "Using runner labels"},
			{URL: "https://example.org/p2", Title: "CI Comparison", Snippet: "GitHub Actions runner labels comparison"},
			{URL: "https://example.org/p3", Title: "Runner Notes", Snippet: "Actions runner overview"},
			{URL: "https://example.org/p4", Title: "Labels Tips", Snippet: "GitHub runner labels"},
			{URL: "https://example.org/p5", Title: "DevOps Blog", Snippet: "Actions workflow labels"},
			{URL: "https://example.org/p6", Title: "Workflow Guide", Snippet: "Runner images and labels"},
			{URL: "https://example.org/p7", Title: "Self-Hosted Runners", Snippet: "Manage runner labels"},
			{
				URL:      "https://docs.blacksmith.sh/blacksmith-runners/overview",
				Title:    "Instance Types - Blacksmith",
				Snippet:  "Available runner labels like blacksmith-4vcpu-ubuntu-2404.",
				Vertical: engine.VerticalWeb,
			},
		}
		sets := []EngineHitSet{
			{EngineID: "mwmbl", Tier: engine.TierB, Hits: blacksmithNoisyMwmblHits()},
			{EngineID: "ddg", Tier: engine.TierB, Hits: ddgHits},
		}

		res, err := FuseWithOptions(context.Background(), engine.Query{
			Query:      "Blacksmith GitHub Actions runner labels",
			Vertical:   engine.VerticalAuto,
			MaxResults: 10,
		}, sets, norm, nil, opts)
		if err != nil {
			t.Fatalf("FuseWithOptions error: %v", err)
		}
		if res.Results[0].URL != "https://docs.blacksmith.sh/blacksmith-runners/overview" {
			t.Fatalf("rank #1 = %q, want docs.blacksmith.sh/blacksmith-runners/overview; top 5: %v",
				res.Results[0].URL, topURLs(res.Results, 5))
		}
	})

	t.Run("brand term not in first position still ranks official docs first", func(t *testing.T) {
		sets := []EngineHitSet{
			{EngineID: "mwmbl", Tier: engine.TierB, Hits: blacksmithNoisyMwmblHits()},
			{
				EngineID: "ddg",
				Tier:     engine.TierB,
				Hits: []engine.RawHit{
					{
						URL:      "https://docs.blacksmith.sh/blacksmith-runners/overview",
						Title:    "Instance Types - Blacksmith",
						Snippet:  "Available runner labels like blacksmith-4vcpu-ubuntu-2404.",
						Vertical: engine.VerticalWeb,
					},
				},
			},
		}

		res, err := FuseWithOptions(context.Background(), engine.Query{
			Query:      "GitHub Actions Blacksmith runner labels",
			Vertical:   engine.VerticalAuto,
			MaxResults: 10,
		}, sets, norm, nil, opts)
		if err != nil {
			t.Fatalf("FuseWithOptions error: %v", err)
		}
		if res.Results[0].URL != "https://docs.blacksmith.sh/blacksmith-runners/overview" {
			t.Fatalf("rank #1 = %q, want docs.blacksmith.sh/blacksmith-runners/overview; top 5: %v",
				res.Results[0].URL, topURLs(res.Results, 5))
		}
	})

	t.Run("single noisy engine still promotes rare brand hit above tutorials and stale changelogs", func(t *testing.T) {
		hits := append([]engine.RawHit(nil), blacksmithNoisyMwmblHits()...)
		hits = append(hits, engine.RawHit{
			URL:      "https://www.ycombinator.com/companies/blacksmith",
			Title:    "Blacksmith: The fastest way to run your GitHub Actions | Y Combinator",
			Snippet:  "Blacksmith runs your GitHub Actions workflows on high-performance runners.",
			Vertical: engine.VerticalWeb,
		})
		sets := []EngineHitSet{
			{EngineID: "mwmbl", Tier: engine.TierB, Hits: hits},
		}
		res, err := FuseWithOptions(context.Background(), engine.Query{
			Query:      "Blacksmith GitHub Actions runner labels",
			Vertical:   engine.VerticalAuto,
			MaxResults: 10,
		}, sets, norm, nil, opts)
		if err != nil {
			t.Fatalf("FuseWithOptions error: %v", err)
		}
		foundInTop3 := false
		for _, r := range res.Results[:3] {
			if r.URL == "https://www.ycombinator.com/companies/blacksmith" {
				foundInTop3 = true
			}
		}
		if !foundInTop3 {
			t.Fatalf("expected Blacksmith hit in top 3 even without docs.blacksmith.sh; top 5: %v", topURLs(res.Results, 5))
		}
	})
}

func TestFuseOfficialDocsAuthorityGeneralCases(t *testing.T) {
	norm := urlnorm.New()
	opts := Options{ReferenceYear: 2026}

	cases := []struct {
		name    string
		query   string
		wantTop string
		hits    []engine.RawHit
	}{
		{
			name:    "Cloudflare Workers KV limits",
			query:   "Cloudflare Workers KV limits",
			wantTop: "https://developers.cloudflare.com/kv/platform/limits/",
			hits: []engine.RawHit{
				{
					URL:     "https://www.devopsschool.com/tutorials/cloudflare-workers-kv-limits-handbook/",
					Title:   "Cloudflare Workers KV Limits Complete Tutorial",
					Snippet: "Learn Cloudflare Workers KV limits and quotas in this tutorial.",
				},
				{
					URL:     "https://blog.cloudflare.com/2020-09-10-workers-kv-updates",
					Title:   "Workers KV updates - Cloudflare Blog",
					Snippet: "Announcing new Cloudflare Workers KV limits and throughput.",
				},
				{
					URL:     "https://github.com/someone/cf-demo/labels",
					Title:   "Labels · someone/cf-demo · GitHub",
					Snippet: "Saved searches Use saved searches to filter your results more quickly You signed in with another tab or window.",
				},
				{
					URL:     "https://developers.cloudflare.com/kv/platform/limits/",
					Title:   "Limits · Cloudflare Workers KV",
					Snippet: "Key size, value size, and daily operation limits for KV namespaces.",
				},
			},
		},
		{
			name:    "Stripe webhook signature verification",
			query:   "Stripe webhook signature verification",
			wantTop: "https://docs.stripe.com/webhooks/signatures",
			hits: []engine.RawHit{
				{
					URL:     "https://tutorialspoint.example.com/tutorials/stripe-webhook-signature-verification",
					Title:   "Stripe Webhook Signature Verification Tutorial",
					Snippet: "Step-by-step guide to Stripe webhook signature verification.",
				},
				{
					URL:     "https://stripe.com/blog/2019/05/webhook-improvements",
					Title:   "Webhook improvements",
					Snippet: "Stripe webhook signature verification best practices from 2019.",
				},
				{
					URL:     "https://github.com/acme/payments/issues/99",
					Title:   "Stripe webhook signature verification failing",
					Snippet: "Issue tracking webhook signature verification in acme/payments.",
				},
				{
					URL:     "https://docs.stripe.com/webhooks/signatures",
					Title:   "Verify webhook signatures",
					Snippet: "Check the Stripe-Signature header to confirm events came from Stripe.",
				},
			},
		},
		{
			name:    "GitHub Actions runner labels without third-party brand",
			query:   "GitHub Actions runner labels",
			wantTop: "https://docs.github.com/en/actions/using-github-hosted-runners/about-github-hosted-runners",
			hits:    blacksmithNoisyMwmblHits(),
		},
		{
			name:    "Python asyncio TaskGroup",
			query:   "Python asyncio TaskGroup",
			wantTop: "https://docs.python.org/3/library/asyncio-task.html",
			hits: []engine.RawHit{
				{
					URL:     "https://pythonschool.example.org/tutorials/python-asyncio-taskgroup",
					Title:   "Python asyncio TaskGroup Complete Tutorial",
					Snippet: "Master Python asyncio TaskGroup with examples.",
				},
				{
					URL:     "https://example.org/blog/2021-01-01-python-asyncio",
					Title:   "Python asyncio notes",
					Snippet: "Old notes about Python asyncio TaskGroup proposals.",
				},
				{
					URL:     "https://github.com/user/async-demo/issues/4",
					Title:   "Python asyncio TaskGroup question",
					Snippet: "Saved searches Use saved searches to filter your results more quickly You signed in with another tab or window.",
				},
				{
					URL:     "https://docs.python.org/3/library/asyncio-task.html",
					Title:   "Coroutines and Tasks — Python documentation",
					Snippet: "asyncio.TaskGroup provides structured concurrency for tasks.",
				},
			},
		},
		{
			name:    "Golang net/http client",
			query:   "golang net/http client",
			wantTop: "https://pkg.go.dev/net/http",
			hits: []engine.RawHit{
				{
					URL:     "https://goschool.example.net/tutorials/golang-net-http-client",
					Title:   "Golang net/http client tutorial",
					Snippet: "Complete golang net/http client tutorial.",
				},
				{
					URL:     "https://example.com/blog/2020-02-02-golang-http-client",
					Title:   "Golang net/http client tips",
					Snippet: "Tips for golang net/http client timeouts.",
				},
				{
					URL:     "https://github.com/user/httpclient/pulls",
					Title:   "Pull requests · user/httpclient",
					Snippet: "You signed in with another tab or window. Reload to refresh your session.",
				},
				{
					URL:     "https://pkg.go.dev/net/http",
					Title:   "http package - net/http - Go Packages",
					Snippet: "Package http provides HTTP client and server implementations.",
				},
			},
		},
		{
			name:    "Rust tokio runtime docs.rs",
			query:   "rust tokio runtime",
			wantTop: "https://docs.rs/tokio/latest/tokio/runtime/",
			hits: []engine.RawHit{
				{
					URL:     "https://rustschool.example.org/tutorials/rust-tokio-runtime",
					Title:   "Rust Tokio Runtime Tutorial",
					Snippet: "Learn rust tokio runtime basics in this tutorial.",
				},
				{
					URL:     "https://example.org/blog/2021-04-01-tokio-runtime",
					Title:   "Understanding Rust tokio runtime",
					Snippet: "Blog post about rust tokio runtime internals.",
				},
				{
					URL:     "https://github.com/user/demo/issues/1",
					Title:   "rust tokio runtime issue",
					Snippet: "You signed in with another tab or window. Reload to refresh your session.",
				},
				{
					URL:     "https://docs.rs/tokio/latest/tokio/runtime/",
					Title:   "tokio::runtime - Rust",
					Snippet: "The Tokio runtime for executing asynchronous applications.",
				},
			},
		},
		{
			name:    "Read the Docs project subdomain",
			query:   "requests session timeout",
			wantTop: "https://requests.readthedocs.io/en/latest/user/quickstart/",
			hits: []engine.RawHit{
				{
					URL:     "https://codetutorials.example.com/tutorials/requests-session-timeout",
					Title:   "Requests Session Timeout Tutorial",
					Snippet: "Learn Python requests session timeout settings.",
				},
				{
					URL:     "https://example.org/blog/2020-06-15-requests-timeout",
					Title:   "Requests session timeout blog post",
					Snippet: "Always pass a timeout to requests session calls.",
				},
				{
					URL:     "https://github.com/someone/client/issues/55",
					Title:   "requests session timeout hang",
					Snippet: "Issue about requests session timeout.",
				},
				{
					URL:     "https://requests.readthedocs.io/en/latest/user/quickstart/",
					Title:   "Quickstart — Requests documentation",
					Snippet: "Configure timeout values on requests and session objects.",
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := FuseWithOptions(context.Background(), engine.Query{
				Query:      tc.query,
				Vertical:   engine.VerticalAuto,
				MaxResults: 10,
			}, []EngineHitSet{{EngineID: "web", Tier: engine.TierB, Hits: tc.hits}}, norm, nil, opts)
			if err != nil {
				t.Fatalf("FuseWithOptions error: %v", err)
			}
			if len(res.Results) == 0 || res.Results[0].URL != tc.wantTop {
				t.Fatalf("rank #1 = %q, want %q; got: %v", firstURL(res.Results), tc.wantTop, topURLs(res.Results, 4))
			}
		})
	}
}

func TestFuseIntentRespectsExplicitChangelogAndTutorialQueries(t *testing.T) {
	norm := urlnorm.New()
	opts := Options{ReferenceYear: 2026}

	t.Run("explicit changelog and year query keeps 2021 changelog first", func(t *testing.T) {
		res, err := FuseWithOptions(context.Background(), engine.Query{
			Query:      "GitHub changelog 2021 runner labels",
			Vertical:   engine.VerticalAuto,
			MaxResults: 10,
		}, []EngineHitSet{{EngineID: "mwmbl", Tier: engine.TierB, Hits: blacksmithNoisyMwmblHits()}}, norm, nil, opts)
		if err != nil {
			t.Fatalf("FuseWithOptions error: %v", err)
		}
		want := "https://github.blog/changelog/2021-11-24-api-support-for-managing-labels-of-actions-self-hosted-runners"
		if len(res.Results) == 0 || res.Results[0].URL != want {
			t.Fatalf("rank #1 = %q, want %q; got: %v", firstURL(res.Results), want, topURLs(res.Results, 4))
		}
	})

	t.Run("explicit tutorial query does not penalize tutorial surface", func(t *testing.T) {
		hits := []engine.RawHit{
			{
				URL:     "https://www.devopsschool.com/tutorials/github-actions-complete-tutorial-production-handbook/",
				Title:   "GitHub Actions — Complete Tutorial & Production Handbook",
				Snippet: "Complete tutorial for GitHub Actions workflows and runners.",
			},
			{
				URL:     "https://example.org/notes/actions",
				Title:   "Actions notes",
				Snippet: "Short notes about GitHub Actions.",
			},
		}
		res, err := FuseWithOptions(context.Background(), engine.Query{
			Query:      "GitHub Actions complete tutorial",
			Vertical:   engine.VerticalAuto,
			MaxResults: 5,
		}, []EngineHitSet{{EngineID: "web", Tier: engine.TierB, Hits: hits}}, norm, nil, opts)
		if err != nil {
			t.Fatalf("FuseWithOptions error: %v", err)
		}
		want := "https://www.devopsschool.com/tutorials/github-actions-complete-tutorial-production-handbook/"
		if len(res.Results) == 0 || res.Results[0].URL != want {
			t.Fatalf("rank #1 = %q, want %q; got: %v", firstURL(res.Results), want, topURLs(res.Results, 2))
		}
	})
}

func firstURL(items []engine.ResultItem) string {
	if len(items) == 0 {
		return ""
	}
	return items[0].URL
}

func topURLs(items []engine.ResultItem, limit int) []string {
	n := min(len(items), limit)
	out := make([]string, n)
	for i := range n {
		out[i] = items[i].URL
	}
	return out
}

func TestFuseSearXNGUpstreamConsensusAndTierAMetadataPreservation(t *testing.T) {
	norm := urlnorm.New()
	refTime := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	opts := Options{ReferenceTime: refTime}

	t.Run("multi-engine SearXNG consensus promotes corroborated hit over single-engine hit", func(t *testing.T) {
		sets := []EngineHitSet{
			{
				EngineID: "searxng",
				Tier:     engine.TierC,
				Hits: []engine.RawHit{
					{
						URL:        "https://alpha.example.org/guide",
						Title:      "Runner Cache Guide",
						Snippet:    "Overview of runner cache layout.",
						Structured: map[string]any{"upstreamEngines": []string{"bing"}, "upstreamCount": 1},
					},
					{
						URL:        "https://beta.example.org/guide",
						Title:      "Runner Cache Guide",
						Snippet:    "Overview of runner cache layout.",
						Structured: map[string]any{"upstreamEngines": []string{"brave", "bing", "duckduckgo", "qwant"}, "upstreamCount": 4},
					},
				},
			},
		}
		res, err := FuseWithOptions(context.Background(), engine.Query{
			Query:      "runner cache guide",
			Vertical:   engine.VerticalWeb,
			MaxResults: 5,
		}, sets, norm, nil, opts)
		if err != nil {
			t.Fatalf("FuseWithOptions error: %v", err)
		}
		if len(res.Results) != 2 || res.Results[0].URL != "https://beta.example.org/guide" {
			t.Fatalf("expected 4-engine consensus hit first, got %v", topURLs(res.Results, 2))
		}
	})

	t.Run("SearXNG 4-engine consensus on tutorial still cannot beat official brand docs", func(t *testing.T) {
		sets := []EngineHitSet{
			{
				EngineID: "searxng",
				Tier:     engine.TierC,
				Hits: []engine.RawHit{
					{
						URL:        "https://www.devopsschool.com/tutorials/github-actions-complete-tutorial-production-handbook/",
						Title:      "GitHub Actions — Complete Tutorial & Production Handbook",
						Snippet:    "Blacksmith GitHub Actions runner labels tutorial.",
						Structured: map[string]any{"upstreamEngines": []string{"brave", "bing", "duckduckgo", "qwant"}, "upstreamCount": 4},
					},
					{
						URL:        "https://docs.blacksmith.sh/blacksmith-runners/overview",
						Title:      "Instance Types - Blacksmith",
						Snippet:    "Configure runs-on runner labels for Blacksmith GitHub Actions runners.",
						Structured: map[string]any{"upstreamEngines": []string{"brave"}, "upstreamCount": 1},
					},
				},
			},
		}
		res, err := FuseWithOptions(context.Background(), engine.Query{
			Query:      "Blacksmith GitHub Actions runner labels",
			Vertical:   engine.VerticalAuto,
			MaxResults: 5,
		}, sets, norm, nil, opts)
		if err != nil {
			t.Fatalf("FuseWithOptions error: %v", err)
		}
		if len(res.Results) < 2 || res.Results[0].URL != "https://docs.blacksmith.sh/blacksmith-runners/overview" {
			t.Fatalf("official docs must beat 4-engine tutorial consensus, got %v", topURLs(res.Results, 2))
		}
	})

	t.Run("upstream consensus avoids double-counting direct ddg source", func(t *testing.T) {
		sets := []EngineHitSet{
			{
				EngineID: "ddg",
				Tier:     engine.TierB,
				Hits: []engine.RawHit{
					{URL: "https://dup.example.org/page", Title: "Page", Snippet: "Snippet"},
					{URL: "https://multi.example.org/page", Title: "Page", Snippet: "Snippet"},
				},
			},
			{
				EngineID: "searxng",
				Tier:     engine.TierC,
				Hits: []engine.RawHit{
					{
						URL:        "https://dup.example.org/page",
						Title:      "Page",
						Snippet:    "Snippet",
						Structured: map[string]any{"upstreamEngines": []string{"duckduckgo", "brave"}, "upstreamCount": 2},
					},
					{
						URL:        "https://multi.example.org/page",
						Title:      "Page",
						Snippet:    "Snippet",
						Structured: map[string]any{"upstreamEngines": []string{"duckduckgo", "brave", "bing"}, "upstreamCount": 3},
					},
				},
			},
		}
		res, err := FuseWithOptions(context.Background(), engine.Query{
			Query:      "page snippet",
			Vertical:   engine.VerticalWeb,
			MaxResults: 5,
		}, sets, norm, nil, opts)
		if err != nil {
			t.Fatalf("FuseWithOptions error: %v", err)
		}
		if len(res.Results) != 2 || res.Results[0].URL != "https://multi.example.org/page" {
			t.Fatalf("expected genuinely broader consensus hit first, got %v", topURLs(res.Results, 2))
		}
		// dup.example.org has only 1 novel upstream (brave) after deduping duckduckgo against ddg -> 0 extra bonus.
		if bonus := computeUpstreamConsensusBonus(res.Results[1]); bonus != 0 {
			t.Fatalf("expected 0 extra bonus after deduping ddg, got %.5f", bonus)
		}
		// multi.example.org has 2 novel upstreams (brave, bing) -> 1 extra step (0.004).
		if bonus := computeUpstreamConsensusBonus(res.Results[0]); bonus != upstreamConsensusStep {
			t.Fatalf("expected %.4f bonus, got %.5f", upstreamConsensusStep, bonus)
		}
	})

	t.Run("mergeMetadata preserves SearXNG upstreamEngines and infobox alongside Tier A fields in either order", func(t *testing.T) {
		tierAHit := EngineHitSet{
			EngineID: "github",
			Tier:     engine.TierA,
			Hits: []engine.RawHit{
				{
					URL:        "https://github.com/org/tool",
					Title:      "org/tool",
					Snippet:    "Official GitHub repository.",
					Structured: map[string]any{"stars": 900},
				},
			},
		}
		searxHit := EngineHitSet{
			EngineID: "searxng",
			Tier:     engine.TierC,
			Hits: []engine.RawHit{
				{
					URL:     "https://github.com/org/tool",
					Title:   "org/tool",
					Snippet: "Repo via SearXNG.",
					Structured: map[string]any{
						"upstreamEngines": []string{"brave", "bing", "duckduckgo"},
						"upstreamCount":   3,
						"infobox":         map[string]any{"title": "Tool"},
					},
				},
			},
		}
		for _, order := range [][]EngineHitSet{{searxHit, tierAHit}, {tierAHit, searxHit}} {
			res, err := FuseWithOptions(context.Background(), engine.Query{
				Query:      "org tool",
				Vertical:   engine.VerticalAuto,
				MaxResults: 5,
			}, order, norm, nil, opts)
			if err != nil || len(res.Results) != 1 {
				t.Fatalf("FuseWithOptions failed: len=%d err=%v", len(res.Results), err)
			}
			st := res.Results[0].Structured
			if st["stars"] != 900 {
				t.Fatalf("Tier A structured stars lost: %#v", st)
			}
			if st["upstreamCount"] != 3 {
				t.Fatalf("SearXNG upstreamCount lost during Tier A merge: %#v", st)
			}
			if _, ok := st["infobox"]; !ok {
				t.Fatalf("SearXNG infobox lost during Tier A merge: %#v", st)
			}
		}
	})
}

func TestFuseBoundedFreshnessScoring(t *testing.T) {
	norm := urlnorm.New()
	refTime := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	opts := Options{ReferenceTime: refTime}

	t.Run("news vertical promotes fresh reporting over multi-year-old articles", func(t *testing.T) {
		sets := []EngineHitSet{
			{
				EngineID: "searxng",
				Tier:     engine.TierC,
				Hits: []engine.RawHit{
					{
						URL:         "https://news.example.org/2023/launch",
						Title:       "Mythos Release Coverage",
						Snippet:     "Detailed coverage of Mythos launch.",
						PublishedAt: "2023-06-10T09:00:00Z",
						Vertical:    engine.VerticalNews,
					},
					{
						URL:         "https://news.example.org/2026/launch",
						Title:       "Mythos Release Coverage",
						Snippet:     "Detailed coverage of Mythos launch.",
						PublishedAt: "2026-12-15T09:00:00Z",
						Vertical:    engine.VerticalNews,
					},
				},
			},
		}
		res, err := FuseWithOptions(context.Background(), engine.Query{
			Query:      "Mythos release coverage",
			Vertical:   engine.VerticalNews,
			TimeRange:  engine.TimeRangeWeek,
			MaxResults: 5,
		}, sets, norm, nil, opts)
		if err != nil {
			t.Fatalf("FuseWithOptions error: %v", err)
		}
		if len(res.Results) != 2 || res.Results[0].URL != "https://news.example.org/2026/launch" {
			t.Fatalf("expected 2026 news article first, got %v", topURLs(res.Results, 2))
		}
	})

	t.Run("evergreen official docs without PublishedAt still beat freshly dated third-party blog", func(t *testing.T) {
		sets := []EngineHitSet{
			{
				EngineID: "searxng",
				Tier:     engine.TierC,
				Hits: []engine.RawHit{
					{
						URL:         "https://blog.thirdparty.example/2026/stripe-webhooks",
						Title:       "Stripe Webhook Signature Verification",
						Snippet:     "How to verify Stripe webhook signatures in production.",
						PublishedAt: "2026-12-16T08:00:00Z",
						Vertical:    engine.VerticalWeb,
					},
					{
						URL:      "https://docs.stripe.com/webhooks/signatures",
						Title:    "Verify webhook signatures",
						Snippet:  "Check the Stripe-Signature header to verify Stripe webhook signatures.",
						Vertical: engine.VerticalWeb,
					},
				},
			},
		}
		res, err := FuseWithOptions(context.Background(), engine.Query{
			Query:      "Stripe webhook signature verification",
			Vertical:   engine.VerticalAuto,
			MaxResults: 5,
		}, sets, norm, nil, opts)
		if err != nil {
			t.Fatalf("FuseWithOptions error: %v", err)
		}
		if len(res.Results) != 2 || res.Results[0].URL != "https://docs.stripe.com/webhooks/signatures" {
			t.Fatalf("evergreen official docs must beat freshly dated third-party blog, got %v", topURLs(res.Results, 2))
		}
	})

	t.Run("explicit historical year query disables recency bias", func(t *testing.T) {
		sets := []EngineHitSet{
			{
				EngineID: "searxng",
				Tier:     engine.TierC,
				Hits: []engine.RawHit{
					{
						URL:         "https://example.org/archive/2021-notes",
						Title:       "2021 Release Notes",
						Snippet:     "Official 2021 release notes.",
						PublishedAt: "2021-05-01T00:00:00Z",
					},
					{
						URL:         "https://example.org/archive/2026-recap",
						Title:       "2021 Release Notes",
						Snippet:     "Official 2021 release notes.",
						PublishedAt: "2026-12-15T00:00:00Z",
					},
				},
			},
		}
		res, err := FuseWithOptions(context.Background(), engine.Query{
			Query:      "2021 release notes",
			Vertical:   engine.VerticalWeb,
			MaxResults: 5,
		}, sets, norm, nil, opts)
		if err != nil {
			t.Fatalf("FuseWithOptions error: %v", err)
		}
		if len(res.Results) != 2 || res.Results[0].URL != "https://example.org/archive/2021-notes" {
			t.Fatalf("explicit historical year query should keep rank-1 2021 hit first, got %v", topURLs(res.Results, 2))
		}
	})
}

func TestFuseRecencyWordsPromoteFreshResults(t *testing.T) {
	norm := urlnorm.New()
	opts := Options{ReferenceTime: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)}
	sets := []EngineHitSet{{
		EngineID: "mwmbl",
		Tier:     engine.TierB,
		Hits: []engine.RawHit{
			{URL: "https://status.example.org/2023/outage", Title: "Mythos cloud outage", Snippet: "Mythos cloud outage report.", PublishedAt: "2023-06-10T09:00:00Z", Vertical: engine.VerticalWeb},
			{URL: "https://status.example.org/2026/outage", Title: "Mythos cloud outage", Snippet: "Mythos cloud outage report.", PublishedAt: "2026-12-18T09:00:00Z", Vertical: engine.VerticalWeb},
		},
	}}
	res, err := FuseWithOptions(context.Background(), engine.Query{Query: "latest mythos cloud outage", MaxResults: 5}, sets, norm, nil, opts)
	if err != nil {
		t.Fatalf("FuseWithOptions: %v", err)
	}
	if len(res.Results) != 2 || res.Results[0].URL != "https://status.example.org/2026/outage" {
		t.Fatalf("recency query should rank the 2026 report first, got %v", topURLs(res.Results, 2))
	}
}
