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

const (
	githubHost       = "api.github.com"
	githubAPIVersion = "2022-11-28"
)

// GitHub implements the Tier A GitHub repositories/issues search and repository lookup engine.
type GitHub struct {
	base      baseConfig
	token     string
	keySource string
}

// NewGitHub constructs a GitHub engine using cfg.Credentials.GitHubToken when configured.
func NewGitHub(doer engine.HTTPDoer, cfg config.Config) *GitHub {
	return &GitHub{
		base:      newBaseConfig(doer, cfg),
		token:     strings.TrimSpace(cfg.Credentials.GitHubToken),
		keySource: sourceOrNone(cfg.Credentials, "github"),
	}
}

// ID returns the engine identifier.
func (g *GitHub) ID() string { return "github" }

// ConjunctiveMatch reports that the upstream requires every query term (see engine.ConjunctiveEngine).
func (*GitHub) ConjunctiveMatch() bool { return true }

// Tier returns TierA.
func (g *GitHub) Tier() engine.Tier { return engine.TierA }

// Verticals returns the code vertical.
func (g *GitHub) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalCode} }

// SupportsSearch returns true.
func (g *GitHub) SupportsSearch() bool { return true }

// Enabled returns true.
func (g *GitHub) Enabled() bool { return true }

// RequiresKey returns false.
func (g *GitHub) RequiresKey() bool { return false }

// KeyConfigured reports whether an optional GitHub token is configured.
func (g *GitHub) KeyConfigured() bool { return g.token != "" }

// KeySource returns the provenance of the configured token or "none".
func (g *GitHub) KeySource() string { return g.keySource }

// DefaultLicense returns the per-repo SPDX attribution policy.
func (g *GitHub) DefaultLicense() string { return "Per-repo SPDX" }

// RateLimitDesc describes the active GitHub rate limit.
func (g *GitHub) RateLimitDesc() string {
	if g.token != "" {
		return "30 req/min (authenticated)"
	}
	return "10 req/min (unauthenticated)"
}

// RatePolicy returns the unauthenticated or authenticated GitHub rate policy.
func (g *GitHub) RatePolicy() engine.RateLimitPolicy {
	if g.token != "" {
		return engine.RateLimitPolicy{MaxConcurrency: 2, RequestsPerSecond: 0.5, Burst: 5}
	}
	return engine.RateLimitPolicy{MaxConcurrency: 1, RequestsPerSecond: 1.0 / 6.0, Burst: 2}
}

// LookupKinds returns supported lookup kinds.
func (g *GitHub) LookupKinds() []engine.LookupKind {
	return []engine.LookupKind{engine.LookupKindRepo}
}

func (g *GitHub) headers() http.Header {
	h := g.base.defaultHeaders("application/vnd.github+json")
	h.Set("X-GitHub-Api-Version", githubAPIVersion)
	if g.token != "" {
		h.Set("Authorization", "Bearer "+g.token)
	}
	return h
}

func (g *GitHub) noRedirects() bool {
	return g.token != ""
}

// Search queries GitHub repositories or issues (never /search/code).
func (g *GitHub) Search(ctx context.Context, q engine.Query) engine.Response {
	ctx, cancel := withRequestTimeout(ctx, q.TimeoutMs)
	defer cancel()

	queryStr := strings.TrimSpace(q.Query)
	if queryStr == "" {
		return engine.Response{Status: engine.StatusError, Reason: "empty query"}
	}

	// Fast-path explicit github.com/owner/repo queries to /repos/{owner}/{repo}
	// (uses the 60 req/hr core quota instead of the 10 req/min Search API quota).
	if owner, repo, ok := parseDirectGitHubURLQuery(queryStr); ok {
		return g.searchDirectRepo(ctx, owner, repo, q.MaxSnippetChars)
	}

	maxRes := normalizeMaxResults(q.MaxResults)
	isIssue := looksLikeGitHubIssueQuery(queryStr)
	endpoint := "https://" + githubHost + "/search/repositories"
	if isIssue {
		endpoint = "https://" + githubHost + "/search/issues"
	}

	if cutoff, ok := timeRangeCutoff(q.TimeRange, time.Now()); ok {
		lower := strings.ToLower(queryStr)
		if !strings.Contains(lower, "created:") && !strings.Contains(lower, "pushed:") && !strings.Contains(lower, "updated:") {
			if isIssue {
				queryStr += " created:>=" + cutoff.Format("2006-01-02")
			} else {
				queryStr += " pushed:>=" + cutoff.Format("2006-01-02")
			}
		}
	}

	params := url.Values{}
	params.Set("q", queryStr)
	params.Set("per_page", strconv.Itoa(maxRes))
	reqURL := endpoint + "?" + params.Encode()

	resp, status, reason, dur := doGet(ctx, g.base.doer, reqURL, []string{githubHost}, g.headers(), 0, g.noRedirects())
	if status != engine.StatusOK {
		return engine.Response{Status: status, Reason: reason, Duration: dur}
	}
	if st, retryAfter, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return engine.Response{Status: st, RetryAfter: retryAfter, Reason: r, Duration: dur}
	}

	if isIssue {
		return parseGitHubIssueSearch(resp.Body, maxRes, q.MaxSnippetChars, dur)
	}
	return parseGitHubRepoSearch(resp.Body, maxRes, q.MaxSnippetChars, dur)
}

