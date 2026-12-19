package vertical

import (
	"context"
	"fmt"
	"html"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
)

const stackExchangeHost = "api.stackexchange.com"

// stackExchangeFilter is a public, immutable API filter (created 2026-12-19 with
// /2.3/filters/create?base=default&include=question.body;question.answers;answer.body;answer.score;answer.is_accepted)
// so one search request also returns each question's text and its answers. Stack Overflow pages
// usually answer scrapers with a Cloudflare challenge, so the text in the result is what agents
// can actually read.
const stackExchangeFilter = "!20aKG._8Oscv*6djs8Pgm"

// stackExchangeTextChars bounds the question and answer text carried in each hit.
const stackExchangeTextChars = 2000

// StackExchange implements the Tier A Stack Exchange / Stack Overflow search engine.
type StackExchange struct {
	base      baseConfig
	appKey    string
	keySource string
}

// NewStackExchange constructs a StackExchange engine using cfg.Credentials.StackAppsKey when set.
func NewStackExchange(doer engine.HTTPDoer, cfg config.Config) *StackExchange {
	return &StackExchange{
		base:      newBaseConfig(doer, cfg),
		appKey:    strings.TrimSpace(cfg.Credentials.StackAppsKey),
		keySource: sourceOrNone(cfg.Credentials, "stackexchange"),
	}
}

// ID returns "stackexchange".
func (s *StackExchange) ID() string { return "stackexchange" }

// ConjunctiveMatch reports that the upstream requires every query term (see engine.ConjunctiveEngine).
func (*StackExchange) ConjunctiveMatch() bool { return true }

// Tier returns TierA.
func (s *StackExchange) Tier() engine.Tier { return engine.TierA }

// Verticals returns discussions and code.
func (s *StackExchange) Verticals() []engine.Vertical {
	return []engine.Vertical{engine.VerticalDiscussions, engine.VerticalCode}
}

// SupportsSearch returns true.
func (s *StackExchange) SupportsSearch() bool { return true }

// Enabled returns true.
func (s *StackExchange) Enabled() bool { return true }

// RequiresKey returns false.
func (s *StackExchange) RequiresKey() bool { return false }

// KeyConfigured reports whether a Stack Apps key is configured.
func (s *StackExchange) KeyConfigured() bool { return s.appKey != "" }

// KeySource returns the provenance of the Stack Apps key or "none".
func (s *StackExchange) KeySource() string { return s.keySource }

// DefaultLicense returns "CC-BY-SA-4.0".
func (s *StackExchange) DefaultLicense() string { return "CC-BY-SA-4.0" }

// RateLimitDesc describes the Stack Exchange quota.
func (s *StackExchange) RateLimitDesc() string {
	if s.appKey != "" {
		return "10,000 req/day (Stack Apps key)"
	}
	return "300 req/day (keyless)"
}

// RatePolicy returns the StackExchange rate limit policy.
func (s *StackExchange) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 2, RequestsPerSecond: 2.0, Burst: 3}
}

