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

const exaEndpoint = "https://api.exa.ai/search"

// Exa implements the Tier C Exa Search API adapter.
type Exa struct {
	doer      engine.HTTPDoer
	apiKey    string
	keySource string
}

// NewExa constructs an Exa adapter configured from cfg.
func NewExa(doer engine.HTTPDoer, cfg config.Config) *Exa {
	key := strings.TrimSpace(cfg.Credentials.ExaAPIKey)
	return &Exa{
		doer:      doer,
		apiKey:    key,
		keySource: resolveSource(cfg.Credentials, "exa", key),
	}
}

// ID returns the canonical engine identifier.
func (e *Exa) ID() string { return "exa" }

// Tier returns TierC.
func (e *Exa) Tier() engine.Tier { return engine.TierC }

// Verticals returns the supported verticals for Exa.
func (e *Exa) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalWeb} }

// SupportsSearch reports whether Exa supports search queries.
func (e *Exa) SupportsSearch() bool { return true }

// Enabled reports whether an Exa API key is configured.
func (e *Exa) Enabled() bool { return e.apiKey != "" }

// RequiresKey reports whether Exa requires an API key.
func (e *Exa) RequiresKey() bool { return true }

// KeyConfigured reports whether an Exa API key is configured.
func (e *Exa) KeyConfigured() bool { return e.apiKey != "" }

// KeySource returns the provenance label of the configured key.
func (e *Exa) KeySource() string { return e.keySource }

// DefaultLicense returns the default license identifier.
func (e *Exa) DefaultLicense() string { return "" }

// RateLimitDesc returns a human-readable rate limit description.
func (e *Exa) RateLimitDesc() string { return "2 concurrent, 5 req/s" }

// RatePolicy returns the per-engine concurrency and token-bucket policy.
func (e *Exa) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 2, RequestsPerSecond: 5.0, Burst: 5}
}

type exaRequest struct {
	Query          string   `json:"query"`
	NumResults     int      `json:"numResults"`
	IncludeDomains []string `json:"includeDomains,omitempty"`
	ExcludeDomains []string `json:"excludeDomains,omitempty"`
	Contents       struct {
		Highlights struct {
			NumSentences int `json:"numSentences"`
		} `json:"highlights"`
	} `json:"contents"`
}

type exaResponse struct {
	Results []struct {
		URL           string   `json:"url"`
		Title         string   `json:"title"`
		Text          string   `json:"text"`
		Snippet       string   `json:"snippet"`
		Highlights    []string `json:"highlights"`
		PublishedDate string   `json:"publishedDate"`
	} `json:"results"`
}

// Search executes a POST search request against api.exa.ai/search.
func (e *Exa) Search(ctx context.Context, q engine.Query) engine.Response {
	start := time.Now()
	if !e.Enabled() {
		return engine.Response{Status: engine.StatusDisabled, Reason: "exa API key not configured", Duration: time.Since(start)}
	}
	if e.doer == nil {
		return engine.Response{Status: engine.StatusError, Reason: "http doer is nil", Duration: time.Since(start)}
	}

	limit := defaultLimit(q.MaxResults, 10, 50)
	reqBody := exaRequest{
		Query:          q.Query,
		NumResults:     limit,
		IncludeDomains: q.IncludeDomains,
		ExcludeDomains: q.ExcludeDomains,
	}
	reqBody.Contents.Highlights.NumSentences = 2
	rawBody, err := json.Marshal(reqBody)
	if err != nil {
		return engine.Response{Status: engine.StatusError, Reason: err.Error(), Duration: time.Since(start)}
	}

	headers := make(http.Header)
	headers.Set("x-api-key", e.apiKey)
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", "application/json")

	resp, err := e.doer.Do(ctx, engine.HTTPRequest{
		Method:       http.MethodPost,
		URL:          exaEndpoint,
		Headers:      headers,
		Body:         rawBody,
		AllowedHosts: []string{"api.exa.ai"},
		NoRedirects:  true,
		Tier:         engine.TierC,
	})
	dur := time.Since(start)
	if out, failed := classifyHTTPOrDoerError(resp, err, dur, "Exa"); failed {
		return out
	}

	var decoded exaResponse
	if err := json.Unmarshal(resp.Body, &decoded); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: fmt.Sprintf("invalid JSON from Exa: %v", err), Duration: dur}
	}

	hits := make([]engine.RawHit, 0, len(decoded.Results))
	for _, r := range decoded.Results {
		if strings.TrimSpace(r.URL) == "" {
			continue
		}
		snip := strings.TrimSpace(strings.Join(r.Highlights, " "))
		if snip == "" {
			snip = strings.TrimSpace(r.Text)
		}
		if snip == "" {
			snip = strings.TrimSpace(r.Snippet)
		}
		hits = append(hits, engine.RawHit{
			URL:         strings.TrimSpace(r.URL),
			Title:       strings.TrimSpace(r.Title),
			Snippet:     snip,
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
