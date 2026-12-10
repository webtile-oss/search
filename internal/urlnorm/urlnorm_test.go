package urlnorm

import (
	"encoding/base64"
	"net/url"
	"testing"

	"github.com/webtile-oss/search/internal/serr"
)

func TestNormalizeWrappersAndCanonicalization(t *testing.T) {
	n := New()

	bingTarget := "https://Example.COM:443/?b=2&utm_source=bing&a=1#frag"
	bingURL := "https://www.bing.com/ck/a?!&&p=123&u=a1" + base64.RawURLEncoding.EncodeToString([]byte(bingTarget)) + "&ntb=1"

	ddgTarget := "https://docs.python.org/3/library/json.html?fbclid=abc&q=dumps"
	ddgURL := "//duckduckgo.com/l/?uddg=" + url.QueryEscape(ddgTarget) + "&rut=xyz"

	googleTarget := "https://go.dev/doc/effective_go?utm_medium=cpc&tab=1"
	googleURL := "https://www.google.com/url?q=" + url.QueryEscape(googleTarget) + "&sa=U"

	yahooTarget := "https://arxiv.org/abs/2401.00001?yclid=999"
	yahooURL := "https://r.search.yahoo.com/_ylt=abc/RV=2/RE=123/RO=10/RU=" + url.QueryEscape(yahooTarget) + "/RK=2/RS=xyz"

	cases := []struct {
		name        string
		in          string
		wantCanon   string
		wantID      string
		wantDomain  string
		wantCloaked bool
	}{
		{
			name:       "ddg",
			in:         ddgURL,
			wantCanon:  "https://docs.python.org/3/library/json.html?q=dumps",
			wantID:     "docs.python.org/3/library/json.html?q=dumps",
			wantDomain: "docs.python.org",
		},
		{
			name:       "bing",
			in:         bingURL,
			wantCanon:  "https://example.com/?a=1&b=2",
			wantID:     "example.com/?a=1&b=2",
			wantDomain: "example.com",
		},
		{
			name:       "google",
			in:         googleURL,
			wantCanon:  "https://go.dev/doc/effective_go?tab=1",
			wantID:     "go.dev/doc/effective_go?tab=1",
			wantDomain: "go.dev",
		},
		{
			name:       "yahoo",
			in:         yahooURL,
			wantCanon:  "https://arxiv.org/abs/2401.00001",
			wantID:     "arxiv.org/abs/2401.00001",
			wantDomain: "arxiv.org",
		},
		{
			name:        "brave_cloaked",
			in:          "https://search.brave.com/go/v1/opaque-token?utm_source=brave",
			wantCanon:   "https://search.brave.com/go/v1/opaque-token",
			wantID:      "search.brave.com/go/v1/opaque-token",
			wantDomain:  "search.brave.com",
			wantCloaked: true,
		},
		{
			name:       "http_default_port_root",
			in:         "HTTP://EXAMPLE.COM:80",
			wantCanon:  "http://example.com/",
			wantID:     "example.com/",
			wantDomain: "example.com",
		},
		{
			name:       "all_tracking_stripped",
			in:         "https://example.com/p?utm_campaign=x&gclid=1&dclid=2&msclkid=3&mc_cid=4&mc_eid=5&ref_src=6&ref_url=7&si=8&spm=9&igshid=10&keep=ok",
			wantCanon:  "https://example.com/p?keep=ok",
			wantID:     "example.com/p?keep=ok",
			wantDomain: "example.com",
		},
		{
			name:       "trailing_dot_stripped",
			in:         "https://evil.com./page?x=1",
			wantCanon:  "https://evil.com/page?x=1",
			wantID:     "evil.com/page?x=1",
			wantDomain: "evil.com",
		},
		{
			name:       "google_spoof_not_unwrapped",
			in:         "https://google.evil.com/url?q=" + url.QueryEscape("https://victim.example/"),
			wantCanon:  "https://google.evil.com/url?q=https%3A%2F%2Fvictim.example%2F",
			wantID:     "google.evil.com/url?q=https%3A%2F%2Fvictim.example%2F",
			wantDomain: "google.evil.com",
		},
		{
			name:       "google_attacker_subdomain_not_unwrapped",
			in:         "https://x.google.attacker.org/url?q=" + url.QueryEscape("https://victim.example/"),
			wantCanon:  "https://x.google.attacker.org/url?q=https%3A%2F%2Fvictim.example%2F",
			wantID:     "x.google.attacker.org/url?q=https%3A%2F%2Fvictim.example%2F",
			wantDomain: "x.google.attacker.org",
		},
		{
			name:       "google_cc_unwrapped",
			in:         "https://m.google.co.uk/url?q=" + url.QueryEscape("https://example.org/uk"),
			wantCanon:  "https://example.org/uk",
			wantID:     "example.org/uk",
			wantDomain: "example.org",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := n.Normalize(tc.in)
			if err != nil {
				t.Fatalf("Normalize(%q) failed: %v", tc.in, err)
			}
			if got.Canonical != tc.wantCanon || got.CanonicalID != tc.wantID || got.Domain != tc.wantDomain || got.Cloaked != tc.wantCloaked {
				t.Fatalf("got %+v, want canon=%q id=%q domain=%q cloaked=%v", got, tc.wantCanon, tc.wantID, tc.wantDomain, tc.wantCloaked)
			}
		})
	}
}

func TestNormalizeRejections(t *testing.T) {
	n := New()
	bad := []string{
		"",
		"   ",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"ftp://example.com/file",
		"https://user:pass@example.com/path",
		"https://user@example.com/",
		"https://duckduckgo.com/l/?uddg=" + url.QueryEscape("https://user:pass@evil.com/"),
		"https://example.com:0/",
		"https://example.com:99999/",
		"not-a-url",
	}
	for _, raw := range bad {
		_, err := n.Normalize(raw)
		if code, ok := serr.CodeOf(err); !ok || code != serr.CodeInvalidURL {
			t.Errorf("Normalize(%q) err = %v, want INVALID_URL", raw, err)
		}
	}
}

func FuzzNormalize(f *testing.F) {
	seeds := []string{
		"https://example.com",
		"HTTP://EXAMPLE.COM:80/Path?b=2&a=1&utm_source=test#frag",
		"//duckduckgo.com/l/?uddg=https%3A%2F%2Fgo.dev%2F",
		"https://www.bing.com/ck/a?u=a1aHR0cHM6Ly9leGFtcGxlLmNvbQ",
		"https://www.google.com/url?q=https://example.com/a",
		"https://r.search.yahoo.com/RV=2/RU=https%3A%2F%2Fexample.com/RK=2",
		"https://search.brave.com/go/v1/abc",
		"javascript:alert(1)",
		"https://user:pass@example.com/",
		"https://[::1]:443/",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	n := New()
	f.Fuzz(func(t *testing.T, raw string) {
		res, err := n.Normalize(raw)
		if err != nil {
			return
		}
		if res.Canonical == "" || res.CanonicalID == "" || res.Domain == "" {
			t.Fatalf("Normalize(%q) returned empty fields: %+v", raw, res)
		}
		again, err := n.Normalize(res.Canonical)
		if err != nil {
			t.Fatalf("re-normalizing %q failed: %v", res.Canonical, err)
		}
		if again.Canonical != res.Canonical || again.CanonicalID != res.CanonicalID {
			t.Fatalf("non-idempotent normalization: %+v vs %+v", res, again)
		}
	})
}
