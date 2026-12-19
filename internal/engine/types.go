// Package engine defines the shared search, lookup, telemetry, reranking, and service interfaces
// and wire types used across all webtile-search subsystems.
package engine

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/webtile-oss/search/internal/serr"
)

// maxQueryRunes is the longest query, batch query or lookup target in characters. It counts characters, not UTF-8 bytes,
// so a query in a script that needs three bytes per character gets the same room as an ASCII one.
const maxQueryRunes = 512

// Tier classifies an upstream search engine by provenance and activation policy.
type Tier string

const (
	// TierA denotes official, documented public zero-key vertical APIs.
	TierA Tier = "A"
	// TierB denotes best-effort keyless general web metasearch engines.
	TierB Tier = "B"
	// TierC denotes opt-in self-hosted (SearXNG) or paid BYOK engines.
	TierC Tier = "C"
)

// Vertical names a search domain category.
type Vertical string

// Supported search vertical categories.
const (
	VerticalAuto        Vertical = "auto"
	VerticalWeb         Vertical = "web"
	VerticalCode        Vertical = "code"
	VerticalPackages    Vertical = "packages"
	VerticalPapers      Vertical = "papers"
	VerticalDiscussions Vertical = "discussions"
	VerticalReference   Vertical = "reference"
	VerticalDocs        Vertical = "docs"
	VerticalNews        Vertical = "news"
)

// ValidVertical reports whether v is a recognized Vertical value.
func ValidVertical(v Vertical) bool {
	switch v {
	case VerticalAuto, VerticalWeb, VerticalCode, VerticalPackages,
		VerticalPapers, VerticalDiscussions, VerticalReference, VerticalDocs, VerticalNews:
		return true
	default:
		return false
	}
}

// TimeRange filters results by recency where supported by upstream engines.
type TimeRange string

// Supported recency filter windows.
const (
	TimeRangeAny   TimeRange = "any"
	TimeRangeDay   TimeRange = "day"
	TimeRangeWeek  TimeRange = "week"
	TimeRangeMonth TimeRange = "month"
	TimeRangeYear  TimeRange = "year"
)

// SafeSearch controls safe-search filtering where supported.
type SafeSearch string

// Supported safe-search filtering levels.
const (
	SafeSearchOff      SafeSearch = "off"
	SafeSearchModerate SafeSearch = "moderate"
	SafeSearchStrict   SafeSearch = "strict"
)

// Status is the closed per-engine outcome enum reported in every search response (M3).
type Status string

// Closed per-engine outcome states.
const (
	StatusOK              Status = "ok"
	StatusEmpty           Status = "empty"
	StatusBlocked         Status = "blocked"
	StatusRateLimited     Status = "rate_limited"
	StatusParseDrift      Status = "parse_drift"
	StatusTimeout         Status = "timeout"
	StatusCooldownSkipped Status = "cooldown_skipped"
	StatusError           Status = "error"
	StatusDisabled        Status = "disabled"
)

// Verdict is the honest 3-state overall search outcome (M3).
type Verdict string

// Closed overall search verdicts.
const (
	VerdictOK          Verdict = "ok"
	VerdictPartial     Verdict = "partial"
	VerdictUnavailable Verdict = "unavailable"
)

// LookupStatus is the honest 3-state outcome for direct entity lookups.
type LookupStatus string

// Closed direct entity lookup states.
const (
	LookupStatusOK          LookupStatus = "ok"
	LookupStatusNotFound    LookupStatus = "not_found"
	LookupStatusUnavailable LookupStatus = "unavailable"
)

// LookupKind enumerates supported direct primary-source entity lookups.
type LookupKind string

// Supported direct primary-source entity lookup kinds.
const (
	LookupKindPackage LookupKind = "package"
	LookupKindRepo    LookupKind = "repo"
	LookupKindPaper   LookupKind = "paper"
	LookupKindWiki    LookupKind = "wiki"
	LookupKindLLMsTxt LookupKind = "llms_txt"
)

