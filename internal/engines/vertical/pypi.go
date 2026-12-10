package vertical

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

const pypiHost = "pypi.org"

// PyPI implements exact-name Tier A package lookup via pypi.org/pypi/<pkg>/json.
// PyPI disabled keyword search, so SupportsSearch returns false.
type PyPI struct {
	base baseConfig
}

// NewPyPI constructs a PyPI lookup engine.
func NewPyPI(doer engine.HTTPDoer, cfg config.Config) *PyPI {
	return &PyPI{base: newBaseConfig(doer, cfg)}
}

// ID returns "pypi".
func (p *PyPI) ID() string { return "pypi" }

// Tier returns TierA.
func (p *PyPI) Tier() engine.Tier { return engine.TierA }

// Verticals returns packages.
func (p *PyPI) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalPackages} }

// SupportsSearch returns false because PyPI disabled public keyword search.
func (p *PyPI) SupportsSearch() bool { return false }

// Enabled returns true.
func (p *PyPI) Enabled() bool { return true }

// RequiresKey returns false.
func (p *PyPI) RequiresKey() bool { return false }

// KeyConfigured returns false.
func (p *PyPI) KeyConfigured() bool { return false }

// KeySource returns "none".
func (p *PyPI) KeySource() string { return "none" }

// DefaultLicense returns "Per-package metadata".
func (p *PyPI) DefaultLicense() string { return "Per-package metadata" }

// RateLimitDesc describes PyPI lookup limits.
func (p *PyPI) RateLimitDesc() string { return "exact lookup only (pypi.org/pypi/<pkg>/json)" }

// RatePolicy returns the PyPI rate policy.
func (p *PyPI) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 3, RequestsPerSecond: 5.0, Burst: 5}
}

// LookupKinds returns package lookup support.
func (p *PyPI) LookupKinds() []engine.LookupKind {
	return []engine.LookupKind{engine.LookupKindPackage}
}

// Search returns StatusDisabled because PyPI supports exact-name lookup only.
func (p *PyPI) Search(_ context.Context, _ engine.Query) engine.Response {
	return engine.Response{
		Status: engine.StatusDisabled,
		Reason: "pypi supports exact-name lookup only",
	}
}

// Lookup fetches exact package metadata from https://pypi.org/pypi/{pkg}/json.
func (p *PyPI) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	start := time.Now()
	if req.Kind != engine.LookupKindPackage {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "pypi supports package lookup only")
	}
	if req.Ecosystem != "" && req.Ecosystem != "pypi" {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "pypi lookup requires ecosystem pypi")
	}
	pkg := strings.TrimSpace(req.Target)
	if pkg == "" || pkg == "." || pkg == ".." || strings.ContainsAny(pkg, "/\\ \t\n\r?#") {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "invalid pypi package name")
	}

	ctx, cancel := withRequestTimeout(ctx, req.TimeoutMs)
	defer cancel()

	reqURL := fmt.Sprintf("https://%s/pypi/%s/json", pypiHost, url.PathEscape(pkg))
	resp, status, reason, _ := doGet(ctx, p.base.doer, reqURL, []string{pypiHost}, p.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindPackage, pkg, p.ID(), reason, start), nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return lookupNotFound(engine.LookupKindPackage, pkg, p.ID(), "Package not found on PyPI", start), nil
	}
	if st, _, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindPackage, pkg, p.ID(), r, start), nil
	}

	var payload struct {
		Info struct {
			Name              string            `json:"name"`
			Version           string            `json:"version"`
			Summary           string            `json:"summary"`
			License           string            `json:"license"`
			LicenseExpression string            `json:"license_expression"`
			HomePage          string            `json:"home_page"`
			PackageURL        string            `json:"package_url"`
			ProjectURL        string            `json:"project_url"`
			RequiresPython    string            `json:"requires_python"`
			ProjectURLs       map[string]string `json:"project_urls"`
		} `json:"info"`
	}
	if err := decodeJSONObject(resp.Body, &payload); err != nil {
		return lookupUnavailable(engine.LookupKindPackage, pkg, p.ID(), "invalid pypi JSON: "+err.Error(), start), nil
	}

	info := payload.Info
	name := info.Name
	if name == "" {
		name = pkg
	}
	canonical := cleanHTTPURL(info.PackageURL)
	if canonical == "" {
		canonical = cleanHTTPURL(info.ProjectURL)
	}
	if canonical == "" {
		canonical = "https://pypi.org/project/" + url.PathEscape(name) + "/"
	}

	lic := strings.TrimSpace(info.LicenseExpression)
	if lic == "" {
		lic = strings.TrimSpace(info.License)
	}

	seen := make(map[string]struct{})
	var links []engine.LookupLink
	links = appendUniqueLink(links, seen, "PyPI", canonical)
	links = appendUniqueLink(links, seen, "Homepage", info.HomePage)
	if len(info.ProjectURLs) > 0 {
		keys := make([]string, 0, len(info.ProjectURLs))
		for k := range info.ProjectURLs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			links = appendUniqueLink(links, seen, k, info.ProjectURLs[k])
		}
	}

	meta := map[string]any{
		"ecosystem":      "pypi",
		"version":        info.Version,
		"requiresPython": info.RequiresPython,
		"license":        lic,
	}
	if len(info.ProjectURLs) > 0 {
		meta["projectURLs"] = info.ProjectURLs
	}

	return engine.LookupResult{
		Status:       engine.LookupStatusOK,
		Kind:         engine.LookupKindPackage,
		Target:       name,
		CanonicalURL: canonical,
		Title:        name,
		Summary:      truncateText(info.Summary, req.MaxChars),
		License:      lic,
		Attribution:  "PyPI",
		Links:        links,
		Metadata:     meta,
		SourceEngine: p.ID(),
		DurationMs:   time.Since(start).Milliseconds(),
	}, nil
}
