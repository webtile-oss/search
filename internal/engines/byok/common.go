// Package byok implements Tier C strictly opt-in self-hosted (SearXNG) and paid BYOK
// search engine adapters with no-redirect enforcement (m10, m11) and fixed host allowlists.
package byok

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

func resolveSource(creds config.Credentials, name, val string) string {
	if strings.TrimSpace(val) == "" {
		return "none"
	}
	if src := creds.SourceOf(name); src != "" && src != "none" {
		return src
	}
	return "config"
}

func defaultLimit(maxResults, def, maxCap int) int {
	if maxResults <= 0 {
		maxResults = def
	}
	if maxResults > maxCap {
		maxResults = maxCap
	}
	return maxResults
}

func byokParseCap(q engine.Query, def, maxCap int) int {
	limit := defaultLimit(q.MaxResults, def, maxCap)
	if len(q.IncludeDomains) > 0 || len(q.ExcludeDomains) > 0 {
		expanded := max(limit*2, 15)
		if expanded > maxCap {
			expanded = maxCap
		}
		return expanded
	}
	return limit
}

func buildScopedWebQuery(query string, includeDomains []string) string {
	q := strings.TrimSpace(query)
	if q == "" || len(includeDomains) == 0 || hasSiteOperator(q) {
		return q
	}
	var domains []string
	seen := make(map[string]bool, len(includeDomains))
	for _, raw := range includeDomains {
		d := strings.ToLower(strings.TrimSpace(raw))
		d = strings.TrimPrefix(d, "*.")
		d = strings.TrimPrefix(d, ".")
		if h, _, ok := strings.Cut(d, ":"); ok {
			d = h
		}
		d = strings.TrimRight(d, ".")
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		domains = append(domains, d)
	}
	if len(domains) == 0 || len(domains) > 5 {
		return q
	}
	if len(domains) == 1 {
		return q + " site:" + domains[0]
	}
	return q + " (site:" + strings.Join(domains, " OR site:") + ")"
}

func hasSiteOperator(q string) bool {
	lower := strings.ToLower(q)
	offset := 0
	for {
		idx := strings.Index(lower[offset:], "site:")
		if idx < 0 {
			return false
		}
		pos := offset + idx
		if pos == 0 {
			return true
		}
		prev := lower[pos-1]
		if prev == ' ' || prev == '\t' || prev == '\n' || prev == '\r' || prev == '(' || prev == '-' {
			return true
		}
		offset = pos + len("site:")
	}
}

func classifyHTTPOrDoerError(resp engine.HTTPResponse, err error, dur time.Duration, engineName string) (engine.Response, bool) {
	if err != nil {
		msg := serr.SanitizeErrorMessage(err.Error())
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return engine.Response{Status: engine.StatusTimeout, Reason: msg, Duration: dur}, true
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return engine.Response{Status: engine.StatusTimeout, Reason: msg, Duration: dur}, true
		}
		if code, ok := serr.CodeOf(err); ok {
			switch code {
			case serr.CodeUpstreamTimeout:
				return engine.Response{Status: engine.StatusTimeout, Reason: msg, Duration: dur}, true
			case serr.CodeRateLimited, serr.CodeQueueTimeout:
				return engine.Response{Status: engine.StatusRateLimited, Reason: msg, Duration: dur}, true
			case serr.CodeForbiddenHost, serr.CodeSSRFBlocked:
				return engine.Response{Status: engine.StatusBlocked, Reason: msg, Duration: dur}, true
			}
		}
		return engine.Response{Status: engine.StatusError, Reason: msg, Duration: dur}, true
	}

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return engine.Response{
			Status:   engine.StatusBlocked,
			Reason:   fmt.Sprintf("HTTP %d from %s", resp.StatusCode, engineName),
			Duration: dur,
		}, true
	case resp.StatusCode == http.StatusTooManyRequests:
		return engine.Response{
			Status:     engine.StatusRateLimited,
			Reason:     fmt.Sprintf("HTTP 429 from %s", engineName),
			RetryAfter: parseRetryAfter(resp.Headers),
			Duration:   dur,
		}, true
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return engine.Response{
			Status:   engine.StatusError,
			Reason:   fmt.Sprintf("unexpected HTTP %d from %s", resp.StatusCode, engineName),
			Duration: dur,
		}, true
	}
	return engine.Response{}, false
}

func parseRetryAfter(h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	val := strings.TrimSpace(h.Get("Retry-After"))
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(val); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}