// Query is the normalized request for a single search.
type Query struct {
	Query            string     `json:"query"`
	Vertical         Vertical   `json:"vertical,omitempty"`
	MaxResults       int        `json:"maxResults,omitempty"`
	TimeRange        TimeRange  `json:"timeRange,omitempty"`
	IncludeDomains   []string   `json:"includeDomains,omitempty"`
	ExcludeDomains   []string   `json:"excludeDomains,omitempty"`
	IncludeEngines   []string   `json:"includeEngines,omitempty"`
	ExcludeEngines   []string   `json:"excludeEngines,omitempty"`
	Language         string     `json:"language,omitempty"`
	Region           string     `json:"region,omitempty"`
	SafeSearch       SafeSearch `json:"safeSearch,omitempty"`
	MaxSnippetChars  int        `json:"maxSnippetChars,omitempty"`
	MaxResponseChars int        `json:"maxResponseChars,omitempty"`
	TimeoutMs        int        `json:"timeoutMs,omitempty"`
	NoCache          bool       `json:"noCache,omitempty"`
}

// ApplyDefaults fills unset Query fields with canonical defaults and validates bounds.
func (q *Query) ApplyDefaults() error {
	q.Query = strings.TrimSpace(q.Query)
	if q.Query == "" || utf8.RuneCountInString(q.Query) > maxQueryRunes {
		return serr.New(serr.CodeInvalidRequest, "query must be 1 to 512 characters")
	}
	if q.Vertical == "" {
		q.Vertical = VerticalAuto
	}
	if !ValidVertical(q.Vertical) {
		return serr.New(serr.CodeInvalidRequest, "invalid vertical: "+string(q.Vertical))
	}
	if q.MaxResults == 0 {
		q.MaxResults = 10
	}
	if q.MaxResults < 1 || q.MaxResults > 50 {
		return serr.New(serr.CodeInvalidRequest, "maxResults must be between 1 and 50")
	}
	if q.TimeRange == "" {
		q.TimeRange = TimeRangeAny
	}
	switch q.TimeRange {
	case TimeRangeAny, TimeRangeDay, TimeRangeWeek, TimeRangeMonth, TimeRangeYear:
	default:
		return serr.New(serr.CodeInvalidRequest, "invalid timeRange: "+string(q.TimeRange))
	}
	if q.SafeSearch == "" {
		q.SafeSearch = SafeSearchModerate
	}
	switch q.SafeSearch {
	case SafeSearchOff, SafeSearchModerate, SafeSearchStrict:
	default:
		return serr.New(serr.CodeInvalidRequest, "invalid safeSearch: "+string(q.SafeSearch))
	}
	if len(q.IncludeDomains) > 20 || len(q.ExcludeDomains) > 20 {
		return serr.New(serr.CodeInvalidFilter, "includeDomains and excludeDomains accept at most 20 entries each")
	}
	if q.MaxSnippetChars == 0 {
		q.MaxSnippetChars = 320
	}
	if q.MaxSnippetChars < 80 || q.MaxSnippetChars > 2000 {
		return serr.New(serr.CodeInvalidRequest, "maxSnippetChars must be between 80 and 2000")
	}
	if q.MaxResponseChars == 0 {
		q.MaxResponseChars = 24000
	}
	if q.MaxResponseChars < 2000 || q.MaxResponseChars > 100000 {
		return serr.New(serr.CodeInvalidRequest, "maxResponseChars must be between 2000 and 100000")
	}
	if q.TimeoutMs == 0 {
		q.TimeoutMs = 8000
	}
	if q.TimeoutMs < 1000 || q.TimeoutMs > 30000 {
		return serr.New(serr.CodeInvalidRequest, "timeoutMs must be between 1000 and 30000")
	}
	return nil
}

// BatchQueryItem is one object element in BatchRequest.Queries (m3: objects only, no string/object union).
type BatchQueryItem struct {
	Query          string    `json:"query"`
	Vertical       Vertical  `json:"vertical,omitempty"`
	MaxResults     int       `json:"maxResults,omitempty"`
	TimeRange      TimeRange `json:"timeRange,omitempty"`
	IncludeDomains []string  `json:"includeDomains,omitempty"`
	ExcludeDomains []string  `json:"excludeDomains,omitempty"`
	IncludeEngines []string  `json:"includeEngines,omitempty"`
	ExcludeEngines []string  `json:"excludeEngines,omitempty"`
}

