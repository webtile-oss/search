package byok

import (
	"context"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

func TestSearXNGVerticalsAndCategoryMapping(t *testing.T) {
	cfg := config.Default()
	cfg.Credentials.SearXNGURL = "http://127.0.0.1:8888"

	var lastURL string
	sx := NewSearXNG(&fakeDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
		lastURL = req.URL
		return engine.HTTPResponse{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"results":[{"url":"https://docs.blacksmith.sh/overview","title":"Blacksmith","content":"Runner docs","engines":["brave","bing"],"category":"general"}]}`),
		}, nil
	}}, cfg)

	verts := sx.Verticals()
	for _, want := range []engine.Vertical{engine.VerticalWeb, engine.VerticalNews, engine.VerticalDocs} {
		if !slices.Contains(verts, want) {
			t.Fatalf("SearXNG.Verticals() = %v, missing %q", verts, want)
		}
	}

	cases := []struct {
		vertical engine.Vertical
		wantCat  string
	}{
		{engine.VerticalWeb, "general"},
		{engine.VerticalAuto, "general"},
		{engine.VerticalNews, "news"},
		{engine.VerticalDocs, "general,it"},
		{engine.VerticalCode, "it"},
		{engine.VerticalPackages, "it"},
		{engine.VerticalPapers, "science"},
	}
	for _, tc := range cases {
		resp := sx.Search(context.Background(), engine.Query{
			Query:      "blacksmith runner",
			Vertical:   tc.vertical,
			TimeRange:  engine.TimeRangeWeek,
			SafeSearch: engine.SafeSearchOff,
			Language:   "en-US",
		})
		if resp.Status != engine.StatusOK {
			t.Fatalf("vertical=%s status=%q reason=%q", tc.vertical, resp.Status, resp.Reason)
		}
		u, err := url.Parse(lastURL)
		if err != nil {
			t.Fatalf("parse %q: %v", lastURL, err)
		}
		if got := u.Query().Get("categories"); got != tc.wantCat {
			t.Fatalf("vertical=%s categories=%q, want %q", tc.vertical, got, tc.wantCat)
		}
		if got := u.Query().Get("time_range"); got != "week" {
			t.Fatalf("time_range=%q, want week", got)
		}
		if got := u.Query().Get("safesearch"); got != "0" {
			t.Fatalf("safesearch=%q, want 0", got)
		}
		if got := u.Query().Get("language"); got != "en-US" {
			t.Fatalf("language=%q, want en-US", got)
		}
	}
}

func TestSearXNGRichJSONExtractionConsensusDatesInfoboxAndUnresponsive(t *testing.T) {
	cfg := config.Default()
	cfg.Credentials.SearXNGURL = "http://127.0.0.1:8888"

	body := `{
		"query": "blacksmith runner labels",
		"results": [
			{
				"url": "https://docs.blacksmith.sh/blacksmith-runners/overview",
				"title": "Instance Types - Blacksmith",
				"content": "Configure Blacksmith GitHub Actions runner labels.",
				"engine": "brave",
				"engines": ["Brave", "duckduckgo", "bing", "brave"],
				"positions": [1, 2, 1],
				"score": 4.5,
				"category": "general",
				"publishedDate": "2026-12-15T10:30:00"
			},
			{
				"url": "https://news.example.org/release",
				"title": "Runner Release",
				"snippet": "Fallback snippet field.",
				"engine": "brave.news",
				"category": "news",
				"pubdate": "Tue, 15 Dec 2026 08:00:00 GMT"
			}
		],
		"infoboxes": [
			{
				"infobox": "Blacksmith",
				"id": "https://docs.blacksmith.sh/blacksmith-runners/overview/",
				"content": "High-performance GitHub Actions runners.",
				"urls": [{"title": "Docs", "url": "https://docs.blacksmith.sh/"}],
				"attributes": [
					{"label": "Category", "value": "CI/CD"},
					{"label": "Tags", "values": ["runners", "cache"]}
				],
				"engines": ["wikipedia", "wikidata"]
			},
			{
				"infobox": "GitHub Actions",
				"id": "https://en.wikipedia.org/wiki/GitHub_Actions",
				"content": "Workflow automation platform integrated with GitHub.",
				"urls": [{"title": "Wikipedia", "url": "https://en.wikipedia.org/wiki/GitHub_Actions"}],
				"engine": "wikipedia"
			}
		],
		"unresponsive_engines": [
			["google", "CAPTCHA"],
			["startpage", "HTTP 403"]
		]
	}`

	sx := NewSearXNG(&fakeDoer{fn: func(_ context.Context, _ engine.HTTPRequest) (engine.HTTPResponse, error) {
		return engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(body)}, nil
	}}, cfg)

	resp := sx.Search(context.Background(), engine.Query{Query: "blacksmith runner labels", MaxResults: 10})
	if resp.Status != engine.StatusOK {
		t.Fatalf("status = %q, want ok (reason=%q)", resp.Status, resp.Reason)
	}
	if !strings.Contains(resp.Reason, "google (CAPTCHA)") || !strings.Contains(resp.Reason, "startpage (HTTP 403)") {
		t.Fatalf("expected unresponsive_engines surfaced in telemetry Reason, got %q", resp.Reason)
	}
	if len(resp.Hits) != 3 {
		t.Fatalf("len(Hits) = %d, want 3 (2 results + 1 non-matching infobox hit): %+v", len(resp.Hits), resp.Hits)
	}

	first := resp.Hits[0]
	if first.PublishedAt != "2026-12-15T10:30:00Z" {
		t.Fatalf("naive ISO publishedDate normalized = %q, want 2026-12-15T10:30:00Z", first.PublishedAt)
	}
	wantEngines := []string{"brave", "duckduckgo", "bing"}
	if !reflect.DeepEqual(first.Structured["upstreamEngines"], wantEngines) {
		t.Fatalf("upstreamEngines = %#v, want %v", first.Structured["upstreamEngines"], wantEngines)
	}
	if first.Structured["upstreamCount"] != 3 {
		t.Fatalf("upstreamCount = %#v, want 3", first.Structured["upstreamCount"])
	}
	if first.Structured["upstreamEngine"] != "brave" {
		t.Fatalf("upstreamEngine = %#v, want brave", first.Structured["upstreamEngine"])
	}
	if !reflect.DeepEqual(first.Structured["upstreamPositions"], []int{1, 2, 1}) {
		t.Fatalf("upstreamPositions = %#v", first.Structured["upstreamPositions"])
	}
	if first.Structured["upstreamScore"] != 4.5 {
		t.Fatalf("upstreamScore = %#v, want 4.5", first.Structured["upstreamScore"])
	}
	if first.Structured["category"] != "general" {
		t.Fatalf("category = %#v, want general", first.Structured["category"])
	}
	ib, ok := first.Structured["infobox"].(map[string]any)
	if !ok || ib["title"] != "Blacksmith" {
		t.Fatalf("expected matching infobox attached to hit 0, got %#v", first.Structured["infobox"])
	}

	second := resp.Hits[1]
	if second.Snippet != "Fallback snippet field." {
		t.Fatalf("second snippet = %q", second.Snippet)
	}
	if second.PublishedAt != "2026-12-15T08:00:00Z" {
		t.Fatalf("RFC1123 pubdate normalized = %q, want 2026-12-15T08:00:00Z", second.PublishedAt)
	}
	if second.Vertical != engine.VerticalNews {
		t.Fatalf("second vertical = %q, want news", second.Vertical)
	}

	third := resp.Hits[2]
	if third.URL != "https://en.wikipedia.org/wiki/GitHub_Actions" || third.Structured["kind"] != "infobox" {
		t.Fatalf("expected non-matching infobox emitted as authoritative hit, got %+v", third)
	}
}

func TestSearXNGMultiInstancePoolFailoverAndCooldownRecovery(t *testing.T) {
	cfg := config.Default()
	cfg.Credentials.SearXNGURLs = []string{
		"http://127.0.0.1:8888",
		"http://10.0.0.5:8888",
		"http://100.64.0.9:8888",
	}

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	failHosts := map[string]bool{"127.0.0.1": true}
	var attempted []string

	doer := &fakeDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
		if !req.PinnedHost || !req.NoRedirects || len(req.AllowedHosts) != 1 {
			t.Errorf("request missing pinned/no-redirect security invariants: %+v", req)
		}
		host := req.AllowedHosts[0]
		attempted = append(attempted, host)
		if failHosts[host] {
			return engine.HTTPResponse{}, serr.New(serr.CodeFetchFailed, "connection refused")
		}
		return engine.HTTPResponse{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"results":[{"url":"https://docs.example.org/ok","title":"OK","content":"Served by ` + host + `","engines":["brave","bing"]}]}`),
		}, nil
	}}

	sx := NewSearXNG(doer, cfg)
	sx.now = func() time.Time { return now }

	if sx.InstanceCount() != 3 {
		t.Fatalf("InstanceCount = %d, want 3", sx.InstanceCount())
	}
	if sx.RatePolicy().MaxConcurrency != 24 {
		t.Fatalf("pool MaxConcurrency = %d, want 24", sx.RatePolicy().MaxConcurrency)
	}

	// Call 1: starts at 127.0.0.1 (fails), immediately fails over to 10.0.0.5 (succeeds).
	resp1 := sx.Search(context.Background(), engine.Query{Query: "test"})
	if resp1.Status != engine.StatusOK || len(resp1.Hits) != 1 {
		t.Fatalf("call 1 failed: %+v", resp1)
	}
	if !reflect.DeepEqual(attempted, []string{"127.0.0.1", "10.0.0.5"}) {
		t.Fatalf("call 1 attempts = %v, want [127.0.0.1 10.0.0.5]", attempted)
	}

	// Calls 2 & 3 while 127.0.0.1 is cooling: must skip 127.0.0.1 completely and balance across healthy 10.0.0.5 / 100.64.0.9.
	attempted = nil
	resp2 := sx.Search(context.Background(), engine.Query{Query: "test"})
	resp3 := sx.Search(context.Background(), engine.Query{Query: "test"})
	if resp2.Status != engine.StatusOK || resp3.Status != engine.StatusOK {
		t.Fatalf("calls 2/3 failed: %+v / %+v", resp2, resp3)
	}
	if slices.Contains(attempted, "127.0.0.1") {
		t.Fatalf("cooling instance 127.0.0.1 should have been skipped, got attempts %v", attempted)
	}

	// Advance clock past cooldown and mark 127.0.0.1 healthy again: it rejoins rotation.
	now = now.Add(20 * time.Second)
	failHosts["127.0.0.1"] = false
	attempted = nil
	for range 3 {
		r := sx.Search(context.Background(), engine.Query{Query: "test"})
		if r.Status != engine.StatusOK {
			t.Fatalf("post-recovery call failed: %+v", r)
		}
	}
	if !slices.Contains(attempted, "127.0.0.1") {
		t.Fatalf("recovered instance 127.0.0.1 did not rejoin rotation: %v", attempted)
	}
}

func TestSearXNGFailoverOnDegradedEmptyResponse(t *testing.T) {
	cfg := config.Default()
	cfg.Credentials.SearXNGURLs = []string{"http://127.0.0.1:8888", "http://127.0.0.1:8889"}

	var calls int
	sx := NewSearXNG(&fakeDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
		calls++
		if strings.HasPrefix(req.URL, "http://127.0.0.1:8888/") {
			return engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"results":[],"unresponsive_engines":[["brave","timeout"],["bing","CAPTCHA"]]}`),
			}, nil
		}
		return engine.HTTPResponse{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"results":[{"url":"https://docs.example.org/rescued","title":"Rescued","content":"Backup instance hit","engines":["duckduckgo"]}]}`),
		}, nil
	}}, cfg)

	resp := sx.Search(context.Background(), engine.Query{Query: "test"})
	if resp.Status != engine.StatusOK || len(resp.Hits) != 1 || resp.Hits[0].URL != "https://docs.example.org/rescued" {
		t.Fatalf("expected failover rescue from degraded-empty primary, got %+v", resp)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}
