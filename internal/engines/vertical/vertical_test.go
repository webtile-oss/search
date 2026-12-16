package vertical_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/engines/vertical"
	"github.com/webtile-oss/search/internal/serr"
)

type stubResponse struct {
	resp engine.HTTPResponse
	err  error
}

type mockDoer struct {
	mu       sync.Mutex
	requests []engine.HTTPRequest
	handler  func(req engine.HTTPRequest) (engine.HTTPResponse, error)
}

func newMockDoer(routes map[string]stubResponse) *mockDoer {
	return &mockDoer{
		handler: func(req engine.HTTPRequest) (engine.HTTPResponse, error) {
			for prefix, out := range routes {
				if strings.HasPrefix(req.URL, prefix) {
					return out.resp, out.err
				}
			}
			return engine.HTTPResponse{StatusCode: http.StatusNotFound, Body: []byte(`{"error":"not found"}`)}, nil
		},
	}
}

func (m *mockDoer) Do(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	h := m.handler
	m.mu.Unlock()
	return h(req)
}

func (m *mockDoer) Requests() []engine.HTTPRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]engine.HTTPRequest, len(m.requests))
	copy(out, m.requests)
	return out
}

func baseTestConfig() config.Config {
	cfg := config.Default()
	cfg.ContactEmail = "ops@example.com"
	return cfg
}

func TestRegisterAllDeterministicAndInvariants(t *testing.T) {
	t.Parallel()
	doer := newMockDoer(nil)
	engines := vertical.RegisterAll(doer, config.Default())
	wantIDs := []string{
		"github", "npm", "pypi", "crates", "gopkg",
		"openalex", "arxiv", "crossref",
		"hn", "stackexchange", "wikipedia", "gdelt", "llms_txt",
	}
	if len(engines) != len(wantIDs) {
		t.Fatalf("RegisterAll returned %d engines, want %d", len(engines), len(wantIDs))
	}
	for i, eng := range engines {
		if eng.ID() != wantIDs[i] {
			t.Errorf("engine[%d].ID() = %q, want %q", i, eng.ID(), wantIDs[i])
		}
		if eng.Tier() != engine.TierA {
			t.Errorf("%s Tier() = %q, want %q", eng.ID(), eng.Tier(), engine.TierA)
		}
		if eng.RequiresKey() {
			t.Errorf("%s RequiresKey() = true, want false for Tier A", eng.ID())
		}
		if eng.ID() == "gdelt" && eng.Enabled() {
			t.Errorf("gdelt should be disabled by default")
		}
		if eng.ID() == "wikipedia" {
			verts := eng.Verticals()
			if len(verts) != 1 || verts[0] != engine.VerticalReference {
				t.Errorf("wikipedia verticals = %v, want [reference] only", verts)
			}
		}
		if (eng.ID() == "pypi" || eng.ID() == "llms_txt") && eng.SupportsSearch() {
			t.Errorf("%s SupportsSearch() = true, want false", eng.ID())
		}
	}
}

