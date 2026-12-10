package httpclient

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

func newTestClient(t *testing.T, profile config.TLSProfile, searxngURL string, allowPrivate bool) *Client {
	t.Helper()
	cfg := config.Default()
	cfg.AllowPrivate = allowPrivate
	cfg.TLSProfile = profile
	cfg.ContactEmail = "ops@example.com"
	cfg.Credentials.SearXNGURL = searxngURL
	c, err := New(cfg, nil, WithVersion("1.0.0"))
	if err != nil {
		t.Fatalf("New client failed: %v", err)
	}
	t.Cleanup(c.Close)
	return c
}

func TestTierAPoliteUAAndAllowlistRedirectRefusal(t *testing.T) {
	var seenUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			seenUA = r.Header.Get("User-Agent")
			_, _ = w.Write([]byte("hello-tier-a"))
		case "/redir-same":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/redir-evil":
			http.Redirect(w, r, "http://evil.example.com/leak", http.StatusFound)
		case "/redir-loop":
			http.Redirect(w, r, "/redir-loop", http.StatusFound)
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	c := newTestClient(t, config.TLSProfileChrome, "", true)

	resp, err := c.Do(context.Background(), engine.HTTPRequest{
		URL:          srv.URL + "/redir-same",
		AllowedHosts: []string{u.Hostname()},
		Tier:         engine.TierA,
	})
	if err != nil {
		t.Fatalf("Tier A same-host redirect failed: %v", err)
	}
	if string(resp.Body) != "hello-tier-a" || resp.FinalURL != srv.URL+"/ok" {
		t.Fatalf("unexpected resp: body=%q final=%q", resp.Body, resp.FinalURL)
	}
	if !strings.Contains(seenUA, "webtile-search/1.0.0") || !strings.Contains(seenUA, "ops@example.com") {
		t.Fatalf("expected polite UA with contact email, got %q", seenUA)
	}

	// Off-host redirect must fail with CodeForbiddenHost.
	_, err = c.Do(context.Background(), engine.HTTPRequest{
		URL:          srv.URL + "/redir-evil",
		AllowedHosts: []string{u.Hostname()},
		Tier:         engine.TierA,
	})
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeForbiddenHost {
		t.Fatalf("off-host redirect err = %v, want FORBIDDEN_HOST", err)
	}

	// Excessive redirects (>3) must fail.
	_, err = c.Do(context.Background(), engine.HTTPRequest{
		URL:          srv.URL + "/redir-loop",
		AllowedHosts: []string{u.Hostname()},
		Tier:         engine.TierA,
	})
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeFetchFailed {
		t.Fatalf("redirect loop err = %v, want FETCH_FAILED", err)
	}
}

func TestTierBProfilesChromeFirefoxStd(t *testing.T) {
	var seenUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "text/plain")
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte("tier-b-ok:POST"))
			return
		}
		_, _ = w.Write([]byte("tier-b-ok:OTHER"))
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)

	for _, tc := range []struct {
		profile config.TLSProfile
		wantUA  string
	}{
		{config.TLSProfileChrome, "Chrome/"},
		{config.TLSProfileFirefox, "Firefox/"},
		{config.TLSProfileStd, "webtile-search/"},
	} {
		t.Run(string(tc.profile), func(t *testing.T) {
			c := newTestClient(t, tc.profile, "", true)
			resp, err := c.Do(context.Background(), engine.HTTPRequest{
				Method:       http.MethodPost,
				URL:          srv.URL,
				Body:         []byte("q=golang"),
				AllowedHosts: []string{u.Hostname()},
				Tier:         engine.TierB,
			})
			if err != nil {
				t.Fatalf("Tier B (%s) failed: %v", tc.profile, err)
			}
			if string(resp.Body) != "tier-b-ok:POST" {
				t.Fatalf("body = %q, want tier-b-ok:POST", resp.Body)
			}
			if !strings.Contains(seenUA, tc.wantUA) {
				t.Fatalf("UA = %q, want substring %q", seenUA, tc.wantUA)
			}
		})
	}
}

