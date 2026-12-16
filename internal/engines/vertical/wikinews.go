package vertical

import (
	"context"
	"html"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
)

const wikinewsHost = "en.wikinews.org"

// Wikinews implements the Tier A Wikinews MediaWiki news search engine.
type Wikinews struct {
	base baseConfig
	now  func() time.Time
}

// NewWikinews constructs a Wikinews engine.
func NewWikinews(doer engine.HTTPDoer, cfg config.Config) *Wikinews {
	return &Wikinews{
		base: newBaseConfig(doer, cfg),
		now:  time.Now,
	}
}

// ID returns "wikinews".
func (w *Wikinews) ID() string { return "wikinews" }

// Tier returns TierA.
func (w *Wikinews) Tier() engine.Tier { return engine.TierA }

// Verticals returns news.
func (w *Wikinews) Verticals() []engine.Vertical {
	return []engine.Vertical{engine.VerticalNews}
}

// SupportsSearch returns true.
func (w *Wikinews) SupportsSearch() bool { return true }

// Enabled returns true.
func (w *Wikinews) Enabled() bool { return true }

// RequiresKey returns false.
func (w *Wikinews) RequiresKey() bool { return false }

// KeyConfigured returns false.
func (w *Wikinews) KeyConfigured() bool { return false }

// KeySource returns "none".
func (w *Wikinews) KeySource() string { return "none" }

// DefaultLicense returns "CC-BY-SA-4.0".
func (w *Wikinews) DefaultLicense() string { return "CC-BY-SA-4.0" }

// RateLimitDesc describes Wikinews's conservative rate policy.
func (w *Wikinews) RateLimitDesc() string { return "120 req/min (max concurrency 2, contact UA)" }

// RatePolicy returns Wikinews's concurrency-2, 2 req/s rate limit policy.
func (w *Wikinews) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 2, RequestsPerSecond: 2.0, Burst: 2}
}

// Search queries https://en.wikinews.org/w/api.php?action=query&list=search in main article namespace.
func (w *Wikinews) Search(ctx context.Context, q engine.Query) engine.Response {
	ctx, cancel := withRequestTimeout(ctx, q.TimeoutMs)
	defer cancel()

	queryStr := strings.TrimSpace(q.Query)
	if queryStr == "" {
		return engine.Response{Status: engine.StatusError, Reason: "empty query"}
	}
	now := time.Now()
	if w.now != nil {
		now = w.now()
	}

	maxRes := normalizeMaxResults(q.MaxResults)
	cutoff, hasCutoff := timeRangeCutoff(q.TimeRange, now)
	fetchLimit := maxRes
	if hasCutoff {
		fetchLimit = min(max(maxRes*2, 20), 50)
	}

	params := url.Values{}
	params.Set("action", "query")
	params.Set("list", "search")
	params.Set("format", "json")
	params.Set("formatversion", "2")
	params.Set("utf8", "1")
	params.Set("srnamespace", "0")
	params.Set("srsearch", queryStr)
	params.Set("srlimit", strconv.Itoa(fetchLimit))
	params.Set("srprop", "snippet|timestamp|wordcount")
	if hasCutoff {
		params.Set("srsort", "create_timestamp_desc")
	}
	reqURL := "https://" + wikinewsHost + "/w/api.php?" + params.Encode()

	resp, status, reason, dur := doGet(ctx, w.base.doer, reqURL, []string{wikinewsHost}, w.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK {
		return engine.Response{Status: status, Reason: reason, Duration: dur}
	}
	if st, retryAfter, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return engine.Response{Status: st, RetryAfter: retryAfter, Reason: r, Duration: dur}
	}

	var payload struct {
		Query struct {
			Search []struct {
				Title     string `json:"title"`
				PageID    int64  `json:"pageid"`
				Snippet   string `json:"snippet"`
				Timestamp string `json:"timestamp"`
				WordCount int    `json:"wordcount"`
			} `json:"search"`
		} `json:"query"`
		Error *struct {
			Code string `json:"code"`
			Info string `json:"info"`
		} `json:"error"`
	}
	if err := decodeJSONObject(resp.Body, &payload); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid wikinews JSON: " + err.Error(), Duration: dur}
	}
	if payload.Error != nil {
		return engine.Response{Status: engine.StatusError, Reason: payload.Error.Info, Duration: dur}
	}
	if len(payload.Query.Search) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}

	hits := make([]engine.RawHit, 0, min(len(payload.Query.Search), maxRes))
	filteredByTime := false
	for _, item := range payload.Query.Search {
		if len(hits) >= maxRes {
			break
		}
		title := collapseWhitespace(html.UnescapeString(item.Title))
		if title == "" {
			continue
		}
		pubStr, pubTime := normalizeWikinewsTimestamp(item.Timestamp)
		if hasCutoff && !pubTime.IsZero() && pubTime.Before(cutoff) {
			filteredByTime = true
			continue
		}
		articleURL := wikinewsArticleURL(title)
		snippet := stripHTMLTags(item.Snippet)
		hits = append(hits, engine.RawHit{
			URL:         articleURL,
			Title:       title,
			Snippet:     truncateText(snippet, q.MaxSnippetChars),
			PublishedAt: pubStr,
			Vertical:    engine.VerticalNews,
			License:     "CC-BY-SA-4.0",
			Attribution: "Wikinews (CC-BY-SA-4.0)",
			Structured: map[string]any{
				"pageId":    item.PageID,
				"wordCount": item.WordCount,
			},
		})
	}
	if len(hits) == 0 {
		if filteredByTime {
			return engine.Response{Status: engine.StatusEmpty, Duration: dur}
		}
		return engine.Response{Status: engine.StatusParseDrift, Reason: "wikinews search items missing titles", Duration: dur}
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, Duration: dur}
}

func wikinewsArticleURL(title string) string {
	slug := strings.ReplaceAll(strings.TrimSpace(title), " ", "_")
	return "https://en.wikinews.org/wiki/" + url.PathEscape(slug)
}

func normalizeWikinewsTimestamp(raw string) (string, time.Time) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		u := t.UTC()
		return u.Format(time.RFC3339), u
	}
	return s, time.Time{}
}