// BatchRequest executes up to 10 queries concurrently with Scrape-aligned spillToFiles shaping (M4).
type BatchRequest struct {
	Queries        []BatchQueryItem `json:"queries"`
	Vertical       Vertical         `json:"vertical,omitempty"`
	MaxResults     int              `json:"maxResults,omitempty"`
	TimeRange      TimeRange        `json:"timeRange,omitempty"`
	IncludeDomains []string         `json:"includeDomains,omitempty"`
	ExcludeDomains []string         `json:"excludeDomains,omitempty"`
	IncludeEngines []string         `json:"includeEngines,omitempty"`
	ExcludeEngines []string         `json:"excludeEngines,omitempty"`
	TimeoutMs      int              `json:"timeoutMs,omitempty"`
	MaxTotalChars  int              `json:"maxTotalChars,omitempty"`
	SpillToFiles   *bool            `json:"spillToFiles,omitempty"`
	NoCache        bool             `json:"noCache,omitempty"`
}

// ApplyDefaults fills unset BatchRequest fields, sets SpillToFiles to defaultSpill if nil,
// and validates batch bounds and per-item query constraints.
func (b *BatchRequest) ApplyDefaults(defaultSpill bool) error {
	if len(b.Queries) == 0 || len(b.Queries) > 10 {
		return serr.New(serr.CodeInvalidRequest, "queries must contain between 1 and 10 items")
	}
	if b.Vertical == "" {
		b.Vertical = VerticalAuto
	}
	if !ValidVertical(b.Vertical) {
		return serr.New(serr.CodeInvalidRequest, "invalid batch vertical: "+string(b.Vertical))
	}
	if b.MaxResults == 0 {
		b.MaxResults = 5
	}
	if b.MaxResults < 1 || b.MaxResults > 20 {
		return serr.New(serr.CodeInvalidRequest, "batch maxResults must be between 1 and 20")
	}
	if b.TimeRange == "" {
		b.TimeRange = TimeRangeAny
	}
	switch b.TimeRange {
	case TimeRangeAny, TimeRangeDay, TimeRangeWeek, TimeRangeMonth, TimeRangeYear:
	default:
		return serr.New(serr.CodeInvalidRequest, "invalid batch timeRange: "+string(b.TimeRange))
	}
	if b.TimeoutMs == 0 {
		b.TimeoutMs = 15000
	}
	if b.TimeoutMs < 1000 || b.TimeoutMs > 60000 {
		return serr.New(serr.CodeInvalidRequest, "batch timeoutMs must be between 1000 and 60000")
	}
	if b.MaxTotalChars == 0 {
		b.MaxTotalChars = 80000
	}
	if b.MaxTotalChars < 4000 || b.MaxTotalChars > 500000 {
		return serr.New(serr.CodeInvalidRequest, "batch maxTotalChars must be between 4000 and 500000")
	}
	if b.SpillToFiles == nil {
		v := defaultSpill
		b.SpillToFiles = &v
	}
	for i := range b.Queries {
		item := &b.Queries[i]
		item.Query = strings.TrimSpace(item.Query)
		if item.Query == "" || utf8.RuneCountInString(item.Query) > maxQueryRunes {
			return serr.New(serr.CodeInvalidRequest, "each batch query must be 1 to 512 characters")
		}
		if item.Vertical != "" && !ValidVertical(item.Vertical) {
			return serr.New(serr.CodeInvalidRequest, "invalid item vertical: "+string(item.Vertical))
		}
		if item.MaxResults < 0 || item.MaxResults > 50 {
			return serr.New(serr.CodeInvalidRequest, "item maxResults must be between 1 and 50")
		}
		if item.TimeRange != "" {
			switch item.TimeRange {
			case TimeRangeAny, TimeRangeDay, TimeRangeWeek, TimeRangeMonth, TimeRangeYear:
			default:
				return serr.New(serr.CodeInvalidRequest, "invalid item timeRange: "+string(item.TimeRange))
			}
		}
		if len(item.IncludeDomains) > 20 || len(item.ExcludeDomains) > 20 {
			return serr.New(serr.CodeInvalidFilter, "includeDomains and excludeDomains accept at most 20 entries each")
		}
	}
	return nil
}

