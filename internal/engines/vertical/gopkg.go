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
	pkgGoDevHost = "pkg.go.dev"
	goProxyHost  = "proxy.golang.org"
)

// GoPkg implements the Tier A Go package/module search and lookup engine.
type GoPkg struct {
	base baseConfig
}

// NewGoPkg constructs a GoPkg engine.
func NewGoPkg(doer engine.HTTPDoer, cfg config.Config) *GoPkg {
	return &GoPkg{base: newBaseConfig(doer, cfg)}
}

// ID returns "gopkg".
func (g *GoPkg) ID() string { return "gopkg" }

// Tier returns TierA.
func (g *GoPkg) Tier() engine.Tier { return engine.TierA }

// Verticals returns packages.
func (g *GoPkg) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalPackages} }

// SupportsSearch returns true.
func (g *GoPkg) SupportsSearch() bool { return true }

// Enabled returns true.
func (g *GoPkg) Enabled() bool { return true }

// RequiresKey returns false.
func (g *GoPkg) RequiresKey() bool { return false }

// KeyConfigured returns false.
func (g *GoPkg) KeyConfigured() bool { return false }

// KeySource returns "none".
func (g *GoPkg) KeySource() string { return "none" }

// DefaultLicense returns "Per-module license".
func (g *GoPkg) DefaultLicense() string { return "Per-module license" }

// RateLimitDesc describes the pkg.go.dev rate policy.
func (g *GoPkg) RateLimitDesc() string { return "2 req/s (pkg.go.dev / proxy.golang.org)" }

// RatePolicy returns the GoPkg rate policy.
func (g *GoPkg) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 2, RequestsPerSecond: 2.0, Burst: 3}
}

// LookupKinds returns package lookup support.
func (g *GoPkg) LookupKinds() []engine.LookupKind {
	return []engine.LookupKind{engine.LookupKindPackage}
}

// Search queries https://pkg.go.dev/v1/search.
func (g *GoPkg) Search(ctx context.Context, q engine.Query) engine.Response {
	ctx, cancel := withRequestTimeout(ctx, q.TimeoutMs)
	defer cancel()

	queryStr := stripEcosystemPrefix(q.Query, "go")
	if queryStr == "" {
		return engine.Response{Status: engine.StatusError, Reason: "empty query"}
	}
	maxRes := normalizeMaxResults(q.MaxResults)
	params := url.Values{}
	params.Set("q", queryStr)
	params.Set("limit", strconv.Itoa(maxRes))
	reqURL := "https://" + pkgGoDevHost + "/v1/search?" + params.Encode()

	resp, status, reason, dur := doGet(ctx, g.base.doer, reqURL, []string{pkgGoDevHost}, g.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK {
		return engine.Response{Status: status, Reason: reason, Duration: dur}
	}
	if st, retryAfter, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return engine.Response{Status: st, RetryAfter: retryAfter, Reason: r, Duration: dur}
	}

	var payload struct {
		Items   []goPkgSearchItem `json:"items"`
		Results []goPkgSearchItem `json:"results"`
	}
	if err := decodeJSONObject(resp.Body, &payload); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid pkg.go.dev search JSON: " + err.Error(), Duration: dur}
	}
	items := payload.Items
	if len(items) == 0 {
		items = payload.Results
	}
	if len(items) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}

	hits := make([]engine.RawHit, 0, min(len(items), maxRes))
	for _, item := range items {
		if len(hits) >= maxRes {
			break
		}
		path := item.bestPath()
		if path == "" {
			continue
		}
		hitURL := cleanHTTPURL(item.URL)
		if hitURL == "" {
			hitURL = "https://pkg.go.dev/" + path
		}
		desc := item.bestSynopsis()
		if item.Version != "" {
			if desc != "" {
				desc += " — "
			}
			desc += item.Version
		}
		lic := item.bestLicense()
		pub := item.bestPublishedAt()
		hits = append(hits, engine.RawHit{
			URL:         hitURL,
			Title:       path,
			Snippet:     truncateText(desc, q.MaxSnippetChars),
			PublishedAt: pub,
			Vertical:    engine.VerticalPackages,
			License:     lic,
			Attribution: "pkg.go.dev",
			Structured: map[string]any{
				"ecosystem":  "go",
				"version":    item.Version,
				"modulePath": item.bestModulePath(),
			},
		})
	}
	if len(hits) == 0 {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "pkg.go.dev search items missing package paths", Duration: dur}
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, Duration: dur}
}

