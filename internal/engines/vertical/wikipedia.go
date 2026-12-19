package vertical

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

const wikipediaHost = "en.wikipedia.org"

// Wikipedia implements the Tier A Wikipedia reference search and article summary lookup engine.
type Wikipedia struct {
	base baseConfig
}

// NewWikipedia constructs a Wikipedia engine.
func NewWikipedia(doer engine.HTTPDoer, cfg config.Config) *Wikipedia {
	return &Wikipedia{base: newBaseConfig(doer, cfg)}
}

// ID returns "wikipedia".
func (w *Wikipedia) ID() string { return "wikipedia" }

// PrefersCoreKeywords reports that long questions should reach Wikipedia as core keywords (see engine.KeywordFocusedEngine).
func (*Wikipedia) PrefersCoreKeywords() bool { return true }

// Tier returns TierA.
func (w *Wikipedia) Tier() engine.Tier { return engine.TierA }

// Verticals returns reference only (M1/m2: never discussions).
func (w *Wikipedia) Verticals() []engine.Vertical {
	return []engine.Vertical{engine.VerticalReference}
}

// SupportsSearch returns true.
func (w *Wikipedia) SupportsSearch() bool { return true }

// Enabled returns true.
func (w *Wikipedia) Enabled() bool { return true }

// RequiresKey returns false.
func (w *Wikipedia) RequiresKey() bool { return false }

// KeyConfigured returns false.
func (w *Wikipedia) KeyConfigured() bool { return false }

// KeySource returns "none".
func (w *Wikipedia) KeySource() string { return "none" }

// DefaultLicense returns "CC-BY-SA-4.0".
func (w *Wikipedia) DefaultLicense() string { return "CC-BY-SA-4.0" }

// RateLimitDesc describes Wikipedia's polite rate policy.
func (w *Wikipedia) RateLimitDesc() string { return "200 req/min (max concurrency 3, contact UA)" }

// RatePolicy returns Wikipedia's concurrency-3, 3 req/s rate limit policy.
func (w *Wikipedia) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 3, RequestsPerSecond: 3.0, Burst: 3}
}

// LookupKinds returns wiki lookup support.
func (w *Wikipedia) LookupKinds() []engine.LookupKind {
	return []engine.LookupKind{engine.LookupKindWiki}
}

// Search queries https://en.wikipedia.org/w/api.php?action=query&list=search.
func (w *Wikipedia) Search(ctx context.Context, q engine.Query) engine.Response {
	ctx, cancel := withRequestTimeout(ctx, q.TimeoutMs)
	defer cancel()

	queryStr := strings.TrimSpace(q.Query)
	if queryStr == "" {
		return engine.Response{Status: engine.StatusError, Reason: "empty query"}
	}
	maxRes := normalizeMaxResults(q.MaxResults)
	params := url.Values{}
	params.Set("action", "query")
	params.Set("list", "search")
	params.Set("format", "json")
	params.Set("utf8", "1")
	params.Set("srsearch", queryStr)
	params.Set("srlimit", strconv.Itoa(maxRes))
	reqURL := "https://" + wikipediaHost + "/w/api.php?" + params.Encode()

	resp, status, reason, dur := doGet(ctx, w.base.doer, reqURL, []string{wikipediaHost}, w.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK {
		return engine.Response{Status: status, Reason: reason, Duration: dur}
	}
	if st, retryAfter, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return engine.Response{Status: st, RetryAfter: retryAfter, Reason: r, Duration: dur}
	}

	var payload struct {
		Query struct {
			Search []struct {
				Title     string `json:"title"`
				PageID    int64  `json:"pageid"`
				Snippet   string `json:"snippet"`
				Timestamp string `json:"timestamp"`
				WordCount int    `json:"wordcount"`
			} `json:"search"`
		} `json:"query"`
		Error *struct {
			Code string `json:"code"`
			Info string `json:"info"`
		} `json:"error"`
	}
	if err := decodeJSONObject(resp.Body, &payload); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid wikipedia JSON: " + err.Error(), Duration: dur}
	}
	if payload.Error != nil {
		return engine.Response{Status: engine.StatusError, Reason: payload.Error.Info, Duration: dur}
	}
	if len(payload.Query.Search) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}

	hits := make([]engine.RawHit, 0, min(len(payload.Query.Search), maxRes))
	for _, item := range payload.Query.Search {
		if len(hits) >= maxRes {
			break
		}
		title := collapseWhitespace(html.UnescapeString(item.Title))
		if title == "" {
			continue
		}
		articleURL := wikipediaArticleURL(title)
		snippet := stripHTMLTags(item.Snippet)
		hits = append(hits, engine.RawHit{
			URL:         articleURL,
			Title:       title,
			Snippet:     truncateText(snippet, q.MaxSnippetChars),
			PublishedAt: item.Timestamp,
			Vertical:    engine.VerticalReference,
			License:     "CC-BY-SA-4.0",
			Attribution: "Wikipedia (CC-BY-SA-4.0)",
			Structured: map[string]any{
				"pageId":    item.PageID,
				"wordCount": item.WordCount,
			},
		})
	}
	if len(hits) == 0 {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "wikipedia search items missing titles", Duration: dur}
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, Duration: dur}
}