func TestGitHubSearchAndLookup(t *testing.T) {
	t.Parallel()
	routes := map[string]stubResponse{
		"https://api.github.com/search/repositories": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"items": [{
						"full_name": "webtile-oss/search",
						"html_url": "https://github.com/webtile-oss/search",
						"description": "Single-binary search engine",
						"language": "Go",
						"stargazers_count": 420,
						"forks_count": 19,
						"open_issues_count": 3,
						"default_branch": "main",
						"topics": ["search", "mcp"],
						"pushed_at": "2026-12-01T10:00:00Z",
						"license": {"spdx_id": "MIT", "name": "MIT License"}
					}]
				}`),
			},
		},
		"https://api.github.com/search/issues": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"items": [{
						"html_url": "https://github.com/golang/go/issues/12345",
						"repository_url": "https://api.github.com/repos/golang/go",
						"number": 12345,
						"title": "runtime: nil pointer panic in scheduler",
						"body": "Crash details when goroutine parks.",
						"state": "open",
						"comments": 7,
						"updated_at": "2026-12-05T12:00:00Z"
					}]
				}`),
			},
		},
		"https://api.github.com/repos/webtile-oss/search": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"full_name": "webtile-oss/search",
					"html_url": "https://github.com/webtile-oss/search",
					"description": "Single-binary search engine",
					"homepage": "https://webtile.sh/search/",
					"language": "Go",
					"stargazers_count": 420,
					"forks_count": 19,
					"open_issues_count": 3,
					"default_branch": "main",
					"topics": ["search", "mcp"],
					"license": {"spdx_id": "MIT"}
				}`),
			},
		},
	}

	// Unauthenticated policy + repository search.
	doer := newMockDoer(routes)
	gh := vertical.NewGitHub(doer, baseTestConfig())
	if pol := gh.RatePolicy(); pol.MaxConcurrency != 1 || pol.Burst != 2 {
		t.Fatalf("unexpected unauth GitHub rate policy: %+v", pol)
	}
	res := gh.Search(context.Background(), engine.Query{Query: "webtile search go", MaxResults: 5})
	if res.Status != engine.StatusOK || len(res.Hits) != 1 {
		t.Fatalf("repo search failed: %+v", res)
	}
	if res.Hits[0].License != "MIT" || res.Hits[0].Vertical != engine.VerticalCode {
		t.Errorf("unexpected hit metadata: %+v", res.Hits[0])
	}
	reqs := doer.Requests()
	if len(reqs) != 1 || reqs[0].NoRedirects {
		t.Errorf("unauth request should not enforce NoRedirects or miss request: %+v", reqs)
	}
	if ua := reqs[0].Headers.Get("User-Agent"); !strings.Contains(ua, "ops@example.com") {
		t.Errorf("User-Agent missing contact email: %q", ua)
	}
	if reqs[0].Headers.Get("Authorization") != "" {
		t.Errorf("unexpected Authorization header on unauth request")
	}

	// Issue/error query routes to /search/issues, never /search/code.
	issueRes := gh.Search(context.Background(), engine.Query{Query: "nil pointer panic go", MaxResults: 5})
	if issueRes.Status != engine.StatusOK || len(issueRes.Hits) != 1 {
		t.Fatalf("issue search failed: %+v", issueRes)
	}
	if !strings.Contains(issueRes.Hits[0].Title, "[golang/go#12345]") {
		t.Errorf("unexpected issue title: %q", issueRes.Hits[0].Title)
	}
	for _, r := range doer.Requests() {
		if strings.Contains(r.URL, "/search/code") {
			t.Fatalf("GitHub engine must never hit /search/code: %s", r.URL)
		}
		if len(r.AllowedHosts) != 1 || r.AllowedHosts[0] != "api.github.com" {
			t.Errorf("bad AllowedHosts: %v", r.AllowedHosts)
		}
	}

	// Authenticated policy + NoRedirects + Lookup.
	authCfg := baseTestConfig()
	authCfg.Credentials.GitHubToken = "ghp_test_value_not_real"
	authCfg.Credentials.Sources = map[string]string{"github": "credentials.toml"}
	authDoer := newMockDoer(routes)
	authGH := vertical.NewGitHub(authDoer, authCfg)
	if !authGH.KeyConfigured() || authGH.KeySource() != "credentials.toml" {
		t.Errorf("expected KeyConfigured=true, KeySource=credentials.toml")
	}
	if pol := authGH.RatePolicy(); pol.MaxConcurrency != 2 || pol.RequestsPerSecond != 0.5 || pol.Burst != 5 {
		t.Errorf("unexpected auth rate policy: %+v", pol)
	}
	lookupRes, err := authGH.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindRepo, Target: "webtile-oss/search"})
	if err != nil {
		t.Fatalf("Lookup returned err: %v", err)
	}
	if lookupRes.Status != engine.LookupStatusOK || lookupRes.License != "MIT" || lookupRes.Title != "webtile-oss/search" {
		t.Errorf("unexpected repo lookup: %+v", lookupRes)
	}
	authReqs := authDoer.Requests()
	if !authReqs[0].NoRedirects || authReqs[0].Headers.Get("Authorization") != "Bearer ghp_test_value_not_real" {
		t.Errorf("auth lookup missing Bearer or NoRedirects: %+v", authReqs[0])
	}

	// Not found + invalid target.
	nf, err := authGH.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindRepo, Target: "missing/repo"})
	if err != nil || nf.Status != engine.LookupStatusNotFound {
		t.Errorf("expected not_found, got %+v err=%v", nf, err)
	}
	if _, err := authGH.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindRepo, Target: "invalid"}); err == nil {
		t.Errorf("expected error for invalid owner/repo target")
	}
}

func TestNPMSearchAndLookup(t *testing.T) {
	t.Parallel()
	routes := map[string]stubResponse{
		"https://registry.npmjs.org/-/v1/search": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"objects": [{
						"package": {
							"name": "@modelcontextprotocol/sdk",
							"version": "1.9.0",
							"description": "MCP TypeScript SDK",
							"date": "2026-11-10T00:00:00Z",
							"license": "MIT",
							"links": {
								"npm": "https://www.npmjs.com/package/@modelcontextprotocol/sdk",
								"homepage": "https://modelcontextprotocol.io",
								"repository": "git+https://github.com/modelcontextprotocol/typescript-sdk.git"
							}
						}
					}]
				}`),
			},
		},
		"https://registry.npmjs.org/@modelcontextprotocol%2Fsdk": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"name": "@modelcontextprotocol/sdk",
					"dist-tags": {"latest": "1.9.0"},
					"versions": {
						"1.9.0": {
							"version": "1.9.0",
							"description": "MCP TypeScript SDK",
							"license": {"type": "MIT"},
							"homepage": "https://modelcontextprotocol.io",
							"repository": {"type": "git", "url": "git+https://github.com/modelcontextprotocol/typescript-sdk.git"}
						}
					}
				}`),
			},
		},
		"https://api.npmjs.org/downloads/point/last-week/@modelcontextprotocol%2Fsdk": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"downloads": 987654}`),
			},
		},
	}

	doer := newMockDoer(routes)
	npm := vertical.NewNPM(doer, baseTestConfig())
	sr := npm.Search(context.Background(), engine.Query{Query: "mcp sdk"})
	if sr.Status != engine.StatusOK || len(sr.Hits) != 1 || sr.Hits[0].License != "MIT" {
		t.Fatalf("npm search failed: %+v", sr)
	}

	lr, err := npm.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPackage, Ecosystem: "npm", Target: "@modelcontextprotocol/sdk"})
	if err != nil {
		t.Fatalf("npm lookup error: %v", err)
	}
	if lr.Status != engine.LookupStatusOK || lr.Metadata["version"] != "1.9.0" || lr.Metadata["weeklyDownloads"] != int64(987654) {
		t.Errorf("unexpected npm lookup result: %+v", lr)
	}
	if lr.License != "MIT" {
		t.Errorf("unexpected npm license: %q", lr.License)
	}

	// Non-fatal downloads endpoint failure still succeeds.
	delete(routes, "https://api.npmjs.org/downloads/point/last-week/@modelcontextprotocol%2Fsdk")
	lr2, err := npm.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPackage, Ecosystem: "npm", Target: "@modelcontextprotocol/sdk"})
	if err != nil || lr2.Status != engine.LookupStatusOK {
		t.Errorf("expected npm lookup to succeed when downloads fails: %+v err=%v", lr2, err)
	}
}

