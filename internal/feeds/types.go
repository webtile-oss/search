// Package feeds implements a zero-dependency RSS 2.0 and Atom 1.0 feed parser,
// TOML feed-list loader, conditional-HTTP lazy cache, curated open feed packs,
// and deterministic local BM25 + recency ranker.
package feeds

import "time"

const (
	// DefaultRefreshTTL is the default lazy refresh interval per feed URL.
	DefaultRefreshTTL = 15 * time.Minute
	// MaxFeedBodyBytes caps the decoded response body size per feed fetch (2 MiB).
	MaxFeedBodyBytes int64 = 2 * 1024 * 1024
	// MaxConfigFileBytes caps feeds.toml size (128 KiB).
	MaxConfigFileBytes int64 = 128 * 1024
	// MaxCacheFileBytes caps feeds-cache.json size (8 MiB).
	MaxCacheFileBytes int64 = 8 * 1024 * 1024
	// MaxConfiguredFeeds bounds the total number of feeds aggregated per search.
	MaxConfiguredFeeds = 64
	// MaxItemsPerFeed bounds cached items retained from any single feed.
	MaxItemsPerFeed = 200
)

// FeedSource describes a single configured RSS or Atom feed.
type FeedSource struct {
	Name     string   `json:"name"`
	URL      string   `json:"url"`
	Tags     []string `json:"tags,omitempty"`
	Vertical string   `json:"vertical,omitempty"` // "news" (default) or "web"
	License  string   `json:"license,omitempty"`
}

// FeedConfig holds parsed feed definitions from feeds.toml.
type FeedConfig struct {
	Pack  string
	Feeds []FeedSource
}

// Item is one normalized entry parsed from an RSS or Atom feed.
type Item struct {
	FeedName    string    `json:"feedName"`
	FeedURL     string    `json:"feedUrl"`
	FeedTags    []string  `json:"feedTags,omitempty"`
	FeedLicense string    `json:"feedLicense,omitempty"`
	Vertical    string    `json:"vertical,omitempty"`
	ID          string    `json:"id,omitempty"`
	URL         string    `json:"url"`
	Title       string    `json:"title"`
	Summary     string    `json:"summary"`
	Author      string    `json:"author,omitempty"`
	Categories  []string  `json:"categories,omitempty"`
	PublishedAt time.Time `json:"publishedAt,omitempty"`
}

// CachedFeed stores the conditional-HTTP metadata and parsed items for one feed URL.
type CachedFeed struct {
	URL          string    `json:"url"`
	Name         string    `json:"name"`
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"lastModified,omitempty"`
	FetchedAt    time.Time `json:"fetchedAt"`
	Items        []Item    `json:"items"`
}

// ScoredItem pairs a cached feed Item with its local deterministic relevance score.
type ScoredItem struct {
	Item  Item
	Score float64
}