// Lookup resolves a Go module via pkg.go.dev/v1/package/{modulePath}, falling back to proxy.golang.org/@latest.
func (g *GoPkg) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	start := time.Now()
	if req.Kind != engine.LookupKindPackage {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "gopkg supports package lookup only")
	}
	if req.Ecosystem != "" && req.Ecosystem != "go" {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "gopkg lookup requires ecosystem go")
	}
	modPath := strings.Trim(strings.TrimSpace(req.Target), "/")
	if modPath == "" || strings.ContainsAny(modPath, " \t\n\r?#\\") || strings.Contains(modPath, "..") {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "invalid go module path")
	}

	ctx, cancel := withRequestTimeout(ctx, req.TimeoutMs)
	defer cancel()

	// Step 1: Try pkg.go.dev/v1/package/{modulePath}.
	pkgURL := fmt.Sprintf("https://%s/v1/package/%s", pkgGoDevHost, modPath)
	resp, status, _, _ := doGet(ctx, g.base.doer, pkgURL, []string{pkgGoDevHost}, g.base.defaultHeaders("application/json"), 0, false)
	if status == engine.StatusOK && resp.StatusCode == http.StatusOK {
		var item goPkgSearchItem
		if decodeJSONObject(resp.Body, &item) == nil && (item.bestPath() != "" || item.Version != "" || item.bestSynopsis() != "") {
			canonical := "https://pkg.go.dev/" + modPath
			lic := item.bestLicense()
			seen := make(map[string]struct{})
			var links []engine.LookupLink
			links = appendUniqueLink(links, seen, "pkg.go.dev", canonical)
			links = appendUniqueLink(links, seen, "Repository", cleanRepoURL(item.Repository))
			return engine.LookupResult{
				Status:       engine.LookupStatusOK,
				Kind:         engine.LookupKindPackage,
				Target:       modPath,
				CanonicalURL: canonical,
				Title:        modPath,
				Summary:      truncateText(item.bestSynopsis(), req.MaxChars),
				License:      lic,
				Attribution:  "pkg.go.dev",
				Links:        links,
				Metadata: map[string]any{
					"ecosystem":   "go",
					"version":     item.Version,
					"license":     lic,
					"publishedAt": item.bestPublishedAt(),
				},
				SourceEngine: g.ID(),
				DurationMs:   time.Since(start).Milliseconds(),
			}, nil
		}
	}

	// Step 2: Fallback to proxy.golang.org/{escapedModule}/@latest.
	escapedMod := escapeGoModulePath(modPath)
	proxyURL := fmt.Sprintf("https://%s/%s/@latest", goProxyHost, escapedMod)
	pResp, pStatus, pReason, _ := doGet(ctx, g.base.doer, proxyURL, []string{goProxyHost}, g.base.defaultHeaders("application/json"), 0, false)
	if pStatus != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindPackage, modPath, g.ID(), pReason, start), nil
	}
	if pResp.StatusCode == http.StatusNotFound || pResp.StatusCode == http.StatusGone {
		return lookupNotFound(engine.LookupKindPackage, modPath, g.ID(), "Go module not found on pkg.go.dev or proxy.golang.org", start), nil
	}
	if st, _, r := classifyHTTPStatus(pResp); st != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindPackage, modPath, g.ID(), r, start), nil
	}

	var latest struct {
		Version string `json:"Version"`
		Time    string `json:"Time"`
	}
	if err := decodeJSONObject(pResp.Body, &latest); err != nil || latest.Version == "" {
		return lookupUnavailable(engine.LookupKindPackage, modPath, g.ID(), "invalid proxy.golang.org @latest JSON", start), nil
	}

	canonical := "https://pkg.go.dev/" + modPath
	return engine.LookupResult{
		Status:       engine.LookupStatusOK,
		Kind:         engine.LookupKindPackage,
		Target:       modPath,
		CanonicalURL: canonical,
		Title:        modPath,
		Summary:      fmt.Sprintf("Go module %s (latest %s)", modPath, latest.Version),
		Attribution:  "proxy.golang.org",
		Links: []engine.LookupLink{
			{Label: "pkg.go.dev", URL: canonical},
		},
		Metadata: map[string]any{
			"ecosystem":   "go",
			"version":     latest.Version,
			"publishedAt": latest.Time,
		},
		SourceEngine: g.ID(),
		DurationMs:   time.Since(start).Milliseconds(),
	}, nil
}

type goPkgSearchItem struct {
	PackagePathCamel string   `json:"packagePath"`
	ModulePathCamel  string   `json:"modulePath"`
	PackagePath      string   `json:"package_path"`
	ModulePath       string   `json:"module_path"`
	Path             string   `json:"path"`
	Synopsis         string   `json:"synopsis"`
	Description      string   `json:"description"`
	Version          string   `json:"version"`
	License          string   `json:"license"`
	Licenses         []string `json:"licenses"`
	PublishedAtCamel string   `json:"publishedAt"`
	CommitTimeCamel  string   `json:"commitTime"`
	PublishedAt      string   `json:"published_at"`
	CommitTime       string   `json:"commit_time"`
	URL              string   `json:"url"`
	Repository       string   `json:"repository"`
}

func (i goPkgSearchItem) bestPath() string {
	if i.PackagePathCamel != "" {
		return i.PackagePathCamel
	}
	if i.PackagePath != "" {
		return i.PackagePath
	}
	if i.Path != "" {
		return i.Path
	}
	return i.bestModulePath()
}

func (i goPkgSearchItem) bestModulePath() string {
	if i.ModulePathCamel != "" {
		return i.ModulePathCamel
	}
	return i.ModulePath
}

func (i goPkgSearchItem) bestPublishedAt() string {
	for _, s := range []string{i.PublishedAtCamel, i.PublishedAt, i.CommitTimeCamel, i.CommitTime} {
		if s != "" {
			return s
		}
	}
	return ""
}

func (i goPkgSearchItem) bestSynopsis() string {
	if i.Synopsis != "" {
		return i.Synopsis
	}
	return i.Description
}

func (i goPkgSearchItem) bestLicense() string {
	if i.License != "" {
		return i.License
	}
	if len(i.Licenses) > 0 {
		return strings.Join(i.Licenses, ", ")
	}
	return ""
}

// escapeGoModulePath encodes uppercase ASCII letters as '!' followed by the lowercase letter per Go module proxy spec.
func escapeGoModulePath(path string) string {
	var b strings.Builder
	b.Grow(len(path))
	for i := 0; i < len(path); i++ {
		c := path[i]
		if c >= 'A' && c <= 'Z' {
			b.WriteByte('!')
			b.WriteByte(c + ('a' - 'A'))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}