func parseGitHubRepoSearch(body []byte, maxRes, maxSnippet int, dur time.Duration) engine.Response {
	var payload struct {
		Items []githubRepoItem `json:"items"`
	}
	if err := decodeJSONObject(body, &payload); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid github repository search JSON: " + err.Error(), Duration: dur}
	}
	if len(payload.Items) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}
	hits := make([]engine.RawHit, 0, min(len(payload.Items), maxRes))
	for _, item := range payload.Items {
		if len(hits) >= maxRes {
			break
		}
		if item.HTMLURL == "" || item.FullName == "" {
			continue
		}
		desc := collapseWhitespace(item.Description)
		var meta []string
		meta = append(meta, fmt.Sprintf("%d stars", item.StargazersCount))
		if item.Language != "" {
			meta = append(meta, item.Language)
		}
		if item.License != nil && item.License.SPDXID != "" && item.License.SPDXID != "NOASSERTION" {
			meta = append(meta, item.License.SPDXID)
		}
		snippet := desc
		if len(meta) > 0 {
			if snippet != "" {
				snippet += " — "
			}
			snippet += strings.Join(meta, " · ")
		}
		lic := ""
		if item.License != nil && item.License.SPDXID != "NOASSERTION" {
			lic = item.License.SPDXID
		}
		pub := item.PushedAt
		if pub == "" {
			pub = item.UpdatedAt
		}
		hits = append(hits, engine.RawHit{
			URL:         item.HTMLURL,
			Title:       item.FullName,
			Snippet:     truncateText(snippet, maxSnippet),
			PublishedAt: pub,
			Vertical:    engine.VerticalCode,
			License:     lic,
			Attribution: "GitHub",
			Structured: map[string]any{
				"stars":         item.StargazersCount,
				"forks":         item.ForksCount,
				"language":      item.Language,
				"openIssues":    item.OpenIssuesCount,
				"defaultBranch": item.DefaultBranch,
				"topics":        item.Topics,
				"archived":      item.Archived,
			},
		})
	}
	if len(hits) == 0 {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "github repository search items missing required fields", Duration: dur}
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, Duration: dur}
}

func parseGitHubIssueSearch(body []byte, maxRes, maxSnippet int, dur time.Duration) engine.Response {
	var payload struct {
		Items []struct {
			HTMLURL       string `json:"html_url"`
			RepositoryURL string `json:"repository_url"`
			Number        int    `json:"number"`
			Title         string `json:"title"`
			Body          string `json:"body"`
			State         string `json:"state"`
			Comments      int    `json:"comments"`
			CreatedAt     string `json:"created_at"`
			UpdatedAt     string `json:"updated_at"`
			PullRequest   any    `json:"pull_request"`
		} `json:"items"`
	}
	if err := decodeJSONObject(body, &payload); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid github issue search JSON: " + err.Error(), Duration: dur}
	}
	if len(payload.Items) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}
	hits := make([]engine.RawHit, 0, min(len(payload.Items), maxRes))
	for _, item := range payload.Items {
		if len(hits) >= maxRes {
			break
		}
		if item.HTMLURL == "" || item.Title == "" {
			continue
		}
		repoSlug := strings.TrimPrefix(item.RepositoryURL, "https://api.github.com/repos/")
		title := collapseWhitespace(item.Title)
		if repoSlug != "" && item.Number > 0 {
			title = fmt.Sprintf("[%s#%d] %s", repoSlug, item.Number, title)
		}
		kindLabel := "issue"
		if item.PullRequest != nil {
			kindLabel = "PR"
		}
		meta := fmt.Sprintf("%s (%s, %d comments)", kindLabel, item.State, item.Comments)
		snippet := collapseWhitespace(item.Body)
		if snippet != "" {
			snippet = meta + " — " + snippet
		} else {
			snippet = meta
		}
		pub := item.UpdatedAt
		if pub == "" {
			pub = item.CreatedAt
		}
		hits = append(hits, engine.RawHit{
			URL:         item.HTMLURL,
			Title:       title,
			Snippet:     truncateText(snippet, maxSnippet),
			PublishedAt: pub,
			Vertical:    engine.VerticalCode,
			Attribution: "GitHub",
			Structured: map[string]any{
				"state":    item.State,
				"comments": item.Comments,
				"isPR":     item.PullRequest != nil,
				"repo":     repoSlug,
			},
		})
	}
	if len(hits) == 0 {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "github issue search items missing required fields", Duration: dur}
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, Duration: dur}
}

