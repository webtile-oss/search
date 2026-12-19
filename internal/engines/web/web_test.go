package web

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

func TestRegisterAllExcludesRemovedEngines(t *testing.T) {
	cfg := config.Default()
	engines := RegisterAll(&fakeDoer{}, cfg)
	if len(engines) != 3 {
		t.Fatalf("len(engines) = %d, want 3", len(engines))
	}
	ids := make(map[string]bool)
	for _, e := range engines {
		ids[e.ID()] = true
	}
	for _, required := range []string{"ddg", "marginalia", "mwmbl"} {
		if !ids[required] {
			t.Fatalf("missing required engine %q", required)
		}
	}
	for _, banned := range []string{"stract", "mojeek", "startpage", "brave_html", "bing_html", "yahoo_html"} {
		if ids[banned] {
			t.Fatalf("banned engine %q was registered", banned)
		}
	}
}

func TestMarginalia(t *testing.T) {
	t.Run("enabled by default with the shared public key", func(t *testing.T) {
		if !NewMarginalia(&fakeDoer{}, config.Default()).Enabled() {
			t.Fatalf("expected marginalia enabled by default (owner 2026-12-19)")
		}
	})

	t.Run("disabled when the public key is turned off", func(t *testing.T) {
		cfg := config.Default()
		cfg.MarginaliaPublic = false
		m := NewMarginalia(&fakeDoer{}, cfg)
		if m.Enabled() {
			t.Fatalf("expected marginalia disabled when MarginaliaPublic=false")
		}
		resp := m.Search(context.Background(), engine.Query{Query: "go"})
		if resp.Status != engine.StatusDisabled {
			t.Fatalf("status = %q, want disabled", resp.Status)
		}
	})

	t.Run("public opt-in sends API-Key public and attaches CC-BY-NC-SA-4.0", func(t *testing.T) {
		cfg := config.Default()
		cfg.MarginaliaPublic = true
		var gotReq engine.HTTPRequest
		m := NewMarginalia(&fakeDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
			gotReq = req
			return engine.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"results":[{"url":"https://example.org/a","title":"A","description":"Desc A"}]}`),
			}, nil
		}}, cfg)
		if !m.Enabled() {
			t.Fatalf("expected marginalia enabled with MarginaliaPublic=true")
		}
		resp := m.Search(context.Background(), engine.Query{Query: "indie web", MaxResults: 5})
		if resp.Status != engine.StatusOK || len(resp.Hits) != 1 {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if gotReq.Headers.Get("API-Key") != "public" {
			t.Fatalf("API-Key = %q, want public", gotReq.Headers.Get("API-Key"))
		}
		if gotReq.AllowedHosts[0] != "api2.marginalia-search.com" {
			t.Fatalf("AllowedHosts = %v", gotReq.AllowedHosts)
		}
		if resp.Hits[0].License != "CC-BY-NC-SA-4.0" || resp.Hits[0].Attribution != "Marginalia Search (CC-BY-NC-SA-4.0)" {
			t.Fatalf("missing CC-BY-NC-SA-4.0 license/attribution: %+v", resp.Hits[0])
		}
	})

	t.Run("API key overrides public", func(t *testing.T) {
		cfg := config.Default()
		cfg.Credentials.MarginaliaAPIKey = "secret-key"
		cfg.Credentials.Sources = map[string]string{"marginalia": "env"}
		var gotKey string
		m := NewMarginalia(&fakeDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
			gotKey = req.Headers.Get("API-Key")
			return engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"results":[]}`)}, nil
		}}, cfg)
		if m.KeySource() != "env" {
			t.Fatalf("KeySource = %q, want env", m.KeySource())
		}
		resp := m.Search(context.Background(), engine.Query{Query: "test"})
		if resp.Status != engine.StatusEmpty {
			t.Fatalf("status = %q, want empty", resp.Status)
		}
		if gotKey != "secret-key" {
			t.Fatalf("API-Key = %q, want secret-key", gotKey)
		}
	})
}