func TestTierCPinnedSearXNGAndNoRedirectBYOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/ok", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("searxng-ok"))
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)

	// AllowPrivate is FALSE globally, yet PinnedHost=true allows the configured SearXNG loopback URL.
	c := newTestClient(t, config.TLSProfileChrome, srv.URL, false)

	resp, err := c.Do(context.Background(), engine.HTTPRequest{
		URL:          srv.URL + "/search",
		AllowedHosts: []string{u.Hostname()},
		PinnedHost:   true,
		Tier:         engine.TierC,
	})
	if err != nil {
		t.Fatalf("Tier C pinned host failed: %v", err)
	}
	if string(resp.Body) != "searxng-ok" {
		t.Fatalf("body = %q, want searxng-ok", resp.Body)
	}

	// Unpinned request to loopback when AllowPrivate=false must be blocked by SSRF guard.
	_, err = c.Do(context.Background(), engine.HTTPRequest{
		URL:          srv.URL + "/search",
		AllowedHosts: []string{u.Hostname()},
		PinnedHost:   false,
		Tier:         engine.TierA,
	})
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeSSRFBlocked {
		t.Fatalf("unpinned loopback err = %v, want SSRF_BLOCKED", err)
	}

	// Tier C ALWAYS refuses redirects (m11), even to the same host.
	_, err = c.Do(context.Background(), engine.HTTPRequest{
		URL:          srv.URL + "/redirect",
		AllowedHosts: []string{u.Hostname()},
		PinnedHost:   true,
		Tier:         engine.TierC,
	})
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeForbiddenHost {
		t.Fatalf("Tier C redirect err = %v, want FORBIDDEN_HOST", err)
	}
}

func TestDecompressionAndBombProtection(t *testing.T) {
	payload := []byte("hello compressed world")
	bombPayload := bytes.Repeat([]byte("A"), 4096)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gzip":
			w.Header().Set("Content-Encoding", "gzip")
			gw := gzip.NewWriter(w)
			_, _ = gw.Write(payload)
			_ = gw.Close()
		case "/deflate":
			w.Header().Set("Content-Encoding", "deflate")
			fw, _ := flate.NewWriter(w, flate.DefaultCompression)
			_, _ = fw.Write(payload)
			_ = fw.Close()
		case "/br":
			w.Header().Set("Content-Encoding", "br")
			bw := brotli.NewWriter(w)
			_, _ = bw.Write(payload)
			_ = bw.Close()
		case "/zstd":
			w.Header().Set("Content-Encoding", "zstd")
			zw, _ := zstd.NewWriter(w)
			_, _ = zw.Write(payload)
			_ = zw.Close()
		case "/bomb":
			w.Header().Set("Content-Encoding", "gzip")
			gw := gzip.NewWriter(w)
			_, _ = gw.Write(bombPayload)
			_ = gw.Close()
		}
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	c := newTestClient(t, config.TLSProfileChrome, "", true)

	for _, path := range []string{"/gzip", "/deflate", "/br", "/zstd"} {
		resp, err := c.Do(context.Background(), engine.HTTPRequest{
			URL:          srv.URL + path,
			AllowedHosts: []string{u.Hostname()},
			Tier:         engine.TierA,
		})
		if err != nil {
			t.Fatalf("%s failed: %v", path, err)
		}
		if !bytes.Equal(resp.Body, payload) {
			t.Fatalf("%s body = %q, want %q", path, resp.Body, payload)
		}
	}

	// Compressed bomb is tiny on the wire (<100 bytes) but expands past MaxBodyBytes (1024).
	_, err := c.Do(context.Background(), engine.HTTPRequest{
		URL:          srv.URL + "/bomb",
		AllowedHosts: []string{u.Hostname()},
		Tier:         engine.TierA,
		MaxBodyBytes: 1024,
	})
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeBodyTooLarge {
		t.Fatalf("bomb err = %v, want BODY_TOO_LARGE", err)
	}
}
