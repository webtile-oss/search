package vertical

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"sort"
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
	now  func() time.Time
}

// NewHN constructs an HN engine.
func NewHN(doer engine.HTTPDoer, cfg config.Config) *HN {
	return &HN{
		base: newBaseConfig(doer, cfg),
		now:  time.Now,
	}
}

// ID returns "hn".
func (h *HN) ID() string { return "hn" }

// ConjunctiveMatch reports that the upstream requires every query term (see engine.ConjunctiveEngine).
func (*HN) ConjunctiveMatch() bool { return true }

// Tier returns TierA.
func (h *HN) Tier() engine.Tier { return engine.TierA }

// Verticals returns discussions and news.
func (h *HN) Verticals() []engine.Vertical {
	return []engine.Vertical{engine.VerticalDiscussions, engine.VerticalNews}
}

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

// Search queries Algolia's HN Search API (/api/v1/search or /api/v1/search_by_date for fresh news/recency queries).
func (h *HN) Search(ctx context.Context, q engine.Query) engine.Response {
	ctx, cancel := withRequestTimeout(ctx, q.TimeoutMs)
	defer cancel()

	queryStr := strings.TrimSpace(q.Query)
	if queryStr == "" {
		return engine.Response{Status: engine.StatusError, Reason: "empty query"}
	}
	now := time.Now()
	if h.now != nil {
		now = h.now()
	}

	maxRes := normalizeMaxResults(q.MaxResults)
	isNews := q.Vertical == engine.VerticalNews
	useDateEndpoint := isNews || q.TimeRange == engine.TimeRangeDay || q.TimeRange == engine.TimeRangeWeek

	fetchLimit := maxRes
	if useDateEndpoint {
		fetchLimit = min(max(maxRes*2, 20), 50)
	}

	params := url.Values{}
	params.Set("query", queryStr)
	params.Set("hitsPerPage", strconv.Itoa(fetchLimit))
	if isNews {
		params.Set("tags", "story")
	}
	if cutoff, ok := timeRangeCutoff(q.TimeRange, now); ok {
		params.Set("numericFilters", "created_at_i>"+strconv.FormatInt(cutoff.Unix(), 10))
	}

	endpoint := "/api/v1/search"
	if useDateEndpoint {
		endpoint = "/api/v1/search_by_date"
	}
	reqURL := "https://" + hnHost + endpoint + "?" + params.Encode()

	resp, status, reason, dur := doGet(ctx, h.base.doer, reqURL, []string{hnHost}, h.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK {
		return engine.Response{Status: status, Reason: reason, Duration: dur}
	}
	if st, retryAfter, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return engine.Response{Status: st, RetryAfter: retryAfter, Reason: r, Duration: dur}
	}

	var payload hnAlgoliaResponse
	if err := decodeJSONObject(resp.Body, &payload); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid hn algolia JSON: " + err.Error(), Duration: dur}
	}
	if len(payload.Hits) == 0 {
		if relaxed, ok := relaxHNQuery(queryStr); ok && hasBudgetForRetry(ctx, 800*time.Millisecond) {
			rParams := url.Values{}
			rParams.Set("query", relaxed)
			rParams.Set("hitsPerPage", strconv.Itoa(fetchLimit))
			if isNews {
				rParams.Set("tags", "story")
			}
			if cutoff, ok := timeRangeCutoff(q.TimeRange, now); ok {
				rParams.Set("numericFilters", "created_at_i>"+strconv.FormatInt(cutoff.Unix(), 10))
			}
			rURL := "https://" + hnHost + endpoint + "?" + rParams.Encode()
			rResp, rStatus, _, rDur := doGet(ctx, h.base.doer, rURL, []string{hnHost}, h.base.defaultHeaders("application/json"), 0, false)
			dur += rDur
			if rStatus == engine.StatusOK && rResp.StatusCode == 200 {
				var rPayload hnAlgoliaResponse
				if decodeJSONObject(rResp.Body, &rPayload) == nil && len(rPayload.Hits) > 0 {
					payload = rPayload
				}
			}
		}
	}
	if len(payload.Hits) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}

	hitVertical := engine.VerticalDiscussions
	if isNews {
		hitVertical = engine.VerticalNews
	}

	type scoredHNHit struct {
		hit   engine.RawHit
		score float64
	}
	queryTokens := hnQueryTokens(queryStr)
	candidates := make([]scoredHNHit, 0, len(payload.Hits))
	for _, item := range payload.Hits {
		if !useDateEndpoint && len(candidates) >= maxRes {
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

		publishedAt, publishedTime := normalizeHNPublishedAt(item.CreatedAt, item.CreatedAtI)
		rawHit := engine.RawHit{
			URL:         hitURL,
			Title:       title,
			Snippet:     truncateText(snippet, q.MaxSnippetChars),
			PublishedAt: publishedAt,
			Vertical:    hitVertical,
			Attribution: "Hacker News via Algolia",
			Structured: map[string]any{
				"objectId":    item.ObjectID,
				"hnUrl":       hnURL,
				"author":      item.Author,
				"points":      item.Points,
				"numComments": item.NumComments,
			},
		}

		var score float64
		if useDateEndpoint {
			score = scoreHNDateHit(title, item.Points, item.NumComments, publishedTime, now, queryTokens)
		}
		candidates = append(candidates, scoredHNHit{hit: rawHit, score: score})
	}
	if len(candidates) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}

	if useDateEndpoint && len(candidates) > 1 {
		sort.SliceStable(candidates, func(i, j int) bool {
			return candidates[i].score > candidates[j].score
		})
	}

	limit := min(len(candidates), maxRes)
	hits := make([]engine.RawHit, 0, limit)
	for i := 0; i < limit; i++ {
		hits = append(hits, candidates[i].hit)
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, Duration: dur}
}

