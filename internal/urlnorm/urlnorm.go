// Package urlnorm unwraps search-engine redirect/cloaking wrappers, strips tracking
// query parameters, rejects unsafe schemes and credentials, and produces canonical dedup IDs.
package urlnorm

import (
	"encoding/base64"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

const maxUnwrapHops = 5

var trackingExactParams = map[string]bool{
	"fbclid":  true,
	"gclid":   true,
	"dclid":   true,
	"msclkid": true,
	"mc_cid":  true,
	"mc_eid":  true,
	"ref_src": true,
	"ref_url": true,
	"si":      true,
	"spm":     true,
	"igshid":  true,
	"yclid":   true,
}

// Normalizer implements engine.URLNormalizer. It is stateless and safe for concurrent use.
type Normalizer struct{}

var _ engine.URLNormalizer = (*Normalizer)(nil)

// New returns a URL Normalizer.
func New() *Normalizer {
	return &Normalizer{}
}

// Normalize unwraps known search-engine redirect wrappers, validates http/https without userinfo,
// strips tracking parameters and fragments, lowercases scheme/host, removes default ports,
// normalizes the root path, and returns the canonical URL and dedup CanonicalID.
func (*Normalizer) Normalize(rawURL string) (engine.NormalizedURL, error) {
	current := strings.TrimSpace(rawURL)
	if current == "" {
		return engine.NormalizedURL{}, serr.New(serr.CodeInvalidURL, "URL is empty")
	}

	cloaked := false
	var parsed *url.URL

	for hop := 0; hop <= maxUnwrapHops; hop++ {
		u, err := parseStrictHTTPURL(current)
		if err != nil {
			return engine.NormalizedURL{}, err
		}
		if isBraveCloaked(u) {
			cloaked = true
			parsed = u
			break
		}
		unwrapped, ok := unwrapRedirectURL(u)
		if !ok {
			parsed = u
			break
		}
		if hop == maxUnwrapHops {
			return engine.NormalizedURL{}, serr.New(serr.CodeInvalidURL, "redirect wrapper depth exceeded")
		}
		current = unwrapped
		parsed = u
	}

	canonicalizeURL(parsed)
	canon := parsed.String()
	canonID := canonicalID(parsed)

	return engine.NormalizedURL{
		Canonical:   canon,
		CanonicalID: canonID,
		Domain:      strings.TrimRight(strings.ToLower(parsed.Hostname()), "."),
		Cloaked:     cloaked,
	}, nil
}

func parseStrictHTTPURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "//") {
		s = "https:" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, serr.Wrap(serr.CodeInvalidURL, "parse URL", err)
	}
	if u.User != nil {
		return nil, serr.New(serr.CodeInvalidURL, "URL credentials are not allowed")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, serr.New(serr.CodeInvalidURL, "URL scheme must be http or https")
	}
	hostname := strings.TrimRight(strings.ToLower(u.Hostname()), ".")
	if hostname == "" {
		return nil, serr.New(serr.CodeInvalidURL, "URL host is required")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return nil, serr.New(serr.CodeInvalidURL, "URL port must be 1 to 65535")
		}
	}
	return u, nil
}

func isBraveCloaked(u *url.URL) bool {
	host := strings.TrimRight(strings.ToLower(u.Hostname()), ".")
	if host != "brave.com" && !strings.HasSuffix(host, ".brave.com") {
		return false
	}
	return strings.HasPrefix(u.Path, "/go/v1/")
}

