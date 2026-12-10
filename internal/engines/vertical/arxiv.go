package vertical

import (
	"context"
	"encoding/xml"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

const arxivHost = "export.arxiv.org"

// ArXiv implements the Tier A arXiv Atom XML search and paper lookup engine.
type ArXiv struct {
	base baseConfig
}

// NewArXiv constructs an ArXiv engine.
func NewArXiv(doer engine.HTTPDoer, cfg config.Config) *ArXiv {
	return &ArXiv{base: newBaseConfig(doer, cfg)}
}

// ID returns "arxiv".
func (a *ArXiv) ID() string { return "arxiv" }

// Tier returns TierA.
func (a *ArXiv) Tier() engine.Tier { return engine.TierA }

// Verticals returns papers.
func (a *ArXiv) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalPapers} }

// SupportsSearch returns true.
func (a *ArXiv) SupportsSearch() bool { return true }

// Enabled returns true.
func (a *ArXiv) Enabled() bool { return true }

// RequiresKey returns false.
func (a *ArXiv) RequiresKey() bool { return false }

// KeyConfigured returns false.
func (a *ArXiv) KeyConfigured() bool { return false }

// KeySource returns "none".
func (a *ArXiv) KeySource() string { return "none" }

// DefaultLicense returns "arXiv / per-paper".
func (a *ArXiv) DefaultLicense() string { return "arXiv / per-paper" }

// RateLimitDesc describes the strict 1 req/3s arXiv policy.
func (a *ArXiv) RateLimitDesc() string { return "1 req/3s (arXiv API policy)" }

// RatePolicy returns the strict 1 req/3s arXiv rate limit policy.
func (a *ArXiv) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 1, RequestsPerSecond: 1.0 / 3.0, Burst: 1}
}

// LookupKinds returns paper lookup support.
func (a *ArXiv) LookupKinds() []engine.LookupKind {
	return []engine.LookupKind{engine.LookupKindPaper}
}

// Search queries https://export.arxiv.org/api/query and parses Atom XML.
func (a *ArXiv) Search(ctx context.Context, q engine.Query) engine.Response {
	ctx, cancel := withRequestTimeout(ctx, q.TimeoutMs)
	defer cancel()

	queryStr := strings.TrimSpace(q.Query)
	if queryStr == "" {
		return engine.Response{Status: engine.StatusError, Reason: "empty query"}
	}
	maxRes := normalizeMaxResults(q.MaxResults)
	params := url.Values{}
	if arxivID, ok := normalizeArXivID(queryStr); ok {
		params.Set("id_list", arxivID)
	} else {
		params.Set("search_query", "all:"+queryStr)
		params.Set("start", "0")
		params.Set("max_results", strconv.Itoa(maxRes))
	}
	reqURL := "https://" + arxivHost + "/api/query?" + params.Encode()

	resp, status, reason, dur := doGet(ctx, a.base.doer, reqURL, []string{arxivHost}, a.base.defaultHeaders("application/atom+xml"), 0, false)
	if status != engine.StatusOK {
		return engine.Response{Status: status, Reason: reason, Duration: dur}
	}
	if st, retryAfter, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return engine.Response{Status: st, RetryAfter: retryAfter, Reason: r, Duration: dur}
	}

	feed, err := parseArXivFeed(resp.Body)
	if err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid arXiv Atom XML: " + err.Error(), Duration: dur}
	}
	if len(feed.Entries) == 1 && strings.Contains(feed.Entries[0].ID, "/api/errors") {
		return engine.Response{Status: engine.StatusError, Reason: collapseWhitespace(feed.Entries[0].Summary), Duration: dur}
	}
	if len(feed.Entries) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}

	hits := make([]engine.RawHit, 0, min(len(feed.Entries), maxRes))
	for _, entry := range feed.Entries {
		if len(hits) >= maxRes {
			break
		}
		if strings.Contains(entry.ID, "/api/errors") {
			continue
		}
		title := collapseWhitespace(entry.Title)
		hitURL := entry.bestURL()
		if title == "" || hitURL == "" {
			continue
		}
		pub := entry.Published
		if pub == "" {
			pub = entry.Updated
		}
		hits = append(hits, engine.RawHit{
			URL:         hitURL,
			Title:       title,
			Snippet:     truncateText(entry.Summary, q.MaxSnippetChars),
			PublishedAt: strings.TrimSpace(pub),
			Vertical:    engine.VerticalPapers,
			License:     "arXiv",
			Attribution: "arXiv",
			Structured: map[string]any{
				"arxivId":    entry.shortID(),
				"authors":    entry.authorNames(),
				"categories": entry.categoryTerms(),
				"pdfUrl":     entry.pdfURL(),
			},
		})
	}
	if len(hits) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, Duration: dur}
}

