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

const kagiEndpoint = "https://kagi.com/api/v0/search"

// Kagi implements the Tier C Kagi Search API v0 adapter.
type Kagi struct {
	doer      engine.HTTPDoer
	apiKey    string
	keySource string
}

// NewKagi constructs a Kagi adapter configured from cfg.
func NewKagi(doer engine.HTTPDoer, cfg config.Config) *Kagi {
	key := strings.TrimSpace(cfg.Credentials.KagiAPIKey)
	return &Kagi{
		doer:      doer,
		apiKey:    key,
		keySource: resolveSource(cfg.Credentials, "kagi", key),
	}
}

// ID returns the canonical engine identifier.
func (k *Kagi) ID() string { return "kagi" }

// Tier returns TierC.
func (k *Kagi) Tier() engine.Tier { return engine.TierC }

// Verticals returns the supported verticals for Kagi.
func (k *Kagi) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalWeb} }

// SupportsSearch reports whether Kagi supports search queries.
func (k *Kagi) SupportsSearch() bool { return true }

// Enabled reports whether a Kagi API key is configured.
func (k *Kagi) Enabled() bool { return k.apiKey != "" }

// RequiresKey reports whether Kagi requires an API key.
func (k *Kagi) RequiresKey() bool { return true }

// KeyConfigured reports whether a Kagi API key is configured.
func (k *Kagi) KeyConfigured() bool { return k.apiKey != "" }

// KeySource returns the provenance label of the configured key.
func (k *Kagi) KeySource() string { return k.keySource }

// DefaultLicense returns the default license identifier.
func (k *Kagi) DefaultLicense() string { return "" }

// RateLimitDesc returns a human-readable rate limit description.
func (k *Kagi) RateLimitDesc() string { return "2 concurrent, 5 req/s" }

// RatePolicy returns the per-engine concurrency and token-bucket policy.
func (k *Kagi) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 2, RequestsPerSecond: 5.0, Burst: 5}
}

type kagiResponse struct {
	Data []struct {
		T         int    `json:"t"`
		URL       string `json:"url"`
		Title     string `json:"title"`
		Snippet   string `json:"snippet"`
		Published string `json:"published"`
	} `json:"data"`
}

// Search executes a query against Kagi Search API v0.
func (k *Kagi) Search(ctx context.Context, q engine.Query) engine.Response {
	start := time.Now()
	if !k.Enabled() {
		return engine.Response{Status: engine.StatusDisabled, Reason: "kagi API key not configured", Duration: time.Since(start)}
	}
	if k.doer == nil {
		return engine.Response{Status: engine.StatusError, Reason: "http doer is nil", Duration: time.Since(start)}
	}

	limit := defaultLimit(q.MaxResults, 10, 50)
	u, _ := url.Parse(kagiEndpoint)
	params := u.Query()
	params.Set("q", q.Query)
	params.Set("limit", strconv.Itoa(limit))
	u.RawQuery = params.Encode()

	headers := make(http.Header)
	headers.Set("Authorization", "Bot "+k.apiKey)
	headers.Set("Accept", "application/json")

	resp, err := k.doer.Do(ctx, engine.HTTPRequest{
		Method:       http.MethodGet,
		URL:          u.String(),
		Headers:      headers,
		AllowedHosts: []string{"kagi.com"},
		NoRedirects:  true,
		Tier:         engine.TierC,
	})
	dur := time.Since(start)
	if out, failed := classifyHTTPOrDoerError(resp, err, dur, "Kagi"); failed {
		return out
	}

	var decoded kagiResponse
	if err := json.Unmarshal(resp.Body, &decoded); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: fmt.Sprintf("invalid JSON from Kagi: %v", err), Duration: dur}
	}

	hits := make([]engine.RawHit, 0, len(decoded.Data))
	for _, item := range decoded.Data {
		if item.T != 0 || strings.TrimSpace(item.URL) == "" {
			continue
		}
		hits = append(hits, engine.RawHit{
			URL:         strings.TrimSpace(item.URL),
			Title:       strings.TrimSpace(item.Title),
			Snippet:     strings.TrimSpace(item.Snippet),
			PublishedAt: strings.TrimSpace(item.Published),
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