// Search queries https://api.stackexchange.com/2.3/search/advanced and honors JSON backoff.
func (s *StackExchange) Search(ctx context.Context, q engine.Query) engine.Response {
	ctx, cancel := withRequestTimeout(ctx, q.TimeoutMs)
	defer cancel()

	queryStr := strings.TrimSpace(q.Query)
	if queryStr == "" {
		return engine.Response{Status: engine.StatusError, Reason: "empty query"}
	}
	maxRes := normalizeMaxResults(q.MaxResults)
	params := url.Values{}
	params.Set("order", "desc")
	params.Set("sort", "relevance")
	params.Set("site", "stackoverflow")
	params.Set("q", queryStr)
	params.Set("pagesize", strconv.Itoa(maxRes))
	params.Set("filter", stackExchangeFilter)
	if s.appKey != "" {
		params.Set("key", s.appKey)
	}
	if cutoff, ok := timeRangeCutoff(q.TimeRange, time.Now()); ok {
		params.Set("fromdate", strconv.FormatInt(cutoff.Unix(), 10))
	}
	reqURL := "https://" + stackExchangeHost + "/2.3/search/advanced?" + params.Encode()

	resp, status, reason, dur := doGet(ctx, s.base.doer, reqURL, []string{stackExchangeHost}, s.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK {
		return engine.Response{Status: status, Reason: reason, Duration: dur}
	}

	var payload struct {
		Items []struct {
			Title            string   `json:"title"`
			Link             string   `json:"link"`
			Score            int      `json:"score"`
			AnswerCount      int      `json:"answer_count"`
			IsAnswered       bool     `json:"is_answered"`
			Tags             []string `json:"tags"`
			CreationDate     int64    `json:"creation_date"`
			LastActivityDate int64    `json:"last_activity_date"`
			Body             string   `json:"body"`
			Answers          []struct {
				Body       string `json:"body"`
				Score      int    `json:"score"`
				IsAccepted bool   `json:"is_accepted"`
			} `json:"answers"`
		} `json:"items"`
		Backoff      int    `json:"backoff"`
		ErrorID      int    `json:"error_id"`
		ErrorMessage string `json:"error_message"`
		ErrorName    string `json:"error_name"`
	}

	// Check JSON body even on 400/429/502 because StackExchange encodes throttle details in JSON.
	if st, retryAfter, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		if decodeJSONObject(resp.Body, &payload) == nil && payload.Backoff > 0 {
			backoffDur := time.Duration(payload.Backoff) * time.Second
			if backoffDur > retryAfter {
				retryAfter = backoffDur
			}
		}
		if payload.ErrorID == 502 {
			st = engine.StatusRateLimited
		}
		if payload.ErrorMessage != "" {
			r = payload.ErrorMessage
		}
		return engine.Response{Status: st, RetryAfter: retryAfter, Reason: r, Duration: dur}
	}

	if err := decodeJSONObject(resp.Body, &payload); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid stackexchange JSON: " + err.Error(), Duration: dur}
	}

	var backoffDur time.Duration
	if payload.Backoff > 0 {
		backoffDur = time.Duration(payload.Backoff) * time.Second
	}

	if payload.ErrorID != 0 {
		msg := payload.ErrorMessage
		if msg == "" {
			msg = payload.ErrorName
		}
		if payload.ErrorID == 502 {
			return engine.Response{Status: engine.StatusRateLimited, RetryAfter: backoffDur, Reason: msg, Duration: dur}
		}
		return engine.Response{Status: engine.StatusError, RetryAfter: backoffDur, Reason: msg, Duration: dur}
	}

	if len(payload.Items) == 0 {
		if backoffDur > 0 {
			return engine.Response{Status: engine.StatusEmpty, RetryAfter: backoffDur, Duration: dur}
		}
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}

	hits := make([]engine.RawHit, 0, min(len(payload.Items), maxRes))
	for _, item := range payload.Items {
		if len(hits) >= maxRes {
			break
		}
		title := collapseWhitespace(html.UnescapeString(item.Title))
		hitURL := cleanHTTPURL(item.Link)
		if title == "" || hitURL == "" {
			continue
		}
		answered := "unanswered"
		if item.IsAnswered {
			answered = "answered"
		}
		stats := fmt.Sprintf("score %d · %d answers (%s)", item.Score, item.AnswerCount, answered)
		if len(item.Tags) > 0 {
			stats += " · tags: " + strings.Join(item.Tags, ", ")
		}
		questionText := seText(item.Body)
		snippet := stats
		if questionText != "" {
			snippet = questionText + " — " + stats
		}
		// Prefer the accepted answer, then the highest-scored one.
		best := -1
		for i, a := range item.Answers {
			if best < 0 || (a.IsAccepted && !item.Answers[best].IsAccepted) ||
				(a.IsAccepted == item.Answers[best].IsAccepted && a.Score > item.Answers[best].Score) {
				best = i
			}
		}
		var pubAt string
		if item.LastActivityDate > 0 {
			pubAt = time.Unix(item.LastActivityDate, 0).UTC().Format(time.RFC3339)
		} else if item.CreationDate > 0 {
			pubAt = time.Unix(item.CreationDate, 0).UTC().Format(time.RFC3339)
		}
		hits = append(hits, engine.RawHit{
			URL:         hitURL,
			Title:       title,
			Snippet:     truncateText(snippet, q.MaxSnippetChars),
			PublishedAt: pubAt,
			Vertical:    engine.VerticalDiscussions,
			License:     "CC-BY-SA-4.0",
			Attribution: "Stack Overflow (CC-BY-SA-4.0)",
			Structured: seStructured(item.Score, item.AnswerCount, item.IsAnswered, item.Tags, questionText, best, func(i int) (string, int, bool) {
				a := item.Answers[i]
				return a.Body, a.Score, a.IsAccepted
			}),
		})
	}
	if len(hits) == 0 {
		return engine.Response{Status: engine.StatusParseDrift, RetryAfter: backoffDur, Reason: "stackexchange items missing required fields", Duration: dur}
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, RetryAfter: backoffDur, Duration: dur}
}

// seText converts Stack Exchange HTML to bounded plain text.
func seText(body string) string {
	return truncateText(collapseWhitespace(html.UnescapeString(stripHTMLTags(body))), stackExchangeTextChars)
}

func seStructured(score, answerCount int, isAnswered bool, tags []string, questionText string, best int, answer func(int) (string, int, bool)) map[string]any {
	m := map[string]any{
		"score":       score,
		"answerCount": answerCount,
		"isAnswered":  isAnswered,
		"tags":        tags,
	}
	if questionText != "" {
		m["questionText"] = questionText
	}
	if best >= 0 {
		body, aScore, accepted := answer(best)
		if text := seText(body); text != "" {
			m["topAnswerText"] = text
			m["topAnswerScore"] = aScore
			m["topAnswerAccepted"] = accepted
		}
	}
	return m
}
