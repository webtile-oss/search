package vertical

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

const openAlexHost = "api.openalex.org"

// OpenAlex implements the Tier A OpenAlex scholarly works search and DOI/ID lookup engine.
type OpenAlex struct {
	base      baseConfig
	apiKey    string
	keySource string
}

// NewOpenAlex constructs an OpenAlex engine.
func NewOpenAlex(doer engine.HTTPDoer, cfg config.Config) *OpenAlex {
	return &OpenAlex{
		base:      newBaseConfig(doer, cfg),
		apiKey:    strings.TrimSpace(cfg.Credentials.OpenAlexAPIKey),
		keySource: sourceOrNone(cfg.Credentials, "openalex"),
	}
}

// ID returns "openalex".
func (o *OpenAlex) ID() string { return "openalex" }

// Tier returns TierA.
func (o *OpenAlex) Tier() engine.Tier { return engine.TierA }

// Verticals returns papers.
func (o *OpenAlex) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalPapers} }

// SupportsSearch returns true.
func (o *OpenAlex) SupportsSearch() bool { return true }

// Enabled returns true.
func (o *OpenAlex) Enabled() bool { return true }

// RequiresKey returns false.
func (o *OpenAlex) RequiresKey() bool { return false }

// KeyConfigured reports whether an optional OpenAlex API key is set.
func (o *OpenAlex) KeyConfigured() bool { return o.apiKey != "" }

// KeySource returns the provenance of the OpenAlex API key or "none".
func (o *OpenAlex) KeySource() string { return o.keySource }

// DefaultLicense returns "CC0-1.0".
func (o *OpenAlex) DefaultLicense() string { return "CC0-1.0" }

// RateLimitDesc describes OpenAlex rate limits.
func (o *OpenAlex) RateLimitDesc() string {
	return "10 req/s (~100 keyless searches/day; singleton lookups free)"
}

// RatePolicy returns the OpenAlex rate policy.
func (o *OpenAlex) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 3, RequestsPerSecond: 5.0, Burst: 5}
}

// LookupKinds returns paper lookup support.
func (o *OpenAlex) LookupKinds() []engine.LookupKind {
	return []engine.LookupKind{engine.LookupKindPaper}
}

// Search queries https://api.openalex.org/works.
func (o *OpenAlex) Search(ctx context.Context, q engine.Query) engine.Response {
	ctx, cancel := withRequestTimeout(ctx, q.TimeoutMs)
	defer cancel()

	queryStr := strings.TrimSpace(q.Query)
	if queryStr == "" {
		return engine.Response{Status: engine.StatusError, Reason: "empty query"}
	}
	if doi, ok := normalizeDOI(queryStr); ok {
		return o.searchSingletonDOI(ctx, doi, q.MaxSnippetChars)
	}
	maxRes := normalizeMaxResults(q.MaxResults)
	params := url.Values{}
	params.Set("search", queryStr)
	params.Set("per-page", strconv.Itoa(maxRes))
	if o.base.contactEmail != "" {
		params.Set("mailto", o.base.contactEmail)
	}
	if o.apiKey != "" {
		params.Set("api_key", o.apiKey)
	}
	if cutoff, ok := timeRangeCutoff(q.TimeRange, time.Now()); ok {
		params.Set("filter", "from_publication_date:"+cutoff.Format("2006-01-02"))
	}
	reqURL := "https://" + openAlexHost + "/works?" + params.Encode()

	resp, status, reason, dur := doGet(ctx, o.base.doer, reqURL, []string{openAlexHost}, o.base.defaultHeaders("application/json"), 0, o.apiKey != "")
	if status != engine.StatusOK {
		return engine.Response{Status: status, Reason: reason, Duration: dur}
	}
	if st, retryAfter, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return engine.Response{Status: st, RetryAfter: retryAfter, Reason: r, Duration: dur}
	}

	var payload struct {
		Results []openAlexWork `json:"results"`
	}
	if err := decodeJSONObject(resp.Body, &payload); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid openalex JSON: " + err.Error(), Duration: dur}
	}
	if len(payload.Results) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}

	hits := make([]engine.RawHit, 0, min(len(payload.Results), maxRes))
	for _, w := range payload.Results {
		if len(hits) >= maxRes {
			break
		}
		title := w.bestTitle()
		hitURL := w.bestURL()
		if title == "" || hitURL == "" {
			continue
		}
		abstract := reconstructAbstract(w.AbstractInvertedIndex)
		authors := w.authorNames(5)
		snippet := abstract
		if snippet == "" && len(authors) > 0 {
			snippet = strings.Join(authors, ", ")
			if w.PublicationYear > 0 {
				snippet += fmt.Sprintf(" (%d)", w.PublicationYear)
			}
		}
		hits = append(hits, engine.RawHit{
			URL:         hitURL,
			Title:       title,
			Snippet:     truncateText(snippet, q.MaxSnippetChars),
			PublishedAt: w.PublicationDate,
			Vertical:    engine.VerticalPapers,
			License:     "CC0-1.0",
			Attribution: "OpenAlex (CC0-1.0)",
			Structured: map[string]any{
				"openAlexId":   w.ID,
				"doi":          w.DOI,
				"year":         w.PublicationYear,
				"citedByCount": w.CitedByCount,
				"authors":      authors,
			},
		})
	}
	if len(hits) == 0 {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "openalex results missing required fields", Duration: dur}
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, Duration: dur}
}

