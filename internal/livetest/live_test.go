//go:build live

// Package livetest runs opt-in live drift and contract checks against real public search and vertical origins.
//
// Every file in this package carries the "live" build tag so default test suites and CI remain 100% offline.
package livetest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/app"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

type caseResult struct {
	name    string
	status  string
	engine  string
	verdict string
	hits    int
	elapsed time.Duration
	detail  string
}

var (
	resultsMu sync.Mutex
	results   []caseResult
)

func recordCase(r caseResult) {
	resultsMu.Lock()
	defer resultsMu.Unlock()
	results = append(results, r)
}

func TestMain(m *testing.M) {
	code := m.Run()
	printResultTable()
	os.Exit(code)
}

func printResultTable() {
	resultsMu.Lock()
	snapshot := append([]caseResult(nil), results...)
	resultsMu.Unlock()

	fmt.Println("\n=== LIVE DRIFT SUITE SUMMARY ===")
	fmt.Printf("%-28s %-6s %-14s %-11s %-5s %-10s %s\n", "CASE", "STATUS", "ENGINE", "VERDICT", "HITS", "ELAPSED", "DETAIL")
	for _, r := range snapshot {
		eng := r.engine
		if eng == "" {
			eng = "-"
		}
		verdict := r.verdict
		if verdict == "" {
			verdict = "-"
		}
		detail := strings.ReplaceAll(r.detail, "\n", " ")
		fmt.Printf("%-28s %-6s %-14s %-11s %-5d %-10s %s\n",
			r.name, r.status, eng, verdict, r.hits, r.elapsed.Round(time.Millisecond), detail)
	}
	fmt.Println("================================")
}

// baseLiveConfig returns a hardened production-like configuration for live drift tests.
func baseLiveConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.AllowPrivate = false
	cfg.ListenAddr = "off"
	cfg.SpillDir = t.TempDir()
	cfg.UpdateCheckEnv = "off"
	cfg.TLSProfile = config.TLSProfileChrome
	cfg.LogLevel = "warn"
	return cfg
}

// newLiveStack constructs a real app.Stack via app.BuildLocalStack with SSRF protection enabled.
func newLiveStack(t *testing.T, customize func(*config.Config)) (*app.Stack, config.Config) {
	t.Helper()
	cfg := baseLiveConfig(t)
	if customize != nil {
		customize(&cfg)
	}
	st, err := app.BuildLocalStack(t.Context(), cfg, app.WithLogWriter(os.Stderr), app.WithBlockStatePath(filepath.Join(t.TempDir(), "engine-blocks.json")))
	if err != nil {
		t.Fatalf("app.BuildLocalStack: %v", err)
	}
	t.Cleanup(st.Close)
	return st, cfg
}

// searchOrSkip executes q via st.Service.Search, failing on parse_drift or schema contract
// breakage while skipping cleanly on transient upstream/network conditions.
func searchOrSkip(t *testing.T, st *app.Stack, caseName, targetEngine string, q engine.Query) (engine.SearchResult, time.Duration) {
	t.Helper()
	start := time.Now()
	res, err := st.Service.Search(t.Context(), q)
	elapsed := time.Since(start)

	if err != nil {
		if isTransientErr(err) {
			recordCase(caseResult{
				name:    caseName,
				status:  "SKIP",
				engine:  targetEngine,
				elapsed: elapsed,
				detail:  err.Error(),
			})
			t.Skipf("transient error: %v", err)
		}
		recordCase(caseResult{
			name:    caseName,
			status:  "FAIL",
			engine:  targetEngine,
			elapsed: elapsed,
			detail:  err.Error(),
		})
		t.Fatalf("search failed: %v", err)
	}

	for _, tel := range res.Engines {
		if tel.Status == engine.StatusParseDrift {
			msg := fmt.Sprintf("parse_drift on %s: %s", tel.Engine, tel.Reason)
			recordCase(caseResult{
				name:    caseName,
				status:  "FAIL",
				engine:  tel.Engine,
				verdict: string(res.Status),
				hits:    len(res.Results),
				elapsed: elapsed,
				detail:  msg,
			})
			t.Fatal(msg)
		}
	}

	if targetEngine != "" {
		tel, found := findEngineTelemetry(res.Engines, targetEngine)
		if !found {
			msg := fmt.Sprintf("missing telemetry for engine %q", targetEngine)
			recordCase(caseResult{
				name:    caseName,
				status:  "FAIL",
				engine:  targetEngine,
				verdict: string(res.Status),
				hits:    len(res.Results),
				elapsed: elapsed,
				detail:  msg,
			})
			t.Fatal(msg)
		}
		if isTransientEngineTelemetry(tel) {
			detail := fmt.Sprintf("%s: %s", tel.Status, tel.Reason)
			recordCase(caseResult{
				name:    caseName,
				status:  "SKIP",
				engine:  targetEngine,
				verdict: string(res.Status),
				hits:    len(res.Results),
				elapsed: elapsed,
				detail:  detail,
			})
			t.Skipf("transient upstream status (%s): %s", tel.Status, tel.Reason)
		}
	} else if res.Status == engine.VerdictUnavailable && allTransientTelemetry(res.Engines) {
		detail := summarizeTelemetry(res.Engines)
		recordCase(caseResult{
			name:    caseName,
			status:  "SKIP",
			verdict: string(res.Status),
			hits:    len(res.Results),
			elapsed: elapsed,
			detail:  detail,
		})
		t.Skipf("all engines transiently unavailable: %s", detail)
	}

	if res.Status == engine.VerdictUnavailable {
		detail := summarizeTelemetry(res.Engines)
		recordCase(caseResult{
			name:    caseName,
			status:  "FAIL",
			engine:  targetEngine,
			verdict: string(res.Status),
			hits:    len(res.Results),
			elapsed: elapsed,
			detail:  detail,
		})
		t.Fatalf("search unavailable: %s", detail)
	}

	return res, elapsed
}