func TestPyPISearchDisabledAndLookup(t *testing.T) {
	t.Parallel()
	doer := newMockDoer(map[string]stubResponse{
		"https://pypi.org/pypi/httpx/json": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"info": {
						"name": "httpx",
						"version": "0.28.1",
						"summary": "The next generation HTTP client.",
						"license_expression": "BSD-3-Clause",
						"package_url": "https://pypi.org/project/httpx/",
						"requires_python": ">=3.8",
						"project_urls": {
							"Documentation": "https://www.python-httpx.org/",
							"Source": "https://github.com/encode/httpx"
						}
					}
				}`),
			},
		},
	})
	pypi := vertical.NewPyPI(doer, baseTestConfig())
	sr := pypi.Search(context.Background(), engine.Query{Query: "httpx"})
	if sr.Status != engine.StatusDisabled || !strings.Contains(sr.Reason, "exact-name lookup only") {
		t.Fatalf("unexpected pypi search response: %+v", sr)
	}
	if len(doer.Requests()) != 0 {
		t.Errorf("pypi search must make 0 HTTP calls")
	}

	lr, err := pypi.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPackage, Ecosystem: "pypi", Target: "httpx"})
	if err != nil || lr.Status != engine.LookupStatusOK || lr.License != "BSD-3-Clause" {
		t.Fatalf("pypi lookup failed: %+v err=%v", lr, err)
	}
	if lr.Metadata["requiresPython"] != ">=3.8" || len(lr.Links) < 2 {
		t.Errorf("unexpected pypi metadata/links: %+v", lr)
	}

	nf, err := pypi.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPackage, Ecosystem: "pypi", Target: "does-not-exist"})
	if err != nil || nf.Status != engine.LookupStatusNotFound {
		t.Errorf("expected not_found, got %+v err=%v", nf, err)
	}
}

func TestCratesSearchAndSparseLookup(t *testing.T) {
	t.Parallel()
	routes := map[string]stubResponse{
		"https://crates.io/api/v1/crates?": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"crates": [{
						"id": "serde",
						"name": "serde",
						"description": "A generic serialization/deserialization framework",
						"max_version": "1.0.215",
						"downloads": 400000000,
						"documentation": "https://docs.rs/serde",
						"repository": "https://github.com/serde-rs/serde"
					}]
				}`),
			},
		},
		// Sparse index path tests for lengths 1, 2, 3, >=4.
		"https://index.crates.io/1/a": {
			resp: engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"name":"a","vers":"0.1.0","yanked":false}` + "\n")},
		},
		"https://index.crates.io/2/io": {
			resp: engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"name":"io","vers":"0.2.0","yanked":false}` + "\n")},
		},
		"https://index.crates.io/3/f/foo": {
			resp: engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"name":"foo","vers":"0.3.0","yanked":false}` + "\n")},
		},
		"https://index.crates.io/se/rd/serde": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(strings.Join([]string{
					`{"name":"serde","vers":"1.0.214","yanked":false,"rust_version":"1.56"}`,
					`{"name":"serde","vers":"1.0.215","yanked":false,"rust_version":"1.56"}`,
					`{"name":"serde","vers":"1.0.216","yanked":true}`,
				}, "\n")),
			},
		},
		"https://crates.io/api/v1/crates/serde": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"crate": {
						"description": "A generic serialization/deserialization framework",
						"documentation": "https://docs.rs/serde",
						"repository": "https://github.com/serde-rs/serde",
						"homepage": "https://serde.rs",
						"downloads": 400000000
					},
					"versions": [{"num": "1.0.215", "license": "MIT OR Apache-2.0"}]
				}`),
			},
		},
	}

	doer := newMockDoer(routes)
	cr := vertical.NewCrates(doer, baseTestConfig())
	if pol := cr.RatePolicy(); pol.MaxConcurrency != 1 || pol.RequestsPerSecond != 1.0 || pol.Burst != 1 {
		t.Errorf("unexpected crates rate policy: %+v", pol)
	}
	sr := cr.Search(context.Background(), engine.Query{Query: "serde"})
	if sr.Status != engine.StatusOK || len(sr.Hits) != 1 || sr.Hits[0].Title != "serde" {
		t.Fatalf("crates search failed: %+v", sr)
	}

	for _, target := range []struct {
		name string
		vers string
	}{
		{"a", "0.1.0"},
		{"io", "0.2.0"},
		{"Foo", "0.3.0"},
		{"serde", "1.0.215"},
	} {
		lr, err := cr.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPackage, Ecosystem: "cargo", Target: target.name})
		if err != nil || lr.Status != engine.LookupStatusOK {
			t.Fatalf("crates lookup %q failed: %+v err=%v", target.name, lr, err)
		}
		if lr.Metadata["version"] != target.vers {
			t.Errorf("crate %q version = %v, want %q", target.name, lr.Metadata["version"], target.vers)
		}
		if target.name == "serde" && lr.License != "MIT OR Apache-2.0" {
			t.Errorf("serde license = %q, want MIT OR Apache-2.0", lr.License)
		}
	}
}

