package vertical

import (
	"bufio"
	"bytes"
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
	cratesAPIHost   = "crates.io"
	cratesIndexHost = "index.crates.io"
)

// Crates implements the Tier A crates.io search and sparse-index lookup engine.
type Crates struct {
	base baseConfig
}

// NewCrates constructs a Crates engine.
func NewCrates(doer engine.HTTPDoer, cfg config.Config) *Crates {
	return &Crates{base: newBaseConfig(doer, cfg)}
}

// ID returns "crates".
func (c *Crates) ID() string { return "crates" }

// Tier returns TierA.
func (c *Crates) Tier() engine.Tier { return engine.TierA }

// Verticals returns packages.
func (c *Crates) Verticals() []engine.Vertical { return []engine.Vertical{engine.VerticalPackages} }

// SupportsSearch returns true.
func (c *Crates) SupportsSearch() bool { return true }

// Enabled returns true.
func (c *Crates) Enabled() bool { return true }

// RequiresKey returns false.
func (c *Crates) RequiresKey() bool { return false }

// KeyConfigured returns false.
func (c *Crates) KeyConfigured() bool { return false }

// KeySource returns "none".
func (c *Crates) KeySource() string { return "none" }

// DefaultLicense returns "Per-crate SPDX".
func (c *Crates) DefaultLicense() string { return "Per-crate SPDX" }

// RateLimitDesc describes the crates.io RFC 3463 rate policy.
func (c *Crates) RateLimitDesc() string {
	return "1 req/s (crates.io policy); unlimited sparse index lookup"
}

// RatePolicy returns the 1 req/s crates.io policy.
func (c *Crates) RatePolicy() engine.RateLimitPolicy {
	return engine.RateLimitPolicy{MaxConcurrency: 1, RequestsPerSecond: 1.0, Burst: 1}
}

// LookupKinds returns package lookup support.
func (c *Crates) LookupKinds() []engine.LookupKind {
	return []engine.LookupKind{engine.LookupKindPackage}
}

// Search queries https://crates.io/api/v1/crates.
func (c *Crates) Search(ctx context.Context, q engine.Query) engine.Response {
	ctx, cancel := withRequestTimeout(ctx, q.TimeoutMs)
	defer cancel()

	queryStr := stripEcosystemPrefix(q.Query, "cargo")
	if queryStr == "" {
		return engine.Response{Status: engine.StatusError, Reason: "empty query"}
	}
	maxRes := normalizeMaxResults(q.MaxResults)
	params := url.Values{}
	params.Set("q", queryStr)
	params.Set("per_page", strconv.Itoa(maxRes))
	reqURL := "https://" + cratesAPIHost + "/api/v1/crates?" + params.Encode()

	resp, status, reason, dur := doGet(ctx, c.base.doer, reqURL, []string{cratesAPIHost}, c.base.defaultHeaders("application/json"), 0, false)
	if status != engine.StatusOK {
		return engine.Response{Status: status, Reason: reason, Duration: dur}
	}
	if st, retryAfter, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return engine.Response{Status: st, RetryAfter: retryAfter, Reason: r, Duration: dur}
	}

	var payload struct {
		Crates []struct {
			ID              string `json:"id"`
			Name            string `json:"name"`
			Description     string `json:"description"`
			MaxVersion      string `json:"max_version"`
			NewestVersion   string `json:"newest_version"`
			Downloads       int64  `json:"downloads"`
			RecentDownloads int64  `json:"recent_downloads"`
			Homepage        string `json:"homepage"`
			Documentation   string `json:"documentation"`
			Repository      string `json:"repository"`
			UpdatedAt       string `json:"updated_at"`
			License         string `json:"license"`
		} `json:"crates"`
	}
	if err := decodeJSONObject(resp.Body, &payload); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "invalid crates.io search JSON: " + err.Error(), Duration: dur}
	}
	if len(payload.Crates) == 0 {
		return engine.Response{Status: engine.StatusEmpty, Duration: dur}
	}

	hits := make([]engine.RawHit, 0, min(len(payload.Crates), maxRes))
	for _, cr := range payload.Crates {
		if len(hits) >= maxRes {
			break
		}
		name := cr.Name
		if name == "" {
			name = cr.ID
		}
		if name == "" {
			continue
		}
		ver := cr.MaxVersion
		if ver == "" {
			ver = cr.NewestVersion
		}
		snippet := collapseWhitespace(cr.Description)
		if ver != "" {
			if snippet != "" {
				snippet += " — "
			}
			snippet += "v" + ver
		}
		hits = append(hits, engine.RawHit{
			URL:         "https://crates.io/crates/" + url.PathEscape(name),
			Title:       name,
			Snippet:     truncateText(snippet, q.MaxSnippetChars),
			PublishedAt: cr.UpdatedAt,
			Vertical:    engine.VerticalPackages,
			License:     cr.License,
			Attribution: "crates.io",
			Structured: map[string]any{
				"ecosystem":     "cargo",
				"version":       ver,
				"downloads":     cr.Downloads,
				"documentation": cleanHTTPURL(cr.Documentation),
				"repository":    cleanRepoURL(cr.Repository),
				"homepage":      cleanHTTPURL(cr.Homepage),
			},
		})
	}
	if len(hits) == 0 {
		return engine.Response{Status: engine.StatusParseDrift, Reason: "crates.io search results missing crate names", Duration: dur}
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, Duration: dur}
}