// LookupRequest performs a direct primary-source entity lookup without general SERP noise.
type LookupRequest struct {
	Kind      LookupKind `json:"kind"`
	Target    string     `json:"target"`
	Ecosystem string     `json:"ecosystem,omitempty"`
	TimeoutMs int        `json:"timeoutMs,omitempty"`
	MaxChars  int        `json:"maxChars,omitempty"`
	NoCache   bool       `json:"noCache,omitempty"`
}

// ApplyDefaults validates and fills LookupRequest defaults, resolving eco:name conflicts (m3).
func (r *LookupRequest) ApplyDefaults() error {
	r.Target = strings.TrimSpace(r.Target)
	if r.Target == "" || utf8.RuneCountInString(r.Target) > maxQueryRunes {
		return serr.New(serr.CodeInvalidRequest, "target must be 1 to 512 characters")
	}
	switch r.Kind {
	case LookupKindPackage, LookupKindRepo, LookupKindPaper, LookupKindWiki, LookupKindLLMsTxt:
	default:
		return serr.New(serr.CodeInvalidRequest, "invalid lookup kind: "+string(r.Kind))
	}
	r.Ecosystem = strings.ToLower(strings.TrimSpace(r.Ecosystem))
	if r.Kind == LookupKindPackage {
		if prefix, rest, ok := strings.Cut(r.Target, ":"); ok {
			p := strings.ToLower(strings.TrimSpace(prefix))
			if isKnownEcosystem(p) {
				if r.Ecosystem != "" && r.Ecosystem != p {
					return serr.New(serr.CodeInvalidRequest, "conflicting package ecosystem between field "+r.Ecosystem+" and target prefix "+p)
				}
				r.Ecosystem = p
				r.Target = strings.TrimSpace(rest)
			}
		}
		if !isKnownEcosystem(r.Ecosystem) {
			return serr.New(serr.CodeInvalidRequest, "package lookup requires ecosystem npm, pypi, cargo, or go")
		}
		if r.Target == "" {
			return serr.New(serr.CodeInvalidRequest, "package target name is empty")
		}
	}
	if r.TimeoutMs == 0 {
		r.TimeoutMs = 8000
	}
	if r.TimeoutMs < 1000 || r.TimeoutMs > 20000 {
		return serr.New(serr.CodeInvalidRequest, "timeoutMs must be between 1000 and 20000")
	}
	if r.MaxChars == 0 {
		r.MaxChars = 12000
	}
	if r.MaxChars < 1000 || r.MaxChars > 30000 {
		return serr.New(serr.CodeInvalidRequest, "maxChars must be between 1000 and 30000")
	}
	return nil
}

func isKnownEcosystem(eco string) bool {
	switch eco {
	case "npm", "pypi", "cargo", "go":
		return true
	default:
		return false
	}
}

// SourceAttribution records one upstream engine's contribution to a fused result.
type SourceAttribution struct {
	Engine string `json:"engine"`
	Tier   Tier   `json:"tier"`
	Rank   int    `json:"rank"`
}

// RawHit is a single un-fused item returned by one upstream Engine.
type RawHit struct {
	URL         string         `json:"url"`
	Title       string         `json:"title"`
	Snippet     string         `json:"snippet"`
	PublishedAt string         `json:"publishedAt,omitempty"`
	Vertical    Vertical       `json:"vertical"`
	License     string         `json:"license,omitempty"`
	Attribution string         `json:"attribution,omitempty"`
	Structured  map[string]any `json:"structured,omitempty"`
}

// ResultItem is a deduplicated, de-cloaked, fused search result returned to callers.
type ResultItem struct {
	Rank        int                 `json:"rank"`
	URL         string              `json:"url"`
	CanonicalID string              `json:"-"`
	Title       string              `json:"title"`
	Snippet     string              `json:"snippet"`
	Domain      string              `json:"domain"`
	Vertical    Vertical            `json:"vertical"`
	PublishedAt string              `json:"publishedAt,omitempty"`
	Score       float64             `json:"score"`
	Sources     []SourceAttribution `json:"sources"`
	Cloaked     bool                `json:"cloaked,omitempty"`
	License     string              `json:"license,omitempty"`
	Attribution string              `json:"attribution,omitempty"`
	Structured  map[string]any      `json:"structured,omitempty"`
}