func TestGoPkgSearchLookupAndProxyFallback(t *testing.T) {
	t.Parallel()
	routes := map[string]stubResponse{
		"https://pkg.go.dev/v1beta/search": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"results": [{
						"package_path": "golang.org/x/sync/errgroup",
						"module_path": "golang.org/x/sync",
						"synopsis": "Package errgroup provides synchronization for groups of goroutines.",
						"version": "v0.10.0",
						"license": "BSD-3-Clause"
					}]
				}`),
			},
		},
		"https://pkg.go.dev/v1beta/package/golang.org/x/sync": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"package_path": "golang.org/x/sync",
					"synopsis": "Go concurrency primitives",
					"version": "v0.10.0",
					"license": "BSD-3-Clause"
				}`),
			},
		},
		"https://proxy.golang.org/github.com/!burnt!sushi/toml/@latest": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"Version":"v1.4.0","Time":"2026-05-01T00:00:00Z"}`),
			},
		},
	}

	doer := newMockDoer(routes)
	gp := vertical.NewGoPkg(doer, baseTestConfig())
	sr := gp.Search(context.Background(), engine.Query{Query: "errgroup"})
	if sr.Status != engine.StatusOK || len(sr.Hits) != 1 || sr.Hits[0].License != "BSD-3-Clause" {
		t.Fatalf("gopkg search failed: %+v", sr)
	}

	lr, err := gp.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPackage, Ecosystem: "go", Target: "golang.org/x/sync"})
	if err != nil || lr.Status != engine.LookupStatusOK || lr.Metadata["version"] != "v0.10.0" {
		t.Fatalf("gopkg primary lookup failed: %+v err=%v", lr, err)
	}

	// Fallback with uppercase escaping to proxy.golang.org/@latest.
	lr2, err := gp.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPackage, Ecosystem: "go", Target: "github.com/BurntSushi/toml"})
	if err != nil || lr2.Status != engine.LookupStatusOK || lr2.Metadata["version"] != "v1.4.0" {
		t.Fatalf("gopkg proxy fallback failed: %+v err=%v", lr2, err)
	}
}

func TestOpenAlexSearchAndLookup(t *testing.T) {
	t.Parallel()
	routes := map[string]stubResponse{
		"https://api.openalex.org/works?": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"results": [{
						"id": "https://openalex.org/W2741809807",
						"doi": "https://doi.org/10.1038/nature12373",
						"title": "Quantum search algorithms",
						"publication_year": 2025,
						"publication_date": "2025-05-01",
						"cited_by_count": 42,
						"abstract_inverted_index": {"Quantum": [0], "search": [1], "works.": [2]},
						"authorships": [{"author": {"display_name": "Ada Lovelace"}}]
					}]
				}`),
			},
		},
		"https://api.openalex.org/works/https://doi.org/10.1038/nature12373": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"id": "https://openalex.org/W2741809807",
					"doi": "https://doi.org/10.1038/nature12373",
					"title": "Quantum search algorithms",
					"publication_year": 2025,
					"publication_date": "2025-05-01",
					"cited_by_count": 42,
					"abstract_inverted_index": {"We": [0], "present": [1], "results.": [2]},
					"authorships": [{"author": {"display_name": "Ada Lovelace"}}]
				}`),
			},
		},
		"https://api.openalex.org/works/W2741809807": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"id": "https://openalex.org/W2741809807",
					"title": "Quantum search algorithms",
					"abstract_inverted_index": {"OpenAlex": [0], "singleton": [1], "lookup.": [2]}
				}`),
			},
		},
	}

	cfg := baseTestConfig()
	cfg.Credentials.OpenAlexAPIKey = "oa_key_123"
	doer := newMockDoer(routes)
	oa := vertical.NewOpenAlex(doer, cfg)
	sr := oa.Search(context.Background(), engine.Query{Query: "quantum search"})
	if sr.Status != engine.StatusOK || len(sr.Hits) != 1 || sr.Hits[0].License != "CC0-1.0" {
		t.Fatalf("openalex search failed: %+v", sr)
	}
	if sr.Hits[0].Snippet != "Quantum search works." {
		t.Errorf("unexpected reconstructed abstract snippet: %q", sr.Hits[0].Snippet)
	}
	reqURL := doer.Requests()[0].URL
	if !strings.Contains(reqURL, "mailto=ops%40example.com") || !strings.Contains(reqURL, "api_key=oa_key_123") {
		t.Errorf("expected mailto and api_key in search URL, got %s", reqURL)
	}

	lrDOI, err := oa.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPaper, Target: "10.1038/nature12373"})
	if err != nil || lrDOI.Status != engine.LookupStatusOK || lrDOI.Summary != "We present results." {
		t.Fatalf("openalex DOI lookup failed: %+v err=%v", lrDOI, err)
	}
	lrID, err := oa.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPaper, Target: "W2741809807"})
	if err != nil || lrID.Status != engine.LookupStatusOK || lrID.Summary != "OpenAlex singleton lookup." {
		t.Fatalf("openalex W-id lookup failed: %+v err=%v", lrID, err)
	}
}

