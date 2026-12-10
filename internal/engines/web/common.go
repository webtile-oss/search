// Package web implements Tier B best-effort keyless general web metasearch engines
// (ddg, marginalia, mwmbl) with fixed host allowlists and honest anomaly/drift detection.
package web

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

func classifyDoerError(err error) (engine.Status, string) {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return engine.StatusTimeout, err.Error()
	}
	if code, ok := serr.CodeOf(err); ok {
		switch code {
		case serr.CodeUpstreamTimeout:
			return engine.StatusTimeout, err.Error()
		case serr.CodeRateLimited, serr.CodeQueueTimeout:
			return engine.StatusRateLimited, err.Error()
		}
	}
	return engine.StatusError, err.Error()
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