// Lookup fetches repository metadata from https://api.github.com/repos/{owner}/{repo}.
func (g *GitHub) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	start := time.Now()
	if req.Kind != engine.LookupKindRepo {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "github supports repo lookup only")
	}
	owner, repo, err := parseGitHubRepoTarget(req.Target)
	if err != nil {
		return engine.LookupResult{}, err
	}
	target := owner + "/" + repo

	ctx, cancel := withRequestTimeout(ctx, req.TimeoutMs)
	defer cancel()

	reqURL := fmt.Sprintf("https://%s/repos/%s/%s", githubHost, url.PathEscape(owner), url.PathEscape(repo))
	resp, status, reason, _ := doGet(ctx, g.base.doer, reqURL, []string{githubHost}, g.headers(), 0, g.noRedirects())
	if status != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindRepo, target, g.ID(), reason, start), nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return lookupNotFound(engine.LookupKindRepo, target, g.ID(), "Repository not found on GitHub", start), nil
	}
	if st, _, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindRepo, target, g.ID(), r, start), nil
	}

	var item githubRepoItem
	if err := decodeJSONObject(resp.Body, &item); err != nil {
		return lookupUnavailable(engine.LookupKindRepo, target, g.ID(), "invalid github repository JSON: "+err.Error(), start), nil
	}
	lic := ""
	if item.License != nil && item.License.SPDXID != "NOASSERTION" {
		lic = item.License.SPDXID
	}

	seen := make(map[string]struct{})
	var links []engine.LookupLink
	links = appendUniqueLink(links, seen, "Repository", item.HTMLURL)
	links = appendUniqueLink(links, seen, "Homepage", item.Homepage)
	if item.HTMLURL != "" {
		links = appendUniqueLink(links, seen, "Issues", item.HTMLURL+"/issues")
	}

	title := item.FullName
	if title == "" {
		title = target
	}
	canonical := item.HTMLURL
	if canonical == "" {
		canonical = "https://github.com/" + target
	}

	return engine.LookupResult{
		Status:       engine.LookupStatusOK,
		Kind:         engine.LookupKindRepo,
		Target:       target,
		CanonicalURL: canonical,
		Title:        title,
		Summary:      truncateText(item.Description, req.MaxChars),
		License:      lic,
		Attribution:  "GitHub",
		Links:        links,
		Metadata: map[string]any{
			"stars":         item.StargazersCount,
			"forks":         item.ForksCount,
			"openIssues":    item.OpenIssuesCount,
			"defaultBranch": item.DefaultBranch,
			"topics":        item.Topics,
			"language":      item.Language,
			"archived":      item.Archived,
			"license":       lic,
		},
		SourceEngine: g.ID(),
		DurationMs:   time.Since(start).Milliseconds(),
	}, nil
}

type githubRepoItem struct {
	FullName        string   `json:"full_name"`
	HTMLURL         string   `json:"html_url"`
	Description     string   `json:"description"`
	Homepage        string   `json:"homepage"`
	Language        string   `json:"language"`
	StargazersCount int      `json:"stargazers_count"`
	ForksCount      int      `json:"forks_count"`
	OpenIssuesCount int      `json:"open_issues_count"`
	DefaultBranch   string   `json:"default_branch"`
	Topics          []string `json:"topics"`
	Archived        bool     `json:"archived"`
	UpdatedAt       string   `json:"updated_at"`
	PushedAt        string   `json:"pushed_at"`
	License         *struct {
		SPDXID string `json:"spdx_id"`
		Name   string `json:"name"`
	} `json:"license"`
}

func parseGitHubRepoTarget(raw string) (string, string, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "https://github.com/")
	s = strings.TrimPrefix(s, "http://github.com/")
	s = strings.Trim(s, "/")
	s = strings.TrimSuffix(s, ".git")
	parts := strings.Split(s, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || parts[0] == "." || parts[0] == ".." || parts[1] == "." || parts[1] == ".." {
		return "", "", serr.New(serr.CodeInvalidRequest, "repo target must be owner/repo")
	}
	return parts[0], parts[1], nil
}