func TestArXivSearchAndLookup(t *testing.T) {
	t.Parallel()
	atomXML := `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <id>http://arxiv.org/abs/2301.00001v1</id>
    <updated>2023-01-02T00:00:00Z</updated>
    <published>2023-01-01T00:00:00Z</published>
    <title>Reciprocal Rank Fusion
      in Hybrid Search</title>
    <summary>We evaluate RRF across multiple vertical search APIs.</summary>
    <author><name>Grace Hopper</name></author>
    <link href="http://arxiv.org/abs/2301.00001v1" rel="alternate" type="text/html"/>
    <link title="pdf" href="http://arxiv.org/pdf/2301.00001v1" rel="related" type="application/pdf"/>
    <category term="cs.IR" scheme="http://arxiv.org/schemas/atom"/>
  </entry>
</feed>`

	doer := newMockDoer(map[string]stubResponse{
		"https://export.arxiv.org/api/query": {
			resp: engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(atomXML)},
		},
	})
	ax := vertical.NewArXiv(doer, baseTestConfig())
	if pol := ax.RatePolicy(); pol.MaxConcurrency != 1 || pol.Burst != 1 || pol.RequestsPerSecond > 0.34 {
		t.Errorf("unexpected arXiv rate policy: %+v", pol)
	}
	sr := ax.Search(context.Background(), engine.Query{Query: "reciprocal rank fusion"})
	if sr.Status != engine.StatusOK || len(sr.Hits) != 1 {
		t.Fatalf("arxiv search failed: %+v", sr)
	}
	if sr.Hits[0].Title != "Reciprocal Rank Fusion in Hybrid Search" || sr.Hits[0].URL != "https://arxiv.org/abs/2301.00001v1" {
		t.Errorf("unexpected arxiv hit: %+v", sr.Hits[0])
	}

	lr, err := ax.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPaper, Target: "arXiv:2301.00001"})
	if err != nil || lr.Status != engine.LookupStatusOK || len(lr.Links) != 2 {
		t.Fatalf("arxiv lookup failed: %+v err=%v", lr, err)
	}
}

func TestCrossrefRatePolicySearchAndLookup(t *testing.T) {
	t.Parallel()
	routes := map[string]stubResponse{
		"https://api.crossref.org/works?": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"message": {
						"items": [{
							"DOI": "10.1145/123456",
							"URL": "https://doi.org/10.1145/123456",
							"title": ["Deterministic Search Fusion"],
							"abstract": "<jats:p>Clean abstract text.</jats:p>",
							"author": [{"given": "Alan", "family": "Turing"}],
							"published": {"date-parts": [[2025, 11, 2]]},
							"container-title": ["SIGIR"],
							"is-referenced-by-count": 15
						}]
					}
				}`),
			},
		},
		"https://api.crossref.org/works/10.1145/123456": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"message": {
						"DOI": "10.1145/123456",
						"URL": "https://doi.org/10.1145/123456",
						"title": ["Deterministic Search Fusion"],
						"abstract": "<jats:p>Clean abstract text.</jats:p>",
						"author": [{"given": "Alan", "family": "Turing"}],
						"published": {"date-parts": [[2025, 11, 2]]}
					}
				}`),
			},
		},
	}

	// Without ContactEmail: 1 req/s, concurrency 1.
	pubCR := vertical.NewCrossref(newMockDoer(routes), config.Default())
	if pol := pubCR.RatePolicy(); pol.MaxConcurrency != 1 || pol.RequestsPerSecond != 1.0 || pol.Burst != 1 {
		t.Errorf("unexpected Crossref public policy: %+v", pol)
	}

	// With ContactEmail: 3 req/s, concurrency 3.
	doer := newMockDoer(routes)
	politeCR := vertical.NewCrossref(doer, baseTestConfig())
	if pol := politeCR.RatePolicy(); pol.MaxConcurrency != 3 || pol.RequestsPerSecond != 3.0 || pol.Burst != 3 {
		t.Errorf("unexpected Crossref polite policy: %+v", pol)
	}

	sr := politeCR.Search(context.Background(), engine.Query{Query: "search fusion"})
	if sr.Status != engine.StatusOK || len(sr.Hits) != 1 || sr.Hits[0].Snippet != "Clean abstract text." || sr.Hits[0].License != "CC0-1.0" {
		t.Fatalf("crossref search failed: %+v", sr)
	}

	// Exact DOI search hits /works/{doi} directly.
	srDOI := politeCR.Search(context.Background(), engine.Query{Query: "10.1145/123456"})
	if srDOI.Status != engine.StatusOK || len(srDOI.Hits) != 1 {
		t.Fatalf("crossref exact DOI search failed: %+v", srDOI)
	}
	lr, err := politeCR.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPaper, Target: "doi:10.1145/123456"})
	if err != nil || lr.Status != engine.LookupStatusOK || lr.License != "CC0-1.0" {
		t.Fatalf("crossref lookup failed: %+v err=%v", lr, err)
	}
}

