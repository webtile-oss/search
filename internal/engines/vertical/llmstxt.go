package vertical

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

const (
	llmsTxtMaxBodyBytes = 2 * 1024 * 1024
	robotsMaxBodyBytes  = 512 * 1024
)

// LLMsTxt implements direct https://<domain>/llms.txt lookup (M2/Q2 strict scope:
// never fetches /llms-full.txt or sitemap.xml, checks robots.txt first).
type LLMsTxt struct {
	base baseConfig
}

// NewLLMsTxt constructs an LLMsTxt lookup engine.
func NewLLMsTxt(doer engine.HTTPDoer, cfg config.Config) *LLMsTxt {
	return &LLMsTxt{base: newBaseConfig(doer, cfg)}
}

// ID returns "llms_txt".
func (l *LLMsTxt) ID() string { return "llms_txt" }

// Tier returns TierA.
func (l *LLMsTxt) Tier() engine.Tier { return engine.TierA }

// Verticals returns docs.
func (l *LLMsTxt) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalDocs} }

// SupportsSearch returns false because llms_txt performs direct domain lookups only.
func (l *LLMsTxt) SupportsSearch() bool { return false }

// Enabled returns true.
func (l *LLMsTxt) Enabled() bool { return true }

// RequiresKey returns false.
func (l *LLMsTxt) RequiresKey() bool { return false }

// KeyConfigured returns false.
func (l *LLMsTxt) KeyConfigured() bool { return false }

// KeySource returns "none".
func (l *LLMsTxt) KeySource() string { return "none" }

// DefaultLicense returns "Site-defined".
func (l *LLMsTxt) DefaultLicense() string { return "Site-defined" }

// RateLimitDesc describes the per-domain lookup policy.
func (l *LLMsTxt) RateLimitDesc() string { return "2 req/s per-domain /llms.txt lookup" }

// RatePolicy returns the llms_txt rate policy.
func (l *LLMsTxt) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 2, RequestsPerSecond: 2.0, Burst: 2}
}

// LookupKinds returns llms_txt lookup support.
func (l *LLMsTxt) LookupKinds() []engine.LookupKind {
	return []engine.LookupKind{engine.LookupKindLLMsTxt}
}

// Search returns StatusDisabled because llms_txt supports direct domain lookup only.
func (l *LLMsTxt) Search(_ context.Context, _ engine.Query) engine.Response {
	return engine.Response{
		Status: engine.StatusDisabled,
		Reason: "llms_txt supports direct domain lookup only",
	}
}

// Lookup checks robots.txt and fetches ONLY https://<domain>/llms.txt (never /llms-full.txt or sitemap.xml).
func (l *LLMsTxt) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	start := time.Now()
	if req.Kind != engine.LookupKindLLMsTxt {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "llms_txt supports llms_txt lookup only")
	}
	domain, err := parseLLMsTxtDomain(req.Target)
	if err != nil {
		return engine.LookupResult{}, err
	}

	ctx, cancel := withRequestTimeout(ctx, req.TimeoutMs)
	defer cancel()

	allowed := []string{domain}

	// Step 1: Check https://<domain>/robots.txt first.
	robotsURL := "https://" + domain + "/robots.txt"
	robotsResp, rStatus, rReason, _ := doGet(ctx, l.base.doer, robotsURL, allowed, l.base.defaultHeaders("text/plain"), robotsMaxBodyBytes, false)
	if rStatus != engine.StatusOK {
		if rStatus == engine.StatusBlocked || rStatus == engine.StatusTimeout {
			return lookupUnavailable(engine.LookupKindLLMsTxt, domain, l.ID(), rReason, start), nil
		}
	} else if robotsResp.StatusCode >= 200 && robotsResp.StatusCode < 300 {
		if !robotsAllowsLLMsTxt(string(robotsResp.Body)) {
			return lookupUnavailable(engine.LookupKindLLMsTxt, domain, l.ID(), "Disallowed by robots.txt", start), nil
		}
	}

	// Step 2: Fetch ONLY https://<domain>/llms.txt (2 MiB cap).
	llmsURL := "https://" + domain + "/llms.txt"
	resp, status, reason, _ := doGet(ctx, l.base.doer, llmsURL, allowed, l.base.defaultHeaders("text/plain, text/markdown"), llmsTxtMaxBodyBytes, false)
	if status != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindLLMsTxt, domain, l.ID(), reason, start), nil
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return lookupNotFound(engine.LookupKindLLMsTxt, domain, l.ID(), llmsNotFoundHint(domain), start), nil
	}
	if st, _, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindLLMsTxt, domain, l.ID(), r, start), nil
	}

	content := string(resp.Body)
	if strings.TrimSpace(content) == "" {
		return lookupNotFound(engine.LookupKindLLMsTxt, domain, l.ID(), llmsNotFoundHint(domain), start), nil
	}

	title, summary, links := ParseLLMsTxt(domain, content, req.MaxChars)
	if title == "" {
		title = domain
	}

	return engine.LookupResult{
		Status:       engine.LookupStatusOK,
		Kind:         engine.LookupKindLLMsTxt,
		Target:       domain,
		CanonicalURL: llmsURL,
		Title:        title,
		Summary:      summary,
		Links:        links,
		License:      "Site-defined",
		Attribution:  domain,
		Metadata: map[string]any{
			"domain":    domain,
			"linkCount": len(links),
		},
		SourceEngine: l.ID(),
		DurationMs:   time.Since(start).Milliseconds(),
	}, nil
}