// Lookup fetches a Wikipedia page summary via https://en.wikipedia.org/api/rest_v1/page/summary/{title}.
func (w *Wikipedia) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	start := time.Now()
	if req.Kind != engine.LookupKindWiki {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "wikipedia supports wiki lookup only")
	}
	slug, err := normalizeWikiTitle(req.Target)
	if err != nil {
		return engine.LookupResult{}, err
	}

	ctx, cancel := withRequestTimeout(ctx, req.TimeoutMs)
	defer cancel()

	reqURL := fmt.Sprintf("https://%s/api/rest_v1/page/summary/%s", wikipediaHost, url.PathEscape(slug))
	resp, status, reason, _ := doGet(ctx, w.base.doer, reqURL, []string{wikipediaHost}, w.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindWiki, slug, w.ID(), reason, start), nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return lookupNotFound(engine.LookupKindWiki, slug, w.ID(), "Wikipedia article not found", start), nil
	}
	if st, _, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindWiki, slug, w.ID(), r, start), nil
	}

	var doc struct {
		Type        string `json:"type"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Extract     string `json:"extract"`
		PageID      int64  `json:"pageid"`
		Timestamp   string `json:"timestamp"`
		ContentURLs struct {
			Desktop struct {
				Page string `json:"page"`
			} `json:"desktop"`
		} `json:"content_urls"`
	}
	if err := decodeJSONObject(resp.Body, &doc); err != nil {
		return lookupUnavailable(engine.LookupKindWiki, slug, w.ID(), "invalid wikipedia summary JSON: "+err.Error(), start), nil
	}

	title := collapseWhitespace(doc.Title)
	if title == "" {
		title = strings.ReplaceAll(slug, "_", " ")
	}
	canonical := cleanHTTPURL(doc.ContentURLs.Desktop.Page)
	if canonical == "" {
		canonical = wikipediaArticleURL(title)
	}
	summary := collapseWhitespace(doc.Extract)
	if summary == "" {
		summary = collapseWhitespace(doc.Description)
	}

	return engine.LookupResult{
		Status:       engine.LookupStatusOK,
		Kind:         engine.LookupKindWiki,
		Target:       slug,
		CanonicalURL: canonical,
		Title:        title,
		Summary:      truncateText(summary, req.MaxChars),
		License:      "CC-BY-SA-4.0",
		Attribution:  "Wikipedia (CC-BY-SA-4.0)",
		Links: []engine.LookupLink{
			{Label: "Wikipedia", URL: canonical},
		},
		Metadata: map[string]any{
			"pageId":      doc.PageID,
			"type":        doc.Type,
			"description": doc.Description,
			"timestamp":   doc.Timestamp,
		},
		SourceEngine: w.ID(),
		DurationMs:   time.Since(start).Milliseconds(),
	}, nil
}

func wikipediaArticleURL(title string) string {
	slug := strings.ReplaceAll(strings.TrimSpace(title), " ", "_")
	return "https://en.wikipedia.org/wiki/" + url.PathEscape(slug)
}

func normalizeWikiTitle(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	for _, prefix := range []string{
		"https://en.wikipedia.org/wiki/",
		"http://en.wikipedia.org/wiki/",
	} {
		if strings.HasPrefix(strings.ToLower(s), prefix) {
			s = s[len(prefix):]
			break
		}
	}
	if decoded, err := url.PathUnescape(s); err == nil {
		s = decoded
	}
	s = strings.Trim(s, "/ ")
	if s == "" || strings.ContainsAny(s, "\n\r?#\\") {
		return "", serr.New(serr.CodeInvalidRequest, "invalid wikipedia article title")
	}
	return strings.ReplaceAll(s, " ", "_"), nil
}
