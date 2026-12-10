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

const crossrefHost = "api.crossref.org"

// Crossref implements the Tier A Crossref scholarly works search and DOI lookup engine.
type Crossref struct {
	base baseConfig
}

// NewCrossref constructs a Crossref engine, using polite-pool rates when cfg.ContactEmail is configured.
func NewCrossref(doer engine.HTTPDoer, cfg config.Config) *Crossref {
	return &Crossref{base: newBaseConfig(doer, cfg)}
}

// ID returns "crossref".
func (c *Crossref) ID() string { return "crossref" }

// Tier returns TierA.
func (c *Crossref) Tier() engine.Tier { return engine.TierA }

// Verticals returns papers.
func (c *Crossref) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalPapers} }

// SupportsSearch returns true.
func (c *Crossref) SupportsSearch() bool { return true }

// Enabled returns true.
func (c *Crossref) Enabled() bool { return true }

// RequiresKey returns false.
func (c *Crossref) RequiresKey() bool { return false }

// KeyConfigured returns false.
func (c *Crossref) KeyConfigured() bool { return false }

// KeySource returns "none".
func (c *Crossref) KeySource() string { return "none" }

// DefaultLicense returns "CC0-1.0".
func (c *Crossref) DefaultLicense() string { return "CC0-1.0" }

// RateLimitDesc describes the public or polite pool rate limit.
func (c *Crossref) RateLimitDesc() string {
	if c.base.contactEmail != "" {
		return "3 req/s (polite pool)"
	}
	return "1 req/s (public pool)"
}

// RatePolicy returns the M1 public (1 req/s) or polite (3 req/s) rate limit policy.
func (c *Crossref) RatePolicy() engine.RateLimitPolicy {
	if c.base.contactEmail != "" {
		return engine.RateLimitPolicy{MaxConcurrency: 3, RequestsPerSecond: 3.0, Burst: 3}
	}
	return engine.RateLimitPolicy{MaxConcurrency: 1, RequestsPerSecond: 1.0, Burst: 1}
}

// LookupKinds returns paper lookup support.
func (c *Crossref) LookupKinds() []engine.LookupKind {
	return []engine.LookupKind{engine.LookupKindPaper}
}

// Search queries https://api.crossref.org/works (hitting /works/{doi} directly for exact DOI queries).
func (c *Crossref) Search(ctx context.Context, q engine.Query) engine.Response {
	ctx, cancel := withRequestTimeout(ctx, q.TimeoutMs)
	defer cancel()

	queryStr := strings.TrimSpace(q.Query)
	if queryStr == "" {
		return engine.Response{Status: engine.StatusError, Reason: "empty query"}
	}
	maxRes := normalizeMaxResults(q.MaxResults)

	if doi, ok := normalizeDOI(queryStr); ok {
		return c.searchSingletonDOI(ctx, doi, q.MaxSnippetChars)
	}

	params := url.Values{}
	params.Set("query", queryStr)
	params.Set("rows", strconv.Itoa(maxRes))
	if c.base.contactEmail != "" {
		params.Set("mailto", c.base.contactEmail)
	}
	if cutoff, ok := timeRangeCutoff(q.TimeRange, time.Now()); ok {
		params.Set("filter", "from-pub-date:"+cutoff.Format("2006-01-02"))
	}
	reqURL := "https://" + crossrefHost + "/works?" + params.Encode()

	resp, status, reason, dur := doGet(ctx, c.base.doer, reqURL, []string{crossrefHost}, c.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK {
		return engine.Response{Status: status, Reason: reason, Duration: dur}
	}
	if st, retryAfter, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return engine.Response{Status: st, RetryAfter: retryAfter, Reason: r, Duration: dur}
	}

	var payload struct {
		Message struct {
			Items []crossrefWork `json:"items"`
		} `json:"message"`
	}
	if err := decodeJSONObject(resp.Body, &payload); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid crossref JSON: " + err.Error(), Duration: dur}
	}
	if len(payload.Message.Items) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}

	hits := make([]engine.RawHit, 0, min(len(payload.Message.Items), maxRes))
	for _, w := range payload.Message.Items {
		if len(hits) >= maxRes {
			break
		}
		hit, ok := w.toRawHit(q.MaxSnippetChars)
		if ok {
			hits = append(hits, hit)
		}
	}
	if len(hits) == 0 {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "crossref results missing required fields", Duration: dur}
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, Duration: dur}
}