type hnAlgoliaResponse struct {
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
		CreatedAtI  int64  `json:"created_at_i"`
	} `json:"hits"`
}

var hnRelaxStopWords = map[string]bool{
	"a": true, "an": true, "and": true, "or": true, "the": true, "of": true,
	"in": true, "on": true, "for": true, "to": true, "with": true, "how": true,
	"vs": true, "versus": true, "best": true, "guide": true, "overview": true,
	"comparison": true, "commercial": true, "search": true, "api": true, "apis": true,
	"page": true, "memory": true, "accounting": true,
}

func relaxHNQuery(raw string) (string, bool) {
	tokens := hnQueryTokens(raw)
	if len(tokens) < 4 {
		return "", false
	}
	kept := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if hnRelaxStopWords[tok] {
			continue
		}
		kept = append(kept, tok)
	}
	if len(kept) < 2 {
		return "", false
	}
	if len(kept) > 2 {
		kept = kept[:2]
	}
	relaxed := strings.Join(kept, " ")
	if strings.EqualFold(relaxed, strings.TrimSpace(raw)) {
		return "", false
	}
	return relaxed, true
}

func hasBudgetForRetry(ctx context.Context, minRemaining time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	dl, ok := ctx.Deadline()
	if !ok {
		return true
	}
	return time.Until(dl) >= minRemaining
}

func normalizeHNPublishedAt(createdAt string, createdAtI int64) (string, time.Time) {
	raw := strings.TrimSpace(createdAt)
	if raw != "" {
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			u := t.UTC()
			return u.Format(time.RFC3339), u
		}
	}
	if createdAtI > 0 {
		u := time.Unix(createdAtI, 0).UTC()
		return u.Format(time.RFC3339), u
	}
	return raw, time.Time{}
}

func hnQueryTokens(q string) []string {
	fields := strings.Fields(strings.ToLower(q))
	out := make([]string, 0, len(fields))
	seen := make(map[string]struct{}, len(fields))
	for _, f := range fields {
		tok := strings.Trim(f, "\"'`,.;:!?()[]{}")
		if len(tok) < 2 {
			continue
		}
		if _, ok := seen[tok]; ok {
			continue
		}
		seen[tok] = struct{}{}
		out = append(out, tok)
	}
	return out
}

func scoreHNDateHit(title string, points, numComments int, publishedAt, now time.Time, queryTokens []string) float64 {
	recency := 0.5
	if !publishedAt.IsZero() {
		ageDays := now.UTC().Sub(publishedAt.UTC()).Hours() / 24.0
		if ageDays < 0 {
			ageDays = 0
		}
		recency = 1.0 / (1.0 + ageDays/14.0)
	}
	signal := max(points, 0)
	comments := max(numComments, 0)
	engagement := 1.0 + 0.35*math.Log1p(float64(signal)+0.5*float64(comments))

	titleBoost := 1.0
	if len(queryTokens) > 0 {
		lowerTitle := strings.ToLower(title)
		matched := 0
		for _, tok := range queryTokens {
			if strings.Contains(lowerTitle, tok) {
				matched++
			}
		}
		titleBoost += 0.25 * (float64(matched) / float64(len(queryTokens)))
	}
	return recency * engagement * titleBoost
}