func TestHNSearchAndTimeRange(t *testing.T) {
	t.Parallel()
	doer := newMockDoer(map[string]stubResponse{
		"https://hn.algolia.com/api/v1/search": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"hits": [{
						"objectID": "420001",
						"title": "Show HN: Webtile Search",
						"url": "https://webtile.sh/search/",
						"author": "salman",
						"points": 120,
						"num_comments": 34,
						"created_at": "2026-12-01T00:00:00Z"
					}]
				}`),
			},
		},
	})
	hn := vertical.NewHN(doer, baseTestConfig())
	sr := hn.Search(context.Background(), engine.Query{Query: "webtile", TimeRange: engine.TimeRangeWeek, MaxResults: 5})
	if sr.Status != engine.StatusOK || len(sr.Hits) != 1 || sr.Hits[0].Vertical != engine.VerticalDiscussions {
		t.Fatalf("hn search failed: %+v", sr)
	}
	if !strings.Contains(doer.Requests()[0].URL, "numericFilters=created_at_i%3E") {
		t.Errorf("expected numericFilters in HN URL: %s", doer.Requests()[0].URL)
	}
}

func TestStackExchangeSearchAndBackoff(t *testing.T) {
	t.Parallel()
	doer := newMockDoer(map[string]stubResponse{
		"https://api.stackexchange.com/2.3/search/advanced": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"items": [{
						"title": "Go &amp; context cancellation best practices",
						"link": "https://stackoverflow.com/questions/123/go-context",
						"score": 88,
						"answer_count": 4,
						"is_answered": true,
						"tags": ["go", "context"],
						"last_activity_date": 1764547200
					}],
					"backoff": 12
				}`),
			},
		},
	})
	cfg := baseTestConfig()
	cfg.Credentials.StackAppsKey = "stack_public_key"
	se := vertical.NewStackExchange(doer, cfg)
	sr := se.Search(context.Background(), engine.Query{Query: "go context"})
	if sr.Status != engine.StatusOK || len(sr.Hits) != 1 {
		t.Fatalf("stackexchange search failed: %+v", sr)
	}
	if sr.Hits[0].Title != "Go & context cancellation best practices" || sr.Hits[0].License != "CC-BY-SA-4.0" {
		t.Errorf("unexpected stackexchange hit: %+v", sr.Hits[0])
	}
	if sr.RetryAfter != 12*time.Second {
		t.Errorf("RetryAfter = %v, want 12s from JSON backoff", sr.RetryAfter)
	}
	if !strings.Contains(doer.Requests()[0].URL, "key=stack_public_key") {
		t.Errorf("expected key param in stackexchange URL: %s", doer.Requests()[0].URL)
	}
}

func TestWikipediaSearchAndLookup(t *testing.T) {
	t.Parallel()
	doer := newMockDoer(map[string]stubResponse{
		"https://en.wikipedia.org/w/api.php": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"query": {
						"search": [{
							"title": "Happy Eyeballs",
							"pageid": 36000,
							"snippet": "<span class=\"searchmatch\">Happy</span> <span class=\"searchmatch\">Eyeballs</span> is an algorithm.",
							"timestamp": "2026-10-10T00:00:00Z",
							"wordcount": 1200
						}]
					}
				}`),
			},
		},
		"https://en.wikipedia.org/api/rest_v1/page/summary/Happy_Eyeballs": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"type": "standard",
					"title": "Happy Eyeballs",
					"description": "Dual-stack connection algorithm",
					"extract": "Happy Eyeballs (RFC 8305) races IPv6 and IPv4 connections.",
					"pageid": 36000,
					"content_urls": {"desktop": {"page": "https://en.wikipedia.org/wiki/Happy_Eyeballs"}}
				}`),
			},
		},
	})
	wiki := vertical.NewWikipedia(doer, baseTestConfig())
	if pol := wiki.RatePolicy(); pol.MaxConcurrency != 3 || pol.RequestsPerSecond != 3.0 {
		t.Errorf("unexpected wikipedia rate policy: %+v", pol)
	}
	sr := wiki.Search(context.Background(), engine.Query{Query: "Happy Eyeballs"})
	if sr.Status != engine.StatusOK || len(sr.Hits) != 1 {
		t.Fatalf("wikipedia search failed: %+v", sr)
	}
	if sr.Hits[0].Snippet != "Happy Eyeballs is an algorithm." || sr.Hits[0].Vertical != engine.VerticalReference {
		t.Errorf("unexpected wikipedia hit: %+v", sr.Hits[0])
	}

	lr, err := wiki.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindWiki, Target: "Happy Eyeballs"})
	if err != nil || lr.Status != engine.LookupStatusOK || lr.License != "CC-BY-SA-4.0" {
		t.Fatalf("wikipedia lookup failed: %+v err=%v", lr, err)
	}
}

