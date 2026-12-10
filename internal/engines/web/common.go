// Package web implements Tier B best-effort keyless general web metasearch engines
// (ddg, marginalia, mwmbl) with fixed host allowlists and honest anomaly/drift detection.
package web

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

func classifyDoerError(err error) (engine.Status, string) {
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
		case serr.CodeRateLimited, serr.CodeQueueTimeout:
			return engine.StatusRateLimited, msg
		case serr.CodeForbiddenHost, serr.CodeSSRFBlocked:
			return engine.StatusBlocked, msg
		}
	}
	return engine.StatusError, msg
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

func webParseCap(q engine.Query) int {
	limit := q.MaxResults
	if limit <= 0 {
		limit = 10
	}
	if len(q.IncludeDomains) > 0 || len(q.ExcludeDomains) > 0 {
		limit = max(limit*2, 15)
	}
	return limit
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

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