func unwrapRedirectURL(u *url.URL) (string, bool) {
	host := strings.TrimRight(strings.ToLower(u.Hostname()), ".")

	switch {
	case host == "duckduckgo.com" || strings.HasSuffix(host, ".duckduckgo.com"):
		if u.Path == "/l/" || u.Path == "/l" {
			if target := strings.TrimSpace(u.Query().Get("uddg")); target != "" {
				return target, true
			}
		}

	case host == "bing.com" || strings.HasSuffix(host, ".bing.com"):
		if u.Path == "/ck/a" || strings.HasPrefix(u.Path, "/ck/a/") {
			if encoded := strings.TrimSpace(u.Query().Get("u")); strings.HasPrefix(encoded, "a1") && len(encoded) > 2 {
				if decoded, ok := decodeBase64URL(encoded[2:]); ok {
					return decoded, true
				}
			}
		}

	case isGoogleHost(host):
		if u.Path == "/url" {
			q := u.Query()
			if target := strings.TrimSpace(q.Get("q")); target != "" {
				return target, true
			}
			if target := strings.TrimSpace(q.Get("url")); target != "" {
				return target, true
			}
		}

	case host == "yahoo.com" || strings.HasSuffix(host, ".yahoo.com"):
		if target, ok := extractYahooRU(u.EscapedPath()); ok {
			return target, true
		}
		if target, ok := extractYahooRU(u.Path); ok {
			return target, true
		}
	}

	return "", false
}

func isGoogleHost(host string) bool {
	h := strings.TrimRight(strings.ToLower(host), ".")
	for _, sub := range []string{"www.", "m.", "encrypted."} {
		if strings.HasPrefix(h, sub) {
			h = h[len(sub):]
			break
		}
	}
	if !strings.HasPrefix(h, "google.") {
		return false
	}
	rest := h[len("google."):]
	if rest == "com" || isASCIIAlpha2(rest) {
		return true
	}
	if cc, ok := strings.CutPrefix(rest, "co."); ok && isASCIIAlpha2(cc) {
		return true
	}
	if cc, ok := strings.CutPrefix(rest, "com."); ok && isASCIIAlpha2(cc) {
		return true
	}
	return false
}

func isASCIIAlpha2(s string) bool {
	return len(s) == 2 && s[0] >= 'a' && s[0] <= 'z' && s[1] >= 'a' && s[1] <= 'z'
}

func decodeBase64URL(s string) (string, bool) {
	if raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "=")); err == nil && len(raw) > 0 {
		return string(raw), true
	}
	if raw, err := base64.URLEncoding.DecodeString(s); err == nil && len(raw) > 0 {
		return string(raw), true
	}
	return "", false
}

func extractYahooRU(path string) (string, bool) {
	idx := strings.Index(path, "/RU=")
	if idx < 0 {
		return "", false
	}
	rest := path[idx+len("/RU="):]
	if end := strings.IndexByte(rest, '/'); end >= 0 {
		rest = rest[:end]
	}
	if rest == "" {
		return "", false
	}
	unescaped, err := url.QueryUnescape(rest)
	if err != nil || strings.TrimSpace(unescaped) == "" {
		return "", false
	}
	return unescaped, true
}

func canonicalizeURL(u *url.URL) {
	u.Scheme = strings.ToLower(u.Scheme)
	hostname := strings.TrimRight(strings.ToLower(u.Hostname()), ".")
	port := u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		u.Host = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		u.Host = "[" + hostname + "]"
	} else {
		u.Host = hostname
	}

	if u.Path == "" {
		u.Path = "/"
		u.RawPath = ""
	}

	u.Fragment = ""
	u.RawFragment = ""

	if u.RawQuery != "" {
		q := u.Query()
		clean := make(url.Values, len(q))
		for k, vals := range q {
			if isTrackingParam(k) {
				continue
			}
			clean[k] = vals
		}
		u.RawQuery = clean.Encode()
	}
}

func isTrackingParam(key string) bool {
	lk := strings.ToLower(key)
	if strings.HasPrefix(lk, "utm_") {
		return true
	}
	return trackingExactParams[lk]
}

func canonicalID(u *url.URL) string {
	var b strings.Builder
	b.WriteString(u.Host)
	b.WriteString(u.EscapedPath())
	if u.RawQuery != "" {
		b.WriteByte('?')
		b.WriteString(u.RawQuery)
	}
	return b.String()
}
