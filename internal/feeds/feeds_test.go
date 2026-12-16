package feeds_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/egress"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/feeds"
	"github.com/webtile-oss/search/internal/httpclient"
)

type mockDoer struct {
	mu       sync.Mutex
	requests []engine.HTTPRequest
	fn       func(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error)
}

func (m *mockDoer) Do(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	fn := m.fn
	m.mu.Unlock()
	return fn(ctx, req)
}

func (m *mockDoer) Requests() []engine.HTTPRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]engine.HTTPRequest, len(m.requests))
	copy(out, m.requests)
	return out
}

func TestParseFeedRSS20QuirksAndSanitization(t *testing.T) {
	t.Parallel()
	// Includes UTF-8 BOM, unescaped &, CDATA HTML with script/style, dc:creator, dc:date,
	// content:encoded fallback, relative link, non-http link rejection, and math inequality text.
	rssXML := "\xEF\xBB\xBF" + `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:content="http://purl.org/rss/1.0/modules/content/">
  <channel>
    <title>Systems & Engineering Weekly</title>
    <image><title>Logo Title Must Not Override</title></image>
    <item>
      <title><![CDATA[Go 1.27 &amp; Runtime Scheduler Notes]]></title>
      <link>/posts/go-127-scheduler</link>
      <guid isPermaLink="false">post-127</guid>
      <description><![CDATA[<p>Check x < 10 and y > 5.<script>alert(1)</script><style>.x{color:red}</style> Fast &mdash; clean!</p>]]></description>
      <pubDate>Mon, 2 Nov 2026 09:30:00 EST</pubDate>
      <dc:creator>Ada Lovelace</dc:creator>
      <category>Go</category>
      <category>Runtime</category>
    </item>
    <item>
      <title>Content Encoded Fallback Story</title>
      <guid>https://news.example.com/encoded-fallback</guid>
      <content:encoded><![CDATA[<div>Deep dive into kernel eBPF tracing.</div>]]></content:encoded>
      <dc:date>2026-12-01T12:00:00Z</dc:date>
    </item>
    <item>
      <title>Duplicate URL Ignored</title>
      <link>https://news.example.com/posts/go-127-scheduler</link>
      <description>Should be deduplicated.</description>
    </item>
    <item>
      <title>Unsafe Scheme Rejected</title>
      <link>javascript:alert(1)</link>
      <description>Must not appear.</description>
    </item>
  </channel>
</rss>`

	src := feeds.FeedSource{
		Name:     "",
		URL:      "https://news.example.com/rss.xml",
		Tags:     []string{"systems"},
		Vertical: "news",
		License:  "CC-BY-4.0",
	}
	title, items, err := feeds.ParseFeed([]byte(rssXML), src)
	if err != nil {
		t.Fatalf("ParseFeed RSS error: %v", err)
	}
	if title != "Systems & Engineering Weekly" {
		t.Fatalf("feed title = %q, want Systems & Engineering Weekly", title)
	}
	if len(items) != 2 {
		t.Fatalf("got %d items, want 2: %+v", len(items), items)
	}

	first := items[0]
	if first.URL != "https://news.example.com/posts/go-127-scheduler" {
		t.Errorf("first.URL = %q", first.URL)
	}
	if first.Title != "Go 1.27 & Runtime Scheduler Notes" {
		t.Errorf("first.Title = %q", first.Title)
	}
	if strings.Contains(first.Summary, "alert(1)") || strings.Contains(first.Summary, "color:red") {
		t.Errorf("script/style leaked into summary: %q", first.Summary)
	}
	if !strings.Contains(first.Summary, "x < 10 and y > 5.") || !strings.Contains(first.Summary, "Fast — clean!") {
		t.Errorf("unexpected sanitized summary: %q", first.Summary)
	}
	if first.Author != "Ada Lovelace" {
		t.Errorf("first.Author = %q", first.Author)
	}
	wantTime := time.Date(2026, 11, 2, 14, 30, 0, 0, time.UTC)
	if !first.PublishedAt.Equal(wantTime) {
		t.Errorf("first.PublishedAt = %v, want %v", first.PublishedAt, wantTime)
	}
	if first.FeedName != "Systems & Engineering Weekly" || first.FeedLicense != "CC-BY-4.0" {
		t.Errorf("unexpected feed metadata: %+v", first)
	}

	second := items[1]
	if second.URL != "https://news.example.com/encoded-fallback" {
		t.Errorf("second.URL = %q", second.URL)
	}
	if second.Summary != "Deep dive into kernel eBPF tracing." {
		t.Errorf("second.Summary = %q", second.Summary)
	}
}