func (o *OpenAlex) searchSingletonDOI(ctx context.Context, doi string, maxSnippet int) engine.Response {
	reqURL := fmt.Sprintf("https://%s/works/https://doi.org/%s", openAlexHost, escapeDOISegments(doi))
	if o.base.contactEmail != "" {
		reqURL += "?mailto=" + url.QueryEscape(o.base.contactEmail)
	}

	resp, status, reason, dur := doGet(ctx, o.base.doer, reqURL, []string{openAlexHost}, o.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK {
		return engine.Response{Status: status, Reason: reason, Duration: dur}
	}
	if resp.StatusCode == http.StatusNotFound {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}
	if st, retryAfter, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return engine.Response{Status: st, RetryAfter: retryAfter, Reason: r, Duration: dur}
	}

	var w openAlexWork
	if err := decodeJSONObject(resp.Body, &w); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid openalex singleton JSON: " + err.Error(), Duration: dur}
	}
	title := w.bestTitle()
	hitURL := w.bestURL()
	if title == "" || hitURL == "" {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}
	abstract := reconstructAbstract(w.AbstractInvertedIndex)
	authors := w.authorNames(5)
	snippet := abstract
	if snippet == "" && len(authors) > 0 {
		snippet = strings.Join(authors, ", ")
		if w.PublicationYear > 0 {
			snippet += fmt.Sprintf(" (%d)", w.PublicationYear)
		}
	}
	return engine.Response{
		Status:   engine.StatusOK,
		Duration: dur,
		Hits: []engine.RawHit{{
			URL:         hitURL,
			Title:       title,
			Snippet:     truncateText(snippet, maxSnippet),
			PublishedAt: w.PublicationDate,
			Vertical:    engine.VerticalPapers,
			License:     "CC0-1.0",
			Attribution: "OpenAlex (CC0-1.0)",
			Structured: map[string]any{
				"openAlexId":   w.ID,
				"doi":          w.DOI,
				"year":         w.PublicationYear,
				"citedByCount": w.CitedByCount,
				"authors":      authors,
			},
		}},
	}
}

// Lookup resolves a paper by DOI or OpenAlex work ID (W...) using free singleton endpoints.
func (o *OpenAlex) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	start := time.Now()
	if req.Kind != engine.LookupKindPaper {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "openalex supports paper lookup only")
	}
	target := strings.TrimSpace(req.Target)
	if target == "" {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "empty paper target")
	}

	endpoint, normTarget, err := openAlexSingletonEndpoint(target)
	if err != nil {
		return engine.LookupResult{}, err
	}
	if o.base.contactEmail != "" {
		endpoint += "?mailto=" + url.QueryEscape(o.base.contactEmail)
	}

	ctx, cancel := withRequestTimeout(ctx, req.TimeoutMs)
	defer cancel()

	resp, status, reason, _ := doGet(ctx, o.base.doer, endpoint, []string{openAlexHost}, o.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindPaper, normTarget, o.ID(), reason, start), nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return lookupNotFound(engine.LookupKindPaper, normTarget, o.ID(), "Work not found in OpenAlex", start), nil
	}
	if st, _, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindPaper, normTarget, o.ID(), r, start), nil
	}

	var w openAlexWork
	if err := decodeJSONObject(resp.Body, &w); err != nil {
		return lookupUnavailable(engine.LookupKindPaper, normTarget, o.ID(), "invalid openalex work JSON: "+err.Error(), start), nil
	}
	if w.bestTitle() == "" && w.ID == "" {
		return lookupUnavailable(engine.LookupKindPaper, normTarget, o.ID(), "openalex work response missing title and id", start), nil
	}

	abstract := reconstructAbstract(w.AbstractInvertedIndex)
	authors := w.authorNames(10)
	seen := make(map[string]struct{})
	var links []engine.LookupLink
	links = appendUniqueLink(links, seen, "DOI", w.DOI)
	if w.PrimaryLocation != nil {
		links = appendUniqueLink(links, seen, "Landing Page", w.PrimaryLocation.LandingPageURL)
	}
	if w.OpenAccess != nil {
		links = appendUniqueLink(links, seen, "Open Access", w.OpenAccess.OAURL)
	}
	links = appendUniqueLink(links, seen, "OpenAlex", w.ID)

	return engine.LookupResult{
		Status:       engine.LookupStatusOK,
		Kind:         engine.LookupKindPaper,
		Target:       normTarget,
		CanonicalURL: w.bestURL(),
		Title:        w.bestTitle(),
		Summary:      truncateText(abstract, req.MaxChars),
		License:      "CC0-1.0",
		Attribution:  "OpenAlex (CC0-1.0)",
		Links:        links,
		Metadata: map[string]any{
			"openAlexId":      w.ID,
			"doi":             w.DOI,
			"publicationDate": w.PublicationDate,
			"year":            w.PublicationYear,
			"citedByCount":    w.CitedByCount,
			"authors":         authors,
		},
		SourceEngine: o.ID(),
		DurationMs:   time.Since(start).Milliseconds(),
	}, nil
}

