package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

type fakeDoer struct {
	fn func(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error)
}

func (f *fakeDoer) Do(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
	return f.fn(ctx, req)
}

const sampleDDGHTML = `<!DOCTYPE html>
<html>
<body>
<div class="serp__results">
  <div class="result results_links results_links_deep web-result">
    <h2 class="result__title">
      <a class="result__a" href="/l/?uddg=https%3A%2F%2Fgo.dev%2Fdoc%2F">Go Documentation</a>
    </h2>
    <a class="result__snippet" href="/l/?uddg=https%3A%2F%2Fgo.dev%2Fdoc%2F">Official Go programming language documentation and tutorials.</a>
  </div>
  <div class="result result--ad">
    <a class="result__a" href="https://duckduckgo.com/y.js?ad=1">Sponsored Ad</a>
    <a class="result__snippet">Buy stuff</a>
  </div>
  <div class="result web-result">
    <a class="result__a" href="https://pkg.go.dev/std">Go Standard Library</a>
    <div class="result__snippet">Packages in the Go standard library.</div>
  </div>
</div>
</body>
</html>`

func TestParseDDGHTML(t *testing.T) {
	t.Run("parses results and skips ads", func(t *testing.T) {
		hits, status, reason := ParseDDGHTML([]byte(sampleDDGHTML))
		if status != engine.StatusOK {
			t.Fatalf("status = %q, want %q (reason=%q)", status, engine.StatusOK, reason)
		}
		if len(hits) != 2 {
			t.Fatalf("len(hits) = %d, want 2", len(hits))
		}
		if hits[0].Title != "Go Documentation" || !strings.Contains(hits[0].URL, "html.duckduckgo.com/l/?uddg=") {
			t.Fatalf("unexpected hit[0]: %+v", hits[0])
		}
		if hits[1].URL != "https://pkg.go.dev/std" {
			t.Fatalf("unexpected hit[1]: %+v", hits[1])
		}
	})

	t.Run("detects anomaly challenge as StatusBlocked", func(t *testing.T) {
		html := `<html><body><div class="anomaly-modal__title">Unfortunately, bots use DuckDuckGo too.</div></body></html>`
		hits, status, _ := ParseDDGHTML([]byte(html))
		if status != engine.StatusBlocked || len(hits) != 0 {
			t.Fatalf("status=%q hits=%d, want blocked/0", status, len(hits))
		}
	})

	t.Run("detects explicit no results as StatusEmpty", func(t *testing.T) {
		html := `<html><body><div class="no-results">No results found for xyzzy12345.</div></body></html>`
		hits, status, _ := ParseDDGHTML([]byte(html))
		if status != engine.StatusEmpty || len(hits) != 0 {
			t.Fatalf("status=%q hits=%d, want empty/0", status, len(hits))
		}
	})

	t.Run("detects non-trivial HTML without results as StatusParseDrift", func(t *testing.T) {
		bigHTML := "<html><body><div>" + strings.Repeat("changed layout markup ", 150) + "</div></body></html>"
		hits, status, _ := ParseDDGHTML([]byte(bigHTML))
		if status != engine.StatusParseDrift || len(hits) != 0 {
			t.Fatalf("status=%q hits=%d, want parse_drift/0", status, len(hits))
		}
	})

	t.Run("does not false-positive block on captcha search query results", func(t *testing.T) {
		captchaQueryHTML := `<!DOCTYPE html><html><body>
		<input name="q" value="cloudflare turnstile captcha"/>
		<div class="result web-result">
		  <a class="result__a" href="https://developers.cloudflare.com/turnstile/">Cloudflare Turnstile Captcha Alternative</a>
		  <div class="result__snippet">Smart captcha replacement without puzzles.</div>
		</div></body></html>`
		hits, status, reason := ParseDDGHTML([]byte(captchaQueryHTML))
		if status != engine.StatusOK || len(hits) != 1 {
			t.Fatalf("status=%q len=%d reason=%q, want ok/1", status, len(hits), reason)
		}
	})
}