func TestParseFeedAtom10AndRDFAndErrors(t *testing.T) {
	t.Parallel()
	atomXML := `<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Go Engineering Blog</title>
  <entry>
    <id>tag:go.dev,2026:release-127</id>
    <title>Announcing Go 1.27</title>
    <link rel="self" href="https://go.dev/blog/go1.27.atom" type="application/atom+xml"/>
    <link rel="enclosure" href="https://go.dev/blog/go1.27.mp3" type="audio/mpeg"/>
    <link rel="alternate" href="https://go.dev/blog/go1.27" type="text/html"/>
    <published>2026-12-10T16:00:00Z</published>
    <updated>2026-12-11T09:00:00Z</updated>
    <author><name>Go Team</name></author>
    <category term="release" label="Releases"/>
    <content type="xhtml"><div xmlns="http://www.w3.org/1999/xhtml"><p>Compiler improvements &amp; lower latency GC.</p></div></content>
  </entry>
  <entry>
    <id>https://go.dev/blog/updated-only</id>
    <title>Updated Only Entry</title>
    <updated>2026-12-09T08:00:00</updated>
    <summary>Uses updated timestamp and id fallback link.</summary>
  </entry>
</feed>`

	src := feeds.FeedSource{Name: "The Go Blog", URL: "https://go.dev/blog/feed.atom", Vertical: "web"}
	_, items, err := feeds.ParseFeed([]byte(atomXML), src)
	if err != nil {
		t.Fatalf("ParseFeed Atom error: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("got %d Atom items, want 2", len(items))
	}
	if items[0].URL != "https://go.dev/blog/go1.27" {
		t.Errorf("Atom link priority picked %q, want alternate html link", items[0].URL)
	}
	if items[0].Author != "Go Team" || items[0].Vertical != "web" {
		t.Errorf("unexpected Atom metadata: %+v", items[0])
	}
	if !strings.Contains(items[0].Summary, "Compiler improvements & lower latency GC.") {
		t.Errorf("unexpected XHTML content extraction: %q", items[0].Summary)
	}
	if items[1].URL != "https://go.dev/blog/updated-only" || items[1].PublishedAt.IsZero() {
		t.Errorf("Atom fallback id/updated failed: %+v", items[1])
	}

	// RSS 1.0 / RDF support.
	rdfXML := `<?xml version="1.0" encoding="ISO-8859-1"?>
<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns:dc="http://purl.org/dc/elements/1.1/">
  <item>
    <title>Caf` + string([]byte{0xE9}) + ` Kernel Update</title>
    <link>https://lwn.net/Articles/12345/</link>
    <description>New scheduler patches.</description>
    <dc:date>2026-12-05T00:00:00Z</dc:date>
  </item>
</rdf:RDF>`
	_, rdfItems, err := feeds.ParseFeed([]byte(rdfXML), feeds.FeedSource{Name: "LWN", URL: "https://lwn.net/headlines/newrss"})
	if err != nil || len(rdfItems) != 1 || rdfItems[0].Title != "Café Kernel Update" {
		t.Fatalf("RDF + ISO-8859-1 parse failed: err=%v items=%+v", err, rdfItems)
	}

	// Non-feed HTML must fail cleanly.
	if _, _, err := feeds.ParseFeed([]byte(`<!doctype html><html><body>Not a feed</body></html>`), src); err == nil {
		t.Fatal("expected HTML document to fail ParseFeed")
	}
}

func TestParseFeedTimeWaterfall(t *testing.T) {
	t.Parallel()
	cases := []struct {
		raw  string
		want string
	}{
		{"2026-12-10T16:30:00Z", "2026-12-10T16:30:00Z"},
		{"2026-12-10T16:30:00.123456Z", "2026-12-10T16:30:00Z"},
		{"Thu, 10 Dec 2026 16:30:00 +0000", "2026-12-10T16:30:00Z"},
		{"Thu, 3 Dec 2026 16:30:00 GMT", "2026-12-03T16:30:00Z"},
		{"2026-12-10T16:30:00", "2026-12-10T16:30:00Z"},
		{"2026-12-10", "2026-12-10T00:00:00Z"},
	}
	for _, tc := range cases {
		got := feeds.ParseFeedTime(tc.raw)
		if got.IsZero() || got.UTC().Format(time.RFC3339) != tc.want {
			t.Errorf("ParseFeedTime(%q) = %v, want %s", tc.raw, got, tc.want)
		}
	}
	if !feeds.ParseFeedTime("not-a-date").IsZero() {
		t.Error("expected invalid date to return zero time")
	}
}

func TestFeedsTOMLConfigAndCuratedPacks(t *testing.T) {
	t.Parallel()
	tomlBody := `# User feeds configuration
pack = "tech"

[[feeds]]
name = "Company Engineering"
url = "https://engineering.example.com/feed.xml" # inline comment
tags = ["internal", "releases"]
vertical = "web"
license = "MIT"

[[feed]]
url = "https://status.example.org/atom.xml"
`
	cfg, err := feeds.ParseFeedsTOML([]byte(tomlBody))
	if err != nil {
		t.Fatalf("ParseFeedsTOML error: %v", err)
	}
	if cfg.Pack != "tech" || len(cfg.Feeds) != 2 {
		t.Fatalf("unexpected FeedConfig: %+v", cfg)
	}
	if cfg.Feeds[0].Vertical != "web" || len(cfg.Feeds[0].Tags) != 2 || cfg.Feeds[0].License != "MIT" {
		t.Errorf("unexpected first feed: %+v", cfg.Feeds[0])
	}
	if cfg.Feeds[1].Name != "status.example.org" || cfg.Feeds[1].Vertical != "news" {
		t.Errorf("unexpected default feed name/vertical: %+v", cfg.Feeds[1])
	}

	// Reject bad URLs and bad sections.
	for _, bad := range []string{
		"[[feeds]]\nurl = \"ftp://example.com/rss\"\n",
		"[[feeds]]\nurl = \"https://user:pass@example.com/rss\"\n",
		"[[feeds]]\nname = \"Missing URL\"\n",
		"[[feeds]]\nurl = \"https://example.com/rss\"\nvertical = \"invalid\"\n",
		"[feeds]\nurl = \"https://example.com/rss\"\n",
	} {
		if _, err := feeds.ParseFeedsTOML([]byte(bad)); err == nil {
			t.Errorf("expected error for invalid TOML:\n%s", bad)
		}
	}

	// Symlink refusal on Unix.
	dir := t.TempDir()
	realPath := filepath.Join(dir, "feeds.toml")
	if err := os.WriteFile(realPath, []byte(tomlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := feeds.LoadFeedsFile(realPath); err != nil {
		t.Fatalf("LoadFeedsFile valid file failed: %v", err)
	}
	if runtime.GOOS != "windows" {
		symPath := filepath.Join(dir, "sym-feeds.toml")
		if err := os.Symlink(realPath, symPath); err != nil {
			t.Fatal(err)
		}
		if _, err := feeds.LoadFeedsFile(symPath); err == nil {
			t.Fatal("expected LoadFeedsFile to reject symlink")
		}
	}

	// Curated packs validation.
	tech, ok := feeds.PackFeeds("tech")
	if !ok || len(tech) < 8 {
		t.Fatalf("tech pack failed: ok=%t len=%d", ok, len(tech))
	}
	world, ok := feeds.PackFeeds("world")
	if !ok || len(world) < 3 {
		t.Fatalf("world pack failed: ok=%t len=%d", ok, len(world))
	}
	all, ok := feeds.PackFeeds("all")
	if !ok || len(all) != len(tech)+len(world) {
		t.Fatalf("all pack len=%d, want %d", len(all), len(tech)+len(world))
	}
	for _, src := range all {
		u, err := url.Parse(src.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			t.Errorf("curated feed URL must be clean HTTPS: %+v", src)
		}
		if strings.Contains(strings.ToLower(src.URL), "news.google.com") || strings.Contains(src.URL, "CBMi") {
			t.Errorf("forbidden Google News wrapper in curated pack: %s", src.URL)
		}
	}
	if _, ok := feeds.PackFeeds("nonexistent-pack"); ok {
		t.Fatal("expected unknown pack to return ok=false")
	}
}

func TestRankItemsBM25RecencyAndPerformance(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	items := []feeds.Item{
		{
			FeedName:    "Go Blog",
			URL:         "https://go.dev/blog/go1.27-fresh",
			Title:       "Go 1.27 Release Notes",
			Summary:     "Official release notes for Go 1.27 compiler and standard library.",
			PublishedAt: now.Add(-6 * time.Hour),
		},
		{
			FeedName:    "Go Blog",
			URL:         "https://go.dev/blog/go1.27-old",
			Title:       "Go 1.27 Release Notes",
			Summary:     "Official release notes for Go 1.27 compiler and standard library.",
			PublishedAt: now.Add(-60 * 24 * time.Hour),
		},
		{
			FeedName:    "Systems Weekly",
			URL:         "https://systems.example.com/mention",
			Title:       "Weekly Roundup",
			Summary:     "Brief mention of release notes for several tools.",
			PublishedAt: now.Add(-1 * time.Hour),
		},
		{
			FeedName:    "Unrelated",
			URL:         "https://cooking.example.com/pasta",
			Title:       "Homemade Pasta Recipe",
			Summary:     "Flour, eggs, and olive oil.",
			PublishedAt: now,
		},
	}

	scored := feeds.RankItems("go 1.27 release notes", items, feeds.SearchOptions{
		MaxResults: 10,
		Now:        now,
	})
	if len(scored) != 3 {
		t.Fatalf("expected 3 matched items (excluding pasta), got %d", len(scored))
	}
	if scored[0].Item.URL != "https://go.dev/blog/go1.27-fresh" {
		t.Fatalf("expected fresh exact title match #1, got %s", scored[0].Item.URL)
	}
	if scored[1].Item.URL != "https://go.dev/blog/go1.27-old" {
		t.Fatalf("expected older exact title match #2 over weak summary mention, got %s", scored[1].Item.URL)
	}

	// Cutoff filters out 60-day-old item.
	weekOnly := feeds.RankItems("go 1.27 release notes", items, feeds.SearchOptions{
		MaxResults: 10,
		Cutoff:     now.AddDate(0, 0, -7),
		Now:        now,
	})
	for _, s := range weekOnly {
		if s.Item.URL == "https://go.dev/blog/go1.27-old" {
			t.Fatalf("60-day-old item should have been excluded by 7-day cutoff")
		}
	}
}

func TestStoreLazyConditionalRefreshDiskCacheAndConcurrency(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "cache", "feeds-cache.json")

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	rssBody := `<?xml version="1.0"?><rss version="2.0"><channel><title>Test Wire</title>
<item><title>Alpha Launch</title><link>https://wire.example.com/alpha</link><description>Alpha details.</description><pubDate>Wed, 16 Dec 2026 10:00:00 GMT</pubDate></item>
</channel></rss>`

	var mode atomic.Int32 // 0 = 200 OK, 1 = 304 Not Modified, 2 = 500 error
	doer := &mockDoer{
		fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
			switch mode.Load() {
			case 1:
				if req.Headers.Get("If-None-Match") != `"etag-v1"` {
					return engine.HTTPResponse{StatusCode: http.StatusInternalServerError}, nil
				}
				if req.Headers.Get("If-Modified-Since") != "Wed, 16 Dec 2026 10:00:00 GMT" {
					return engine.HTTPResponse{StatusCode: http.StatusInternalServerError}, nil
				}
				return engine.HTTPResponse{
					StatusCode: http.StatusNotModified,
					Headers:    http.Header{"ETag": []string{`"etag-v1"`}},
				}, nil
			case 2:
				return engine.HTTPResponse{StatusCode: http.StatusInternalServerError}, nil
			default:
				return engine.HTTPResponse{
					StatusCode: http.StatusOK,
					Headers: http.Header{
						"ETag":          []string{`"etag-v1"`},
						"Last-Modified": []string{"Wed, 16 Dec 2026 10:00:00 GMT"},
					},
					Body: []byte(rssBody),
				}, nil
			}
		},
	}

	src := []feeds.FeedSource{{Name: "Test Wire", URL: "https://wire.example.com/rss.xml", Vertical: "news"}}
	store := feeds.NewStore(doer, "webtile-search/test", cachePath, feeds.WithRefreshTTL(15*time.Minute), feeds.WithClock(clock))

	// Zero network and zero disk I/O at construction time.
	if len(doer.Requests()) != 0 {
		t.Fatalf("NewStore must make 0 HTTP calls")
	}
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("NewStore must not create cache file on startup")
	}

	// 1. First search lazily fetches and persists 0600 cache file.
	items, stats := store.RefreshAndCollect(context.Background(), src)
	if len(items) != 1 || stats.FetchedFeeds != 1 || len(doer.Requests()) != 1 {
		t.Fatalf("first fetch failed: len=%d stats=%+v reqs=%d", len(items), stats, len(doer.Requests()))
	}
	req0 := doer.Requests()[0]
	if len(req0.AllowedHosts) != 1 || req0.AllowedHosts[0] != "wire.example.com" {
		t.Errorf("bad AllowedHosts on feed request: %v", req0.AllowedHosts)
	}
	if req0.MaxBodyBytes != feeds.MaxFeedBodyBytes {
		t.Errorf("MaxBodyBytes = %d, want %d", req0.MaxBodyBytes, feeds.MaxFeedBodyBytes)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(cachePath)
		if err != nil {
			t.Fatalf("expected cache file at %s: %v", cachePath, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("feeds-cache.json mode = %04o, want 0600", perm)
		}
	}

	// 2. Second call within TTL uses RAM cache with zero network calls.
	advance(5 * time.Minute)
	items2, stats2 := store.RefreshAndCollect(context.Background(), src)
	if len(items2) != 1 || stats2.FreshFeeds != 1 || len(doer.Requests()) != 1 {
		t.Fatalf("warm cache should make 0 HTTP calls: stats=%+v reqs=%d", stats2, len(doer.Requests()))
	}

	// 3. New Store loads 0600 disk cache lazily and serves within TTL with zero HTTP calls.
	coldDoer := &mockDoer{fn: func(_ context.Context, _ engine.HTTPRequest) (engine.HTTPResponse, error) {
		t.Errorf("unexpected HTTP call when disk cache is fresh")
		return engine.HTTPResponse{StatusCode: http.StatusInternalServerError}, nil
	}}
	storeFromDisk := feeds.NewStore(coldDoer, "webtile-search/test", cachePath, feeds.WithRefreshTTL(15*time.Minute), feeds.WithClock(clock))
	diskItems, diskStats := storeFromDisk.RefreshAndCollect(context.Background(), src)
	if len(diskItems) != 1 || diskStats.FreshFeeds != 1 || len(coldDoer.Requests()) != 0 {
		t.Fatalf("disk cache reload failed: len=%d stats=%+v reqs=%d", len(diskItems), diskStats, len(coldDoer.Requests()))
	}

	// 4. After TTL expires, sends If-None-Match + If-Modified-Since and handles 304 cleanly.
	advance(20 * time.Minute)
	mode.Store(1)
	items3, stats3 := store.RefreshAndCollect(context.Background(), src)
	if len(items3) != 1 || stats3.NotModified != 1 || len(doer.Requests()) != 2 {
		t.Fatalf("conditional 304 failed: len=%d stats=%+v reqs=%d", len(items3), stats3, len(doer.Requests()))
	}

	// 5. After TTL expires again and upstream fails (500), stale items are still served gracefully.
	advance(20 * time.Minute)
	mode.Store(2)
	items4, stats4 := store.RefreshAndCollect(context.Background(), src)
	if len(items4) != 1 || stats4.FailedFeeds != 1 || stats4.StaleUsed != 1 {
		t.Fatalf("stale fallback failed: len=%d stats=%+v", len(items4), stats4)
	}

	// 6. Concurrent refresh storm under -race.
	advance(20 * time.Minute)
	mode.Store(0)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, _ := store.RefreshAndCollect(context.Background(), src)
			if len(got) != 1 {
				t.Errorf("concurrent RefreshAndCollect returned %d items", len(got))
			}
		}()
	}
	wg.Wait()
}

