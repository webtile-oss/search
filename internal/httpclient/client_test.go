package httpclient

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"io"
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

func TestTierCMultiInstancePinnedSearXNG(t *testing.T) {
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("instance-a"))
	}))
	defer srvA.Close()
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("instance-b"))
	}))
	defer srvB.Close()

	uA, _ := url.Parse(srvA.URL)
	uB, _ := url.Parse(srvB.URL)
	// Use localhost for the second URL to verify two distinct pinned host keys work simultaneously.
	localhostURL := "http://localhost:" + uB.Port()

	cfg := config.Default()
	cfg.AllowPrivate = false
	cfg.Credentials.SearXNGURLs = []string{srvA.URL, localhostURL}

	c, err := New(cfg, nil, WithVersion("1.0.0"))
	if err != nil {
		t.Fatalf("New client failed: %v", err)
	}
	t.Cleanup(c.Close)

	respA, err := c.Do(context.Background(), engine.HTTPRequest{
		URL:          srvA.URL + "/search",
		AllowedHosts: []string{uA.Hostname()},
		PinnedHost:   true,
		Tier:         engine.TierC,
	})
	if err != nil || string(respA.Body) != "instance-a" {
		t.Fatalf("pinned instance A failed: resp=%q err=%v", respA.Body, err)
	}

	respB, err := c.Do(context.Background(), engine.HTTPRequest{
		URL:          localhostURL + "/search",
		AllowedHosts: []string{"localhost"},
		PinnedHost:   true,
		Tier:         engine.TierC,
	})
	if err != nil || string(respB.Body) != "instance-b" {
		t.Fatalf("pinned instance B failed: resp=%q err=%v", respB.Body, err)
	}

	// Unconfigured host must be refused even when PinnedHost=true.
	_, err = c.Do(context.Background(), engine.HTTPRequest{
		URL:          "http://127.0.0.2:8888/search",
		AllowedHosts: []string{"127.0.0.2"},
		PinnedHost:   true,
		Tier:         engine.TierC,
	})
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeSSRFBlocked {
		t.Fatalf("unconfigured pinned host err = %v, want SSRF_BLOCKED", err)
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

func TestMultiHeaderContentEncodingAndTierBDisableCompression(t *testing.T) {
	payload := []byte("multi-layer payload")
	bombPayload := bytes.Repeat([]byte("B"), 4096)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/two-headers":
			w.Header().Add("Content-Encoding", "gzip")
			w.Header().Add("Content-Encoding", "deflate")
			var gzBuf bytes.Buffer
			gw := gzip.NewWriter(&gzBuf)
			_, _ = gw.Write(payload)
			_ = gw.Close()
			var flBuf bytes.Buffer
			fw, _ := flate.NewWriter(&flBuf, flate.DefaultCompression)
			_, _ = fw.Write(gzBuf.Bytes())
			_ = fw.Close()
			_, _ = w.Write(flBuf.Bytes())
		case "/four-headers":
			for range 4 {
				w.Header().Add("Content-Encoding", "gzip")
			}
			_, _ = w.Write([]byte("ignored"))
		case "/tierb-bomb":
			w.Header().Set("Content-Encoding", "gzip")
			gw := gzip.NewWriter(w)
			_, _ = gw.Write(bombPayload)
			_ = gw.Close()
		}
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	c := newTestClient(t, config.TLSProfileChrome, "", true)

	// (a) 4 separate Content-Encoding: gzip header lines must be rejected (3-layer cap).
	_, err := c.Do(context.Background(), engine.HTTPRequest{
		URL:          srv.URL + "/four-headers",
		AllowedHosts: []string{u.Hostname()},
		Tier:         engine.TierA,
	})
	if err == nil {
		t.Fatalf("expected 4 Content-Encoding headers to be rejected")
	}

	// (b) 2 separate valid Content-Encoding header lines (gzip then deflate) decode properly.
	resp, err := c.Do(context.Background(), engine.HTTPRequest{
		URL:          srv.URL + "/two-headers",
		AllowedHosts: []string{u.Hostname()},
		Tier:         engine.TierA,
	})
	if err != nil {
		t.Fatalf("two-headers failed: %v", err)
	}
	if !bytes.Equal(resp.Body, payload) {
		t.Fatalf("two-headers body = %q, want %q", resp.Body, payload)
	}

	// (c) Tier B client preserves raw compressed body for our bounded decoder (bomb rejected with BODY_TOO_LARGE).
	_, err = c.Do(context.Background(), engine.HTTPRequest{
		URL:          srv.URL + "/tierb-bomb",
		AllowedHosts: []string{u.Hostname()},
		Tier:         engine.TierB,
		MaxBodyBytes: 1024,
	})
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeBodyTooLarge {
		t.Fatalf("Tier B bomb err = %v, want BODY_TOO_LARGE", err)
	}
}

