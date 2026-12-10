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

const serperEndpoint = "https://google.serper.dev/search"

// Serper implements the Tier C Serper.dev search API adapter.
type Serper struct {
	doer      engine.HTTPDoer
	apiKey    string
	keySource string
}

// NewSerper constructs a Serper adapter configured from cfg.
func NewSerper(doer engine.HTTPDoer, cfg config.Config) *Serper {
	key := strings.TrimSpace(cfg.Credentials.SerperAPIKey)
	return &Serper{
		doer:      doer,
		apiKey:    key,
		keySource: resolveSource(cfg.Credentials, "serper", key),
	}
}

// ID returns the canonical engine identifier.
func (s *Serper) ID() string { return "serper" }

// Tier returns TierC.
func (s *Serper) Tier() engine.Tier { return engine.TierC }

// Verticals returns the supported verticals for Serper.
func (s *Serper) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalWeb} }

// SupportsSearch reports whether Serper supports search queries.
func (s *Serper) SupportsSearch() bool { return true }

// Enabled reports whether a Serper API key is configured.
func (s *Serper) Enabled() bool { return s.apiKey != "" }

// RequiresKey reports whether Serper requires an API key.
func (s *Serper) RequiresKey() bool { return true }

// KeyConfigured reports whether a Serper API key is configured.
func (s *Serper) KeyConfigured() bool { return s.apiKey != "" }

// KeySource returns the provenance label of the configured key.
func (s *Serper) KeySource() string { return s.keySource }

// DefaultLicense returns the default license identifier.
func (s *Serper) DefaultLicense() string { return "" }

// RateLimitDesc returns a human-readable rate limit description.
func (s *Serper) RateLimitDesc() string { return "2 concurrent, 5 req/s" }

// RatePolicy returns the per-engine concurrency and token-bucket policy.
func (s *Serper) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 2, RequestsPerSecond: 5.0, Burst: 5}
}

type serperRequest struct {
	Q   string `json:"q"`
	Num int    `json:"num,omitempty"`
	GL  string `json:"gl,omitempty"`
	HL  string `json:"hl,omitempty"`
	TBS string `json:"tbs,omitempty"`
}

type serperResponse struct {
	Organic []struct {
		Link    string `json:"link"`
		Title   string `json:"title"`
		Snippet string `json:"snippet"`
		Date    string `json:"date"`
	} `json:"organic"`
}

// Search executes a POST search request against google.serper.dev/search.
func (s *Serper) Search(ctx context.Context, q engine.Query) engine.Response {
	start := time.Now()
	if !s.Enabled() {
		return engine.Response{Status: engine.StatusDisabled, Reason: "serper API key not configured", Duration: time.Since(start)}
	}
	if s.doer == nil {
		return engine.Response{Status: engine.StatusError, Reason: "http doer is nil", Duration: time.Since(start)}
	}

	limit := defaultLimit(q.MaxResults, 10, 50)
	reqBody := serperRequest{
		Q:   q.Query,
		Num: limit,
		GL:  strings.TrimSpace(q.Region),
		HL:  strings.TrimSpace(q.Language),
		TBS: serperTBS(q.TimeRange),
	}
	rawBody, err := json.Marshal(reqBody)
	if err != nil {
		return engine.Response{Status: engine.StatusError, Reason: err.Error(), Duration: time.Since(start)}
	}

	headers := make(http.Header)
	headers.Set("X-API-KEY", s.apiKey)
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", "application/json")

	resp, err := s.doer.Do(ctx, engine.HTTPRequest{
		Method:       http.MethodPost,
		URL:          serperEndpoint,
		Headers:      headers,
		Body:         rawBody,
		AllowedHosts: []string{"google.serper.dev"},
		NoRedirects:  true,
		Tier:         engine.TierC,
	})
	dur := time.Since(start)
	if out, failed := classifyHTTPOrDoerError(resp, err, dur, "Serper"); failed {
		return out
	}

	var decoded serperResponse
	if err := json.Unmarshal(resp.Body, &decoded); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: fmt.Sprintf("invalid JSON from Serper: %v", err), Duration: dur}
	}

	hits := make([]engine.RawHit, 0, len(decoded.Organic))
	for _, r := range decoded.Organic {
		if strings.TrimSpace(r.Link) == "" {
			continue
		}
		hits = append(hits, engine.RawHit{
			URL:         strings.TrimSpace(r.Link),
			Title:       strings.TrimSpace(r.Title),
			Snippet:     strings.TrimSpace(r.Snippet),
			PublishedAt: strings.TrimSpace(r.Date),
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

func serperTBS(tr engine.TimeRange) string {
	switch tr {
	case engine.TimeRangeDay:
		return "qdr:d"
	case engine.TimeRangeWeek:
		return "qdr:w"
	case engine.TimeRangeMonth:
		return "qdr:m"
	case engine.TimeRangeYear:
		return "qdr:y"
	default:
		return ""
	}
}