// Lookup resolves an arXiv identifier (arXiv:YYMM.NNNNN or YYMM.NNNNN) via export.arxiv.org/api/query.
func (a *ArXiv) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	start := time.Now()
	if req.Kind != engine.LookupKindPaper {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "arxiv supports paper lookup only")
	}
	arxivID, ok := normalizeArXivID(req.Target)
	if !ok {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "invalid arXiv identifier")
	}

	ctx, cancel := withRequestTimeout(ctx, req.TimeoutMs)
	defer cancel()

	params := url.Values{}
	params.Set("id_list", arxivID)
	reqURL := "https://" + arxivHost + "/api/query?" + params.Encode()

	resp, status, reason, _ := doGet(ctx, a.base.doer, reqURL, []string{arxivHost}, a.base.defaultHeaders("application/atom+xml"), 0, false)
	if status != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindPaper, arxivID, a.ID(), reason, start), nil
	}
	if st, _, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindPaper, arxivID, a.ID(), r, start), nil
	}

	feed, err := parseArXivFeed(resp.Body)
	if err != nil {
		return lookupUnavailable(engine.LookupKindPaper, arxivID, a.ID(), "invalid arXiv Atom XML: "+err.Error(), start), nil
	}
	if len(feed.Entries) == 0 {
		return lookupNotFound(engine.LookupKindPaper, arxivID, a.ID(), "Paper not found on arXiv", start), nil
	}
	entry := feed.Entries[0]
	if strings.Contains(entry.ID, "/api/errors") || collapseWhitespace(entry.Title) == "" {
		return lookupNotFound(engine.LookupKindPaper, arxivID, a.ID(), "Paper not found on arXiv", start), nil
	}

	seen := make(map[string]struct{})
	var links []engine.LookupLink
	canonical := entry.bestURL()
	links = appendUniqueLink(links, seen, "Abstract", canonical)
	links = appendUniqueLink(links, seen, "PDF", entry.pdfURL())

	return engine.LookupResult{
		Status:       engine.LookupStatusOK,
		Kind:         engine.LookupKindPaper,
		Target:       arxivID,
		CanonicalURL: canonical,
		Title:        collapseWhitespace(entry.Title),
		Summary:      truncateText(entry.Summary, req.MaxChars),
		License:      "arXiv",
		Attribution:  "arXiv",
		Links:        links,
		Metadata: map[string]any{
			"arxivId":    entry.shortID(),
			"authors":    entry.authorNames(),
			"categories": entry.categoryTerms(),
			"published":  strings.TrimSpace(entry.Published),
			"updated":    strings.TrimSpace(entry.Updated),
		},
		SourceEngine: a.ID(),
		DurationMs:   time.Since(start).Milliseconds(),
	}, nil
}

type arxivFeed struct {
	XMLName xml.Name     `xml:"feed"`
	Entries []arxivEntry `xml:"entry"`
}

type arxivEntry struct {
	ID         string          `xml:"id"`
	Title      string          `xml:"title"`
	Summary    string          `xml:"summary"`
	Published  string          `xml:"published"`
	Updated    string          `xml:"updated"`
	Authors    []arxivAuthor   `xml:"author"`
	Links      []arxivLink     `xml:"link"`
	Categories []arxivCategory `xml:"category"`
}

type arxivAuthor struct {
	Name string `xml:"name"`
}