func (c *Crossref) searchSingletonDOI(ctx context.Context, doi string, maxSnippet int) engine.Response {
	reqURL := c.workURL(doi)
	resp, status, reason, dur := doGet(ctx, c.base.doer, reqURL, []string{crossrefHost}, c.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK {
		return engine.Response{Status: status, Reason: reason, Duration: dur}
	}
	if resp.StatusCode == http.StatusNotFound {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}
	if st, retryAfter, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return engine.Response{Status: st, RetryAfter: retryAfter, Reason: r, Duration: dur}
	}
	var payload struct {
		Message crossrefWork `json:"message"`
	}
	if err := decodeJSONObject(resp.Body, &payload); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid crossref singleton JSON: " + err.Error(), Duration: dur}
	}
	hit, ok := payload.Message.toRawHit(maxSnippet)
	if !ok {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}
	return engine.Response{Status: engine.StatusOK, Hits: []engine.RawHit{hit}, Duration: dur}
}

// Lookup resolves a DOI via https://api.crossref.org/works/{doi}.
func (c *Crossref) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	start := time.Now()
	if req.Kind != engine.LookupKindPaper {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "crossref supports paper lookup only")
	}
	doi, ok := normalizeDOI(req.Target)
	if !ok {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "crossref paper target must be a valid DOI (10.xxxx/...)")
	}

	ctx, cancel := withRequestTimeout(ctx, req.TimeoutMs)
	defer cancel()

	reqURL := c.workURL(doi)
	resp, status, reason, _ := doGet(ctx, c.base.doer, reqURL, []string{crossrefHost}, c.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindPaper, doi, c.ID(), reason, start), nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return lookupNotFound(engine.LookupKindPaper, doi, c.ID(), "DOI not found in Crossref", start), nil
	}
	if st, _, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindPaper, doi, c.ID(), r, start), nil
	}

	var payload struct {
		Message crossrefWork `json:"message"`
	}
	if err := decodeJSONObject(resp.Body, &payload); err != nil {
		return lookupUnavailable(engine.LookupKindPaper, doi, c.ID(), "invalid crossref work JSON: "+err.Error(), start), nil
	}
	w := payload.Message
	title := w.bestTitle()
	if title == "" && w.DOI == "" {
		return lookupUnavailable(engine.LookupKindPaper, doi, c.ID(), "crossref work response missing title and DOI", start), nil
	}

	canonical := w.bestURL()
	abstract := stripHTMLTags(w.Abstract)
	if abstract == "" {
		var parts []string
		if authors := w.authorNames(5); len(authors) > 0 {
			parts = append(parts, strings.Join(authors, ", "))
		}
		if len(w.ContainerTitle) > 0 && w.ContainerTitle[0] != "" {
			parts = append(parts, w.ContainerTitle[0])
		}
		if pub := w.publishedDate(); pub != "" {
			parts = append(parts, pub)
		}
		abstract = strings.Join(parts, " · ")
	}

	seen := make(map[string]struct{})
	var links []engine.LookupLink
	links = appendUniqueLink(links, seen, "DOI", "https://doi.org/"+doi)
	links = appendUniqueLink(links, seen, "Publisher", w.URL)

	return engine.LookupResult{
		Status:       engine.LookupStatusOK,
		Kind:         engine.LookupKindPaper,
		Target:       doi,
		CanonicalURL: canonical,
		Title:        title,
		Summary:      truncateText(abstract, req.MaxChars),
		License:      "CC0-1.0",
		Attribution:  "Crossref (CC0-1.0)",
		Links:        links,
		Metadata: map[string]any{
			"doi":          doi,
			"authors":      w.authorNames(10),
			"published":    w.publishedDate(),
			"journal":      firstNonEmpty(w.ContainerTitle),
			"citedByCount": w.IsReferencedByCount,
			"type":         w.Type,
		},
		SourceEngine: c.ID(),
		DurationMs:   time.Since(start).Milliseconds(),
	}, nil
}

func (c *Crossref) workURL(doi string) string {
	u := fmt.Sprintf("https://%s/works/%s", crossrefHost, escapeDOISegments(doi))
	if c.base.contactEmail != "" {
		u += "?mailto=" + url.QueryEscape(c.base.contactEmail)
	}
	return u
}