func TestDDGSearch(t *testing.T) {
	t.Run("HTTP 202 returns StatusBlocked and uses TierB + AllowedHosts", func(t *testing.T) {
		var captured engine.HTTPRequest
		d := NewDDG(&fakeDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
			captured = req
			return engine.HTTPResponse{StatusCode: http.StatusAccepted}, nil
		}})
		resp := d.Search(context.Background(), engine.Query{Query: "golang", TimeRange: engine.TimeRangeWeek, Region: "us-en", MaxResults: 5})
		if resp.Status != engine.StatusBlocked {
			t.Fatalf("status = %q, want blocked", resp.Status)
		}
		if captured.Tier != engine.TierB {
			t.Fatalf("tier = %q, want B", captured.Tier)
		}
		if len(captured.AllowedHosts) != 1 || captured.AllowedHosts[0] != "html.duckduckgo.com" {
			t.Fatalf("AllowedHosts = %v", captured.AllowedHosts)
		}
	})

	t.Run("HTTP 429 parses Retry-After", func(t *testing.T) {
		h := make(http.Header)
		h.Set("Retry-After", "42")
		d := NewDDG(&fakeDoer{fn: func(_ context.Context, _ engine.HTTPRequest) (engine.HTTPResponse, error) {
			return engine.HTTPResponse{StatusCode: http.StatusTooManyRequests, Headers: h}, nil
		}})
		resp := d.Search(context.Background(), engine.Query{Query: "golang"})
		if resp.Status != engine.StatusRateLimited {
			t.Fatalf("status = %q, want rate_limited", resp.Status)
		}
		if resp.RetryAfter != 42*time.Second {
			t.Fatalf("RetryAfter = %v, want 42s", resp.RetryAfter)
		}
	})

	t.Run("doer timeout maps to StatusTimeout", func(t *testing.T) {
		d := NewDDG(&fakeDoer{fn: func(_ context.Context, _ engine.HTTPRequest) (engine.HTTPResponse, error) {
			return engine.HTTPResponse{}, serr.New(serr.CodeUpstreamTimeout, "timed out")
		}})
		resp := d.Search(context.Background(), engine.Query{Query: "golang"})
		if resp.Status != engine.StatusTimeout {
			t.Fatalf("status = %q, want timeout", resp.Status)
		}
	})

	t.Run("HTTP 200 caps hits to MaxResults", func(t *testing.T) {
		d := NewDDG(&fakeDoer{fn: func(_ context.Context, _ engine.HTTPRequest) (engine.HTTPResponse, error) {
			return engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(sampleDDGHTML)}, nil
		}})
		resp := d.Search(context.Background(), engine.Query{Query: "golang", MaxResults: 1})
		if resp.Status != engine.StatusOK || len(resp.Hits) != 1 {
			t.Fatalf("status=%q len=%d, want ok/1", resp.Status, len(resp.Hits))
		}
	})

	t.Run("HTTP 304 maps to StatusError not StatusParseDrift", func(t *testing.T) {
		d := NewDDG(&fakeDoer{fn: func(_ context.Context, _ engine.HTTPRequest) (engine.HTTPResponse, error) {
			return engine.HTTPResponse{StatusCode: http.StatusNotModified, Body: []byte("not modified")}, nil
		}})
		resp := d.Search(context.Background(), engine.Query{Query: "golang"})
		if resp.Status != engine.StatusError {
			t.Fatalf("status = %q, want error", resp.Status)
		}
	})

	t.Run("domain-scoped query adds site: and raises parse cap", func(t *testing.T) {
		var sentBody string
		d := NewDDG(&fakeDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
			sentBody = string(req.Body)
			var b strings.Builder
			b.WriteString("<html><body>")
			for i := range 20 {
				b.WriteString(`<div class="result web-result"><a class="result__a" href="https://go.dev/p/` + string(rune('a'+i)) + `">Title</a></div>`)
			}
			b.WriteString("</body></html>")
			return engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(b.String())}, nil
		}})
		resp := d.Search(context.Background(), engine.Query{
			Query:          "context",
			IncludeDomains: []string{"go.dev", "pkg.go.dev"},
			MaxResults:     3,
		})
		if resp.Status != engine.StatusOK || len(resp.Hits) != 15 {
			t.Fatalf("status=%q len=%d, want ok/15", resp.Status, len(resp.Hits))
		}
		vals, _ := url.ParseQuery(sentBody)
		if got := vals.Get("q"); got != "context (site:go.dev OR site:pkg.go.dev)" {
			t.Fatalf("scoped query = %q", got)
		}
	})

	t.Run("uses storm-safe rate policy", func(t *testing.T) {
		d := NewDDG(&fakeDoer{})
		pol := d.RatePolicy()
		if pol.MaxConcurrency != 1 || pol.RequestsPerSecond != 0.5 || pol.Burst != 1 {
			t.Fatalf("RatePolicy = %+v, want {MaxConcurrency:1 RequestsPerSecond:0.5 Burst:1}", pol)
		}
		if desc := d.RateLimitDesc(); desc != "1 concurrent, 0.5 req/s" {
			t.Fatalf("RateLimitDesc = %q, want %q", desc, "1 concurrent, 0.5 req/s")
		}
	})
}

func FuzzParseDDG(f *testing.F) {
	f.Add([]byte(sampleDDGHTML))
	f.Add([]byte(`<html><body><div class="no-results">No results</div></body></html>`))
	f.Add([]byte(`<html><body><div class="anomaly-modal">bots use DuckDuckGo too</div></body></html>`))
	f.Add([]byte(`<html><body>` + strings.Repeat("<p>text</p>", 300) + `</body></html>`))
	f.Add([]byte(""))

	f.Fuzz(func(t *testing.T, data []byte) {
		hits, status, _ := ParseDDGHTML(data)
		switch status {
		case engine.StatusOK:
			if len(hits) == 0 {
				t.Fatalf("StatusOK with zero hits")
			}
		case engine.StatusEmpty, engine.StatusBlocked, engine.StatusParseDrift:
		default:
			t.Fatalf("unexpected status %q", status)
		}
	})
}
