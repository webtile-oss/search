package web

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/html"

	"github.com/webtile-oss/search/internal/engine"
)

const ddgEndpoint = "https://html.duckduckgo.com/html/"

// DDG implements the Tier B DuckDuckGo HTML metasearch engine (D2).
type DDG struct {
	doer engine.HTTPDoer
}

// NewDDG constructs a DuckDuckGo HTML Tier B engine backed by doer.
func NewDDG(doer engine.HTTPDoer) *DDG {
	return &DDG{doer: doer}
}

// ID returns the canonical engine identifier.
func (d *DDG) ID() string { return "ddg" }

// Tier returns TierB.
func (d *DDG) Tier() engine.Tier { return engine.TierB }

// Verticals returns the supported verticals for DuckDuckGo HTML.
func (d *DDG) Verticals() []engine.Vertical {
	return []engine.Vertical{engine.VerticalWeb}
}

// SupportsSearch reports whether this engine supports general queries.
func (d *DDG) SupportsSearch() bool { return true }

// Enabled reports whether DuckDuckGo HTML is enabled (default on per D2).
func (d *DDG) Enabled() bool { return true }

// RequiresKey reports whether an API key is required.
func (d *DDG) RequiresKey() bool { return false }

// KeyConfigured reports whether a key is configured.
func (d *DDG) KeyConfigured() bool { return false }

// KeySource returns the provenance label for any configured key.
func (d *DDG) KeySource() string { return "none" }

// DefaultLicense returns the default license identifier for DuckDuckGo results.
func (d *DDG) DefaultLicense() string { return "" }

// RateLimitDesc returns a human-readable rate limit description.
func (d *DDG) RateLimitDesc() string { return "1 concurrent, 0.5 req/s" }

// RatePolicy returns the per-engine concurrency and token-bucket policy.
func (d *DDG) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{
		MaxConcurrency:    1,
		RequestsPerSecond: 0.5,
		Burst:             1,
	}
}

// Search executes a query against html.duckduckgo.com/html/ and returns honest status telemetry.
func (d *DDG) Search(ctx context.Context, q engine.Query) engine.Response {
	start := time.Now()
	if d.doer == nil {
		return engine.Response{
			Status:   engine.StatusError,
			Reason:   "http doer is nil",
			Duration: time.Since(start),
		}
	}

	form := url.Values{}
	form.Set("q", buildScopedWebQuery(q.Query, q.IncludeDomains))
	if df := ddgTimeRange(q.TimeRange); df != "" {
		form.Set("df", df)
	}
	if kl := strings.TrimSpace(q.Region); kl != "" {
		form.Set("kl", kl)
	}
	switch q.SafeSearch {
	case engine.SafeSearchStrict:
		form.Set("kp", "1")
	case engine.SafeSearchOff:
		form.Set("kp", "-2")
	}

	headers := make(http.Header)
	headers.Set("Content-Type", "application/x-www-form-urlencoded")
	headers.Set("Accept", "text/html,application/xhtml+xml")

	resp, err := d.doer.Do(ctx, engine.HTTPRequest{
		Method:       http.MethodPost,
		URL:          ddgEndpoint,
		Headers:      headers,
		Body:         []byte(form.Encode()),
		AllowedHosts: []string{"html.duckduckgo.com"},
		Tier:         engine.TierB,
	})
	dur := time.Since(start)
	if err != nil {
		st, reason := classifyDoerError(err)
		return engine.Response{Status: st, Reason: reason, Duration: dur}
	}

	switch {
	case resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusForbidden:
		return engine.Response{
			Status:   engine.StatusBlocked,
			Reason:   fmt.Sprintf("HTTP %d anomaly/block from DuckDuckGo", resp.StatusCode),
			Duration: dur,
		}
	case resp.StatusCode == http.StatusTooManyRequests:
		return engine.Response{
			Status:     engine.StatusRateLimited,
			Reason:     "HTTP 429 rate limited",
			RetryAfter: parseRetryAfter(resp.Headers),
			Duration:   dur,
		}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return engine.Response{
			Status:   engine.StatusError,
			Reason:   fmt.Sprintf("unexpected HTTP %d", resp.StatusCode),
			Duration: dur,
		}
	}

	hits, status, reason := ParseDDGHTML(resp.Body)
	if limit := webParseCap(q); limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	return engine.Response{
		Status:   status,
		Hits:     hits,
		Reason:   reason,
		Duration: dur,
	}
}

