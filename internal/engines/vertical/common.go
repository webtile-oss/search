// Package vertical implements Tier A zero-key official primary-source search
// and direct lookup engines for webtile-search.
package vertical

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
	"github.com/webtile-oss/search/internal/version"
)

type baseConfig struct {
	doer         engine.HTTPDoer
	contactEmail string
}

func newBaseConfig(doer engine.HTTPDoer, cfg config.Config) baseConfig {
	return baseConfig{
		doer:         doer,
		contactEmail: strings.TrimSpace(cfg.ContactEmail),
	}
}

func (b baseConfig) userAgent() string {
	return brand.PoliteUserAgent(version.Version, b.contactEmail)
}

func (b baseConfig) defaultHeaders(accept string) http.Header {
	h := make(http.Header)
	h.Set("User-Agent", b.userAgent())
	if accept != "" {
		h.Set("Accept", accept)
	}
	return h
}

func withRequestTimeout(ctx context.Context, timeoutMs int) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline || timeoutMs <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
}

func doGet(ctx context.Context, doer engine.HTTPDoer, rawURL string, allowedHosts []string, headers http.Header, maxBodyBytes int64, noRedirects bool) (engine.HTTPResponse, engine.Status, string, time.Duration) {
	start := time.Now()
	if doer == nil {
		return engine.HTTPResponse{}, engine.StatusError, "http doer is nil", 0
	}
	resp, err := doer.Do(ctx, engine.HTTPRequest{
		Method:       http.MethodGet,
		URL:          rawURL,
		Headers:      headers,
		AllowedHosts: allowedHosts,
		NoRedirects:  noRedirects,
		Tier:         engine.TierA,
		MaxBodyBytes: maxBodyBytes,
	})
	dur := time.Since(start)
	if resp.Duration > 0 {
		dur = resp.Duration
	}
	if err != nil {
		status, reason := classifyTransportError(err)
		return resp, status, reason, dur
	}
	return resp, engine.StatusOK, "", dur
}

func classifyTransportError(err error) (engine.Status, string) {
	msg := serr.SanitizeErrorMessage(err.Error())
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return engine.StatusTimeout, msg
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return engine.StatusTimeout, msg
	}
	if code, ok := serr.CodeOf(err); ok {
		switch code {
		case serr.CodeUpstreamTimeout:
			return engine.StatusTimeout, msg
		case serr.CodeQueueTimeout, serr.CodeRateLimited:
			return engine.StatusRateLimited, msg
		case serr.CodeForbiddenHost, serr.CodeSSRFBlocked:
			return engine.StatusBlocked, msg
		default:
			return engine.StatusError, msg
		}
	}
	return engine.StatusError, msg
}

func stripEcosystemPrefix(query, eco string) string {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" || eco == "" {
		return trimmed
	}
	prefix := strings.ToLower(eco) + ":"
	fields := strings.Fields(trimmed)
	out := make([]string, 0, len(fields))
	for _, tok := range fields {
		if strings.HasPrefix(strings.ToLower(tok), prefix) {
			rest := strings.TrimSpace(tok[len(prefix):])
			if rest != "" {
				out = append(out, rest)
			}
			continue
		}
		out = append(out, tok)
	}
	return strings.Join(out, " ")
}

func classifyHTTPStatus(resp engine.HTTPResponse) (engine.Status, time.Duration, string) {
	code := resp.StatusCode
	if code >= 200 && code < 300 {
		return engine.StatusOK, 0, ""
	}
	retryAfter := parseRetryAfter(resp.Headers)
	switch code {
	case http.StatusTooManyRequests:
		return engine.StatusRateLimited, retryAfter, "upstream rate limited (HTTP 429)"
	case http.StatusUnauthorized:
		return engine.StatusBlocked, 0, "upstream unauthorized (HTTP 401)"
	case http.StatusForbidden:
		if retryAfter > 0 || strings.TrimSpace(resp.Headers.Get("X-RateLimit-Remaining")) == "0" {
			if retryAfter == 0 {
				retryAfter = parseRateLimitReset(resp.Headers.Get("X-RateLimit-Reset"))
			}
			return engine.StatusRateLimited, retryAfter, "upstream rate limited (HTTP 403)"
		}
		return engine.StatusBlocked, 0, "upstream forbidden (HTTP 403)"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return engine.StatusTimeout, 0, "upstream timeout (HTTP " + strconv.Itoa(code) + ")"
	case http.StatusServiceUnavailable:
		if retryAfter > 0 {
			return engine.StatusRateLimited, retryAfter, "upstream service unavailable with Retry-After (HTTP 503)"
		}
		return engine.StatusError, 0, "upstream service unavailable (HTTP 503)"
	default:
		return engine.StatusError, 0, "upstream HTTP " + strconv.Itoa(code)
	}
}

