package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
)

const mwmblEndpoint = "https://api.mwmbl.org/api/v1/search/"

// Mwmbl implements the Tier B Mwmbl anonymous open index adapter.
type Mwmbl struct {
	doer    engine.HTTPDoer
	enabled bool
}

// NewMwmbl constructs a Mwmbl engine configured from cfg.
func NewMwmbl(doer engine.HTTPDoer, cfg config.Config) *Mwmbl {
	return &Mwmbl{
		doer:    doer,
		enabled: cfg.EnableMwmbl,
	}
}

// ID returns the canonical engine identifier.
func (m *Mwmbl) ID() string { return "mwmbl" }

// ConjunctiveMatch reports that the upstream requires every query term (see engine.ConjunctiveEngine).
func (*Mwmbl) ConjunctiveMatch() bool { return true }

// Tier returns TierB.
func (m *Mwmbl) Tier() engine.Tier { return engine.TierB }

// Verticals returns the supported verticals for Mwmbl.
func (m *Mwmbl) Verticals() []engine.Vertical {
	return []engine.Vertical{engine.VerticalWeb}
}

// SupportsSearch reports whether Mwmbl supports search queries.
func (m *Mwmbl) SupportsSearch() bool { return true }

// Enabled reports whether Mwmbl is enabled via configuration.
func (m *Mwmbl) Enabled() bool { return m.enabled }

// RequiresKey reports whether Mwmbl requires an API key.
func (m *Mwmbl) RequiresKey() bool { return false }

// KeyConfigured reports whether a key is configured.
func (m *Mwmbl) KeyConfigured() bool { return false }

// KeySource returns the provenance label for any configured key.
func (m *Mwmbl) KeySource() string { return "none" }

// DefaultLicense returns the default license string for Mwmbl results.
func (m *Mwmbl) DefaultLicense() string { return "" }

// RateLimitDesc returns a human-readable rate limit description.
func (m *Mwmbl) RateLimitDesc() string { return "1 concurrent, 1 req/s" }

// RatePolicy returns the conservative rate limit policy for Mwmbl.
func (m *Mwmbl) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{
		MaxConcurrency:    1,
		RequestsPerSecond: 1.0,
		Burst:             2,
	}
}

type mwmblItem struct {
	URL         string          `json:"url"`
	Title       json.RawMessage `json:"title"`
	Extract     json.RawMessage `json:"extract"`
	Snippet     string          `json:"snippet"`
	Description string          `json:"description"`
}

// Search executes a query against api.mwmbl.org/api/v1/search/.
func (m *Mwmbl) Search(ctx context.Context, q engine.Query) engine.Response {
	start := time.Now()
	if !m.enabled {
		return engine.Response{
			Status:   engine.StatusDisabled,
			Reason:   "mwmbl disabled in config",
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

	u, _ := url.Parse(mwmblEndpoint)
	params := u.Query()
	params.Set("s", buildScopedWebQuery(q.Query, q.IncludeDomains))
	u.RawQuery = params.Encode()

	headers := make(http.Header)
	headers.Set("Accept", "application/json")

	resp, err := m.doer.Do(ctx, engine.HTTPRequest{
		Method:       http.MethodGet,
		URL:          u.String(),
		Headers:      headers,
		AllowedHosts: []string{"api.mwmbl.org"},
		Tier:         engine.TierB,
	})
	dur := time.Since(start)
	if err != nil {
		st, reason := classifyDoerError(err)
		return engine.Response{Status: st, Reason: reason, Duration: dur}
	}

	switch {
	case resp.StatusCode == http.StatusForbidden:
		return engine.Response{
			Status:   engine.StatusBlocked,
			Reason:   "HTTP 403 from Mwmbl",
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

	items, err := decodeMwmblItems(resp.Body)
	if err != nil {
		return engine.Response{
			Status:   engine.StatusParseDrift,
			Reason:   fmt.Sprintf("invalid JSON from Mwmbl: %v", err),
			Duration: dur,
		}
	}

	// Mwmbl returns the full candidate list in a single response without an upstream limit parameter.
	// Retain a wider candidate pool (up to 30, or higher when requested, capped at 50) so fusion can
	// promote specific matches that Mwmbl ranks below noisy generic pages.
	limit := minInt(max(webParseCap(q), 30), 50)

	hits := make([]engine.RawHit, 0, minInt(len(items), limit))
	for _, it := range items {
		if strings.TrimSpace(it.URL) == "" {
			continue
		}
		title := decodeMwmblTextField(it.Title)
		snippet := decodeMwmblTextField(it.Extract)
		if snippet == "" {
			snippet = strings.TrimSpace(it.Snippet)
		}
		if snippet == "" {
			snippet = strings.TrimSpace(it.Description)
		}
		hits = append(hits, engine.RawHit{
			URL:      strings.TrimSpace(it.URL),
			Title:    title,
			Snippet:  snippet,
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

func decodeMwmblItems(body []byte) ([]mwmblItem, error) {
	trimmed := bytesTrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty body")
	}
	if trimmed[0] == '[' {
		var items []mwmblItem
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, err
		}
		return items, nil
	}
	var wrapper struct {
		Results []mwmblItem `json:"results"`
	}
	if err := json.Unmarshal(trimmed, &wrapper); err != nil {
		return nil, err
	}
	return wrapper.Results, nil
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func decodeMwmblTextField(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return normalizeWhitespace(s)
	}
	var parts []struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var joined []string
		for _, p := range parts {
			if v := strings.TrimSpace(p.Value); v != "" {
				joined = append(joined, v)
			}
		}
		return normalizeWhitespace(strings.Join(joined, " "))
	}
	return ""
}