func llmsNotFoundHint(domain string) string {
	return fmt.Sprintf("No /llms.txt found on %s. If webtile-scrape is installed, run: webtile-scrape map %s", domain, domain)
}

func parseLLMsTxtDomain(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", serr.New(serr.CodeInvalidRequest, "llms_txt target domain is empty")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.User != nil {
		return "", serr.New(serr.CodeInvalidRequest, "invalid llms_txt target domain")
	}
	if u.Scheme != "" && !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return "", serr.New(serr.CodeInvalidRequest, "llms_txt target must be an http(s) domain")
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || strings.ContainsAny(host, " \t\n\r/\\") {
		return "", serr.New(serr.CodeInvalidRequest, "invalid llms_txt target domain")
	}
	return host, nil
}

// ParseLLMsTxt parses an llms.txt markdown outline into a title, summary, and sanitized http/https links.
func ParseLLMsTxt(domain, content string, maxChars int) (title, summary string, links []engine.LookupLink) {
	baseURL := &url.URL{Scheme: "https", Host: strings.ToLower(strings.TrimSpace(domain))}
	if baseURL.Host == "" {
		baseURL = nil
	}

	var quoteLines []string
	var introParaLines []string
	var seenSections []string
	seenSectionSet := make(map[string]struct{})
	seenLinks := make(map[string]struct{})
	seenH2 := false

	budget := maxChars
	usedChars := 0

	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "# ") && title == "" {
			title = collapseWhitespace(strings.TrimPrefix(line, "# "))
			continue
		}
		if strings.HasPrefix(line, "## ") {
			seenH2 = true
			sec := collapseWhitespace(strings.TrimPrefix(line, "## "))
			if sec != "" {
				if _, ok := seenSectionSet[sec]; !ok {
					seenSectionSet[sec] = struct{}{}
					seenSections = append(seenSections, sec)
				}
			}
			continue
		}
		if strings.HasPrefix(line, ">") {
			q := collapseWhitespace(strings.TrimPrefix(line, ">"))
			if q != "" {
				quoteLines = append(quoteLines, q)
			}
			continue
		}
		extracted := extractMarkdownLinks(line, baseURL)
		for _, lnk := range extracted {
			if _, exists := seenLinks[lnk.URL]; exists {
				continue
			}
			cost := len(lnk.Label) + len(lnk.URL)
			if budget > 0 && usedChars+cost > budget && len(links) > 0 {
				continue
			}
			seenLinks[lnk.URL] = struct{}{}
			links = append(links, lnk)
			usedChars += cost
		}
		if len(extracted) == 0 && !seenH2 && !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "- ") && !strings.HasPrefix(line, "* ") {
			introParaLines = append(introParaLines, collapseWhitespace(line))
		}
	}

	switch {
	case len(quoteLines) > 0:
		summary = strings.Join(quoteLines, " ")
	case len(introParaLines) > 0:
		summary = strings.Join(introParaLines, " ")
	case len(seenSections) > 0:
		summary = "Sections: " + strings.Join(seenSections, ", ")
	}
	if budget > 0 {
		summaryCap := budget / 3
		if summaryCap < 256 {
			summaryCap = budget
		}
		summary = truncateText(summary, summaryCap)
	} else {
		summary = collapseWhitespace(summary)
	}
	if title != "" && budget > 0 && len([]rune(title)) > 256 {
		title = truncateText(title, 256)
	}
	return title, summary, links
}

func extractMarkdownLinks(line string, base *url.URL) []engine.LookupLink {
	var out []engine.LookupLink
	i := 0
	for i < len(line) {
		openBracket := strings.IndexByte(line[i:], '[')
		if openBracket < 0 {
			break
		}
		openIdx := i + openBracket
		closeBracket := strings.IndexByte(line[openIdx+1:], ']')
		if closeBracket < 0 {
			break
		}
		closeIdx := openIdx + 1 + closeBracket
		if closeIdx+1 >= len(line) || line[closeIdx+1] != '(' {
			i = closeIdx + 1
			continue
		}
		// Skip nested '[' inside label if a closer '[' sits between openIdx and closeIdx.
		if innerOpen := strings.LastIndexByte(line[openIdx+1:closeIdx], '['); innerOpen >= 0 {
			openIdx = openIdx + 1 + innerOpen
		}
		if openIdx > 0 && line[openIdx-1] == '!' {
			i = closeIdx + 2
			continue
		}
		label := collapseWhitespace(line[openIdx+1 : closeIdx])
		parenStart := closeIdx + 2
		parenEnd := findMatchingParen(line, parenStart)
		if parenEnd < 0 {
			i = parenStart
			continue
		}
		rawTarget := strings.TrimSpace(line[parenStart:parenEnd])
		i = parenEnd + 1
		resolved := resolveSanitizedLLMsURL(rawTarget, base)
		if resolved == "" {
			continue
		}
		if label == "" {
			label = resolved
		}
		out = append(out, engine.LookupLink{Label: label, URL: resolved})
	}
	return out
}

