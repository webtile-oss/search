package vertical

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/feeds"
)

// Feeds implements the Tier A zero-dependency local RSS 2.0 / Atom 1.0 feed search engine.
// It performs zero network and zero disk I/O until Search is invoked, refreshing stale feeds
// lazily with conditional HTTP headers (ETag / If-Modified-Since) and ranking locally via BM25.
type Feeds struct {
	base        baseConfig
	feedsPath   string
	enableFeeds bool
	feedsPack   string
	store       *feeds.Store
	now         func() time.Time

	srcMu         sync.RWMutex
	srcCached     bool
	srcExists     bool
	srcModTime    time.Time
	srcSize       int64
	cachedSources []feeds.FeedSource
}

// NewFeeds constructs a Feeds engine from cfg.
func NewFeeds(doer engine.HTTPDoer, cfg config.Config, opts ...feeds.StoreOption) *Feeds {
	base := newBaseConfig(doer, cfg)
	cachePath := feedsCachePath(cfg)
	return &Feeds{
		base:        base,
		feedsPath:   strings.TrimSpace(cfg.FeedsPath),
		enableFeeds: cfg.EnableFeeds,
		feedsPack:   strings.ToLower(strings.TrimSpace(cfg.FeedsPack)),
		store:       feeds.NewStore(doer, base.userAgent(), cachePath, opts...),
		now:         time.Now,
	}
}

func feedsCachePath(cfg config.Config) string {
	spill := strings.TrimSpace(cfg.SpillDir)
	if spill == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(spill), "feeds-cache.json")
}

// ID returns "feeds".
func (f *Feeds) ID() string { return "feeds" }

// Tier returns TierA.
func (f *Feeds) Tier() engine.Tier { return engine.TierA }

// Verticals returns news and web so configured feeds participate in both news and general web searches.
func (f *Feeds) Verticals() []engine.Vertical {
	return []engine.Vertical{engine.VerticalNews, engine.VerticalWeb}
}

// SupportsSearch returns true.
func (f *Feeds) SupportsSearch() bool { return true }

// Enabled reports whether local feeds are configured via feeds.toml, feeds_pack, or enable_feeds.
// Unconfigured installs return false so default queries incur zero network noise.
func (f *Feeds) Enabled() bool {
	if feeds.FileExists(f.feedsPath) {
		return true
	}
	if packFeeds, ok := feeds.PackFeeds(f.feedsPack); ok && len(packFeeds) > 0 {
		return true
	}
	if f.enableFeeds && f.feedsPack != "none" && f.feedsPack != "off" {
		return true
	}
	return false
}

// RequiresKey returns false.
func (f *Feeds) RequiresKey() bool { return false }

// KeyConfigured returns false.
func (f *Feeds) KeyConfigured() bool { return false }

// KeySource returns "none".
func (f *Feeds) KeySource() string { return "none" }

// DefaultLicense returns "Source link attribution".
func (f *Feeds) DefaultLicense() string { return "Source link attribution" }

// RateLimitDesc describes the local feed cache policy.
func (f *Feeds) RateLimitDesc() string {
	return "local BM25 cache (15m lazy conditional refresh, unthrottled local reads)"
}

// RatePolicy returns the local feed engine rate limit policy.
// Local in-memory BM25 search is unthrottled (upstream HTTP refreshes are already concurrency-bounded in Store).
func (f *Feeds) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 16}
}

