package vertical_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/engines/vertical"
	"github.com/webtile-oss/search/internal/httpclient"
)

func TestLLMsTxtLookupAndStrictScope(t *testing.T) {
	t.Parallel()
	doer := newMockDoer(map[string]stubResponse{
		"https://docs.example.com/robots.txt": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte("User-agent: *\nAllow: /llms.txt\nDisallow: /private/\n"),
			},
		},
		"https://docs.example.com/llms.txt": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`# Example Docs
> Concise guide to Example SDK.

## Getting Started
- [Quickstart](/quickstart.md): Start in 5 minutes
- [API Reference](https://docs.example.com/api "API")
- [Unsafe](javascript:alert(1))
![Logo](/logo.png)
`),
			},
		},
	})

	lt := vertical.NewLLMsTxt(doer, baseTestConfig())
	if sr := lt.Search(context.Background(), engine.Query{Query: "example"}); sr.Status != engine.StatusDisabled {
		t.Fatalf("expected llms_txt search StatusDisabled, got %+v", sr)
	}

	res, err := lt.Lookup(context.Background(), engine.LookupRequest{
		Kind:     engine.LookupKindLLMsTxt,
		Target:   "https://docs.example.com/some/page",
		MaxChars: 4000,
	})
	if err != nil {
		t.Fatalf("llms_txt lookup error: %v", err)
	}
	if res.Status != engine.LookupStatusOK || res.Title != "Example Docs" || res.Summary != "Concise guide to Example SDK." {
		t.Fatalf("unexpected llms_txt result: %+v", res)
	}
	if len(res.Links) != 2 {
		t.Fatalf("expected 2 sanitized links, got %+v", res.Links)
	}
	if res.Links[0].URL != "https://docs.example.com/quickstart.md" {
		t.Errorf("relative link not resolved: %+v", res.Links[0])
	}

	for _, r := range doer.Requests() {
		if strings.Contains(r.URL, "llms-full.txt") || strings.Contains(r.URL, "sitemap.xml") {
			t.Fatalf("llms_txt must never fetch llms-full.txt or sitemap.xml: %s", r.URL)
		}
		if r.URL == "https://docs.example.com/llms.txt" && r.MaxBodyBytes != 2*1024*1024 {
			t.Errorf("MaxBodyBytes = %d, want 2 MiB", r.MaxBodyBytes)
		}
		if len(r.AllowedHosts) != 1 || r.AllowedHosts[0] != "docs.example.com" {
			t.Errorf("unexpected AllowedHosts: %v", r.AllowedHosts)
		}
	}
}

func TestLLMsTxtRobotsDisallowAndNotFoundHint(t *testing.T) {
	t.Parallel()
	disallowedDoer := newMockDoer(map[string]stubResponse{
		"https://blocked.example.com/robots.txt": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte("User-agent: *\nDisallow: /llms.txt\n"),
			},
		},
	})
	ltBlocked := vertical.NewLLMsTxt(disallowedDoer, baseTestConfig())
	res, err := ltBlocked.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindLLMsTxt, Target: "blocked.example.com"})
	if err != nil || res.Status != engine.LookupStatusUnavailable {
		t.Fatalf("expected unavailable when robots.txt disallows, got %+v err=%v", res, err)
	}
	if len(disallowedDoer.Requests()) != 1 {
		t.Errorf("expected /llms.txt not to be fetched after robots disallow, got %d requests", len(disallowedDoer.Requests()))
	}

	// Specific User-agent: webtile-search Allow overrides wildcard Disallow: /
	specificDoer := newMockDoer(map[string]stubResponse{
		"https://allow.example.com/robots.txt": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte("User-agent: *\nDisallow: /\n\nUser-agent: webtile-search\nDisallow:\n"),
			},
		},
		"https://allow.example.com/llms.txt": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusNotFound,
			},
		},
	})
	ltNF := vertical.NewLLMsTxt(specificDoer, baseTestConfig())
	nfRes, err := ltNF.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindLLMsTxt, Target: "allow.example.com"})
	if err != nil || nfRes.Status != engine.LookupStatusNotFound {
		t.Fatalf("expected not_found, got %+v err=%v", nfRes, err)
	}
	wantHint := "No /llms.txt found on allow.example.com. If webtile-scrape is installed, run: webtile-scrape map allow.example.com"
	if nfRes.Hint != wantHint {
		t.Errorf("Hint = %q, want %q", nfRes.Hint, wantHint)
	}
}

func TestParseLLMsTxtSanitization(t *testing.T) {
	t.Parallel()
	credURL := "https://" + "user" + ":secret@evil.com/leak"
	content := "# My Tool\n> Fast CLI\n\n## Docs\n" +
		"- [Local](/guide)\n" +
		"- [HTTP](http://example.org/spec)\n" +
		"- [Creds](" + credURL + ")\n" +
		"- [Data](data:text/html,<script>)\n" +
		"- [Script](javascript:void(0))\n"
	title, summary, links := vertical.ParseLLMsTxt("example.com", content, 12000)
	if title != "My Tool" || summary != "Fast CLI" {
		t.Fatalf("unexpected title/summary: %q / %q", title, summary)
	}
	if len(links) != 2 {
		t.Fatalf("expected 2 safe links, got %+v", links)
	}
	if links[0].URL != "https://example.com/guide" || links[1].URL != "http://example.org/spec" {
		t.Errorf("unexpected links: %+v", links)
	}
}