func TestMwmbl(t *testing.T) {
	cfg := config.Default()
	var gotReq engine.HTTPRequest
	m := NewMwmbl(&fakeDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
		gotReq = req
		return engine.HTTPResponse{
			StatusCode: http.StatusOK,
			Body:       []byte(`[{"url":"https://mwmbl.org/doc","title":[{"value":"Mwmbl Doc"}],"extract":[{"value":"Open search index."}]}]`),
		}, nil
	}}, cfg)
	if !m.Enabled() {
		t.Fatalf("expected mwmbl enabled by default")
	}
	if p := m.RatePolicy(); p.MaxConcurrency != 1 || p.RequestsPerSecond != 1.0 || p.Burst != 2 {
		t.Fatalf("unexpected rate policy: %+v", p)
	}
	resp := m.Search(context.Background(), engine.Query{Query: "search", MaxResults: 5})
	if resp.Status != engine.StatusOK || len(resp.Hits) != 1 {
		t.Fatalf("unexpected resp: %+v", resp)
	}
	if gotReq.AllowedHosts[0] != "api.mwmbl.org" {
		t.Fatalf("AllowedHosts = %v", gotReq.AllowedHosts)
	}
	if resp.Hits[0].Title != "Mwmbl Doc" || resp.Hits[0].Snippet != "Open search index." {
		t.Fatalf("unexpected hit: %+v", resp.Hits[0])
	}

	t.Run("retains wider candidate pool up to 30 for fusion", func(t *testing.T) {
		var items strings.Builder
		items.WriteByte('[')
		for i := range 35 {
			if i > 0 {
				items.WriteByte(',')
			}
			items.WriteString(`{"url":"https://example.org/p/`)
			items.WriteByte(byte('a' + (i % 26)))
			items.WriteByte(byte('0' + (i / 26)))
			items.WriteString(`","title":"Doc","extract":"Snippet"}`)
		}
		items.WriteByte(']')
		mWide := NewMwmbl(&fakeDoer{fn: func(_ context.Context, _ engine.HTTPRequest) (engine.HTTPResponse, error) {
			return engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(items.String())}, nil
		}}, cfg)
		wideResp := mWide.Search(context.Background(), engine.Query{Query: "search", MaxResults: 10})
		if wideResp.Status != engine.StatusOK || len(wideResp.Hits) != 30 {
			t.Fatalf("status=%q len=%d, want ok/30", wideResp.Status, len(wideResp.Hits))
		}
	})
}

type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "i/o timeout" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }

func TestClassifyDoerErrorMappings(t *testing.T) {
	st, _ := classifyDoerError(serr.New(serr.CodeForbiddenHost, "forbidden"))
	if st != engine.StatusBlocked {
		t.Fatalf("CodeForbiddenHost -> %q, want blocked", st)
	}
	st, _ = classifyDoerError(serr.New(serr.CodeSSRFBlocked, "ssrf"))
	if st != engine.StatusBlocked {
		t.Fatalf("CodeSSRFBlocked -> %q, want blocked", st)
	}
	st, _ = classifyDoerError(timeoutNetErr{})
	if st != engine.StatusTimeout {
		t.Fatalf("net.Error timeout -> %q, want timeout", st)
	}
}

func TestBuildScopedWebQuery(t *testing.T) {
	if got := buildScopedWebQuery("golang", []string{"go.dev"}); got != "golang site:go.dev" {
		t.Fatalf("1 domain = %q", got)
	}
	five := []string{"a.com", "b.com", "c.com", "d.com", "e.com"}
	if got := buildScopedWebQuery("golang", five); got != "golang (site:a.com OR site:b.com OR site:c.com OR site:d.com OR site:e.com)" {
		t.Fatalf("5 domains = %q", got)
	}
	six := []string{"a.com", "b.com", "c.com", "d.com", "e.com", "f.com"}
	if got := buildScopedWebQuery("golang", six); got != "golang" {
		t.Fatalf("6 domains should return unscoped query, got %q", got)
	}
	if got := buildScopedWebQuery("website: example", []string{"example.com"}); got != "website: example site:example.com" {
		t.Fatalf("website: substring must not block site: scoping, got %q", got)
	}
	if got := buildScopedWebQuery("golang site:go.dev", []string{"pkg.go.dev"}); got != "golang site:go.dev" {
		t.Fatalf("existing site: operator must be preserved, got %q", got)
	}
}
