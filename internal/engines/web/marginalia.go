package web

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

const (
	marginaliaEndpoint    = "https://api2.marginalia-search.com/search"
	marginaliaLicense     = "CC-BY-NC-SA-4.0"
	marginaliaAttribution = "Marginalia Search (CC-BY-NC-SA-4.0)"
)

// Marginalia implements the Tier B Marginalia Search engine (key-gated or explicit public opt-in per D3).
type Marginalia struct {
	doer      engine.HTTPDoer
	apiKey    string
	keySource string
	publicOpt bool
}

// NewMarginalia constructs a Marginalia Search engine configured from cfg.
func NewMarginalia(doer engine.HTTPDoer, cfg config.Config) *Marginalia {
	key := strings.TrimSpace(cfg.Credentials.MarginaliaAPIKey)
	src := cfg.Credentials.SourceOf("marginalia")
	if key != "" && (src == "" || src == "none") {
		src = "config"
	}
	if key == "" && cfg.MarginaliaPublic {
		src = "public"
	}
	return &Marginalia{
		doer:      doer,
		apiKey:    key,
		keySource: src,
		publicOpt: cfg.MarginaliaPublic,
	}
}

// ID returns the canonical engine identifier.
func (m *Marginalia) ID() string { return "marginalia" }

// ConjunctiveMatch reports that Marginalia is a keyword index that needs every term (see engine.ConjunctiveEngine).
func (*Marginalia) ConjunctiveMatch() bool { return true }

// Tier returns TierB.
func (m *Marginalia) Tier() engine.Tier { return engine.TierB }

// Verticals returns the supported verticals for Marginalia.
func (m *Marginalia) Verticals() []engine.Vertical {
	return []engine.Vertical{engine.VerticalWeb}
}

// SupportsSearch reports whether this engine supports search queries.
func (m *Marginalia) SupportsSearch() bool { return true }

// Enabled reports whether Marginalia is enabled (D3: disabled unless API key or public opt-in is set).
func (m *Marginalia) Enabled() bool {
	return m.apiKey != "" || m.publicOpt
}

// RequiresKey reports whether Marginalia requires a key or explicit public opt-in (D3).
func (m *Marginalia) RequiresKey() bool { return true }

// KeyConfigured reports whether a Marginalia API key or explicit public opt-in is configured.
func (m *Marginalia) KeyConfigured() bool { return m.Enabled() }

// KeySource returns the provenance label of the configured key.
func (m *Marginalia) KeySource() string {
	if m.keySource == "" {
		return "none"
	}
	return m.keySource
}

// DefaultLicense returns the CC-BY-NC-SA-4.0 license required by Marginalia Search.
func (m *Marginalia) DefaultLicense() string { return marginaliaLicense }

// RateLimitDesc returns a human-readable rate limit description.
func (m *Marginalia) RateLimitDesc() string { return "1 concurrent, 1 req/s" }

// RatePolicy returns the conservative rate limit policy for Marginalia.
func (m *Marginalia) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{
		MaxConcurrency:    1,
		RequestsPerSecond: 1.0,
		Burst:             2,
	}
}

type marginaliaResponse struct {
	Results []struct {
		URL         string `json:"url"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Snippet     string `json:"snippet"`
	} `json:"results"`
}

// Search executes a query against api2.marginalia-search.com/search.
func (m *Marginalia) Search(ctx context.Context, q engine.Query) engine.Response {
	start := time.Now()
	if !m.Enabled() {
		return engine.Response{
			Status:   engine.StatusDisabled,
			Reason:   "marginalia requires API key or WEBTILE_SEARCH_MARGINALIA_PUBLIC=1",
			Duration: time.Since(start),
		}
	}
	if m.doer == nil {
		return engine.Response{
			Status:   engine.StatusError,
			Reason:   "http doer is nil",
			Duration: time.Since(start),
		}
	}

	count := minInt(webParseCap(q), 50)

	u, _ := url.Parse(marginaliaEndpoint)
	params := u.Query()
	params.Set("query", q.Query)
	params.Set("count", strconv.Itoa(count))
	u.RawQuery = params.Encode()

	apiKey := m.apiKey
	if apiKey == "" {
		apiKey = "public"
	}
	headers := make(http.Header)
	headers.Set("API-Key", apiKey)
	headers.Set("Accept", "application/json")

	resp, err := m.doer.Do(ctx, engine.HTTPRequest{
		Method:       http.MethodGet,
		URL:          u.String(),
		Headers:      headers,
		AllowedHosts: []string{"api2.marginalia-search.com"},
		NoRedirects:  true,
		Tier:         engine.TierB,
	})
	dur := time.Since(start)
	if err != nil {
		st, reason := classifyDoerError(err)
		return engine.Response{Status: st, Reason: reason, Duration: dur}
	}

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return engine.Response{
			Status:   engine.StatusBlocked,
			Reason:   fmt.Sprintf("HTTP %d from Marginalia", resp.StatusCode),
			Duration: dur,
		}
	case resp.StatusCode == http.StatusTooManyRequests:
		return engine.Response{
			Status:     engine.StatusRateLimited,
			Reason:     "HTTP 429 rate limited",
			RetryAfter: parseRetryAfter(resp.Headers),
			Duration:   dur,
		}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return engine.Response{
			Status:   engine.StatusError,
			Reason:   fmt.Sprintf("unexpected HTTP %d", resp.StatusCode),
			Duration: dur,
		}
	}

	var decoded marginaliaResponse
	if err := json.Unmarshal(resp.Body, &decoded); err != nil {
		return engine.Response{
			Status:   engine.StatusParseDrift,
			Reason:   fmt.Sprintf("invalid JSON from Marginalia: %v", err),
			Duration: dur,
		}
	}

	hits := make([]engine.RawHit, 0, minInt(len(decoded.Results), count))
	for _, r := range decoded.Results {
		if strings.TrimSpace(r.URL) == "" {
			continue
		}
		snip := strings.TrimSpace(r.Description)
		if snip == "" {
			snip = strings.TrimSpace(r.Snippet)
		}
		hits = append(hits, engine.RawHit{
			URL:         strings.TrimSpace(r.URL),
			Title:       strings.TrimSpace(r.Title),
			Snippet:     snip,
			Vertical:    engine.VerticalWeb,
			License:     marginaliaLicense,
			Attribution: marginaliaAttribution,
		})
		if len(hits) >= count {
			break
		}
	}

	if len(hits) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Reason: "no results", Duration: dur}
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, Duration: dur}
}
