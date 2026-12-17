package vertical

import (
	"context"
	"encoding/json"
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
	npmRegistryHost = "registry.npmjs.org"
	npmAPIHost      = "api.npmjs.org"
)

// NPM implements the Tier A npm registry search and package lookup engine.
type NPM struct {
	base baseConfig
}

// NewNPM constructs an NPM engine.
func NewNPM(doer engine.HTTPDoer, cfg config.Config) *NPM {
	return &NPM{base: newBaseConfig(doer, cfg)}
}

// ID returns "npm".
func (n *NPM) ID() string { return "npm" }

// Tier returns TierA.
func (n *NPM) Tier() engine.Tier { return engine.TierA }

// Verticals returns packages.
func (n *NPM) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalPackages} }

// SupportsSearch returns true.
func (n *NPM) SupportsSearch() bool { return true }

// Enabled returns true.
func (n *NPM) Enabled() bool { return true }

// RequiresKey returns false.
func (n *NPM) RequiresKey() bool { return false }

// KeyConfigured returns false.
func (n *NPM) KeyConfigured() bool { return false }

// KeySource returns "none".
func (n *NPM) KeySource() string { return "none" }

// DefaultLicense returns "Per-package SPDX".
func (n *NPM) DefaultLicense() string { return "Per-package SPDX" }

// RateLimitDesc describes the npm registry rate policy.
func (n *NPM) RateLimitDesc() string { return "5 req/s (public npm registry)" }

// RatePolicy returns the npm registry rate limit policy.
func (n *NPM) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 3, RequestsPerSecond: 5.0, Burst: 5}
}

// LookupKinds returns package lookup support.
func (n *NPM) LookupKinds() []engine.LookupKind {
	return []engine.LookupKind{engine.LookupKindPackage}
}

// Search queries https://registry.npmjs.org/-/v1/search.
func (n *NPM) Search(ctx context.Context, q engine.Query) engine.Response {
	ctx, cancel := withRequestTimeout(ctx, q.TimeoutMs)
	defer cancel()

	queryStr := stripEcosystemPrefix(q.Query, "npm")
	if queryStr == "" {
		return engine.Response{Status: engine.StatusError, Reason: "empty query"}
	}
	maxRes := normalizeMaxResults(q.MaxResults)
	params := url.Values{}
	params.Set("text", queryStr)
	params.Set("size", strconv.Itoa(maxRes))
	reqURL := "https://" + npmRegistryHost + "/-/v1/search?" + params.Encode()

	resp, status, reason, dur := doGet(ctx, n.base.doer, reqURL, []string{npmRegistryHost}, n.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK {
		return engine.Response{Status: status, Reason: reason, Duration: dur}
	}
	if st, retryAfter, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return engine.Response{Status: st, RetryAfter: retryAfter, Reason: r, Duration: dur}
	}

	var payload struct {
		Objects []struct {
			Package struct {
				Name        string `json:"name"`
				Version     string `json:"version"`
				Description string `json:"description"`
				Date        string `json:"date"`
				License     any    `json:"license"`
				Links       struct {
					NPM        string `json:"npm"`
					Homepage   string `json:"homepage"`
					Repository string `json:"repository"`
				} `json:"links"`
			} `json:"package"`
		} `json:"objects"`
	}
	if err := decodeJSONObject(resp.Body, &payload); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid npm search JSON: " + err.Error(), Duration: dur}
	}
	if len(payload.Objects) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}

	hits := make([]engine.RawHit, 0, min(len(payload.Objects), maxRes))
	for _, obj := range payload.Objects {
		if len(hits) >= maxRes {
			break
		}
		p := obj.Package
		if p.Name == "" {
			continue
		}
		hitURL := cleanHTTPURL(p.Links.NPM)
		if hitURL == "" {
			hitURL = "https://www.npmjs.com/package/" + p.Name
		}
		lic := parseNPMLicense(p.License)
		snippet := collapseWhitespace(p.Description)
		if p.Version != "" {
			if snippet != "" {
				snippet += " — "
			}
			snippet += "v" + p.Version
			if lic != "" {
				snippet += " (" + lic + ")"
			}
		}
		hits = append(hits, engine.RawHit{
			URL:         hitURL,
			Title:       p.Name,
			Snippet:     truncateText(snippet, q.MaxSnippetChars),
			PublishedAt: p.Date,
			Vertical:    engine.VerticalPackages,
			License:     lic,
			Attribution: "npm registry",
			Structured: map[string]any{
				"ecosystem":  "npm",
				"version":    p.Version,
				"homepage":   cleanHTTPURL(p.Links.Homepage),
				"repository": cleanRepoURL(p.Links.Repository),
			},
		})
	}
	if len(hits) == 0 {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "npm search results missing package names", Duration: dur}
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, Duration: dur}
}