type crossrefWork struct {
	DOI                 string   `json:"DOI"`
	URL                 string   `json:"URL"`
	Title               []string `json:"title"`
	Abstract            string   `json:"abstract"`
	Type                string   `json:"type"`
	ContainerTitle      []string `json:"container-title"`
	IsReferencedByCount int      `json:"is-referenced-by-count"`
	Author              []struct {
		Given  string `json:"given"`
		Family string `json:"family"`
		Name   string `json:"name"`
	} `json:"author"`
	Published *struct {
		DateParts [][]int `json:"date-parts"`
	} `json:"published"`
	Issued *struct {
		DateParts [][]int `json:"date-parts"`
	} `json:"issued"`
}

func (w crossrefWork) bestTitle() string {
	return collapseWhitespace(firstNonEmpty(w.Title))
}

func (w crossrefWork) bestURL() string {
	if u := cleanHTTPURL(w.URL); u != "" {
		return u
	}
	if w.DOI != "" {
		return "https://doi.org/" + w.DOI
	}
	return ""
}

func (w crossrefWork) authorNames(limit int) []string {
	out := make([]string, 0, min(len(w.Author), limit))
	for _, a := range w.Author {
		if len(out) >= limit {
			break
		}
		var name string
		switch {
		case a.Given != "" && a.Family != "":
			name = a.Given + " " + a.Family
		case a.Family != "":
			name = a.Family
		default:
			name = a.Name
		}
		if name = collapseWhitespace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

func (w crossrefWork) publishedDate() string {
	dp := w.Published
	if dp == nil || len(dp.DateParts) == 0 {
		dp = w.Issued
	}
	if dp == nil || len(dp.DateParts) == 0 || len(dp.DateParts[0]) == 0 {
		return ""
	}
	parts := dp.DateParts[0]
	switch len(parts) {
	case 1:
		return fmt.Sprintf("%04d", parts[0])
	case 2:
		return fmt.Sprintf("%04d-%02d", parts[0], parts[1])
	default:
		return fmt.Sprintf("%04d-%02d-%02d", parts[0], parts[1], parts[2])
	}
}

func (w crossrefWork) toRawHit(maxSnippet int) (engine.RawHit, bool) {
	title := w.bestTitle()
	hitURL := w.bestURL()
	if title == "" || hitURL == "" {
		return engine.RawHit{}, false
	}
	snippet := stripHTMLTags(w.Abstract)
	authors := w.authorNames(5)
	if snippet == "" {
		var meta []string
		if len(authors) > 0 {
			meta = append(meta, strings.Join(authors, ", "))
		}
		if j := firstNonEmpty(w.ContainerTitle); j != "" {
			meta = append(meta, j)
		}
		if pub := w.publishedDate(); pub != "" {
			meta = append(meta, pub)
		}
		snippet = strings.Join(meta, " · ")
	}
	return engine.RawHit{
		URL:         hitURL,
		Title:       title,
		Snippet:     truncateText(snippet, maxSnippet),
		PublishedAt: w.publishedDate(),
		Vertical:    engine.VerticalPapers,
		License:     "CC0-1.0",
		Attribution: "Crossref (CC0-1.0)",
		Structured: map[string]any{
			"doi":          w.DOI,
			"authors":      authors,
			"journal":      firstNonEmpty(w.ContainerTitle),
			"citedByCount": w.IsReferencedByCount,
		},
	}, true
}

func normalizeDOI(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "doi:"):
		s = strings.TrimSpace(s[len("doi:"):])
	case strings.HasPrefix(lower, "https://doi.org/"):
		s = strings.TrimSpace(s[len("https://doi.org/"):])
	case strings.HasPrefix(lower, "http://doi.org/"):
		s = strings.TrimSpace(s[len("http://doi.org/"):])
	case strings.HasPrefix(lower, "https://dx.doi.org/"):
		s = strings.TrimSpace(s[len("https://dx.doi.org/"):])
	}
	s = strings.Trim(s, "/")
	if !strings.HasPrefix(s, "10.") || strings.ContainsAny(s, " \t\n\r?#\\") {
		return "", false
	}
	slash := strings.IndexByte(s, '/')
	if slash < 4 || slash == len(s)-1 {
		return "", false
	}
	registrant := s[3:slash]
	if !isDigits(registrant) {
		return "", false
	}
	return s, true
}

func escapeDOISegments(doi string) string {
	parts := strings.Split(doi, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func firstNonEmpty(ss []string) string {
	for _, s := range ss {
		if t := strings.TrimSpace(s); t != "" {
			return t
		}
	}
	return ""
}