func parseDirectGitHubURLQuery(raw string) (string, string, bool) {
	s := strings.TrimSpace(raw)
	if strings.ContainsAny(s, " \t\n\r?#") {
		return "", "", false
	}
	lower := strings.ToLower(s)
	var rest string
	switch {
	case strings.HasPrefix(lower, "https://github.com/"):
		rest = s[len("https://github.com/"):]
	case strings.HasPrefix(lower, "http://github.com/"):
		rest = s[len("http://github.com/"):]
	case strings.HasPrefix(lower, "github.com/"):
		rest = s[len("github.com/"):]
	default:
		return "", "", false
	}
	owner, repo, err := parseGitHubRepoTarget(rest)
	if err != nil {
		return "", "", false
	}
	return owner, repo, true
}

func (g *GitHub) searchDirectRepo(ctx context.Context, owner, repo string, maxSnippet int) engine.Response {
	reqURL := fmt.Sprintf("https://%s/repos/%s/%s", githubHost, url.PathEscape(owner), url.PathEscape(repo))
	resp, status, reason, dur := doGet(ctx, g.base.doer, reqURL, []string{githubHost}, g.headers(), 0, g.noRedirects())
	if status != engine.StatusOK {
		return engine.Response{Status: status, Reason: reason, Duration: dur}
	}
	if resp.StatusCode == http.StatusNotFound {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}
	if st, retryAfter, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return engine.Response{Status: st, RetryAfter: retryAfter, Reason: r, Duration: dur}
	}
	var item githubRepoItem
	if err := decodeJSONObject(resp.Body, &item); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid github repository JSON: " + err.Error(), Duration: dur}
	}
	if item.HTMLURL == "" {
		item.HTMLURL = fmt.Sprintf("https://github.com/%s/%s", owner, repo)
	}
	if item.FullName == "" {
		item.FullName = owner + "/" + repo
	}
	desc := collapseWhitespace(item.Description)
	var meta []string
	meta = append(meta, fmt.Sprintf("%d stars", item.StargazersCount))
	if item.Language != "" {
		meta = append(meta, item.Language)
	}
	lic := ""
	if item.License != nil && item.License.SPDXID != "" && item.License.SPDXID != "NOASSERTION" {
		lic = item.License.SPDXID
		meta = append(meta, lic)
	}
	snippet := desc
	if len(meta) > 0 {
		if snippet != "" {
			snippet += " — "
		}
		snippet += strings.Join(meta, " · ")
	}
	pub := item.PushedAt
	if pub == "" {
		pub = item.UpdatedAt
	}
	return engine.Response{
		Status:   engine.StatusOK,
		Duration: dur,
		Hits: []engine.RawHit{{
			URL:         item.HTMLURL,
			Title:       item.FullName,
			Snippet:     truncateText(snippet, maxSnippet),
			PublishedAt: pub,
			Vertical:    engine.VerticalCode,
			License:     lic,
			Attribution: "GitHub",
			Structured: map[string]any{
				"stars":         item.StargazersCount,
				"forks":         item.ForksCount,
				"language":      item.Language,
				"openIssues":    item.OpenIssuesCount,
				"defaultBranch": item.DefaultBranch,
				"topics":        item.Topics,
				"archived":      item.Archived,
			},
		}},
	}
}

func looksLikeGitHubIssueQuery(q string) bool {
	lower := strings.ToLower(q)
	qualifiers := []string{"is:issue", "is:pr", "is:open", "is:closed", "is:merged", "type:issue", "type:pr", "label:"}
	for _, kw := range qualifiers {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	keywords := []string{
		"error", "exception", "panic", "traceback", "stack trace", "stacktrace",
		"segfault", "crash", "bug", "issue", "pull request", "nil pointer",
		"typeerror", "syntaxerror", "referenceerror", "exit code", "cannot find",
		"deadline exceeded", "data race", "race detector", "borrow checker",
		"lifetime", "cancellation", "exceptiongroup", "concurrent write",
	}
	for _, kw := range keywords {
		if containsWordOrPhrase(lower, kw) {
			return true
		}
	}
	return false
}

func containsWordOrPhrase(haystack, needle string) bool {
	idx := strings.Index(haystack, needle)
	for idx >= 0 {
		beforeOK := idx == 0 || !isIdentChar(haystack[idx-1])
		end := idx + len(needle)
		afterOK := end == len(haystack) || !isIdentChar(haystack[end])
		if beforeOK && afterOK {
			return true
		}
		rest := haystack[idx+1:]
		next := strings.Index(rest, needle)
		if next < 0 {
			break
		}
		idx = idx + 1 + next
	}
	return false
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}