func findMatchingParen(s string, start int) int {
	depth := 1
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func resolveSanitizedLLMsURL(rawTarget string, base *url.URL) string {
	s := strings.TrimSpace(rawTarget)
	if s == "" {
		return ""
	}
	// Handle optional title in markdown links: (url "title") or (<url> "title").
	if strings.HasPrefix(s, "<") {
		if end := strings.IndexByte(s, '>'); end > 1 {
			s = strings.TrimSpace(s[1:end])
		}
	} else if sp := strings.IndexAny(s, " \t"); sp > 0 {
		s = strings.TrimSpace(s[:sp])
	}
	if s == "" || strings.HasPrefix(s, "#") {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	if u.IsAbs() {
		if u.User != nil || u.Host == "" {
			return ""
		}
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			return ""
		}
		return u.String()
	}
	if strings.HasPrefix(s, "//") {
		u.Scheme = "https"
		if u.User != nil || u.Host == "" {
			return ""
		}
		return u.String()
	}
	if base == nil {
		return ""
	}
	// Reject opaque non-http relative forms like "javascript:alert(1)" or "data:text/html,...".
	if u.Scheme != "" {
		return ""
	}
	resolved := base.ResolveReference(u)
	if resolved.User != nil || resolved.Host == "" {
		return ""
	}
	if !strings.EqualFold(resolved.Scheme, "http") && !strings.EqualFold(resolved.Scheme, "https") {
		return ""
	}
	return resolved.String()
}

type robotsRule struct {
	allow bool
	path  string
}

func robotsAllowsLLMsTxt(robotsBody string) bool {
	var wildRules []robotsRule
	var specificRules []robotsRule
	sawSpecificGroup := false

	const (
		grpNone = iota
		grpWild
		grpSpecific
	)
	currentGroup := grpNone
	inRules := false

	for _, rawLine := range strings.Split(strings.ReplaceAll(robotsBody, "\r\n", "\n"), "\n") {
		if hash := strings.IndexByte(rawLine, '#'); hash >= 0 {
			rawLine = rawLine[:hash]
		}
		line := strings.TrimSpace(rawLine)
		if line == "" {
			currentGroup = grpNone
			inRules = false
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(key))
		v := strings.TrimSpace(val)
		switch k {
		case "user-agent":
			if inRules {
				currentGroup = grpNone
				inRules = false
			}
			ua := strings.ToLower(v)
			switch {
			case ua == brand.BinaryName:
				currentGroup = grpSpecific
				sawSpecificGroup = true
			case ua == "*" && currentGroup != grpSpecific:
				currentGroup = grpWild
			}
		case "disallow":
			inRules = true
			if v == "" {
				continue
			}
			r := robotsRule{allow: false, path: v}
			switch currentGroup {
			case grpSpecific:
				specificRules = append(specificRules, r)
			case grpWild:
				wildRules = append(wildRules, r)
			}
		case "allow":
			inRules = true
			if v == "" {
				continue
			}
			r := robotsRule{allow: true, path: v}
			switch currentGroup {
			case grpSpecific:
				specificRules = append(specificRules, r)
			case grpWild:
				wildRules = append(wildRules, r)
			}
		}
	}

	rules := wildRules
	if sawSpecificGroup {
		rules = specificRules
	}
	if len(rules) == 0 {
		return true
	}

	const targetPath = "/llms.txt"
	bestLen := -1
	bestAllow := true
	for _, r := range rules {
		if robotsPathMatch(r.path, targetPath) {
			l := len(r.path)
			if l > bestLen || (l == bestLen && r.allow) {
				bestLen = l
				bestAllow = r.allow
			}
		}
	}
	return bestAllow
}

func robotsPathMatch(pattern, target string) bool {
	if pattern == "" {
		return false
	}
	anchorEnd := false
	if strings.HasSuffix(pattern, "$") {
		anchorEnd = true
		pattern = pattern[:len(pattern)-1]
	}
	if !strings.Contains(pattern, "*") {
		if anchorEnd {
			return target == pattern
		}
		return strings.HasPrefix(target, pattern)
	}
	parts := strings.Split(pattern, "*")
	if !strings.HasPrefix(target, parts[0]) {
		return false
	}
	pos := len(parts[0])
	for i := 1; i < len(parts); i++ {
		seg := parts[i]
		if seg == "" {
			continue
		}
		idx := strings.Index(target[pos:], seg)
		if idx < 0 {
			return false
		}
		pos += idx + len(seg)
	}
	if anchorEnd && parts[len(parts)-1] != "" {
		return strings.HasSuffix(target, parts[len(parts)-1]) && pos == len(target)
	}
	return true
}
