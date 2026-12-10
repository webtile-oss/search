package byok

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

type fakeDoer struct {
	fn func(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error)
}

func (f *fakeDoer) Do(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
	return f.fn(ctx, req)
}

func TestAllTierCDisabledByDefault(t *testing.T) {
	cfg := config.Default()
	engines := RegisterAll(&fakeDoer{}, cfg)
	if len(engines) != 8 {
		t.Fatalf("len(engines) = %d, want 8", len(engines))
	}
	for _, e := range engines {
		if e.Tier() != engine.TierC {
			t.Fatalf("engine %s tier = %q, want C", e.ID(), e.Tier())
		}
		if e.Enabled() {
			t.Fatalf("engine %s should be disabled by default", e.ID())
		}
		if !e.RequiresKey() {
			t.Fatalf("engine %s should require key/config", e.ID())
		}
		resp := e.Search(context.Background(), engine.Query{Query: "test"})
		if resp.Status != engine.StatusDisabled {
			t.Fatalf("engine %s search status = %q, want disabled", e.ID(), resp.Status)
		}
	}
}

func TestTierCAdaptersAuthAndSecurity(t *testing.T) {
	cfg := config.Default()
	cfg.Credentials = config.Credentials{ //nolint:gosec // Offline unit-test fixture tokens.
		SearXNGURL:     "http://192.168.1.50:8080/",
		KagiAPIKey:     "kagi-secret",
		ExaAPIKey:      "exa-secret",
		TavilyAPIKey:   "tavily-secret",
		BraveAPIKey:    "brave-secret",
		SerperAPIKey:   "serper-secret",
		ParallelAPIKey: "parallel-secret",
		MojeekAPIKey:   "mojeek-secret",
	}

	bodies := map[string]string{
		"192.168.1.50":         `{"results":[{"url":"https://a.example","title":"SX","content":"SearXNG hit","engine":"ddg"}]}`,
		"kagi.com":             `{"data":[{"t":0,"url":"https://b.example","title":"KG","snippet":"Kagi hit"}]}`,
		"api.exa.ai":           `{"results":[{"url":"https://c.example","title":"EX","highlights":["Exa hit"]}]}`,
		"api.tavily.com":       `{"results":[{"url":"https://d.example","title":"TV","content":"Tavily hit"}]}`,
		"api.search.brave.com": `{"web":{"results":[{"url":"https://e.example","title":"BR","description":"Brave hit"}]}}`,
		"google.serper.dev":    `{"organic":[{"link":"https://f.example","title":"SP","snippet":"Serper hit"}]}`,
		"api.parallel.ai":      `{"results":[{"url":"https://g.example","title":"PR","excerpts":["Parallel hit"]}]}`,
		"api.mojeek.com":       `{"response":{"results":[{"url":"https://h.example","title":"MJ","desc":"Mojeek hit"}]}}`,
	}

	var captured []engine.HTTPRequest
	doer := &fakeDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
		captured = append(captured, req)
		for host, body := range bodies {
			if len(req.AllowedHosts) == 1 && req.AllowedHosts[0] == host {
				return engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(body)}, nil
			}
		}
		return engine.HTTPResponse{StatusCode: http.StatusNotFound}, nil
	}}

	engines := RegisterAll(doer, cfg)
	for _, e := range engines {
		if !e.Enabled() {
			t.Fatalf("engine %s should be enabled when configured", e.ID())
		}
		resp := e.Search(context.Background(), engine.Query{
			Query:      "golang search",
			MaxResults: 5,
			TimeRange:  engine.TimeRangeWeek,
			SafeSearch: engine.SafeSearchStrict,
		})
		if resp.Status != engine.StatusOK || len(resp.Hits) != 1 {
			t.Fatalf("engine %s failed: %+v", e.ID(), resp)
		}
	}

	if len(captured) != 8 {
		t.Fatalf("captured %d requests, want 8", len(captured))
	}
	for i, req := range captured {
		if req.Tier != engine.TierC {
			t.Fatalf("req[%d] tier = %q, want C", i, req.Tier)
		}
		if !req.NoRedirects {
			t.Fatalf("req[%d] (%v) must enforce NoRedirects=true", i, req.AllowedHosts)
		}
		if len(req.AllowedHosts) != 1 {
			t.Fatalf("req[%d] must have 1 AllowedHost, got %v", i, req.AllowedHosts)
		}
		if req.AllowedHosts[0] == "192.168.1.50" && !req.PinnedHost {
			t.Fatalf("searxng must set PinnedHost=true")
		}
		if req.AllowedHosts[0] == "kagi.com" && req.Headers.Get("Authorization") != "Bot kagi-secret" {
			t.Fatalf("kagi auth header = %q", req.Headers.Get("Authorization"))
		}
		if req.AllowedHosts[0] == "api.tavily.com" && req.Headers.Get("Authorization") != "Bearer tavily-secret" {
			t.Fatalf("tavily auth header = %q", req.Headers.Get("Authorization"))
		}
		if req.AllowedHosts[0] == "api.search.brave.com" && req.Headers.Get("X-Subscription-Token") != "brave-secret" {
			t.Fatalf("brave auth header = %q", req.Headers.Get("X-Subscription-Token"))
		}
		if req.AllowedHosts[0] == "google.serper.dev" && req.Headers.Get("X-API-KEY") != "serper-secret" {
			t.Fatalf("serper auth header = %q", req.Headers.Get("X-API-KEY"))
		}
		if req.AllowedHosts[0] == "api.exa.ai" && req.Headers.Get("x-api-key") != "exa-secret" {
			t.Fatalf("exa auth header = %q", req.Headers.Get("x-api-key"))
		}
		if req.AllowedHosts[0] == "api.parallel.ai" && req.Headers.Get("x-api-key") != "parallel-secret" {
			t.Fatalf("parallel auth header = %q", req.Headers.Get("x-api-key"))
		}
		if req.AllowedHosts[0] == "192.168.1.50" && !strings.Contains(req.URL, "format=json") {
			t.Fatalf("searxng url missing format=json: %s", req.URL)
		}
	}
}