func ddgTimeRange(tr engine.TimeRange) string {
	switch tr {
	case engine.TimeRangeDay:
		return "d"
	case engine.TimeRangeWeek:
		return "w"
	case engine.TimeRangeMonth:
		return "m"
	case engine.TimeRangeYear:
		return "y"
	default:
		return ""
	}
}

// ParseDDGHTML parses DuckDuckGo HTML search responses and detects CAPTCHA blocks and DOM drift (M3).
func ParseDDGHTML(body []byte) (hits []engine.RawHit, status engine.Status, reason string) {
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil, engine.StatusParseDrift, fmt.Sprintf("HTML parse error: %v", err)
	}

	var parsedHits []engine.RawHit
	var hasNoResultsMarker bool

	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			if hasClass(n, "no-results") {
				hasNoResultsMarker = true
			}
			if isDDGResultContainer(n) {
				if hit, ok := extractDDGResult(n); ok {
					parsedHits = append(parsedHits, hit)
				}
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)

	if len(parsedHits) > 0 {
		return parsedHits, engine.StatusOK, ""
	}
	lower := strings.ToLower(string(body))
	if containsDDGBlockMarker(lower) {
		return nil, engine.StatusBlocked, "DuckDuckGo anomaly or CAPTCHA challenge detected"
	}
	if hasNoResultsMarker || strings.Contains(lower, "no results") {
		return nil, engine.StatusEmpty, "no results"
	}
	if len(body) > 2048 {
		return nil, engine.StatusParseDrift, "non-trivial HTML (>2 KiB) without result nodes or no-results marker"
	}
	return nil, engine.StatusEmpty, "empty response"
}

func containsDDGBlockMarker(lower string) bool {
	return strings.Contains(lower, "anomaly-modal") ||
		strings.Contains(lower, "bots use duckduckgo too") ||
		strings.Contains(lower, "challenge-form") ||
		strings.Contains(lower, "please complete the following challenge") ||
		strings.Contains(lower, "sorry, but this didn't work") ||
		strings.Contains(lower, "cc=botnet") ||
		strings.Contains(lower, "anomaly.js")
}

func isDDGResultContainer(n *html.Node) bool {
	if n.Data != "div" && n.Data != "article" {
		return false
	}
	if hasClass(n, "result--ad") || hasClass(n, "result--no-result") || hasClass(n, "no-results") {
		return false
	}
	return hasClass(n, "result") || hasClass(n, "web-result") || hasClass(n, "results_links")
}

func extractDDGResult(container *html.Node) (engine.RawHit, bool) {
	var rawURL, title, snippet string

	var find func(*html.Node)
	find = func(n *html.Node) {
		if n.Type == html.ElementNode {
			if n.Data == "a" && hasClass(n, "result__a") && rawURL == "" {
				rawURL = normalizeDDGResultHref(attrVal(n, "href"))
				title = normalizeWhitespace(extractText(n))
			} else if hasClass(n, "result__snippet") && snippet == "" {
				snippet = normalizeWhitespace(extractText(n))
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			find(c)
		}
	}
	find(container)

	if rawURL == "" || title == "" {
		return engine.RawHit{}, false
	}
	if strings.Contains(strings.ToLower(rawURL), "duckduckgo.com/y.js") {
		return engine.RawHit{}, false
	}
	return engine.RawHit{
		URL:      rawURL,
		Title:    title,
		Snippet:  snippet,
		Vertical: engine.VerticalWeb,
	}, true
}

func normalizeDDGResultHref(href string) string {
	href = strings.TrimSpace(href)
	if href == "" || strings.HasPrefix(href, "#") {
		return ""
	}
	lower := strings.ToLower(href)
	if strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "data:") {
		return ""
	}
	if strings.HasPrefix(href, "//") {
		return "https:" + href
	}
	if strings.HasPrefix(href, "/") {
		return "https://html.duckduckgo.com" + href
	}
	return href
}

func hasClass(n *html.Node, target string) bool {
	for _, a := range n.Attr {
		if a.Key == "class" {
			for _, f := range strings.Fields(a.Val) {
				if f == target {
					return true
				}
			}
		}
	}
	return false
}

func attrVal(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func extractText(n *html.Node) string {
	if n.Type == html.TextNode {
		return n.Data
	}
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && (c.Data == "script" || c.Data == "style") {
			continue
		}
		txt := extractText(c)
		if txt != "" {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(txt)
		}
	}
	return b.String()
}

func normalizeWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
