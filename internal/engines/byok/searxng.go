package byok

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

// SearXNG implements the Tier C self-hosted SearXNG bridge (m10: PinnedHost + NoRedirects).
type SearXNG struct {
	doer      engine.HTTPDoer
	baseURL   string
	host      string
	keySource string
}

// NewSearXNG constructs a SearXNG engine from cfg.Credentials.SearXNGURL.
func NewSearXNG(doer engine.HTTPDoer, cfg config.Config) *SearXNG {
	raw := strings.TrimSpace(cfg.Credentials.SearXNGURL)
	var base, host string
	if raw != "" {
		if u, err := url.Parse(raw); err == nil {
			scheme := strings.ToLower(u.Scheme)
			if (scheme == "http" || scheme == "https") && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery {
				u.Scheme = scheme
				u.Fragment = ""
				u.RawFragment = ""
				base = strings.TrimRight(u.String(), "/")
				host = strings.ToLower(u.Hostname())
			}
		}
	}
	src := "none"
	if base != "" {
		src = resolveSource(cfg.Credentials, "searxng", raw)
	}
	return &SearXNG{
		doer:      doer,
		baseURL:   base,
		host:      host,
		keySource: src,
	}
}

// ID returns the canonical engine identifier.
func (s *SearXNG) ID() string { return "searxng" }

// Tier returns TierC.
func (s *SearXNG) Tier() engine.Tier { return engine.TierC }

// Verticals returns the supported verticals for SearXNG.
func (s *SearXNG) Verticals() []engine.Vertical {
	return []engine.Vertical{engine.VerticalWeb}
}

// SupportsSearch reports whether SearXNG supports search queries.
func (s *SearXNG) SupportsSearch() bool { return true }

// Enabled reports whether a valid SearXNG URL is configured.
func (s *SearXNG) Enabled() bool { return s.baseURL != "" && s.host != "" }

// RequiresKey reports whether SearXNG requires configuration.
func (s *SearXNG) RequiresKey() bool { return true }

// KeyConfigured reports whether SearXNG URL is configured.
func (s *SearXNG) KeyConfigured() bool { return s.Enabled() }

// KeySource returns the provenance label for the configured SearXNG URL.
func (s *SearXNG) KeySource() string { return s.keySource }

// DefaultLicense returns the default license identifier.
func (s *SearXNG) DefaultLicense() string { return "" }

// RateLimitDesc returns a human-readable rate limit description.
func (s *SearXNG) RateLimitDesc() string { return "4 concurrent, 5 req/s" }

// RatePolicy returns the per-engine concurrency and token-bucket policy.
func (s *SearXNG) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 4, RequestsPerSecond: 5.0, Burst: 8}
}

type searxngResponse struct {
	Results []struct {
		URL           string `json:"url"`
		Title         string `json:"title"`
		Content       string `json:"content"`
		Snippet       string `json:"snippet"`
		PublishedDate string `json:"publishedDate"`
		Engine        string `json:"engine"`
	} `json:"results"`
}

// Search queries the configured self-hosted SearXNG JSON API with PinnedHost and NoRedirects.
func (s *SearXNG) Search(ctx context.Context, q engine.Query) engine.Response {
	start := time.Now()
	if !s.Enabled() {
		return engine.Response{Status: engine.StatusDisabled, Reason: "searxng URL not configured", Duration: time.Since(start)}
	}
	if s.doer == nil {
		return engine.Response{Status: engine.StatusError, Reason: "http doer is nil", Duration: time.Since(start)}
	}

	u, _ := url.Parse(s.baseURL + "/search")
	params := u.Query()
	params.Set("q", buildScopedWebQuery(q.Query, q.IncludeDomains))
	params.Set("format", "json")
	params.Set("categories", searxngCategory(q.Vertical))
	if tr := searxngTimeRange(q.TimeRange); tr != "" {
		params.Set("time_range", tr)
	}
	params.Set("safesearch", searxngSafeSearch(q.SafeSearch))
	if lang := strings.TrimSpace(q.Language); lang != "" {
		params.Set("language", lang)
	}
	u.RawQuery = params.Encode()

	headers := make(http.Header)
	headers.Set("Accept", "application/json")

	resp, err := s.doer.Do(ctx, engine.HTTPRequest{
		Method:       http.MethodGet,
		URL:          u.String(),
		Headers:      headers,
		AllowedHosts: []string{s.host},
		NoRedirects:  true,
		PinnedHost:   true,
		Tier:         engine.TierC,
	})
	dur := time.Since(start)
	if out, failed := classifyHTTPOrDoerError(resp, err, dur, "SearXNG"); failed {
		return out
	}

	var decoded searxngResponse
	if err := json.Unmarshal(resp.Body, &decoded); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: fmt.Sprintf("invalid JSON from SearXNG: %v", err), Duration: dur}
	}

	limit := byokParseCap(q, 10, 50)
	hits := make([]engine.RawHit, 0, len(decoded.Results))
	for _, r := range decoded.Results {
		if strings.TrimSpace(r.URL) == "" {
			continue
		}
		snip := strings.TrimSpace(r.Content)
		if snip == "" {
			snip = strings.TrimSpace(r.Snippet)
		}
		var structured map[string]any
		if strings.TrimSpace(r.Engine) != "" {
			structured = map[string]any{"upstreamEngine": strings.TrimSpace(r.Engine)}
		}
		hits = append(hits, engine.RawHit{
			URL:         strings.TrimSpace(r.URL),
			Title:       strings.TrimSpace(r.Title),
			Snippet:     snip,
			PublishedAt: strings.TrimSpace(r.PublishedDate),
			Vertical:    engine.VerticalWeb,
			Structured:  structured,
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

func searxngCategory(v engine.Vertical) string {
	switch v {
	case engine.VerticalCode, engine.VerticalPackages:
		return "it"
	case engine.VerticalPapers:
		return "science"
	case engine.VerticalNews:
		return "news"
	default:
		return "general"
	}
}

func searxngTimeRange(tr engine.TimeRange) string {
	switch tr {
	case engine.TimeRangeDay:
		return "day"
	case engine.TimeRangeWeek:
		return "week"
	case engine.TimeRangeMonth:
		return "month"
	case engine.TimeRangeYear:
		return "year"
	default:
		return ""
	}
}

func searxngSafeSearch(ss engine.SafeSearch) string {
	switch ss {
	case engine.SafeSearchOff:
		return "0"
	case engine.SafeSearchStrict:
		return "2"
	default:
		return "1"
	}
}