func TestDeflateZlibAndCINFOValidationAndWireLimit(t *testing.T) {
	payload := []byte("zlib and raw deflate test")
	var zbuf bytes.Buffer
	zw := zlib.NewWriter(&zbuf)
	_, _ = zw.Write(payload)
	_ = zw.Close()

	got, err := readBoundedBody(bytes.NewReader(zbuf.Bytes()), "deflate", 1024)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("zlib deflate = (%q, %v), want %q", got, err, payload)
	}

	// Craft raw deflate stream whose first two bytes satisfy mod-31 == 0 and CM == 8,
	// but have CINFO == 8 (> 7), e.g., 0x88 0x1c -> 0x881c (34844) % 31 == 0.
	// newDeflateReader must fall back to flate.NewReader rather than zlib.NewReader.
	if (uint16(0x88)<<8|uint16(0x1c))%31 != 0 {
		t.Fatalf("test invariant broken")
	}
	r, err := newDeflateReader(bytes.NewReader([]byte{0x88, 0x1c}))
	if err != nil {
		t.Fatalf("newDeflateReader failed: %v", err)
	}
	defer func() { _ = r.Close() }()
	if _, readErr := io.ReadAll(r); readErr == nil {
		t.Fatalf("expected flate reader error on corrupt raw bytes, not zlib")
	}

	// Wire limit rejects oversized compressed stream before decompression.
	var wireBuf bytes.Buffer
	gw := gzip.NewWriter(&wireBuf)
	incompressible := make([]byte, 512)
	for i := range incompressible {
		incompressible[i] = byte(((i*73 + 19) ^ (i >> 2)) & 0xff)
	}
	_, _ = gw.Write(incompressible)
	_ = gw.Close()
	_, err = readBoundedBodyWithWireLimit(bytes.NewReader(wireBuf.Bytes()), "gzip", 4096, 50)
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeBodyTooLarge {
		t.Fatalf("wire limit err = %v, want BODY_TOO_LARGE", err)
	}
}

func TestTransportErrorSanitizationAndRedirectCredentialGuards(t *testing.T) {
	err := classifyError(context.Background(), &url.Error{
		Op:  "Get",
		URL: "https://api.mojeek.com/search?api_key=mojeek-top-secret&q=go",
		Err: errors.New("dial tcp: connection refused"),
	})
	if strings.Contains(err.Error(), "mojeek-top-secret") {
		t.Fatalf("classifyError leaked secret in error: %q", err.Error())
	}

	// Redirect with credential header is refused even on Tier A.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/next", http.StatusFound)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	c := newTestClient(t, config.TLSProfileChrome, "", true)

	_, err = c.Do(context.Background(), engine.HTTPRequest{
		URL:          srv.URL + "/start",
		Headers:      http.Header{"Authorization": []string{"Bearer secret-token"}},
		AllowedHosts: []string{u.Hostname()},
		Tier:         engine.TierA,
	})
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeForbiddenHost {
		t.Fatalf("redirect with Authorization err = %v, want FORBIDDEN_HOST", err)
	}

	// WithForcePublicOnly blocks loopback even when AllowPrivate=true.
	_, err = c.Do(WithForcePublicOnly(context.Background()), engine.HTTPRequest{
		URL:          srv.URL + "/start",
		AllowedHosts: []string{u.Hostname()},
		Tier:         engine.TierA,
	})
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeSSRFBlocked {
		t.Fatalf("WithForcePublicOnly loopback err = %v, want SSRF_BLOCKED", err)
	}
}

