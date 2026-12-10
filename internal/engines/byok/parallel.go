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

const parallelEndpoint = "https://api.parallel.ai/v1beta/search"

// Parallel implements the Tier C Parallel Search API adapter.
type Parallel struct {
	doer      engine.HTTPDoer
	apiKey    string
	keySource string
}

// NewParallel constructs a Parallel Search API adapter configured from cfg.
func NewParallel(doer engine.HTTPDoer, cfg config.Config) *Parallel {
	key := strings.TrimSpace(cfg.Credentials.ParallelAPIKey)
	return &Parallel{
		doer:      doer,
		apiKey:    key,
		keySource: resolveSource(cfg.Credentials, "parallel", key),
	}
}

// ID returns the canonical engine identifier.
func (p *Parallel) ID() string { return "parallel" }

// Tier returns TierC.
func (p *Parallel) Tier() engine.Tier { return engine.TierC }

// Verticals returns the supported verticals for Parallel.
func (p *Parallel) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalWeb} }

// SupportsSearch reports whether Parallel supports search queries.
func (p *Parallel) SupportsSearch() bool { return true }

// Enabled reports whether a Parallel API key is configured.
func (p *Parallel) Enabled() bool { return p.apiKey != "" }

// RequiresKey reports whether Parallel requires an API key.
func (p *Parallel) RequiresKey() bool { return true }

// KeyConfigured reports whether a Parallel API key is configured.
func (p *Parallel) KeyConfigured() bool { return p.apiKey != "" }

// KeySource returns the provenance label of the configured key.
func (p *Parallel) KeySource() string { return p.keySource }

// DefaultLicense returns the default license identifier.
func (p *Parallel) DefaultLicense() string { return "" }

// RateLimitDesc returns a human-readable rate limit description.
func (p *Parallel) RateLimitDesc() string { return "2 concurrent, 5 req/s" }

// RatePolicy returns the per-engine concurrency and token-bucket policy.
func (p *Parallel) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 2, RequestsPerSecond: 5.0, Burst: 5}
}

type parallelRequest struct {
	Objective     string   `json:"objective"`
	SearchQueries []string `json:"search_queries"`
	MaxResults    int      `json:"max_results"`
}

type parallelResponse struct {
	Results []struct {
		URL      string   `json:"url"`
		Title    string   `json:"title"`
		Excerpts []string `json:"excerpts"`
		Snippet  string   `json:"snippet"`
		Content  string   `json:"content"`
	} `json:"results"`
}

// Search executes a POST search request against api.parallel.ai/v1beta/search.
func (p *Parallel) Search(ctx context.Context, q engine.Query) engine.Response {
	start := time.Now()
	if !p.Enabled() {
		return engine.Response{Status: engine.StatusDisabled, Reason: "parallel API key not configured", Duration: time.Since(start)}
	}
	if p.doer == nil {
		return engine.Response{Status: engine.StatusError, Reason: "http doer is nil", Duration: time.Since(start)}
	}

	limit := defaultLimit(q.MaxResults, 10, 50)
	reqBody := parallelRequest{
		Objective:     q.Query,
		SearchQueries: []string{q.Query},
		MaxResults:    limit,
	}
	rawBody, err := json.Marshal(reqBody)
	if err != nil {
		return engine.Response{Status: engine.StatusError, Reason: err.Error(), Duration: time.Since(start)}
	}

	headers := make(http.Header)
	headers.Set("x-api-key", p.apiKey)
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", "application/json")

	resp, err := p.doer.Do(ctx, engine.HTTPRequest{
		Method:       http.MethodPost,
		URL:          parallelEndpoint,
		Headers:      headers,
		Body:         rawBody,
		AllowedHosts: []string{"api.parallel.ai"},
		NoRedirects:  true,
		Tier:         engine.TierC,
	})
	dur := time.Since(start)
	if out, failed := classifyHTTPOrDoerError(resp, err, dur, "Parallel"); failed {
		return out
	}

	var decoded parallelResponse
	if err := json.Unmarshal(resp.Body, &decoded); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: fmt.Sprintf("invalid JSON from Parallel: %v", err), Duration: dur}
	}

	hits := make([]engine.RawHit, 0, len(decoded.Results))
	for _, r := range decoded.Results {
		if strings.TrimSpace(r.URL) == "" {
			continue
		}
		snip := strings.TrimSpace(strings.Join(r.Excerpts, " "))
		if snip == "" {
			snip = strings.TrimSpace(r.Snippet)
		}
		if snip == "" {
			snip = strings.TrimSpace(r.Content)
		}
		hits = append(hits, engine.RawHit{
			URL:      strings.TrimSpace(r.URL),
			Title:    strings.TrimSpace(r.Title),
			Snippet:  snip,
			Vertical: engine.VerticalWeb,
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