type openAlexWork struct {
	ID                    string           `json:"id"`
	DOI                   string           `json:"doi"`
	Title                 string           `json:"title"`
	DisplayName           string           `json:"display_name"`
	PublicationYear       int              `json:"publication_year"`
	PublicationDate       string           `json:"publication_date"`
	CitedByCount          int              `json:"cited_by_count"`
	AbstractInvertedIndex map[string][]int `json:"abstract_inverted_index"`
	PrimaryLocation       *struct {
		LandingPageURL string `json:"landing_page_url"`
	} `json:"primary_location"`
	OpenAccess *struct {
		OAURL string `json:"oa_url"`
	} `json:"open_access"`
	Authorships []struct {
		Author struct {
			DisplayName string `json:"display_name"`
		} `json:"author"`
	} `json:"authorships"`
}

func (w openAlexWork) bestTitle() string {
	if t := collapseWhitespace(w.Title); t != "" {
		return t
	}
	return collapseWhitespace(w.DisplayName)
}

func (w openAlexWork) bestURL() string {
	if u := cleanHTTPURL(w.DOI); u != "" {
		return u
	}
	if w.PrimaryLocation != nil {
		if u := cleanHTTPURL(w.PrimaryLocation.LandingPageURL); u != "" {
			return u
		}
	}
	if w.OpenAccess != nil {
		if u := cleanHTTPURL(w.OpenAccess.OAURL); u != "" {
			return u
		}
	}
	return cleanHTTPURL(w.ID)
}

func (w openAlexWork) authorNames(limit int) []string {
	out := make([]string, 0, min(len(w.Authorships), limit))
	for _, a := range w.Authorships {
		if len(out) >= limit {
			break
		}
		if name := strings.TrimSpace(a.Author.DisplayName); name != "" {
			out = append(out, name)
		}
	}
	return out
}

func reconstructAbstract(inv map[string][]int) string {
	if len(inv) == 0 {
		return ""
	}
	const maxPositions = 10000
	maxIdx := -1
	for _, positions := range inv {
		for _, pos := range positions {
			if pos >= 0 && pos < maxPositions && pos > maxIdx {
				maxIdx = pos
			}
		}
	}
	if maxIdx < 0 {
		return ""
	}
	words := make([]string, maxIdx+1)
	for word, positions := range inv {
		for _, pos := range positions {
			if pos >= 0 && pos <= maxIdx {
				words[pos] = word
			}
		}
	}
	var b strings.Builder
	for _, w := range words {
		if w == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(w)
	}
	return collapseWhitespace(b.String())
}

func openAlexSingletonEndpoint(target string) (endpoint, normalized string, err error) {
	s := strings.TrimSpace(target)
	if id, ok := extractOpenAlexID(s); ok {
		return fmt.Sprintf("https://%s/works/%s", openAlexHost, url.PathEscape(id)), id, nil
	}
	if doi, ok := normalizeDOI(s); ok {
		return fmt.Sprintf("https://%s/works/https://doi.org/%s", openAlexHost, escapeDOISegments(doi)), doi, nil
	}
	return "", "", serr.New(serr.CodeInvalidRequest, "openalex paper target must be a DOI (10.xxxx/...) or OpenAlex work ID (W...)")
}

func extractOpenAlexID(s string) (string, bool) {
	trimmed := strings.TrimSpace(s)
	trimmed = strings.TrimPrefix(trimmed, "https://openalex.org/")
	trimmed = strings.TrimPrefix(trimmed, "http://openalex.org/")
	trimmed = strings.TrimPrefix(trimmed, "https://api.openalex.org/works/")
	if len(trimmed) < 2 || (trimmed[0] != 'W' && trimmed[0] != 'w') {
		return "", false
	}
	for i := 1; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return "", false
		}
	}
	return "W" + trimmed[1:], true
}