// lookupOrSkip executes a lookup function, skipping cleanly on transient upstream/network errors
// and (when allowNotFound is true) on LookupStatusNotFound, while failing on parse/schema breakage.
func lookupOrSkip(
	t *testing.T,
	caseName string,
	targetEngine string,
	allowNotFound bool,
	fn func(ctx context.Context) (engine.LookupResult, error),
) (engine.LookupResult, time.Duration) {
	t.Helper()
	start := time.Now()
	res, err := fn(t.Context())
	elapsed := time.Since(start)

	if err != nil {
		if isTransientErr(err) {
			recordCase(caseResult{
				name:    caseName,
				status:  "SKIP",
				engine:  targetEngine,
				elapsed: elapsed,
				detail:  err.Error(),
			})
			t.Skipf("transient error: %v", err)
		}
		recordCase(caseResult{
			name:    caseName,
			status:  "FAIL",
			engine:  targetEngine,
			elapsed: elapsed,
			detail:  err.Error(),
		})
		t.Fatalf("lookup failed: %v", err)
	}

	eng := res.SourceEngine
	if eng == "" {
		eng = targetEngine
	}

	switch res.Status {
	case engine.LookupStatusOK:
		return res, elapsed
	case engine.LookupStatusNotFound:
		if allowNotFound {
			recordCase(caseResult{
				name:    caseName,
				status:  "SKIP",
				engine:  eng,
				verdict: string(res.Status),
				elapsed: elapsed,
				detail:  res.Hint,
			})
			t.Skipf("lookup returned not_found: %s", res.Hint)
		}
		msg := fmt.Sprintf("expected known entity, got not_found: %s", res.Hint)
		recordCase(caseResult{
			name:    caseName,
			status:  "FAIL",
			engine:  eng,
			verdict: string(res.Status),
			elapsed: elapsed,
			detail:  msg,
		})
		t.Fatal(msg)
	case engine.LookupStatusUnavailable:
		if isTransientReason(res.Hint) || (allowNotFound && strings.Contains(strings.ToLower(res.Hint), "robots.txt")) {
			recordCase(caseResult{
				name:    caseName,
				status:  "SKIP",
				engine:  eng,
				verdict: string(res.Status),
				elapsed: elapsed,
				detail:  res.Hint,
			})
			t.Skipf("lookup transiently unavailable: %s", res.Hint)
		}
		msg := fmt.Sprintf("lookup unavailable: %s", res.Hint)
		recordCase(caseResult{
			name:    caseName,
			status:  "FAIL",
			engine:  eng,
			verdict: string(res.Status),
			elapsed: elapsed,
			detail:  msg,
		})
		t.Fatal(msg)
	default:
		msg := fmt.Sprintf("unexpected lookup status %q: %s", res.Status, res.Hint)
		recordCase(caseResult{
			name:    caseName,
			status:  "FAIL",
			engine:  eng,
			verdict: string(res.Status),
			elapsed: elapsed,
			detail:  msg,
		})
		t.Fatal(msg)
	}
	return res, elapsed
}

func validateSearchResultSchema(t *testing.T, caseName, targetEngine string, res engine.SearchResult, elapsed time.Duration) {
	t.Helper()
	fail := func(msg string) {
		recordCase(caseResult{
			name:    caseName,
			status:  "FAIL",
			engine:  targetEngine,
			verdict: string(res.Status),
			hits:    len(res.Results),
			elapsed: elapsed,
			detail:  msg,
		})
		t.Fatal(msg)
	}
	if len(res.Results) == 0 {
		fail("expected >= 1 result on status " + string(res.Status))
	}
	for i, item := range res.Results {
		if item.URL == "" || (!strings.HasPrefix(item.URL, "http://") && !strings.HasPrefix(item.URL, "https://")) {
			fail(fmt.Sprintf("result[%d] invalid URL %q", i, item.URL))
		}
		if strings.TrimSpace(item.Title) == "" {
			fail(fmt.Sprintf("result[%d] missing title (url=%q)", i, item.URL))
		}
		if strings.TrimSpace(item.Domain) == "" {
			fail(fmt.Sprintf("result[%d] missing domain (url=%q)", i, item.URL))
		}
		if len(item.Sources) == 0 {
			fail(fmt.Sprintf("result[%d] missing sources (url=%q)", i, item.URL))
		}
	}
}