// Telemetry reports per-engine health, count, and latency for a query.
type Telemetry struct {
	Engine      string `json:"engine"`
	Tier        Tier   `json:"tier"`
	Status      Status `json:"status"`
	ResultCount int    `json:"resultCount"`
	DurationMs  int64  `json:"durationMs"`
	Reason      string `json:"reason,omitempty"`
	RetryAfterS int    `json:"retryAfterSeconds,omitempty"`
}

// RoutingInfo explains why the rule-based router selected its engines.
type RoutingInfo struct {
	RequestedVertical Vertical `json:"requestedVertical"`
	ResolvedVertical  Vertical `json:"resolvedVertical"`
	SelectedEngines   []string `json:"selectedEngines"`
	Reason            string   `json:"reason"`
}

// SearchResult is the top-level response for single search calls.
type SearchResult struct {
	Status            Verdict      `json:"status"`
	Query             string       `json:"query"`
	Routing           RoutingInfo  `json:"routing"`
	Results           []ResultItem `json:"results"`
	Engines           []Telemetry  `json:"engines"`
	TotalCandidates   int          `json:"totalCandidates"`
	Truncated         bool         `json:"truncated"`
	SingleEngineEmpty bool         `json:"singleEngineEmpty,omitempty"`
	CacheHit          bool         `json:"cacheHit"`
	AgeMs             int64        `json:"ageMs,omitempty"`
	DurationMs        int64        `json:"durationMs"`
}

// BatchItemResult holds one query's outcome inside BatchResult.
type BatchItemResult struct {
	Index          int          `json:"index"`
	Query          string       `json:"query"`
	Status         Verdict      `json:"status"`
	Results        []ResultItem `json:"results,omitempty"`
	FullOutputPath string       `json:"fullOutputPath,omitempty"`
	Engines        []Telemetry  `json:"engines"`
	TotalResults   int          `json:"totalResults"`
	CacheHit       bool         `json:"cacheHit"`
	Error          string       `json:"error,omitempty"`
	ErrorCode      string       `json:"errorCode,omitempty"`
}

// BatchResult is the response for search_batch calls.
type BatchResult struct {
	Items          []BatchItemResult `json:"items"`
	Succeeded      int               `json:"succeeded"`
	Partial        int               `json:"partial"`
	Failed         int               `json:"failed"`
	SpilledToFiles bool              `json:"spilledToFiles"`
	DurationMs     int64             `json:"durationMs"`
}

