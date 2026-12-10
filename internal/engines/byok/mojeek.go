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

const mojeekEndpoint = "https://api.mojeek.com/search"

// MojeekAPI implements the Tier C paid Mojeek Search API adapter (no redirects, fixed host).
type MojeekAPI struct {
	doer      engine.HTTPDoer
	apiKey    string
	keySource string
}

// NewMojeekAPI constructs a Mojeek API adapter configured from cfg.
func NewMojeekAPI(doer engine.HTTPDoer, cfg config.Config) *MojeekAPI {
	key := strings.TrimSpace(cfg.Credentials.MojeekAPIKey)
	return &MojeekAPI{
		doer:      doer,
		apiKey:    key,
		keySource: resolveSource(cfg.Credentials, "mojeek_api", key),
	}
}

// ID returns the canonical engine identifier.
func (m *MojeekAPI) ID() string { return "mojeek_api" }

// Tier returns TierC.
func (m *MojeekAPI) Tier() engine.Tier { return engine.TierC }

// Verticals returns the supported verticals for Mojeek API.
func (m *MojeekAPI) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalWeb} }

// SupportsSearch reports whether Mojeek API supports search queries.
func (m *MojeekAPI) SupportsSearch() bool { return true }

// Enabled reports whether a Mojeek API key is configured.
func (m *MojeekAPI) Enabled() bool { return m.apiKey != "" }

// RequiresKey reports whether Mojeek API requires an API key.
func (m *MojeekAPI) RequiresKey() bool { return true }

// KeyConfigured reports whether a Mojeek API key is configured.
func (m *MojeekAPI) KeyConfigured() bool { return m.apiKey != "" }

// KeySource returns the provenance label of the configured key.
func (m *MojeekAPI) KeySource() string { return m.keySource }

// DefaultLicense returns the default license identifier.
func (m *MojeekAPI) DefaultLicense() string { return "" }

// RateLimitDesc returns a human-readable rate limit description.
func (m *MojeekAPI) RateLimitDesc() string { return "2 concurrent, 5 req/s" }

// RatePolicy returns the per-engine concurrency and token-bucket policy.
func (m *MojeekAPI) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 2, RequestsPerSecond: 5.0, Burst: 5}
}

type mojeekHit struct {
	URL   string `json:"url"`
	Title string `json:"title"`
	Desc  string `json:"desc"`
}

type mojeekResponse struct {
	Response struct {
		Results []mojeekHit `json:"results"`
	} `json:"response"`
	Results []mojeekHit `json:"results"`
}

// Search executes a GET search request against api.mojeek.com/search with NoRedirects enforced.
func (m *MojeekAPI) Search(ctx context.Context, q engine.Query) engine.Response {
	start := time.Now()
	if !m.Enabled() {
		return engine.Response{Status: engine.StatusDisabled, Reason: "mojeek API key not configured", Duration: time.Since(start)}
	}
	if m.doer == nil {
		return engine.Response{Status: engine.StatusError, Reason: "http doer is nil", Duration: time.Since(start)}
	}

	limit := defaultLimit(q.MaxResults, 10, 50)
	u, _ := url.Parse(mojeekEndpoint)
	params := u.Query()
	params.Set("api_key", m.apiKey)
	params.Set("q", q.Query)
	params.Set("fmt", "json")
	params.Set("t", strconv.Itoa(limit))
	u.RawQuery = params.Encode()

	headers := make(http.Header)
	headers.Set("Accept", "application/json")

	resp, err := m.doer.Do(ctx, engine.HTTPRequest{
		Method:       http.MethodGet,
		URL:          u.String(),
		Headers:      headers,
		AllowedHosts: []string{"api.mojeek.com"},
		NoRedirects:  true,
		Tier:         engine.TierC,
	})
	dur := time.Since(start)
	if out, failed := classifyHTTPOrDoerError(resp, err, dur, "Mojeek API"); failed {
		return out
	}

	var decoded mojeekResponse
	if err := json.Unmarshal(resp.Body, &decoded); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: fmt.Sprintf("invalid JSON from Mojeek API: %v", err), Duration: dur}
	}

	rawHits := decoded.Response.Results
	if len(rawHits) == 0 {
		rawHits = decoded.Results
	}

	hits := make([]engine.RawHit, 0, len(rawHits))
	for _, r := range rawHits {
		if strings.TrimSpace(r.URL) == "" {
			continue
		}
		hits = append(hits, engine.RawHit{
			URL:      strings.TrimSpace(r.URL),
			Title:    strings.TrimSpace(r.Title),
			Snippet:  strings.TrimSpace(r.Desc),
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