func validateLookupResultSchema(t *testing.T, caseName, wantEngine string, res engine.LookupResult, elapsed time.Duration) {
	t.Helper()
	eng := res.SourceEngine
	if eng == "" {
		eng = wantEngine
	}
	fail := func(msg string) {
		recordCase(caseResult{
			name:    caseName,
			status:  "FAIL",
			engine:  eng,
			verdict: string(res.Status),
			elapsed: elapsed,
			detail:  msg,
		})
		t.Fatal(msg)
	}
	if wantEngine != "" && res.SourceEngine != wantEngine {
		fail(fmt.Sprintf("sourceEngine = %q, want %q", res.SourceEngine, wantEngine))
	}
	if res.CanonicalURL == "" || (!strings.HasPrefix(res.CanonicalURL, "http://") && !strings.HasPrefix(res.CanonicalURL, "https://")) {
		fail(fmt.Sprintf("invalid canonicalUrl %q", res.CanonicalURL))
	}
	if strings.TrimSpace(res.Title) == "" {
		fail("missing title on ok lookup")
	}
}

func findEngineTelemetry(list []engine.Telemetry, engineID string) (engine.Telemetry, bool) {
	for _, tel := range list {
		if tel.Engine == engineID {
			return tel, true
		}
	}
	return engine.Telemetry{}, false
}

func isTransientEngineTelemetry(tel engine.Telemetry) bool {
	switch tel.Status {
	case engine.StatusRateLimited, engine.StatusTimeout, engine.StatusBlocked, engine.StatusCooldownSkipped:
		return true
	case engine.StatusError:
		return isTransientReason(tel.Reason)
	default:
		return false
	}
}

func allTransientTelemetry(list []engine.Telemetry) bool {
	if len(list) == 0 {
		return false
	}
	for _, tel := range list {
		if !isTransientEngineTelemetry(tel) && tel.Status != engine.StatusDisabled {
			return false
		}
	}
	return true
}

func summarizeTelemetry(list []engine.Telemetry) string {
	parts := make([]string, 0, len(list))
	for _, tel := range list {
		if tel.Reason != "" {
			parts = append(parts, fmt.Sprintf("%s=%s(%s)", tel.Engine, tel.Status, tel.Reason))
		} else {
			parts = append(parts, fmt.Sprintf("%s=%s", tel.Engine, tel.Status))
		}
	}
	return strings.Join(parts, "; ")
}

func isTransientErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if code, ok := serr.CodeOf(err); ok {
		switch code {
		case serr.CodeUpstreamTimeout, serr.CodeFetchFailed, serr.CodeEgressUnavailable,
			serr.CodeRateLimited, serr.CodeQueueTimeout, serr.CodeDaemonUnavailable:
			return true
		}
	}
	return isTransientReason(err.Error())
}

func isTransientReason(reason string) bool {
	lower := strings.ToLower(reason)
	for _, marker := range []string{
		"rate_limited", "rate limited", "http 429", "http 202",
		"http 500", "http 502", "http 503", "http 504",
		"upstream_timeout", "timeout", "deadline exceeded",
		"fetch_failed", "egress_unavailable",
		"blocked", "challenge", "anomaly", "cooldown_skipped",
		"connection refused", "no such host", "network is unreachable",
		"tls handshake", "temporarily unavailable",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	if strings.Contains(lower, "eof") &&
		!strings.Contains(lower, "invalid ") &&
		!strings.Contains(lower, "json:") &&
		!strings.Contains(lower, "parse") &&
		!strings.Contains(lower, "xml") {
		return true
	}
	return false
}

func TestIsTransientReasonParseEOF(t *testing.T) {
	t.Parallel()
	for _, parseErr := range []string{
		"invalid openalex work JSON: unexpected EOF",
		"json: unexpected EOF",
		"parse drift: unexpected EOF",
		"invalid arXiv Atom XML: unexpected EOF",
	} {
		if isTransientReason(parseErr) {
			t.Fatalf("parse error %q must NOT be treated as transient", parseErr)
		}
	}
	for _, trans := range []string{
		"fetch_failed: unexpected EOF",
		"EOF",
	} {
		if !isTransientReason(trans) {
			t.Fatalf("transport error %q should be treated as transient", trans)
		}
	}
}