type stubSender struct {
	fn func(req *http.Request) (*http.Response, error)
}

func (s stubSender) Do(req *http.Request) (*http.Response, error) { return s.fn(req) }
func (s stubSender) Close()                                       {}

func TestRedirectSchemeChangeAndHTTPSDowngradeRefusal(t *testing.T) {
	// 1. HTTPS -> HTTP downgrade with Cookie must be refused.
	c1 := &Client{
		defaultMaxBytes: 4096,
		stdSender: stubSender{fn: func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"http://example.com/downgrade"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}},
	}
	_, err := c1.Do(context.Background(), engine.HTTPRequest{
		URL:          "https://example.com/start",
		Headers:      http.Header{"Cookie": []string{"sid=abc"}},
		AllowedHosts: []string{"example.com"},
		Tier:         engine.TierA,
	})
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeForbiddenHost {
		t.Fatalf("HTTPS->HTTP downgrade with Cookie err = %v, want FORBIDDEN_HOST", err)
	}

	// 2. HTTP -> HTTPS scheme change on same host must strip Cookie.
	var secondCookie string
	c2 := &Client{
		defaultMaxBytes: 4096,
		stdSender: stubSender{fn: func(req *http.Request) (*http.Response, error) {
			if req.URL.Scheme == "http" {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"https://example.com/next"}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}
			secondCookie = req.Header.Get("Cookie")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("ok")),
			}, nil
		}},
	}
	resp, err := c2.Do(context.Background(), engine.HTTPRequest{
		URL:          "http://example.com/start",
		Headers:      http.Header{"Cookie": []string{"sid=abc"}},
		AllowedHosts: []string{"example.com"},
		Tier:         engine.TierA,
	})
	if err != nil || string(resp.Body) != "ok" {
		t.Fatalf("HTTP->HTTPS redirect failed: %v", err)
	}
	if secondCookie != "" {
		t.Fatalf("expected Cookie to be stripped on scheme change, got %q", secondCookie)
	}
}