func parseRetryAfter(h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		d := time.Until(t)
		if d > 0 {
			return d
		}
	}
	return 0
}

func parseRateLimitReset(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	unixSec, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || unixSec <= 0 {
		return 0
	}
	d := time.Until(time.Unix(unixSec, 0))
	if d > 0 {
		return d
	}
	return 0
}

func normalizeMaxResults(n int) int {
	if n <= 0 {
		return 10
	}
	if n > 50 {
		return 50
	}
	return n
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func truncateText(s string, maxChars int) string {
	s = collapseWhitespace(s)
	if maxChars <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	if maxChars <= 3 {
		return string(runes[:maxChars])
	}
	return strings.TrimSpace(string(runes[:maxChars-3])) + "..."
}

// stripHTMLTags removes angle-bracket markup tags and unescapes HTML entities cleanly.
func stripHTMLTags(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	inTag := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '<' {
			inTag = true
			continue
		}
		if c == '>' {
			if inTag {
				inTag = false
				b.WriteByte(' ')
			}
			continue
		}
		if !inTag {
			b.WriteByte(c)
		}
	}
	return collapseWhitespace(html.UnescapeString(b.String()))
}

func timeRangeCutoff(tr engine.TimeRange, now time.Time) (time.Time, bool) {
	switch tr {
	case engine.TimeRangeDay:
		return now.UTC().AddDate(0, 0, -1), true
	case engine.TimeRangeWeek:
		return now.UTC().AddDate(0, 0, -7), true
	case engine.TimeRangeMonth:
		return now.UTC().AddDate(0, -1, 0), true
	case engine.TimeRangeYear:
		return now.UTC().AddDate(-1, 0, 0), true
	default:
		return time.Time{}, false
	}
}

func isHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")
}

func cleanHTTPURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if isHTTPURL(raw) {
		return raw
	}
	return ""
}

func cleanRepoURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	raw = strings.TrimPrefix(raw, "git+")
	if strings.HasPrefix(raw, "git://github.com/") {
		raw = "https://github.com/" + strings.TrimPrefix(raw, "git://github.com/")
	}
	raw = strings.TrimSuffix(raw, ".git")
	if isHTTPURL(raw) {
		return raw
	}
	return ""
}

func sourceOrNone(creds config.Credentials, name string) string {
	s := creds.SourceOf(name)
	if s == "" {
		return "none"
	}
	return s
}

func decodeJSONObject(body []byte, dst any) error {
	if len(body) == 0 {
		return errors.New("empty response body")
	}
	return json.Unmarshal(body, dst)
}

func lookupUnavailable(kind engine.LookupKind, target, sourceEngine, hint string, start time.Time) engine.LookupResult {
	return engine.LookupResult{
		Status:       engine.LookupStatusUnavailable,
		Kind:         kind,
		Target:       target,
		SourceEngine: sourceEngine,
		Hint:         hint,
		DurationMs:   time.Since(start).Milliseconds(),
	}
}

func lookupNotFound(kind engine.LookupKind, target, sourceEngine, hint string, start time.Time) engine.LookupResult {
	return engine.LookupResult{
		Status:       engine.LookupStatusNotFound,
		Kind:         kind,
		Target:       target,
		SourceEngine: sourceEngine,
		Hint:         hint,
		DurationMs:   time.Since(start).Milliseconds(),
	}
}

func appendUniqueLink(links []engine.LookupLink, seen map[string]struct{}, label, rawURL string) []engine.LookupLink {
	cleaned := cleanHTTPURL(rawURL)
	if cleaned == "" {
		return links
	}
	if _, exists := seen[cleaned]; exists {
		return links
	}
	seen[cleaned] = struct{}{}
	return append(links, engine.LookupLink{Label: label, URL: cleaned})
}
