package byok

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
)

const braveEndpoint = "https://api.search.brave.com/res/v1/web/search"

// BraveAPI implements the Tier C Brave Search API adapter.
type BraveAPI struct {
	doer      engine.HTTPDoer
	apiKey    string
	keySource string
}

// NewBraveAPI constructs a Brave Search API adapter configured from cfg.
func NewBraveAPI(doer engine.HTTPDoer, cfg config.Config) *BraveAPI {
	key := strings.TrimSpace(cfg.Credentials.BraveAPIKey)
	return &BraveAPI{
		doer:      doer,
		apiKey:    key,
		keySource: resolveSource(cfg.Credentials, "brave_api", key),
	}
}

// ID returns the canonical engine identifier.
func (b *BraveAPI) ID() string { return "brave_api" }

// Tier returns TierC.
func (b *BraveAPI) Tier() engine.Tier { return engine.TierC }

// Verticals returns the supported verticals for Brave API.
func (b *BraveAPI) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalWeb} }

// SupportsSearch reports whether Brave API supports search queries.
func (b *BraveAPI) SupportsSearch() bool { return true }

// Enabled reports whether a Brave API key is configured.
func (b *BraveAPI) Enabled() bool { return b.apiKey != "" }

// RequiresKey reports whether Brave API requires an API key.
func (b *BraveAPI) RequiresKey() bool { return true }

// KeyConfigured reports whether a Brave API key is configured.
func (b *BraveAPI) KeyConfigured() bool { return b.apiKey != "" }

// KeySource returns the provenance label of the configured key.
func (b *BraveAPI) KeySource() string { return b.keySource }

// DefaultLicense returns the default license identifier.
func (b *BraveAPI) DefaultLicense() string { return "" }

// RateLimitDesc returns a human-readable rate limit description.
func (b *BraveAPI) RateLimitDesc() string { return "2 concurrent, 5 req/s" }

// RatePolicy returns the per-engine concurrency and token-bucket policy.
func (b *BraveAPI) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 2, RequestsPerSecond: 5.0, Burst: 5}
}

type braveResponse struct {
	Web struct {
		Results []struct {
			URL         string `json:"url"`
			Title       string `json:"title"`
			Description string `json:"description"`
			PageAge     string `json:"page_age"`
		} `json:"results"`
	} `json:"web"`
}

// Search executes a GET search request against api.search.brave.com/res/v1/web/search.
func (b *BraveAPI) Search(ctx context.Context, q engine.Query) engine.Response {
	start := time.Now()
	if !b.Enabled() {
		return engine.Response{Status: engine.StatusDisabled, Reason: "brave API key not configured", Duration: time.Since(start)}
	}
	if b.doer == nil {
		return engine.Response{Status: engine.StatusError, Reason: "http doer is nil", Duration: time.Since(start)}
	}

	limit := defaultLimit(q.MaxResults, 10, 20)
	u, _ := url.Parse(braveEndpoint)
	params := u.Query()
	params.Set("q", q.Query)
	params.Set("count", strconv.Itoa(limit))
	if f := braveFreshness(q.TimeRange); f != "" {
		params.Set("freshness", f)
	}
	if q.SafeSearch != "" {
		params.Set("safesearch", string(q.SafeSearch))
	}
	if r := strings.TrimSpace(q.Region); r != "" {
		params.Set("country", r)
	}
	u.RawQuery = params.Encode()

	headers := make(http.Header)
	headers.Set("X-Subscription-Token", b.apiKey)
	headers.Set("Accept", "application/json")

	resp, err := b.doer.Do(ctx, engine.HTTPRequest{
		Method:       http.MethodGet,
		URL:          u.String(),
		Headers:      headers,
		AllowedHosts: []string{"api.search.brave.com"},
		NoRedirects:  true,
		Tier:         engine.TierC,
	})
	dur := time.Since(start)
	if out, failed := classifyHTTPOrDoerError(resp, err, dur, "Brave API"); failed {
		return out
	}

	var decoded braveResponse
	if err := json.Unmarshal(resp.Body, &decoded); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: fmt.Sprintf("invalid JSON from Brave API: %v", err), Duration: dur}
	}

	hits := make([]engine.RawHit, 0, len(decoded.Web.Results))
	for _, r := range decoded.Web.Results {
		if strings.TrimSpace(r.URL) == "" {
			continue
		}
		hits = append(hits, engine.RawHit{
			URL:         strings.TrimSpace(r.URL),
			Title:       strings.TrimSpace(r.Title),
			Snippet:     strings.TrimSpace(r.Description),
			PublishedAt: strings.TrimSpace(r.PageAge),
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

func braveFreshness(tr engine.TimeRange) string {
	switch tr {
	case engine.TimeRangeDay:
		return "pd"
	case engine.TimeRangeWeek:
		return "pw"
	case engine.TimeRangeMonth:
		return "pm"
	case engine.TimeRangeYear:
		return "py"
	default:
		return ""
	}
}