func TestBYOKErrorClassification304AndSecretRedaction(t *testing.T) {
	cfg := config.Default()
	cfg.Credentials.KagiAPIKey = "kagi-secret"
	cfg.Credentials.MojeekAPIKey = "mojeek-top-secret-xyz"
	cfg.Credentials.SearXNGURL = "http://127.0.0.1:8080"

	// Kagi redirect refusal (CodeForbiddenHost) maps to StatusBlocked.
	kagi := NewKagi(&fakeDoer{fn: func(_ context.Context, _ engine.HTTPRequest) (engine.HTTPResponse, error) {
		return engine.HTTPResponse{}, serr.New(serr.CodeForbiddenHost, "redirects are refused for this request")
	}}, cfg)
	if resp := kagi.Search(context.Background(), engine.Query{Query: "go"}); resp.Status != engine.StatusBlocked {
		t.Fatalf("Kagi redirect refusal status = %q, want blocked", resp.Status)
	}

	// HTTP 304 maps to StatusError (not StatusParseDrift).
	kagi304 := NewKagi(&fakeDoer{fn: func(_ context.Context, _ engine.HTTPRequest) (engine.HTTPResponse, error) {
		return engine.HTTPResponse{StatusCode: http.StatusNotModified, Body: []byte("not json")}, nil
	}}, cfg)
	if resp := kagi304.Search(context.Background(), engine.Query{Query: "go"}); resp.Status != engine.StatusError {
		t.Fatalf("Kagi HTTP 304 status = %q, want error", resp.Status)
	}

	// Mojeek transport error never exposes api_key query secret in Reason.
	mojeek := NewMojeekAPI(&fakeDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
		return engine.HTTPResponse{}, &url.Error{
			Op:  "Get",
			URL: req.URL,
			Err: serr.New(serr.CodeFetchFailed, "dial tcp failed for "+req.URL),
		}
	}}, cfg)
	mResp := mojeek.Search(context.Background(), engine.Query{Query: "golang"})
	if mResp.Status != engine.StatusError {
		t.Fatalf("Mojeek status = %q, want error", mResp.Status)
	}
	if strings.Contains(mResp.Reason, "mojeek-top-secret-xyz") {
		t.Fatalf("Mojeek Reason leaked API key: %q", mResp.Reason)
	}

	// SearXNG rejects URLs with userinfo or query parameters.
	badUser := config.Default()
	badUser.Credentials.SearXNGURL = "http://user:pass@127.0.0.1:8080"
	if NewSearXNG(&fakeDoer{}, badUser).Enabled() {
		t.Fatalf("SearXNG with userinfo must be disabled")
	}
	badQuery := config.Default()
	badQuery.Credentials.SearXNGURL = "http://127.0.0.1:8080/?q=foo"
	if NewSearXNG(&fakeDoer{}, badQuery).Enabled() {
		t.Fatalf("SearXNG with query must be disabled")
	}

	// SearXNG domain scoping adds site: and raises parse cap.
	var capturedURL string
	sx := NewSearXNG(&fakeDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
		capturedURL = req.URL
		return engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"results":[]}`)}, nil
	}}, cfg)
	sx.Search(context.Background(), engine.Query{Query: "context", IncludeDomains: []string{"go.dev"}})
	u, _ := url.Parse(capturedURL)
	if got := u.Query().Get("q"); got != "context site:go.dev" {
		t.Fatalf("SearXNG scoped query = %q, want %q", got, "context site:go.dev")
	}
}

func TestBYOKBuildScopedWebQuery(t *testing.T) {
	if got := buildScopedWebQuery("golang", []string{"a.com", "b.com", "c.com", "d.com", "e.com"}); got != "golang (site:a.com OR site:b.com OR site:c.com OR site:d.com OR site:e.com)" {
		t.Fatalf("5 domains = %q", got)
	}
	if got := buildScopedWebQuery("golang", []string{"a.com", "b.com", "c.com", "d.com", "e.com", "f.com"}); got != "golang" {
		t.Fatalf("6 domains should return unscoped query, got %q", got)
	}
	if got := buildScopedWebQuery("website: example", []string{"example.com"}); got != "website: example site:example.com" {
		t.Fatalf("website: substring must not block site: scoping, got %q", got)
	}
	if got := buildScopedWebQuery("golang -site:reddit.com", []string{"go.dev"}); got != "golang -site:reddit.com" {
		t.Fatalf("-site: operator must be preserved, got %q", got)
	}
}