// Lookup resolves a crate via the sparse index first and enriches metadata from crates.io/api/v1/crates/{name}.
func (c *Crates) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	start := time.Now()
	if req.Kind != engine.LookupKindPackage {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "crates supports package lookup only")
	}
	if req.Ecosystem != "" && req.Ecosystem != "cargo" {
		return engine.LookupResult{}, serr.New(serr.CodeInvalidRequest, "crates lookup requires ecosystem cargo")
	}

	indexPath, crateName, err := cratesSparseIndexPath(req.Target)
	if err != nil {
		return engine.LookupResult{}, err
	}

	ctx, cancel := withRequestTimeout(ctx, req.TimeoutMs)
	defer cancel()

	indexURL := "https://" + cratesIndexHost + "/" + indexPath
	resp, status, reason, _ := doGet(ctx, c.base.doer, indexURL, []string{cratesIndexHost}, c.base.defaultHeaders("text/plain"), 0, false)
	if status != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindPackage, crateName, c.ID(), reason, start), nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return lookupNotFound(engine.LookupKindPackage, crateName, c.ID(), "Crate not found in crates.io sparse index", start), nil
	}
	if st, _, r := classifyHTTPStatus(resp); st != engine.StatusOK {
		return lookupUnavailable(engine.LookupKindPackage, crateName, c.ID(), r, start), nil
	}

	latest, err := parseCratesSparseIndex(resp.Body)
	if err != nil {
		return lookupUnavailable(engine.LookupKindPackage, crateName, c.ID(), "invalid sparse index NDJSON: "+err.Error(), start), nil
	}

	name := latest.Name
	if name == "" {
		name = crateName
	}
	canonical := "https://crates.io/crates/" + url.PathEscape(name)
	meta := map[string]any{
		"ecosystem": "cargo",
		"version":   latest.Vers,
		"yanked":    latest.Yanked,
	}
	if latest.RustVersion != "" {
		meta["rustVersion"] = latest.RustVersion
	}

	var desc, lic string
	seen := make(map[string]struct{})
	var links []engine.LookupLink
	links = appendUniqueLink(links, seen, "crates.io", canonical)

	// Non-fatal enrichment from crates.io API.
	apiURL := fmt.Sprintf("https://%s/api/v1/crates/%s", cratesAPIHost, url.PathEscape(name))
	if apiResp, apiStatus, _, _ := doGet(ctx, c.base.doer, apiURL, []string{cratesAPIHost}, c.base.defaultHeaders("application/json"), 0, false); apiStatus == engine.StatusOK && apiResp.StatusCode == http.StatusOK {
		var apiDoc struct {
			Crate struct {
				Description   string `json:"description"`
				Documentation string `json:"documentation"`
				Repository    string `json:"repository"`
				Homepage      string `json:"homepage"`
				Downloads     int64  `json:"downloads"`
			} `json:"crate"`
			Versions []struct {
				Num     string `json:"num"`
				License string `json:"license"`
			} `json:"versions"`
		}
		if json.Unmarshal(apiResp.Body, &apiDoc) == nil {
			desc = apiDoc.Crate.Description
			if apiDoc.Crate.Downloads > 0 {
				meta["downloads"] = apiDoc.Crate.Downloads
			}
			for _, v := range apiDoc.Versions {
				if v.Num == latest.Vers && v.License != "" {
					lic = v.License
					break
				}
			}
			if lic == "" && len(apiDoc.Versions) > 0 {
				lic = apiDoc.Versions[0].License
			}
			links = appendUniqueLink(links, seen, "Documentation", apiDoc.Crate.Documentation)
			links = appendUniqueLink(links, seen, "Homepage", apiDoc.Crate.Homepage)
			if repoURL := cleanRepoURL(apiDoc.Crate.Repository); repoURL != "" {
				if _, ok := seen[repoURL]; !ok {
					seen[repoURL] = struct{}{}
					links = append(links, engine.LookupLink{Label: "Repository", URL: repoURL})
				}
			}
		}
	}
	if lic != "" {
		meta["license"] = lic
	}

	return engine.LookupResult{
		Status:       engine.LookupStatusOK,
		Kind:         engine.LookupKindPackage,
		Target:       name,
		CanonicalURL: canonical,
		Title:        name,
		Summary:      truncateText(desc, req.MaxChars),
		License:      lic,
		Attribution:  "crates.io",
		Links:        links,
		Metadata:     meta,
		SourceEngine: c.ID(),
		DurationMs:   time.Since(start).Milliseconds(),
	}, nil
}

type crateIndexEntry struct {
	Name        string `json:"name"`
	Vers        string `json:"vers"`
	Yanked      bool   `json:"yanked"`
	RustVersion string `json:"rust_version"`
}

func parseCratesSparseIndex(body []byte) (crateIndexEntry, error) {
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	var lastAny, lastActive crateIndexEntry
	var haveAny, haveActive bool
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var entry crateIndexEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			return crateIndexEntry{}, err
		}
		if entry.Vers == "" {
			continue
		}
		lastAny = entry
		haveAny = true
		if !entry.Yanked {
			lastActive = entry
			haveActive = true
		}
	}
	if err := sc.Err(); err != nil {
		return crateIndexEntry{}, err
	}
	if haveActive {
		return lastActive, nil
	}
	if haveAny {
		return lastAny, nil
	}
	return crateIndexEntry{}, fmt.Errorf("no crate versions in sparse index")
}

func cratesSparseIndexPath(raw string) (path string, name string, err error) {
	name = strings.ToLower(strings.TrimSpace(raw))
	if name == "" {
		return "", "", serr.New(serr.CodeInvalidRequest, "crate name is empty")
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '-' && ch != '_' {
			return "", "", serr.New(serr.CodeInvalidRequest, "invalid crate name")
		}
	}
	switch len(name) {
	case 1:
		return "1/" + name, name, nil
	case 2:
		return "2/" + name, name, nil
	case 3:
		return "3/" + name[:1] + "/" + name, name, nil
	default:
		return name[:2] + "/" + name[2:4] + "/" + name, name, nil
	}
}
