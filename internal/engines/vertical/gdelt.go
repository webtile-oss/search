package vertical

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
)

const (
	gdeltHost       = "api.gdeltproject.org"
	gdeltMaxTimeout = 3 * time.Second
)

// GDELT implements the opt-in Tier A GDELT Doc 2.0 news search engine.
type GDELT struct {
	base    baseConfig
	enabled bool
}

// NewGDELT constructs a GDELT engine, enabled only when cfg.EnableGDELT is true.
func NewGDELT(doer engine.HTTPDoer, cfg config.Config) *GDELT {
	return &GDELT{
		base:    newBaseConfig(doer, cfg),
		enabled: cfg.EnableGDELT,
	}
}

// ID returns "gdelt".
func (g *GDELT) ID() string { return "gdelt" }

// Tier returns TierA.
func (g *GDELT) Tier() engine.Tier { return engine.TierA }

// Verticals returns news.
func (g *GDELT) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalNews} }

// SupportsSearch returns true.
func (g *GDELT) SupportsSearch() bool { return true }

// Enabled returns cfg.EnableGDELT (false by default per M1).
func (g *GDELT) Enabled() bool { return g.enabled }

// RequiresKey returns false.
func (g *GDELT) RequiresKey() bool { return false }

// KeyConfigured returns false.
func (g *GDELT) KeyConfigured() bool { return false }

// KeySource returns "none".
func (g *GDELT) KeySource() string { return "none" }

// DefaultLicense returns "Source link attribution".
func (g *GDELT) DefaultLicense() string { return "Source link attribution" }

// RateLimitDesc describes the single-flight 1 req/5s GDELT policy.
func (g *GDELT) RateLimitDesc() string { return "1 req/5s single-flight (opt-in news)" }

// RatePolicy returns the strict 1 req/5s single-flight rate limit policy and fast timeout circuit policy.
func (g *GDELT) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{
		MaxConcurrency:      1,
		RequestsPerSecond:   0.2,
		Burst:               1,
		FailureThreshold:    2,
		TimeoutOpenCooldown: 5 * time.Minute,
	}
}

// Search queries https://api.gdeltproject.org/api/v2/doc/doc.
func (g *GDELT) Search(ctx context.Context, q engine.Query) engine.Response {
	capDur := gdeltMaxTimeout
	if q.TimeoutMs > 0 {
		if reqDur := time.Duration(q.TimeoutMs) * time.Millisecond; reqDur < capDur {
			capDur = reqDur
		}
	}
	ctx, cancel := context.WithTimeout(ctx, capDur)
	defer cancel()

	queryStr := strings.TrimSpace(q.Query)
	if queryStr == "" {
		return engine.Response{Status: engine.StatusError, Reason: "empty query"}
	}
	maxRes := normalizeMaxResults(q.MaxResults)
	params := url.Values{}
	params.Set("query", queryStr)
	params.Set("mode", "artlist")
	params.Set("format", "json")
	params.Set("maxrecords", strconv.Itoa(maxRes))
	if ts := gdeltTimespan(q.TimeRange); ts != "" {
		params.Set("timespan", ts)
	}
	reqURL := "https://" + gdeltHost + "/api/v2/doc/doc?" + params.Encode()

	resp, status, reason, dur := doGet(ctx, g.base.doer, reqURL, []string{gdeltHost}, g.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK {
		return engine.Response{Status: status, Reason: reason, Duration: dur}
	}
	if st, retryAfter, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return engine.Response{Status: st, RetryAfter: retryAfter, Reason: r, Duration: dur}
	}

	trimmed := bytes.TrimSpace(resp.Body)
	if len(trimmed) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}
	if trimmed[0] != '{' {
		text := collapseWhitespace(string(trimmed))
		if strings.Contains(strings.ToLower(text), "query") {
			return engine.Response{Status: engine.StatusError, Reason: truncateText(text, 200), Duration: dur}
		}
		return engine.Response{Status: engine.StatusParseDrift, Reason: "unexpected non-JSON GDELT response", Duration: dur}
	}

	var payload struct {
		Articles []struct {
			URL           string `json:"url"`
			Title         string `json:"title"`
			SeenDate      string `json:"seendate"`
			Domain        string `json:"domain"`
			Language      string `json:"language"`
			SourceCountry string `json:"sourcecountry"`
		} `json:"articles"`
	}
	if err := decodeJSONObject(trimmed, &payload); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid gdelt JSON: " + err.Error(), Duration: dur}
	}
	if len(payload.Articles) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}

	hits := make([]engine.RawHit, 0, min(len(payload.Articles), maxRes))
	for _, art := range payload.Articles {
		if len(hits) >= maxRes {
			break
		}
		hitURL := cleanHTTPURL(art.URL)
		title := collapseWhitespace(art.Title)
		if hitURL == "" || title == "" {
			continue
		}
		pubAt := parseGDELTSeenDate(art.SeenDate)
		var meta []string
		if art.Domain != "" {
			meta = append(meta, art.Domain)
		}
		if art.SourceCountry != "" {
			meta = append(meta, art.SourceCountry)
		}
		if art.Language != "" {
			meta = append(meta, art.Language)
		}
		if pubAt != "" {
			meta = append(meta, pubAt)
		}
		snippet := strings.Join(meta, " · ")
		if snippet == "" {
			snippet = fmt.Sprintf("GDELT news article from %s", hitURL)
		}
		hits = append(hits, engine.RawHit{
			URL:         hitURL,
			Title:       title,
			Snippet:     truncateText(snippet, q.MaxSnippetChars),
			PublishedAt: pubAt,
			Vertical:    engine.VerticalNews,
			Attribution: "GDELT Project",
			Structured: map[string]any{
				"domain":        art.Domain,
				"language":      art.Language,
				"sourceCountry": art.SourceCountry,
			},
		})
	}
	if len(hits) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, Duration: dur}
}

func gdeltTimespan(tr engine.TimeRange) string {
	switch tr {
	case engine.TimeRangeDay:
		return "1d"
	case engine.TimeRangeWeek:
		return "1w"
	case engine.TimeRangeMonth:
		return "1m"
	case engine.TimeRangeYear:
		return "1y"
	default:
		return ""
	}
}

func parseGDELTSeenDate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if t, err := time.Parse("20060102T150405Z", s); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return s
}
