package byok

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
)

const tavilyEndpoint = "https://api.tavily.com/search"

// Tavily implements the Tier C Tavily Search API adapter.
type Tavily struct {
	doer      engine.HTTPDoer
	apiKey    string
	keySource string
}

// NewTavily constructs a Tavily adapter configured from cfg.
func NewTavily(doer engine.HTTPDoer, cfg config.Config) *Tavily {
	key := strings.TrimSpace(cfg.Credentials.TavilyAPIKey)
	return &Tavily{
		doer:      doer,
		apiKey:    key,
		keySource: resolveSource(cfg.Credentials, "tavily", key),
	}
}

// ID returns the canonical engine identifier.
func (t *Tavily) ID() string { return "tavily" }

// Tier returns TierC.
func (t *Tavily) Tier() engine.Tier { return engine.TierC }

// Verticals returns the supported verticals for Tavily.
func (t *Tavily) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalWeb} }

// SupportsSearch reports whether Tavily supports search queries.
func (t *Tavily) SupportsSearch() bool { return true }

// Enabled reports whether a Tavily API key is configured.
func (t *Tavily) Enabled() bool { return t.apiKey != "" }

// RequiresKey reports whether Tavily requires an API key.
func (t *Tavily) RequiresKey() bool { return true }

// KeyConfigured reports whether a Tavily API key is configured.
func (t *Tavily) KeyConfigured() bool { return t.apiKey != "" }

// KeySource returns the provenance label of the configured key.
func (t *Tavily) KeySource() string { return t.keySource }

// DefaultLicense returns the default license identifier.
func (t *Tavily) DefaultLicense() string { return "" }

// RateLimitDesc returns a human-readable rate limit description.
func (t *Tavily) RateLimitDesc() string { return "2 concurrent, 5 req/s" }

// RatePolicy returns the per-engine concurrency and token-bucket policy.
func (t *Tavily) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 2, RequestsPerSecond: 5.0, Burst: 5}
}

type tavilyRequest struct {
	Query          string   `json:"query"`
	MaxResults     int      `json:"max_results"`
	SearchDepth    string   `json:"search_depth"`
	TimeRange      string   `json:"time_range,omitempty"`
	IncludeDomains []string `json:"include_domains,omitempty"`
	ExcludeDomains []string `json:"exclude_domains,omitempty"`
}

type tavilyResponse struct {
	Results []struct {
		URL           string `json:"url"`
		Title         string `json:"title"`
		Content       string `json:"content"`
		PublishedDate string `json:"published_date"`
	} `json:"results"`
}

// Search executes a POST search request against api.tavily.com/search.
func (t *Tavily) Search(ctx context.Context, q engine.Query) engine.Response {
	start := time.Now()
	if !t.Enabled() {
		return engine.Response{Status: engine.StatusDisabled, Reason: "tavily API key not configured", Duration: time.Since(start)}
	}
	if t.doer == nil {
		return engine.Response{Status: engine.StatusError, Reason: "http doer is nil", Duration: time.Since(start)}
	}

	limit := defaultLimit(q.MaxResults, 10, 20)
	reqBody := tavilyRequest{
		Query:          q.Query,
		MaxResults:     limit,
		SearchDepth:    "basic",
		TimeRange:      searxngTimeRange(q.TimeRange),
		IncludeDomains: q.IncludeDomains,
		ExcludeDomains: q.ExcludeDomains,
	}
	rawBody, err := json.Marshal(reqBody)
	if err != nil {
		return engine.Response{Status: engine.StatusError, Reason: err.Error(), Duration: time.Since(start)}
	}

	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+t.apiKey)
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", "application/json")

	resp, err := t.doer.Do(ctx, engine.HTTPRequest{
		Method:       http.MethodPost,
		URL:          tavilyEndpoint,
		Headers:      headers,
		Body:         rawBody,
		AllowedHosts: []string{"api.tavily.com"},
		NoRedirects:  true,
		Tier:         engine.TierC,
	})
	dur := time.Since(start)
	if out, failed := classifyHTTPOrDoerError(resp, err, dur, "Tavily"); failed {
		return out
	}

	var decoded tavilyResponse
	if err := json.Unmarshal(resp.Body, &decoded); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: fmt.Sprintf("invalid JSON from Tavily: %v", err), Duration: dur}
	}

	hits := make([]engine.RawHit, 0, len(decoded.Results))
	for _, r := range decoded.Results {
		if strings.TrimSpace(r.URL) == "" {
			continue
		}
		hits = append(hits, engine.RawHit{
			URL:         strings.TrimSpace(r.URL),
			Title:       strings.TrimSpace(r.Title),
			Snippet:     strings.TrimSpace(r.Content),
			PublishedAt: strings.TrimSpace(r.PublishedDate),
			Vertical:    engine.VerticalWeb,
		})
		if len(hits) >= limit {
			break
		}
	}
	if len(hits) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Reason: "no results", Duration: dur}
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, Duration: dur}
}