type arxivLink struct {
	Href  string `xml:"href,attr"`
	Rel   string `xml:"rel,attr"`
	Title string `xml:"title,attr"`
	Type  string `xml:"type,attr"`
}

type arxivCategory struct {
	Term string `xml:"term,attr"`
}

func (e arxivEntry) bestURL() string {
	for _, l := range e.Links {
		if l.Rel == "alternate" {
			if u := upgradeArXivHTTPS(l.Href); u != "" {
				return u
			}
		}
	}
	return upgradeArXivHTTPS(e.ID)
}

func (e arxivEntry) pdfURL() string {
	for _, l := range e.Links {
		if l.Title == "pdf" || l.Type == "application/pdf" {
			if u := upgradeArXivHTTPS(l.Href); u != "" {
				return u
			}
		}
	}
	return ""
}

func (e arxivEntry) shortID() string {
	s := strings.TrimSpace(e.ID)
	s = strings.TrimPrefix(s, "https://arxiv.org/abs/")
	s = strings.TrimPrefix(s, "http://arxiv.org/abs/")
	return s
}

func (e arxivEntry) authorNames() []string {
	out := make([]string, 0, len(e.Authors))
	for _, a := range e.Authors {
		if name := collapseWhitespace(a.Name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

func (e arxivEntry) categoryTerms() []string {
	out := make([]string, 0, len(e.Categories))
	for _, c := range e.Categories {
		if t := strings.TrimSpace(c.Term); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func upgradeArXivHTTPS(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "http://arxiv.org/") {
		s = "https://arxiv.org/" + strings.TrimPrefix(s, "http://arxiv.org/")
	}
	return cleanHTTPURL(s)
}

func parseArXivFeed(body []byte) (arxivFeed, error) {
	if len(body) == 0 {
		return arxivFeed{}, serr.New(serr.CodeFetchFailed, "empty response body")
	}
	var feed arxivFeed
	if err := xml.Unmarshal(body, &feed); err != nil {
		return arxivFeed{}, err
	}
	return feed, nil
}

func normalizeArXivID(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "arxiv:"):
		s = strings.TrimSpace(s[len("arxiv:"):])
	case strings.HasPrefix(lower, "https://arxiv.org/abs/"):
		s = s[len("https://arxiv.org/abs/"):]
	case strings.HasPrefix(lower, "http://arxiv.org/abs/"):
		s = s[len("http://arxiv.org/abs/"):]
	case strings.HasPrefix(lower, "https://arxiv.org/pdf/"):
		s = strings.Trim(s[len("https://arxiv.org/pdf/"):], "/")
		if strings.HasSuffix(strings.ToLower(s), ".pdf") {
			s = s[:len(s)-4]
		}
	case strings.HasPrefix(lower, "http://arxiv.org/pdf/"):
		s = strings.Trim(s[len("http://arxiv.org/pdf/"):], "/")
		if strings.HasSuffix(strings.ToLower(s), ".pdf") {
			s = s[:len(s)-4]
		}
	}
	s = strings.Trim(s, "/")
	if s == "" || strings.ContainsAny(s, " \t\n\r?#") {
		return "", false
	}
	// Modern format: YYMM.NNNN(N)(vN)
	if dot := strings.IndexByte(s, '.'); dot == 4 && isDigits(s[:4]) {
		rest := s[5:]
		if v := strings.IndexByte(rest, 'v'); v >= 0 {
			if len(rest[v+1:]) == 0 || !isDigits(rest[v+1:]) {
				return "", false
			}
			rest = rest[:v]
		}
		if (len(rest) == 4 || len(rest) == 5) && isDigits(rest) {
			return s, true
		}
		return "", false
	}
	// Legacy format: archive/YYMMNNN(vN)
	if slash := strings.IndexByte(s, '/'); slash > 0 && slash < len(s)-1 {
		num := s[slash+1:]
		if v := strings.IndexByte(num, 'v'); v >= 0 {
			if len(num[v+1:]) == 0 || !isDigits(num[v+1:]) {
				return "", false
			}
			num = num[:v]
		}
		if len(num) == 7 && isDigits(num) {
			return s, true
		}
	}
	return "", false
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
