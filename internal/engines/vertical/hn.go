package vertical

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
)

const hnHost = "hn.algolia.com"

// HN implements the Tier A Hacker News Algolia search engine.
type HN struct {
	base baseConfig
}

// NewHN constructs an HN engine.
func NewHN(doer engine.HTTPDoer, cfg config.Config) *HN {
	return &HN{base: newBaseConfig(doer, cfg)}
}

// ID returns "hn".
func (h *HN) ID() string { return "hn" }

// Tier returns TierA.
func (h *HN) Tier() engine.Tier { return engine.TierA }

// Verticals returns discussions.
func (h *HN) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalDiscussions} }

// SupportsSearch returns true.
func (h *HN) SupportsSearch() bool { return true }

// Enabled returns true.
func (h *HN) Enabled() bool { return true }

// RequiresKey returns false.
func (h *HN) RequiresKey() bool { return false }

// KeyConfigured returns false.
func (h *HN) KeyConfigured() bool { return false }

// KeySource returns "none".
func (h *HN) KeySource() string { return "none" }

// DefaultLicense returns "Link attribution".
func (h *HN) DefaultLicense() string { return "Link attribution" }

// RateLimitDesc describes the HN Algolia rate limit.
func (h *HN) RateLimitDesc() string { return "10,000 req/hr/IP (Algolia HN Search API)" }

// RatePolicy returns the HN rate limit policy.
func (h *HN) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 3, RequestsPerSecond: 5.0, Burst: 5}
}

// Search queries https://hn.algolia.com/api/v1/search.
func (h *HN) Search(ctx context.Context, q engine.Query) engine.Response {
	ctx, cancel := withRequestTimeout(ctx, q.TimeoutMs)
	defer cancel()

	queryStr := strings.TrimSpace(q.Query)
	if queryStr == "" {
		return engine.Response{Status: engine.StatusError, Reason: "empty query"}
	}
	maxRes := normalizeMaxResults(q.MaxResults)
	params := url.Values{}
	params.Set("query", queryStr)
	params.Set("hitsPerPage", strconv.Itoa(maxRes))
	if cutoff, ok := timeRangeCutoff(q.TimeRange, time.Now()); ok {
		params.Set("numericFilters", "created_at_i>"+strconv.FormatInt(cutoff.Unix(), 10))
	}
	reqURL := "https://" + hnHost + "/api/v1/search?" + params.Encode()

	resp, status, reason, dur := doGet(ctx, h.base.doer, reqURL, []string{hnHost}, h.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK {
		return engine.Response{Status: status, Reason: reason, Duration: dur}
	}
	if st, retryAfter, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return engine.Response{Status: st, RetryAfter: retryAfter, Reason: r, Duration: dur}
	}

	var payload struct {
		Hits []struct {
			ObjectID    string `json:"objectID"`
			Title       string `json:"title"`
			StoryTitle  string `json:"story_title"`
			URL         string `json:"url"`
			StoryURL    string `json:"story_url"`
			StoryText   string `json:"story_text"`
			CommentText string `json:"comment_text"`
			Author      string `json:"author"`
			Points      int    `json:"points"`
			NumComments int    `json:"num_comments"`
			CreatedAt   string `json:"created_at"`
		} `json:"hits"`
	}
	if err := decodeJSONObject(resp.Body, &payload); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid hn algolia JSON: " + err.Error(), Duration: dur}
	}
	if len(payload.Hits) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}

	hits := make([]engine.RawHit, 0, min(len(payload.Hits), maxRes))
	for _, item := range payload.Hits {
		if len(hits) >= maxRes {
			break
		}
		title := collapseWhitespace(item.Title)
		if title == "" {
			title = collapseWhitespace(item.StoryTitle)
		}
		if title == "" {
			continue
		}
		hnURL := ""
		if item.ObjectID != "" {
			hnURL = "https://news.ycombinator.com/item?id=" + url.PathEscape(item.ObjectID)
		}
		hitURL := cleanHTTPURL(item.URL)
		if hitURL == "" {
			hitURL = cleanHTTPURL(item.StoryURL)
		}
		if hitURL == "" {
			hitURL = hnURL
		}
		if hitURL == "" {
			continue
		}

		body := stripHTMLTags(item.StoryText)
		if body == "" {
			body = stripHTMLTags(item.CommentText)
		}
		meta := fmt.Sprintf("%d points · %d comments", item.Points, item.NumComments)
		if item.Author != "" {
			meta += " · by " + item.Author
		}
		snippet := meta
		if body != "" {
			snippet = meta + " — " + body
		}

		hits = append(hits, engine.RawHit{
			URL:         hitURL,
			Title:       title,
			Snippet:     truncateText(snippet, q.MaxSnippetChars),
			PublishedAt: item.CreatedAt,
			Vertical:    engine.VerticalDiscussions,
			Attribution: "Hacker News via Algolia",
			Structured: map[string]any{
				"objectId":    item.ObjectID,
				"hnUrl":       hnURL,
				"author":      item.Author,
				"points":      item.Points,
				"numComments": item.NumComments,
			},
		})
	}
	if len(hits) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, Duration: dur}
}