func TestGDELTSearchAndDefaultDisabled(t *testing.T) {
	t.Parallel()
	doer := newMockDoer(map[string]stubResponse{
		"https://api.gdeltproject.org/api/v2/doc/doc": {
			resp: engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{
					"articles": [{
						"url": "https://news.example.com/story",
						"title": "Open search standards advance",
						"seendate": "20261208T143000Z",
						"domain": "news.example.com",
						"language": "English",
						"sourcecountry": "United States"
					}]
				}`),
			},
		},
	})

	cfg := baseTestConfig()
	if vertical.NewGDELT(doer, cfg).Enabled() {
		t.Fatal("gdelt must be disabled when EnableGDELT=false")
	}
	cfg.EnableGDELT = true
	gd := vertical.NewGDELT(doer, cfg)
	if !gd.Enabled() {
		t.Fatal("gdelt must be enabled when EnableGDELT=true")
	}
	if pol := gd.RatePolicy(); pol.MaxConcurrency != 1 || pol.RequestsPerSecond != 0.2 || pol.Burst != 1 || pol.FailureThreshold != 2 || pol.TimeoutOpenCooldown != 5*time.Minute {
		t.Errorf("unexpected gdelt rate policy: %+v", pol)
	}
	sr := gd.Search(context.Background(), engine.Query{Query: "open search", TimeRange: engine.TimeRangeDay})
	if sr.Status != engine.StatusOK || len(sr.Hits) != 1 {
		t.Fatalf("gdelt search failed: %+v", sr)
	}
	if sr.Hits[0].PublishedAt != "2026-12-08T14:30:00Z" || sr.Hits[0].Vertical != engine.VerticalNews {
		t.Errorf("unexpected gdelt hit: %+v", sr.Hits[0])
	}

	// Verify GDELT tightens an 8s parent deadline down to <=3s and honors smaller q.TimeoutMs.
	var remaining time.Duration
	deadlineDoer := ctxFuncDoer(func(ctx context.Context, _ engine.HTTPRequest) (engine.HTTPResponse, error) {
		dl, ok := ctx.Deadline()
		if !ok {
			t.Fatal("expected deadline on GDELT request context")
		}
		remaining = time.Until(dl)
		return engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"articles":[]}`)}, nil
	})
	gdTimed := vertical.NewGDELT(deadlineDoer, cfg)
	parentCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_ = gdTimed.Search(parentCtx, engine.Query{Query: "open search", TimeoutMs: 8000})
	if remaining > 3100*time.Millisecond || remaining <= 0 {
		t.Fatalf("GDELT deadline remaining = %v, want <= 3s cap", remaining)
	}
	_ = gdTimed.Search(parentCtx, engine.Query{Query: "open search", TimeoutMs: 1200})
	if remaining > 1300*time.Millisecond || remaining <= 0 {
		t.Fatalf("GDELT small TimeoutMs remaining = %v, want <= 1.2s", remaining)
	}
}

type ctxFuncDoer func(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error)

func (f ctxFuncDoer) Do(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
	return f(ctx, req)
}