// Search lazily loads configured feeds, refreshes stale entries via conditional HTTP GET,
// and ranks items locally in memory using deterministic BM25 + recency scoring.
func (f *Feeds) Search(ctx context.Context, q engine.Query) engine.Response {
	start := time.Now()
	ctx, cancel := withRequestTimeout(ctx, q.TimeoutMs)
	defer cancel()

	queryStr := strings.TrimSpace(q.Query)
	if queryStr == "" {
		return engine.Response{Status: engine.StatusError, Reason: "empty query"}
	}

	sources, err := f.resolveSources()
	if err != nil {
		return engine.Response{Status: engine.StatusError, Reason: err.Error(), Duration: time.Since(start)}
	}
	if len(sources) == 0 {
		return engine.Response{
			Status:   engine.StatusDisabled,
			Reason:   "no feeds configured (create feeds.toml or set WEBTILE_SEARCH_FEEDS_PACK=tech)",
			Duration: time.Since(start),
		}
	}

	now := time.Now()
	if f.now != nil {
		now = f.now()
	}
	cutoff, _ := timeRangeCutoff(q.TimeRange, now)
	maxRes := normalizeMaxResults(q.MaxResults)

	scored, itemCount, stats := f.store.Search(ctx, sources, queryStr, feeds.SearchOptions{
		MaxResults: maxRes,
		Cutoff:     cutoff,
		Now:        now,
	})
	dur := time.Since(start)
	if itemCount == 0 {
		if stats.FailedFeeds > 0 {
			st := stats.FirstStatus
			if st == "" {
				st = engine.StatusError
			}
			return engine.Response{
				Status:   st,
				Reason:   stats.FirstReason,
				Duration: dur,
			}
		}
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}
	if len(scored) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}

	hits := make([]engine.RawHit, 0, len(scored))
	for _, s := range scored {
		it := s.Item
		hitVert := engine.VerticalNews
		if strings.EqualFold(it.Vertical, "web") {
			hitVert = engine.VerticalWeb
		}
		var pubAt string
		if !it.PublishedAt.IsZero() {
			pubAt = it.PublishedAt.UTC().Format(time.RFC3339)
		}
		snippet := it.Summary
		if snippet == "" {
			if it.FeedName != "" {
				snippet = "From " + it.FeedName
			} else {
				snippet = it.Title
			}
		}
		attr := it.FeedName
		if attr == "" {
			attr = "RSS/Atom Feed"
		}
		structured := map[string]any{
			"feedName": it.FeedName,
			"feedUrl":  it.FeedURL,
			"score":    s.Score,
		}
		if it.Author != "" {
			structured["author"] = it.Author
		}
		if len(it.Categories) > 0 {
			structured["categories"] = append([]string(nil), it.Categories...)
		}
		if len(it.FeedTags) > 0 {
			structured["tags"] = append([]string(nil), it.FeedTags...)
		}
		hits = append(hits, engine.RawHit{
			URL:         it.URL,
			Title:       it.Title,
			Snippet:     truncateText(snippet, q.MaxSnippetChars),
			PublishedAt: pubAt,
			Vertical:    hitVert,
			License:     it.FeedLicense,
			Attribution: attr,
			Structured:  structured,
		})
	}

	var reason string
	if stats.FailedFeeds > 0 {
		reason = fmt.Sprintf("%d/%d feeds failed refresh", stats.FailedFeeds, stats.TotalFeeds)
	}
	return engine.Response{
		Status:   engine.StatusOK,
		Hits:     hits,
		Reason:   reason,
		Duration: dur,
	}
}

func (f *Feeds) resolveSources() ([]feeds.FeedSource, error) {
	var exists bool
	var modTime time.Time
	var size int64
	if f.feedsPath != "" {
		if info, err := os.Stat(f.feedsPath); err == nil {
			exists = true
			modTime = info.ModTime()
			size = info.Size()
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}

	f.srcMu.RLock()
	if f.srcCached && f.srcExists == exists && f.srcModTime.Equal(modTime) && f.srcSize == size {
		cached := f.cachedSources
		f.srcMu.RUnlock()
		return cached, nil
	}
	f.srcMu.RUnlock()

	var fileCfg feeds.FeedConfig
	if f.feedsPath != "" && exists {
		parsed, err := feeds.LoadFeedsFile(f.feedsPath)
		if err != nil {
			if !os.IsNotExist(err) {
				return nil, err
			}
			exists = false
		} else {
			fileCfg = parsed
		}
	}

	packSpec := f.feedsPack
	if packSpec == "" {
		packSpec = strings.ToLower(strings.TrimSpace(fileCfg.Pack))
	}
	if packSpec == "" && f.enableFeeds && len(fileCfg.Feeds) == 0 {
		packSpec = "tech"
	}

	packSources, ok := feeds.PackFeeds(packSpec)
	if !ok {
		return nil, fmt.Errorf("unknown feeds pack %q", packSpec)
	}

	combined := make([]feeds.FeedSource, 0, len(fileCfg.Feeds)+len(packSources))
	combined = append(combined, fileCfg.Feeds...)
	combined = append(combined, packSources...)
	deduped := feeds.DedupeSources(combined)

	f.srcMu.Lock()
	f.srcCached = true
	f.srcExists = exists
	f.srcModTime = modTime
	f.srcSize = size
	f.cachedSources = deduped
	f.srcMu.Unlock()
	return deduped, nil
}
