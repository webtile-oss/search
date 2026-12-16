package fusion

import (
	"context"
	"testing"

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
