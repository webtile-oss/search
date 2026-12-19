package engine

import (
	"context"
	"net"
	"net/http"
	"time"
)

// RateLimitPolicy declares an engine's per-engine concurrency, token-bucket rate budget,
// and optional circuit-breaker overrides.
type RateLimitPolicy struct {
	MaxConcurrency      int
	RequestsPerSecond   float64
	Burst               int
	FailureThreshold    int           // Optional consecutive-failure override before opening circuit (0 uses scheduler default).
	TimeoutOpenCooldown time.Duration // Optional minimum cooldown when timeout/error trips the circuit (0 uses standard backoff ladder).
}

// HTTPRequest describes an outbound HTTP request executed by an upstream engine.
type HTTPRequest struct {
	Method       string
	URL          string
	Headers      http.Header
	Body         []byte
	AllowedHosts []string // Fixed host allowlist enforced per engine (D3); redirects off-host are refused.
	NoRedirects  bool     // When true, 3xx responses are not followed (m10/m11: BYOK & SearXNG).
	PinnedHost   bool     // When true, allow configured private/LAN/Tailscale host on pinned client (SearXNG).
	Tier         Tier     // TierA uses honest stdlib HTTP/2; TierB uses configured TLSProfile (D2 chrome default); TierC uses stdlib no-redirect.
	MaxBodyBytes int64    // Zero uses the client default (4 MiB).
}

// HTTPResponse holds a bounded, decompressed upstream HTTP response.
type HTTPResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
	FinalURL   string
	Duration   time.Duration
}

// HTTPDoer executes bounded, SSRF-safe, host-locked HTTP requests for engines.
type HTTPDoer interface {
	Do(ctx context.Context, req HTTPRequest) (HTTPResponse, error)
}

// NormalizedURL holds the canonical, de-cloaked representation of a result URL.
type NormalizedURL struct {
	Canonical   string
	CanonicalID string
	Domain      string
	Cloaked     bool
}

// URLNormalizer unwraps search redirect wrappers, strips tracking parameters, and computes dedup keys.
type URLNormalizer interface {
	Normalize(rawURL string) (NormalizedURL, error)
}

// CacheStats summarizes in-memory LRU cache usage for diagnostics and metrics.
type CacheStats struct {
	Enabled   bool  `json:"enabled"`
	Entries   int   `json:"entries"`
	UsedBytes int64 `json:"usedBytes"`
	MaxBytes  int64 `json:"maxBytes"`
	Hits      int64 `json:"hits"`
	Misses    int64 `json:"misses"`
	Evictions int64 `json:"evictions"`
}

// ResultCache is a bounded in-memory TTL LRU cache for normalized search and lookup results.
type ResultCache interface {
	Get(key string) (val any, age time.Duration, ok bool)
	Set(key string, val any, ttl time.Duration, costBytes int64)
	Stats() CacheStats
}

// CircuitInfo reports the current circuit breaker state for one engine.
type CircuitInfo struct {
	State             string
	CooldownRemaining time.Duration
}

// Scheduler coordinates split web/vertical semaphores, per-engine rate limits,
// circuit breakers, and cancel-safe singleflight coalescing.
type Scheduler interface {
	RegisterPolicy(engineID string, policy RateLimitPolicy)
	Acquire(ctx context.Context, engineID string, tier Tier) (release func(), err error)
	Allow(engineID string) (ok bool, retryAfter time.Duration)
	RecordOutcome(engineID string, status Status, retryAfter time.Duration)
	Circuit(engineID string) CircuitInfo
	DoSingleflight(ctx context.Context, key string, fn func(ctx context.Context) (any, error)) (any, error)
}

// MetricsRecorder captures Prometheus-compatible operational telemetry without storing raw queries or keys.
type MetricsRecorder interface {
	RecordSearch(vertical Vertical, verdict Verdict, duration time.Duration, cacheHit bool)
	RecordEngine(engineID string, tier Tier, status Status, duration time.Duration)
	RecordLookup(kind LookupKind, status LookupStatus, duration time.Duration, cacheHit bool)
	RecordCircuitState(engineID string, state string)
}

// UpdateNoticeProvider returns the update or sibling-release notice for a successful tool result. The MCP server
// decides how often a session asks for it.
type UpdateNoticeProvider interface {
	PendingNotice() string
}

// EgressStatus describes the live status of the configured outbound egress layer.
type EgressStatus struct {
	Mode              string   `json:"mode"`
	Healthy           bool     `json:"healthy"`
	Detail            string   `json:"detail,omitempty"`
	DuplicateKeyPaths []string `json:"duplicateKeyPaths,omitempty"`
}

// EgressController provides outbound dialing (direct or rootless wireguard-go netstack).
type EgressController interface {
	Mode() string
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	Status(ctx context.Context) EgressStatus
	Close() error
}