func TestLLMsTxtHardening503GlobBudgetAndPublicOnly(t *testing.T) {
	t.Parallel()

	// 1. robots.txt HTTP 503 fails closed (RFC 9309 §2.3.1.4).
	doer503 := newMockDoer(map[string]stubResponse{
		"https://err503.example.com/robots.txt": {
			resp: engine.HTTPResponse{StatusCode: http.StatusServiceUnavailable},
		},
	})
	lt503 := vertical.NewLLMsTxt(doer503, baseTestConfig())
	res503, err := lt503.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindLLMsTxt, Target: "err503.example.com"})
	if err != nil || res503.Status != engine.LookupStatusUnavailable {
		t.Fatalf("expected unavailable on 503 robots.txt, got %+v err=%v", res503, err)
	}
	if len(doer503.Requests()) != 1 {
		t.Fatalf("expected /llms.txt not to be fetched after 503 robots.txt, got %d requests", len(doer503.Requests()))
	}

	// 2. Wildcard + end-anchor Disallow: /*t$ matches /llms.txt.
	doerGlob := newMockDoer(map[string]stubResponse{
		"https://glob.example.com/robots.txt": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte("User-agent: *\nDisallow: /*t$\n"),
			},
		},
	})
	ltGlob := vertical.NewLLMsTxt(doerGlob, baseTestConfig())
	resGlob, err := ltGlob.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindLLMsTxt, Target: "glob.example.com"})
	if err != nil || resGlob.Status != engine.LookupStatusUnavailable {
		t.Fatalf("expected Disallow: /*t$ to block /llms.txt, got %+v err=%v", resGlob, err)
	}

	// 3. Redirect to /llms-full.txt is refused.
	doerFull := newMockDoer(map[string]stubResponse{
		"https://full.example.com/robots.txt": {
			resp: engine.HTTPResponse{StatusCode: http.StatusNotFound},
		},
		"https://full.example.com/llms.txt": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				FinalURL:   "https://full.example.com/llms-full.txt",
				Body:       []byte("# Should not be parsed"),
			},
		},
	})
	ltFull := vertical.NewLLMsTxt(doerFull, baseTestConfig())
	resFull, err := ltFull.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindLLMsTxt, Target: "full.example.com"})
	if err != nil || resFull.Status != engine.LookupStatusUnavailable {
		t.Fatalf("expected redirect to llms-full.txt refused, got %+v err=%v", resFull, err)
	}

	// 4. ParseLLMsTxt maxChars=100 bounds a 5000-char first link.
	hugeLabel := strings.Repeat("a", 5000)
	_, _, links := vertical.ParseLLMsTxt("example.com", "- ["+hugeLabel+"](https://example.com/x)", 100)
	if len(links) != 1 {
		t.Fatalf("expected 1 bounded link, got %d", len(links))
	}
	if total := len(links[0].Label) + len(links[0].URL); total > 100 {
		t.Fatalf("first link exceeded maxChars=100: len=%d", total)
	}

	// 5. LLMsTxt ignores AllowPrivate=true and still blocks loopback via public-only PinnedDialer.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("# Private"))
	}))
	defer srv.Close()
	cfg := config.Default()
	cfg.AllowPrivate = true
	hc, err := httpclient.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hc.Close()
	ltPrivate := vertical.NewLLMsTxt(hc, cfg)
	resPriv, err := ltPrivate.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindLLMsTxt, Target: "127.0.0.1"})
	if err != nil || resPriv.Status != engine.LookupStatusUnavailable || !strings.Contains(resPriv.Hint, "SSRF_BLOCKED") {
		t.Fatalf("expected SSRF_BLOCKED even with AllowPrivate=true, got %+v err=%v", resPriv, err)
	}
}

func FuzzParseLLMsTxt(f *testing.F) {
	f.Add("example.com", "# Title\n> Summary\n## Docs\n- [Guide](/docs/guide.md)\n", 12000)
	f.Add("docs.dev", "- [Bad](javascript:alert(1))\n- [Nested [x]](https://docs.dev/a(b))\n", 500)
	f.Add("", "plain text without headings [link](relative)", 0)

	f.Fuzz(func(t *testing.T, domain, content string, maxChars int) {
		_, _, links := vertical.ParseLLMsTxt(domain, content, maxChars)
		for _, lnk := range links {
			if !strings.HasPrefix(lnk.URL, "http://") && !strings.HasPrefix(lnk.URL, "https://") {
				t.Fatalf("non-http(s) link escaped sanitizer: %q", lnk.URL)
			}
		}
	})
}