// LookupLink is an authoritative URL associated with a direct LookupResult.
type LookupLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// LookupResult is the structured response for direct entity lookups.
type LookupResult struct {
	Status       LookupStatus   `json:"status"`
	Kind         LookupKind     `json:"kind"`
	Target       string         `json:"target"`
	CanonicalURL string         `json:"canonicalUrl,omitempty"`
	Title        string         `json:"title,omitempty"`
	Summary      string         `json:"summary,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	Links        []LookupLink   `json:"links,omitempty"`
	License      string         `json:"license,omitempty"`
	Attribution  string         `json:"attribution,omitempty"`
	Hint         string         `json:"hint,omitempty"`
	SourceEngine string         `json:"sourceEngine"`
	CacheHit     bool           `json:"cacheHit"`
	AgeMs        int64          `json:"ageMs,omitempty"`
	DurationMs   int64          `json:"durationMs"`
}

// Info describes a registered engine's live status and requirements.
type Info struct {
	ID                  string     `json:"id"`
	Tier                Tier       `json:"tier"`
	Verticals           []Vertical `json:"verticals"`
	SupportsSearch      bool       `json:"supportsSearch"`
	SupportsLookup      bool       `json:"supportsLookup"`
	Enabled             bool       `json:"enabled"`
	RequiresKey         bool       `json:"requiresKey"`
	KeyConfigured       bool       `json:"keyConfigured"`
	KeySource           string     `json:"keySource,omitempty"`
	CircuitState        string     `json:"circuitState"`
	CooldownRemainingMs int64      `json:"cooldownRemainingMs,omitempty"`
	DefaultLicense      string     `json:"defaultLicense,omitempty"`
	RateLimit           string     `json:"rateLimit,omitempty"`
}

// SiblingStatus reports read-only PATH presence of sibling Webtile tools.
type SiblingStatus struct {
	ScrapeDetected bool `json:"scrapeDetected"`
	FocusDetected  bool `json:"focusDetected"`
	TrackDetected  bool `json:"trackDetected"`
}

// EnginesResult is the response for the engines inspection tool and REST endpoint.
type EnginesResult struct {
	Engines      []Info        `json:"engines"`
	Siblings     SiblingStatus `json:"siblings"`
	EgressMode   string        `json:"egressMode"`
	CacheEnabled bool          `json:"cacheEnabled"`
	Version      string        `json:"version"`
	Hints        []string      `json:"hints,omitempty"`
}

// Response is returned by one Engine.Search invocation.
type Response struct {
	Status     Status
	Hits       []RawHit
	Reason     string
	RetryAfter time.Duration
	Duration   time.Duration
}

// Engine is implemented by every Tier A, Tier B, and Tier C search provider.
type Engine interface {
	ID() string
	Tier() Tier
	Verticals() []Vertical
	SupportsSearch() bool
	Enabled() bool
	RequiresKey() bool
	KeyConfigured() bool
	KeySource() string
	DefaultLicense() string
	RateLimitDesc() string
	RatePolicy() RateLimitPolicy
	Search(ctx context.Context, q Query) Response
}

// ConjunctiveEngine is optionally implemented by engines whose upstream matches only results
// containing every query term (GitHub, Stack Exchange, HN Algolia, Mwmbl). Long
// natural-language queries return nothing from them, so the pipeline retries an empty
// response once with the query's core keywords.
type ConjunctiveEngine interface {
	Engine
	ConjunctiveMatch() bool
}

// FallbackEngine is optionally implemented by engines that only stand in for another engine
// (FallbackFor) while that engine is in cooldown (no shipped engine uses it yet). Automatic
// routing never selects them directly; explicit includeEngines still can.
type FallbackEngine interface {
	Engine
	FallbackFor() string
}

// KeywordFocusedEngine is optionally implemented by fuzzy engines (Wikipedia) that answer a
// long natural-language question with loosely related pages. The pipeline sends them the
// question's core keywords and drops hits whose title shares no content word with it.
type KeywordFocusedEngine interface {
	Engine
	PrefersCoreKeywords() bool
}

// LookupEngine is optionally implemented by engines supporting direct primary-source entity lookups.
type LookupEngine interface {
	Engine
	LookupKinds() []LookupKind
	Lookup(ctx context.Context, req LookupRequest) (LookupResult, error)
}

// Reranker is the pluggable semantic/custom reranking interface (mirrors webtile-focus symsearch.Scorer).
type Reranker interface {
	Rerank(ctx context.Context, query string, candidates []ResultItem) ([]float64, error)
}

// Service is the unified application contract shared by CLI, HTTP API, MCP server, and daemon IPC client.
type Service interface {
	Search(ctx context.Context, q Query) (SearchResult, error)
	SearchBatch(ctx context.Context, req BatchRequest) (BatchResult, error)
	Lookup(ctx context.Context, req LookupRequest) (LookupResult, error)
	Engines(ctx context.Context, vertical Vertical) (EnginesResult, error)
	Readiness(ctx context.Context) ReadinessInfo
}

// ReadinessInfo is returned by GET /health/readiness and checked on daemon attachment (M5).
type ReadinessInfo struct {
	Ready                  bool   `json:"ready"`
	Version                string `json:"version"`
	EgressMode             string `json:"egressMode"`
	AllowPrivate           bool   `json:"allowPrivate"`
	CredentialsFingerprint string `json:"credentialsFingerprint"`
	HealthyTierA           int    `json:"healthyTierA"`
	HealthyTierB           int    `json:"healthyTierB"`
	HealthyTierC           int    `json:"healthyTierC"`
	// AutoStarted reports a daemon that a client started on demand. Clients replace only such a daemon
	// when it runs an older release; an explicitly started "serve" is never stopped by a client.
	AutoStarted bool `json:"autoStarted"`
}