func TestStatusMappingsAcrossEngines(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		stub       stubResponse
		wantStatus engine.Status
		wantRetry  time.Duration
	}{
		{
			name:       "rate_limited_429",
			stub:       stubResponse{resp: engine.HTTPResponse{StatusCode: http.StatusTooManyRequests, Headers: http.Header{"Retry-After": []string{"45"}}}},
			wantStatus: engine.StatusRateLimited,
			wantRetry:  45 * time.Second,
		},
		{
			name:       "blocked_403",
			stub:       stubResponse{resp: engine.HTTPResponse{StatusCode: http.StatusForbidden}},
			wantStatus: engine.StatusBlocked,
		},
		{
			name:       "timeout_err",
			stub:       stubResponse{err: context.DeadlineExceeded},
			wantStatus: engine.StatusTimeout,
		},
		{
			name:       "ssrf_blocked",
			stub:       stubResponse{err: serr.New(serr.CodeSSRFBlocked, "blocked")},
			wantStatus: engine.StatusBlocked,
		},
		{
			name:       "parse_drift",
			stub:       stubResponse{resp: engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`<html>not json</html>`)}},
			wantStatus: engine.StatusParseDrift,
		},
		{
			name:       "empty",
			stub:       stubResponse{resp: engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"hits":[]}`)}},
			wantStatus: engine.StatusEmpty,
		},
		{
			name:       "error_500",
			stub:       stubResponse{resp: engine.HTTPResponse{StatusCode: http.StatusInternalServerError}},
			wantStatus: engine.StatusError,
		},
		{
			name:       "generic_transport_error",
			stub:       stubResponse{err: errors.New("connection reset")},
			wantStatus: engine.StatusError,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			doer := newMockDoer(map[string]stubResponse{
				"https://hn.algolia.com/": tc.stub,
			})
			hn := vertical.NewHN(doer, baseTestConfig())
			res := hn.Search(context.Background(), engine.Query{Query: "test"})
			if res.Status != tc.wantStatus {
				t.Errorf("Status = %q, want %q (reason=%q)", res.Status, tc.wantStatus, res.Reason)
			}
			if tc.wantRetry > 0 && res.RetryAfter != tc.wantRetry {
				t.Errorf("RetryAfter = %v, want %v", res.RetryAfter, tc.wantRetry)
			}
		})
	}
}

func TestExactDOIArXivEcoPrefixesDotRejectionAndSecretRedaction(t *testing.T) {
	t.Parallel()

	// 1. arXiv Search with exact ID sends id_list=.
	var arxivURL string
	ax := vertical.NewArXiv(&mockDoer{handler: func(req engine.HTTPRequest) (engine.HTTPResponse, error) {
		arxivURL = req.URL
		return engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`<?xml version="1.0"?><feed xmlns="http://www.w3.org/2005/Atom"></feed>`)}, nil
	}}, baseTestConfig())
	ax.Search(context.Background(), engine.Query{Query: "arXiv:2401.12345v2"})
	if !strings.Contains(arxivURL, "id_list=2401.12345v2") || strings.Contains(arxivURL, "search_query=") {
		t.Fatalf("arXiv exact ID search URL = %q, want id_list=2401.12345v2", arxivURL)
	}

	// 2. OpenAlex Search with exact DOI hits free singleton endpoint and returns StatusEmpty on 404.
	var oaURL string
	oaStatus := http.StatusOK
	oa := vertical.NewOpenAlex(&mockDoer{handler: func(req engine.HTTPRequest) (engine.HTTPResponse, error) {
		oaURL = req.URL
		if oaStatus == http.StatusNotFound {
			return engine.HTTPResponse{StatusCode: http.StatusNotFound}, nil
		}
		return engine.HTTPResponse{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"https://openalex.org/W1","doi":"https://doi.org/10.1038/nature12373","title":"Paper"}`),
		}, nil
	}}, baseTestConfig())
	srOA := oa.Search(context.Background(), engine.Query{Query: "doi:10.1038/nature12373"})
	if srOA.Status != engine.StatusOK || len(srOA.Hits) != 1 || !strings.Contains(oaURL, "/works/https://doi.org/10.1038/nature12373") {
		t.Fatalf("OpenAlex DOI search = %+v url=%q", srOA, oaURL)
	}
	oaStatus = http.StatusNotFound
	if srOA404 := oa.Search(context.Background(), engine.Query{Query: "10.1038/nature12373"}); srOA404.Status != engine.StatusEmpty {
		t.Fatalf("OpenAlex DOI 404 status = %q, want empty", srOA404.Status)
	}

	// 3. Ecosystem prefixes stripped in npm/crates/gopkg Search.
	var seenNPM, seenCrates, seenGo string
	npm := vertical.NewNPM(&mockDoer{handler: func(req engine.HTTPRequest) (engine.HTTPResponse, error) {
		seenNPM = req.URL
		return engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"objects":[]}`)}, nil
	}}, baseTestConfig())
	npm.Search(context.Background(), engine.Query{Query: "npm:zod"})
	if u, _ := url.Parse(seenNPM); u.Query().Get("text") != "zod" {
		t.Fatalf("npm stripped query = %q, want zod", u.Query().Get("text"))
	}

	cr := vertical.NewCrates(&mockDoer{handler: func(req engine.HTTPRequest) (engine.HTTPResponse, error) {
		seenCrates = req.URL
		return engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"crates":[]}`)}, nil
	}}, baseTestConfig())
	cr.Search(context.Background(), engine.Query{Query: "cargo:serde"})
	if u, _ := url.Parse(seenCrates); u.Query().Get("q") != "serde" {
		t.Fatalf("crates stripped query = %q, want serde", u.Query().Get("q"))
	}

	gp := vertical.NewGoPkg(&mockDoer{handler: func(req engine.HTTPRequest) (engine.HTTPResponse, error) {
		seenGo = req.URL
		return engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"results":[]}`)}, nil
	}}, baseTestConfig())
	gp.Search(context.Background(), engine.Query{Query: "go:golang.org/x/net"})
	if u, _ := url.Parse(seenGo); u.Query().Get("q") != "golang.org/x/net" {
		t.Fatalf("gopkg stripped query = %q, want golang.org/x/net", u.Query().Get("q"))
	}

	// 4. Reject "." and ".." in npm.Lookup and pypi.Lookup with CodeInvalidRequest.
	py := vertical.NewPyPI(newMockDoer(nil), baseTestConfig())
	for _, badTarget := range []string{".", "..", "@scope/.."} {
		_, err := npm.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPackage, Ecosystem: "npm", Target: badTarget})
		if code, ok := serr.CodeOf(err); !ok || code != serr.CodeInvalidRequest {
			t.Fatalf("npm.Lookup(%q) err = %v, want INVALID_REQUEST", badTarget, err)
		}
	}
	for _, badTarget := range []string{".", ".."} {
		_, err := py.Lookup(context.Background(), engine.LookupRequest{Kind: engine.LookupKindPackage, Ecosystem: "pypi", Target: badTarget})
		if code, ok := serr.CodeOf(err); !ok || code != serr.CodeInvalidRequest {
			t.Fatalf("pypi.Lookup(%q) err = %v, want INVALID_REQUEST", badTarget, err)
		}
	}

	// 5. OpenAlex (api_key=...) and StackExchange (key=...) transport errors NEVER leak secrets in Reason.
	cfgSec := baseTestConfig()
	cfgSec.Credentials.OpenAlexAPIKey = "oa-secret-999"
	cfgSec.Credentials.StackAppsKey = "se-secret-888"
	oaSec := vertical.NewOpenAlex(&mockDoer{handler: func(req engine.HTTPRequest) (engine.HTTPResponse, error) {
		return engine.HTTPResponse{}, &url.Error{Op: "Get", URL: req.URL, Err: errors.New("dial failed for " + req.URL)}
	}}, cfgSec)
	if r := oaSec.Search(context.Background(), engine.Query{Query: "quantum"}); strings.Contains(r.Reason, "oa-secret-999") {
		t.Fatalf("OpenAlex leaked api_key in Reason: %q", r.Reason)
	}
	seSec := vertical.NewStackExchange(&mockDoer{handler: func(req engine.HTTPRequest) (engine.HTTPResponse, error) {
		return engine.HTTPResponse{}, &url.Error{Op: "Get", URL: req.URL, Err: errors.New("dial failed for " + req.URL)}
	}}, cfgSec)
	if r := seSec.Search(context.Background(), engine.Query{Query: "go"}); strings.Contains(r.Reason, "se-secret-888") {
		t.Fatalf("StackExchange leaked key in Reason: %q", r.Reason)
	}
}