func TestStoreRealHTTPClientSSRFAndOffHostRedirectGuard(t *testing.T) {
	t.Parallel()

	var hitCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount.Add(1)
		if r.URL.Path == "/redirect-offhost" {
			http.Redirect(w, r, "https://evil.example.com/stolen.xml", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Local Feed</title>
<item><title>Local Sandbox Release</title><link>https://docs.example.com/release</link><description>Local RSS feed works.</description></item>
</channel></rss>`))
	}))
	defer srv.Close()

	// 1. Default AllowPrivate=false MUST SSRF-block loopback feed server (0 requests reach server).
	pubCfg := config.Default()
	pubCfg.AllowPrivate = false
	pubClient, err := httpclient.New(pubCfg, egress.NewDirectController())
	if err != nil {
		t.Fatalf("httpclient.New public: %v", err)
	}
	defer pubClient.Close()

	pubStore := feeds.NewStore(pubClient, "webtile-search/test", "")
	items, stats := pubStore.RefreshAndCollect(context.Background(), []feeds.FeedSource{
		{Name: "Loopback", URL: srv.URL + "/rss.xml"},
	})
	if len(items) != 0 || stats.FirstStatus != engine.StatusBlocked {
		t.Fatalf("expected SSRF StatusBlocked without AllowPrivate, got len=%d stats=%+v", len(items), stats)
	}
	if hitCount.Load() != 0 {
		t.Fatalf("SSRF guard leaked %d requests to loopback server", hitCount.Load())
	}

	// 2. AllowPrivate=true permits local test feed server AND still blocks off-host redirects.
	privCfg := config.Default()
	privCfg.AllowPrivate = true
	privClient, err := httpclient.New(privCfg, egress.NewDirectController())
	if err != nil {
		t.Fatalf("httpclient.New private: %v", err)
	}
	defer privClient.Close()

	privStore := feeds.NewStore(privClient, "webtile-search/test", "")
	okItems, okStats := privStore.RefreshAndCollect(context.Background(), []feeds.FeedSource{
		{Name: "Loopback", URL: srv.URL + "/rss.xml"},
	})
	if len(okItems) != 1 || okStats.FetchedFeeds != 1 || okItems[0].Title != "Local Sandbox Release" {
		t.Fatalf("AllowPrivate=true fetch failed: len=%d stats=%+v items=%+v", len(okItems), okStats, okItems)
	}

	redirItems, redirStats := privStore.RefreshAndCollect(context.Background(), []feeds.FeedSource{
		{Name: "Redirect", URL: srv.URL + "/redirect-offhost"},
	})
	if len(redirItems) != 0 || redirStats.FirstStatus != engine.StatusBlocked {
		t.Fatalf("expected off-host redirect to fail with StatusBlocked, got len=%d stats=%+v", len(redirItems), redirStats)
	}
}

func BenchmarkRankItems500(b *testing.B) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	items := make([]feeds.Item, 500)
	for i := range items {
		items[i] = feeds.Item{
			FeedName:    "Engineering Wire",
			FeedTags:    []string{"go", "systems", "cloud"},
			URL:         fmt.Sprintf("https://wire.example.com/item/%d", i),
			Title:       fmt.Sprintf("Release notes and latency tuning milestone %d for Go runtime", i),
			Summary:     "Detailed benchmarks covering HTTP/2 transport pooling, memory arenas, and distributed build caching.",
			PublishedAt: now.Add(-time.Duration(i) * time.Hour),
		}
	}
	opts := feeds.SearchOptions{MaxResults: 10, Now: now}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := feeds.RankItems("go runtime latency tuning", items, opts)
		if len(res) == 0 {
			b.Fatal("expected matches")
		}
	}
}