// TestTierBIdentityNamesThePlatform checks the browser identity that Tier B sends on each operating system: the user agent
// and, for Chrome, the Sec-Ch-Ua-Platform hint.
func TestTierBIdentityNamesThePlatform(t *testing.T) {
	t.Parallel()
	tests := []struct {
		goos        string
		chromeUA    string
		firefoxUA   string
		platformHnt string
	}{
		{"linux", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/154.0.0.0 Safari/537.36", "Mozilla/5.0 (X11; Linux x86_64; rv:148.0) Gecko/20100101 Firefox/148.0", `"Linux"`},
		{"darwin", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/154.0.0.0 Safari/537.36", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:148.0) Gecko/20100101 Firefox/148.0", `"macOS"`},
		{"windows", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/154.0.0.0 Safari/537.36", "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:148.0) Gecko/20100101 Firefox/148.0", `"Windows"`},
	}
	for _, tt := range tests {
		t.Run(tt.goos, func(t *testing.T) {
			t.Parallel()
			chrome := chromeIdentity(tt.goos)
			if got := chrome.Get("User-Agent"); got != tt.chromeUA {
				t.Errorf("Chrome user agent on %s = %q, want %q", tt.goos, got, tt.chromeUA)
			}
			if got := chrome.Get("Sec-Ch-Ua-Platform"); got != tt.platformHnt {
				t.Errorf("Sec-Ch-Ua-Platform on %s = %q, want %q", tt.goos, got, tt.platformHnt)
			}
			if got := firefoxIdentity(tt.goos).Get("User-Agent"); got != tt.firefoxUA {
				t.Errorf("Firefox user agent on %s = %q, want %q", tt.goos, got, tt.firefoxUA)
			}
		})
	}
}

// TestDuckDuckGoUsesTheFirefoxProfileOnMacOSOnly checks which Tier B transport and identity a request gets: on macOS, with
// the default Chrome profile, DuckDuckGo's HTML endpoint is reached with the Firefox profile and the macOS identity, and
// every other host keeps the Chrome profile. Other systems and other configured profiles are unchanged.
func TestDuckDuckGoUsesTheFirefoxProfileOnMacOSOnly(t *testing.T) {
	t.Parallel()
	newClient := func(t *testing.T, profile config.TLSProfile, goos string) *Client {
		t.Helper()
		cfg := config.Default()
		cfg.TLSProfile = profile
		c, err := New(cfg, nil, WithGOOS(goos))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(c.Close)
		return c
	}
	route := func(t *testing.T, c *Client, rawURL string) (sender, http.Header) {
		t.Helper()
		s, headers, err := c.selectTransport(engine.HTTPRequest{URL: rawURL, Tier: engine.TierB}, false)
		if err != nil {
			t.Fatalf("selectTransport(%s): %v", rawURL, err)
		}
		return s, headers
	}
	const ddg = "https://html.duckduckgo.com/html/"
	const other = "https://api.mwmbl.org/search?s=x"

	t.Run("macOS with Chrome: DuckDuckGo gets Firefox, other hosts keep Chrome", func(t *testing.T) {
		t.Parallel()
		c := newClient(t, config.TLSProfileChrome, "darwin")
		ddgSender, ddgHeaders := route(t, c, ddg)
		otherSender, otherHeaders := route(t, c, other)
		if ddgSender == otherSender {
			t.Fatal("DuckDuckGo and another host share one Tier B transport on macOS")
		}
		if ua := ddgHeaders.Get("User-Agent"); !strings.Contains(ua, "Firefox/148") || !strings.Contains(ua, "Macintosh") {
			t.Errorf("DuckDuckGo user agent = %q, want the macOS Firefox identity", ua)
		}
		if ddgHeaders.Get("Sec-Ch-Ua-Platform") != "" {
			t.Errorf("DuckDuckGo request carries client hints that Firefox does not send: %v", ddgHeaders)
		}
		if ua := otherHeaders.Get("User-Agent"); !strings.Contains(ua, "Chrome/154") || !strings.Contains(ua, "Macintosh") || otherHeaders.Get("Sec-Ch-Ua-Platform") != `"macOS"` {
			t.Errorf("other host identity = %v, want the macOS Chrome identity", otherHeaders)
		}
	})
	t.Run("Linux with Chrome: every host keeps Chrome", func(t *testing.T) {
		t.Parallel()
		c := newClient(t, config.TLSProfileChrome, "linux")
		ddgSender, ddgHeaders := route(t, c, ddg)
		otherSender, _ := route(t, c, other)
		if ddgSender != otherSender || !strings.Contains(ddgHeaders.Get("User-Agent"), "Chrome/154") {
			t.Fatalf("on Linux DuckDuckGo must use the configured Chrome profile; headers %v", ddgHeaders)
		}
	})
	t.Run("macOS with Firefox configured: used as configured", func(t *testing.T) {
		t.Parallel()
		c := newClient(t, config.TLSProfileFirefox, "darwin")
		ddgSender, ddgHeaders := route(t, c, ddg)
		otherSender, _ := route(t, c, other)
		if ddgSender != otherSender || !strings.Contains(ddgHeaders.Get("User-Agent"), "Firefox/148") {
			t.Fatalf("headers %v", ddgHeaders)
		}
	})
	t.Run("macOS with std configured: used as configured", func(t *testing.T) {
		t.Parallel()
		c := newClient(t, config.TLSProfileStd, "darwin")
		ddgSender, _ := route(t, c, ddg)
		if ddgSender != c.stdSender {
			t.Fatal("the std profile was replaced on macOS")
		}
	})
}
