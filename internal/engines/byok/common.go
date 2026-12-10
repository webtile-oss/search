// Package byok implements Tier C strictly opt-in self-hosted (SearXNG) and paid BYOK
// search engine adapters with no-redirect enforcement (m10, m11) and fixed host allowlists.
package byok

import (
	"context"
	"errors"
	"fmt"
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

func classifyHTTPOrDoerError(resp engine.HTTPResponse, err error, dur time.Duration, engineName string) (engine.Response, bool) {
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return engine.Response{Status: engine.StatusTimeout, Reason: err.Error(), Duration: dur}, true
		}
		if code, ok := serr.CodeOf(err); ok {
			switch code {
			case serr.CodeUpstreamTimeout:
				return engine.Response{Status: engine.StatusTimeout, Reason: err.Error(), Duration: dur}, true
			case serr.CodeRateLimited, serr.CodeQueueTimeout:
				return engine.Response{Status: engine.StatusRateLimited, Reason: err.Error(), Duration: dur}, true
			}
		}
		return engine.Response{Status: engine.StatusError, Reason: err.Error(), Duration: dur}, true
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
	case resp.StatusCode < 200 || resp.StatusCode >= 400:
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