// Lookup fetches package metadata from registry.npmjs.org and non-fatal weekly downloads from api.npmjs.org.
func (n *NPM) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	start := time.Now()
	if req.Kind != engine.LookupKindPackage {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "npm supports package lookup only")
	}
	if req.Ecosystem != "" && req.Ecosystem != "npm" {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "npm lookup requires ecosystem npm")
	}
	pkg := strings.TrimSpace(req.Target)
	if !isValidNPMPackageName(pkg) {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "invalid npm package name")
	}
	escaped := escapeNPMPackage(pkg)

	ctx, cancel := withRequestTimeout(ctx, req.TimeoutMs)
	defer cancel()

	// Try the compact /{pkg}/latest manifest first (~3 KB instead of multi-MB full packuments),
	// falling back to /{pkg} when a package lacks a latest dist-tag or in minimal mock tests.
	latestURL := fmt.Sprintf("https://%s/%s/latest", npmRegistryHost, escaped)
	resp, status, reason, _ := doGet(ctx, n.base.doer, latestURL, []string{npmRegistryHost}, n.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK || resp.StatusCode != http.StatusOK {
		reqURL := fmt.Sprintf("https://%s/%s", npmRegistryHost, escaped)
		resp, status, reason, _ = doGet(ctx, n.base.doer, reqURL, []string{npmRegistryHost}, n.base.defaultHeaders("application/json"), 0, false)
	}
	if status != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindPackage, pkg, n.ID(), reason, start), nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return lookupNotFound(engine.LookupKindPackage, pkg, n.ID(), "Package not found on npm", start), nil
	}
	if st, _, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindPackage, pkg, n.ID(), r, start), nil
	}

	var doc struct {
		Name        string            `json:"name"`
		Version     string            `json:"version"`
		Description string            `json:"description"`
		DistTags    map[string]string `json:"dist-tags"`
		License     any               `json:"license"`
		Homepage    string            `json:"homepage"`
		Repository  any               `json:"repository"`
		Versions    map[string]struct {
			Version     string `json:"version"`
			Description string `json:"description"`
			License     any    `json:"license"`
			Homepage    string `json:"homepage"`
			Repository  any    `json:"repository"`
		} `json:"versions"`
	}
	if err := decodeJSONObject(resp.Body, &doc); err != nil {
		return lookupUnavailable(engine.LookupKindPackage, pkg, n.ID(), "invalid npm packument JSON: "+err.Error(), start), nil
	}
	name := doc.Name
	if name == "" {
		name = pkg
	}
	latest := doc.Version
	if latest == "" {
		latest = doc.DistTags["latest"]
	}
	desc := doc.Description
	lic := parseNPMLicense(doc.License)
	homepage := doc.Homepage
	repo := parseNPMRepo(doc.Repository)
	if v, ok := doc.Versions[latest]; ok {
		if v.Description != "" {
			desc = v.Description
		}
		if vl := parseNPMLicense(v.License); vl != "" {
			lic = vl
		}
		if v.Homepage != "" {
			homepage = v.Homepage
		}
		if vr := parseNPMRepo(v.Repository); vr != "" {
			repo = vr
		}
	}

	meta := map[string]any{
		"ecosystem": "npm",
		"version":   latest,
		"license":   lic,
	}

	// Non-fatal weekly downloads enrichment.
	dlURL := fmt.Sprintf("https://%s/downloads/point/last-week/%s", npmAPIHost, escaped)
	if dlResp, dlStatus, _, _ := doGet(ctx, n.base.doer, dlURL, []string{npmAPIHost}, n.base.defaultHeaders("application/json"), 512*1024, false); dlStatus == engine.StatusOK && dlResp.StatusCode == http.StatusOK {
		var dl struct {
			Downloads int64 `json:"downloads"`
		}
		if json.Unmarshal(dlResp.Body, &dl) == nil && dl.Downloads >= 0 {
			meta["weeklyDownloads"] = dl.Downloads
		}
	}

	canonical := "https://www.npmjs.com/package/" + name
	seen := make(map[string]struct{})
	var links []engine.LookupLink
	links = appendUniqueLink(links, seen, "npm", canonical)
	links = appendUniqueLink(links, seen, "Homepage", homepage)
	if cleanedRepo := cleanRepoURL(repo); cleanedRepo != "" {
		if _, exists := seen[cleanedRepo]; !exists {
			seen[cleanedRepo] = struct{}{}
			links = append(links, engine.LookupLink{Label: "Repository", URL: cleanedRepo})
		}
	}

	return engine.LookupResult{
		Status:       engine.LookupStatusOK,
		Kind:         engine.LookupKindPackage,
		Target:       name,
		CanonicalURL: canonical,
		Title:        name,
		Summary:      truncateText(desc, req.MaxChars),
		License:      lic,
		Attribution:  "npm registry",
		Links:        links,
		Metadata:     meta,
		SourceEngine: n.ID(),
		DurationMs:   time.Since(start).Milliseconds(),
	}, nil
}

func isValidNPMPackageName(pkg string) bool {
	if pkg == "" || pkg == "." || pkg == ".." || strings.ContainsAny(pkg, " \t\n\r?#\\") {
		return false
	}
	for _, seg := range strings.Split(pkg, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func escapeNPMPackage(pkg string) string {
	if strings.HasPrefix(pkg, "@") {
		return "@" + url.PathEscape(strings.TrimPrefix(pkg, "@"))
	}
	return url.PathEscape(pkg)
}

func parseNPMLicense(raw any) string {
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		if t, ok := v["type"].(string); ok {
			return strings.TrimSpace(t)
		}
	}
	return ""
}

func parseNPMRepo(raw any) string {
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		if u, ok := v["url"].(string); ok {
			return strings.TrimSpace(u)
		}
	}
	return ""
}
