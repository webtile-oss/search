package byok

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

const (
	searxngBaseCooldown   = 15 * time.Second
	searxngMaxCooldown    = 60 * time.Second
	searxngMaxRetryAfter  = 5 * time.Minute
	searxngMaxInfoboxURLs = 5
	searxngMaxInfoboxAttr = 6
	searxngMaxUnrespShown = 5
)

type searxngInstance struct {
	baseURL             string
	host                string
	consecutiveFailures int
	cooldownUntil       time.Time
}

// SearXNG implements the Tier C self-hosted SearXNG bridge (m10: PinnedHost + NoRedirects),
// supporting single-instance and multi-instance failover pools across loopback, LAN, and Tailscale.
type SearXNG struct {
	doer      engine.HTTPDoer
	keySource string
	now       func() time.Time

	mu        sync.Mutex
	instances []*searxngInstance
	cursor    int
}

// NewSearXNG constructs a SearXNG engine from cfg.Credentials.EffectiveSearXNGURLs()
// (supporting both WEBTILE_SEARCH_SEARXNG_URL and WEBTILE_SEARCH_SEARXNG_URLS).
func NewSearXNG(doer engine.HTTPDoer, cfg config.Config) *SearXNG {
	rawURLs := cfg.Credentials.EffectiveSearXNGURLs()
	instances := make([]*searxngInstance, 0, len(rawURLs))
	seen := make(map[string]bool, len(rawURLs))

	for _, raw := range rawURLs {
		base, host, ok := parseSearXNGURL(raw)
		if !ok {
			continue
		}
		key := strings.ToLower(base)
		if seen[key] {
			continue
		}
		seen[key] = true
		instances = append(instances, &searxngInstance{
			baseURL: base,
			host:    host,
		})
	}

	src := "none"
	if len(instances) > 0 {
		src = resolveSource(cfg.Credentials, "searxng", instances[0].baseURL)
	}
	return &SearXNG{
		doer:      doer,
		keySource: src,
		now:       time.Now,
		instances: instances,
	}
}

func parseSearXNGURL(raw string) (base, host string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery {
		return "", "", false
	}
	u.Scheme = scheme
	u.Fragment = ""
	u.RawFragment = ""
	return strings.TrimRight(u.String(), "/"), strings.ToLower(u.Hostname()), true
}

// ID returns the canonical engine identifier.
func (s *SearXNG) ID() string { return "searxng" }

// Tier returns TierC.
func (s *SearXNG) Tier() engine.Tier { return engine.TierC }

// Verticals returns the supported verticals for SearXNG.
func (s *SearXNG) Verticals() []engine.Vertical {
	return []engine.Vertical{
		engine.VerticalWeb,
		engine.VerticalNews,
		engine.VerticalDocs,
		engine.VerticalCode,
		engine.VerticalPapers,
	}
}

// SupportsSearch reports whether SearXNG supports search queries.
func (s *SearXNG) SupportsSearch() bool { return true }

// Enabled reports whether at least one valid SearXNG URL is configured.
func (s *SearXNG) Enabled() bool { return len(s.instances) > 0 }

// RequiresKey reports whether SearXNG requires configuration.
func (s *SearXNG) RequiresKey() bool { return true }

// KeyConfigured reports whether a valid SearXNG URL is configured.
func (s *SearXNG) KeyConfigured() bool { return s.Enabled() }

// KeySource returns the provenance label for the configured SearXNG URL(s).
func (s *SearXNG) KeySource() string { return s.keySource }

// DefaultLicense returns the default license identifier.
func (s *SearXNG) DefaultLicense() string { return "" }

// InstanceCount returns the number of validated SearXNG instances in the pool.
func (s *SearXNG) InstanceCount() int { return len(s.instances) }

// RateLimitDesc returns a human-readable rate limit description.
func (s *SearXNG) RateLimitDesc() string {
	scale := s.poolRateScale()
	if scale == 1 {
		return "8 concurrent, 10 req/s"
	}
	return fmt.Sprintf("%d concurrent, %d req/s (%d instances)", 8*scale, 10*scale, len(s.instances))
}

// RatePolicy returns the per-engine concurrency and token-bucket policy.
func (s *SearXNG) RatePolicy() engine.RateLimitPolicy {
	scale := s.poolRateScale()
	return engine.RateLimitPolicy{
		MaxConcurrency:    8 * scale,
		RequestsPerSecond: 10.0 * float64(scale),
		Burst:             16 * scale,
	}
}

func (s *SearXNG) poolRateScale() int {
	n := len(s.instances)
	if n <= 1 {
		return 1
	}
	if n > 4 {
		return 4
	}
	return n
}

type searxngResponse struct {
	Results             []searxngResult   `json:"results"`
	Infoboxes           []searxngInfobox  `json:"infoboxes"`
	UnresponsiveEngines []json.RawMessage `json:"unresponsive_engines"`
}

type searxngResult struct {
	URL           string   `json:"url"`
	Title         string   `json:"title"`
	Content       string   `json:"content"`
	Snippet       string   `json:"snippet"`
	PublishedDate string   `json:"publishedDate"`
	PubDate       string   `json:"pubdate"`
	Engine        string   `json:"engine"`
	Engines       []string `json:"engines"`
	Positions     []int    `json:"positions"`
	Score         float64  `json:"score"`
	Category      string   `json:"category"`
}

type searxngInfobox struct {
	Infobox    string              `json:"infobox"`
	ID         string              `json:"id"`
	Content    string              `json:"content"`
	URLs       []searxngInfoboxURL `json:"urls"`
	Attributes []json.RawMessage   `json:"attributes"`
	Engine     string              `json:"engine"`
	Engines    []string            `json:"engines"`
}

type searxngInfoboxURL struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

// Search queries the configured self-hosted SearXNG JSON API pool with PinnedHost,
// NoRedirects, and automatic failover across healthy instances.
func (s *SearXNG) Search(ctx context.Context, q engine.Query) engine.Response {
	start := s.now()
	if !s.Enabled() {
		return engine.Response{Status: engine.StatusDisabled, Reason: "searxng URL not configured", Duration: s.now().Sub(start)}
	}
	if s.doer == nil {
		return engine.Response{Status: engine.StatusError, Reason: "http doer is nil", Duration: s.now().Sub(start)}
	}

	candidates := s.orderedCandidates()
	var lastResp engine.Response
	var haveLast bool

	for attempt, inst := range candidates {
		if attempt > 0 && ctx.Err() != nil {
			break
		}
		attemptCtx := ctx
		var cancel context.CancelFunc
		if len(candidates) > 1 && attempt < len(candidates)-1 {
			if deadline, hasDeadline := ctx.Deadline(); hasDeadline {
				rem := time.Until(deadline)
				if rem > time.Second {
					budget := max(rem/2, 500*time.Millisecond)
					attemptCtx, cancel = context.WithTimeout(ctx, budget)
				}
			}
		}

		resp, degradedEmpty := s.searchInstance(attemptCtx, inst, q)
		if cancel != nil {
			cancel()
		}

		if resp.Status == engine.StatusOK {
			s.recordSuccess(inst)
			resp.Duration = s.now().Sub(start)
			return resp
		}

		if resp.Status == engine.StatusEmpty {
			s.recordSuccess(inst)
			if degradedEmpty && attempt < len(candidates)-1 {
				lastResp = resp
				haveLast = true
				continue
			}
			resp.Duration = s.now().Sub(start)
			return resp
		}

		s.recordFailure(inst, resp.Status, resp.RetryAfter)
		lastResp = resp
		haveLast = true
	}

	if haveLast {
		lastResp.Duration = s.now().Sub(start)
		return lastResp
	}
	return engine.Response{
		Status:   engine.StatusError,
		Reason:   "no SearXNG instances available",
		Duration: s.now().Sub(start),
	}
}

func (s *SearXNG) orderedCandidates() []*searxngInstance {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	n := len(s.instances)
	if n == 0 {
		return nil
	}
	if n == 1 {
		return []*searxngInstance{s.instances[0]}
	}

	start := s.cursor % n
	s.cursor++

	healthy := make([]*searxngInstance, 0, n)
	cooling := make([]*searxngInstance, 0, n)
	for i := range n {
		inst := s.instances[(start+i)%n]
		if inst.cooldownUntil.IsZero() || !now.Before(inst.cooldownUntil) {
			healthy = append(healthy, inst)
		} else {
			cooling = append(cooling, inst)
		}
	}
	if len(cooling) > 1 {
		sort.SliceStable(cooling, func(i, j int) bool {
			return cooling[i].cooldownUntil.Before(cooling[j].cooldownUntil)
		})
	}
	return append(healthy, cooling...)
}

func (s *SearXNG) recordSuccess(inst *searxngInstance) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inst.consecutiveFailures = 0
	inst.cooldownUntil = time.Time{}
}

func (s *SearXNG) recordFailure(inst *searxngInstance, status engine.Status, retryAfter time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inst.consecutiveFailures++
	shift := min(inst.consecutiveFailures-1, 2)
	cooldown := min(searxngBaseCooldown<<shift, searxngMaxCooldown)
	if status == engine.StatusRateLimited && retryAfter > cooldown {
		cooldown = min(retryAfter, searxngMaxRetryAfter)
	}
	inst.cooldownUntil = s.now().Add(cooldown)
}

func (s *SearXNG) searchInstance(ctx context.Context, inst *searxngInstance, q engine.Query) (engine.Response, bool) {
	attemptStart := s.now()
	u, err := url.Parse(inst.baseURL + "/search")
	if err != nil {
		return engine.Response{Status: engine.StatusError, Reason: "invalid SearXNG instance URL", Duration: s.now().Sub(attemptStart)}, false
	}

	params := u.Query()
	params.Set("q", buildScopedWebQuery(q.Query, q.IncludeDomains))
	params.Set("format", "json")
	params.Set("categories", searxngCategory(q.Vertical))
	if tr := searxngTimeRange(q.TimeRange); tr != "" {
		params.Set("time_range", tr)
	}
	params.Set("safesearch", searxngSafeSearch(q.SafeSearch))
	if lang := strings.TrimSpace(q.Language); lang != "" {
		params.Set("language", lang)
	}
	u.RawQuery = params.Encode()

	headers := make(http.Header)
	headers.Set("Accept", "application/json")

	resp, err := s.doer.Do(ctx, engine.HTTPRequest{
		Method:       http.MethodGet,
		URL:          u.String(),
		Headers:      headers,
		AllowedHosts: []string{inst.host},
		NoRedirects:  true,
		PinnedHost:   true,
		Tier:         engine.TierC,
	})
	dur := s.now().Sub(attemptStart)
	if out, failed := classifyHTTPOrDoerError(resp, err, dur, "SearXNG"); failed {
		return out, false
	}

	var decoded searxngResponse
	if err := json.Unmarshal(resp.Body, &decoded); err != nil {
		return engine.Response{Status: engine.StatusParseDrift, Reason: fmt.Sprintf("invalid JSON from SearXNG: %v", err), Duration: dur}, false
	}

	unrespSummary := formatUnresponsiveEngines(decoded.UnresponsiveEngines)

	limit := byokParseCap(q, 10, 50)
	hits := make([]engine.RawHit, 0, min(len(decoded.Results)+len(decoded.Infoboxes), limit))
	for _, r := range decoded.Results {
		rawURL := strings.TrimSpace(r.URL)
		if rawURL == "" {
			continue
		}
		snip := strings.TrimSpace(r.Content)
		if snip == "" {
			snip = strings.TrimSpace(r.Snippet)
		}
		pubDate := normalizePublishedDate(r.PublishedDate)
		if pubDate == "" {
			pubDate = normalizePublishedDate(r.PubDate)
		}
		upstreams := collectUpstreamEngines(r.Engines, r.Engine)
		structured := buildResultStructured(upstreams, r.Positions, r.Score, r.Category)

		hits = append(hits, engine.RawHit{
			URL:         rawURL,
			Title:       strings.TrimSpace(r.Title),
			Snippet:     snip,
			PublishedAt: pubDate,
			Vertical:    searxngHitVertical(r.Category, q.Vertical),
			Structured:  structured,
		})
		if len(hits) >= limit {
			break
		}
	}

	hits = mergeSearXNGInfoboxes(hits, decoded.Infoboxes, q.Vertical, limit)

	if len(hits) == 0 {
		reason := "no results"
		if unrespSummary != "" {
			reason = "no results (" + unrespSummary + ")"
		}
		return engine.Response{Status: engine.StatusEmpty, Reason: reason, Duration: dur}, unrespSummary != ""
	}
	return engine.Response{Status: engine.StatusOK, Hits: hits, Reason: unrespSummary, Duration: dur}, false
}

func collectUpstreamEngines(plural []string, singular string) []string {
	seen := make(map[string]bool, len(plural)+1)
	out := make([]string, 0, len(plural)+1)
	add := func(raw string) {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, name)
	}
	for _, e := range plural {
		add(e)
	}
	add(singular)
	return out
}

func buildResultStructured(upstreams []string, positions []int, score float64, category string) map[string]any {
	structured := make(map[string]any, 6)
	if len(upstreams) > 0 {
		structured["upstreamEngine"] = upstreams[0]
		structured["upstreamEngines"] = upstreams
		structured["upstreamCount"] = len(upstreams)
	}
	if len(positions) > 0 {
		pos := make([]int, 0, len(positions))
		for _, p := range positions {
			if p > 0 {
				pos = append(pos, p)
			}
		}
		if len(pos) > 0 {
			structured["upstreamPositions"] = pos
		}
	}
	if score > 0 {
		structured["upstreamScore"] = score
	}
	if cat := strings.ToLower(strings.TrimSpace(category)); cat != "" {
		structured["category"] = cat
	}
	if len(structured) == 0 {
		return nil
	}
	return structured
}

func mergeSearXNGInfoboxes(hits []engine.RawHit, infoboxes []searxngInfobox, requested engine.Vertical, limit int) []engine.RawHit {
	if len(infoboxes) == 0 {
		return hits
	}
	for _, ib := range infoboxes {
		title := strings.TrimSpace(ib.Infobox)
		summary := strings.TrimSpace(ib.Content)
		if title == "" && summary == "" {
			continue
		}
		infoMap, primaryURL, candidateURLs := buildInfoboxPayload(ib)
		if len(infoMap) == 0 {
			continue
		}

		// 1. Attach to an existing hit if any infobox URL matches a returned result URL.
		attached := false
		for i := range hits {
			if matchesInfoboxURL(hits[i].URL, candidateURLs) {
				if hits[i].Structured == nil {
					hits[i].Structured = make(map[string]any, 1)
				}
				if _, exists := hits[i].Structured["infobox"]; !exists {
					hits[i].Structured["infobox"] = infoMap
				}
				if hits[i].Snippet == "" && summary != "" {
					hits[i].Snippet = summary
				}
				attached = true
				break
			}
		}
		if attached {
			continue
		}

		// 2. Emit as a clean authoritative hit when it carries a valid HTTP(S) URL and fits limit.
		if primaryURL != "" && len(hits) < limit {
			upstreams := collectUpstreamEngines(ib.Engines, ib.Engine)
			structured := buildResultStructured(upstreams, nil, 0, "infobox")
			if structured == nil {
				structured = make(map[string]any, 2)
			}
			structured["infobox"] = infoMap
			structured["kind"] = "infobox"
			hitTitle := title
			if hitTitle == "" {
				hitTitle = primaryURL
			}
			hits = append(hits, engine.RawHit{
				URL:        primaryURL,
				Title:      hitTitle,
				Snippet:    summary,
				Vertical:   searxngHitVertical("general", requested),
				Structured: structured,
			})
			continue
		}

		// 3. Otherwise attach the entity summary to the top hit so callers still receive it.
		if len(hits) > 0 {
			if hits[0].Structured == nil {
				hits[0].Structured = make(map[string]any, 1)
			}
			if _, exists := hits[0].Structured["infobox"]; !exists {
				hits[0].Structured["infobox"] = infoMap
			}
		}
	}
	return hits
}

func buildInfoboxPayload(ib searxngInfobox) (map[string]any, string, map[string]bool) {
	info := make(map[string]any, 5)
	if title := strings.TrimSpace(ib.Infobox); title != "" {
		info["title"] = title
	}
	if summary := strings.TrimSpace(ib.Content); summary != "" {
		info["summary"] = summary
	}

	candidates := make(map[string]bool)
	var primaryURL string
	recordURL := func(raw string) string {
		clean := validInfoboxHTTPURL(raw)
		if clean == "" {
			return ""
		}
		if primaryURL == "" {
			primaryURL = clean
		}
		candidates[normalizeInfoboxURLKey(clean)] = true
		return clean
	}

	idURL := recordURL(ib.ID)
	if idURL != "" {
		info["id"] = idURL
	}

	var urls []map[string]string
	for _, link := range ib.URLs {
		clean := recordURL(link.URL)
		if clean == "" {
			continue
		}
		entry := map[string]string{"url": clean}
		if t := strings.TrimSpace(link.Title); t != "" {
			entry["title"] = t
		}
		urls = append(urls, entry)
		if len(urls) >= searxngMaxInfoboxURLs {
			break
		}
	}
	if len(urls) > 0 {
		info["urls"] = urls
	}

	var attrs []map[string]string
	for _, rawAttr := range ib.Attributes {
		label, val := parseInfoboxAttribute(rawAttr)
		if label == "" || val == "" {
			continue
		}
		attrs = append(attrs, map[string]string{"label": label, "value": val})
		if len(attrs) >= searxngMaxInfoboxAttr {
			break
		}
	}
	if len(attrs) > 0 {
		info["attributes"] = attrs
	}

	if upstreams := collectUpstreamEngines(ib.Engines, ib.Engine); len(upstreams) > 0 {
		info["engines"] = upstreams
	}
	return info, primaryURL, candidates
}

func parseInfoboxAttribute(raw json.RawMessage) (label, value string) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", ""
	}
	if lRaw, ok := obj["label"]; ok {
		var l string
		if json.Unmarshal(lRaw, &l) == nil {
			label = strings.TrimSpace(l)
		}
	}
	if label == "" {
		return "", ""
	}
	if vRaw, ok := obj["value"]; ok {
		value = extractInfoboxAttrValue(vRaw)
	}
	if value == "" {
		if vsRaw, ok := obj["values"]; ok {
			value = extractInfoboxAttrValue(vsRaw)
		}
	}
	return label, value
}

func extractInfoboxAttrValue(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		var parts []string
		for _, item := range list {
			if t := strings.TrimSpace(item); t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, ", ")
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err == nil {
		switch v := generic.(type) {
		case float64:
			return strings.TrimSpace(fmt.Sprintf("%g", v))
		case bool:
			return fmt.Sprintf("%t", v)
		}
	}
	return ""
}

func validInfoboxHTTPURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Hostname() == "" || u.User != nil {
		return ""
	}
	return u.String()
}

func normalizeInfoboxURLKey(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return strings.TrimRight(strings.ToLower(strings.TrimSpace(raw)), "/")
	}
	host := strings.ToLower(u.Hostname())
	host = strings.TrimPrefix(host, "www.")
	path := strings.TrimRight(u.EscapedPath(), "/")
	return host + path
}

func matchesInfoboxURL(hitURL string, candidates map[string]bool) bool {
	if len(candidates) == 0 {
		return false
	}
	return candidates[normalizeInfoboxURLKey(hitURL)]
}

func formatUnresponsiveEngines(raw []json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var entries []string
	seen := make(map[string]bool, len(raw))
	for _, item := range raw {
		name, reason := parseUnresponsiveEntry(item)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		if reason != "" {
			entries = append(entries, fmt.Sprintf("%s (%s)", name, reason))
		} else {
			entries = append(entries, name)
		}
	}
	if len(entries) == 0 {
		return ""
	}
	extra := 0
	if len(entries) > searxngMaxUnrespShown {
		extra = len(entries) - searxngMaxUnrespShown
		entries = entries[:searxngMaxUnrespShown]
	}
	msg := "unresponsive upstreams: " + strings.Join(entries, ", ")
	if extra > 0 {
		msg += fmt.Sprintf(" (+%d more)", extra)
	}
	return serr.SanitizeErrorMessage(msg)
}

func parseUnresponsiveEntry(raw json.RawMessage) (name, reason string) {
	var tuple []string
	if err := json.Unmarshal(raw, &tuple); err == nil && len(tuple) > 0 {
		name = strings.ToLower(strings.TrimSpace(tuple[0]))
		if len(tuple) > 1 {
			reason = compactReason(tuple[1])
		}
		return name, reason
	}
	var mixed []any
	if err := json.Unmarshal(raw, &mixed); err == nil && len(mixed) > 0 {
		if s, ok := mixed[0].(string); ok {
			name = strings.ToLower(strings.TrimSpace(s))
		}
		if len(mixed) > 1 {
			if s, ok := mixed[1].(string); ok {
				reason = compactReason(s)
			}
		}
		return name, reason
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return strings.ToLower(strings.TrimSpace(single)), ""
	}
	return "", ""
}

func compactReason(raw string) string {
	s := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if len(s) > 48 {
		s = strings.TrimSpace(s[:45]) + "..."
	}
	return s
}

var searxngDateLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02 15:04:05-0700",
	"2006-01-02 15:04:05.999999",
	"2006-01-02 15:04:05",
	"2006-01-02",
	time.RFC1123Z,
	time.RFC1123,
	time.RFC822Z,
	time.RFC822,
	"Jan 2, 2006",
	"January 2, 2006",
	"2 Jan 2006",
	"2 January 2006",
}

func normalizePublishedDate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, layout := range searxngDateLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return s
}

func searxngCategory(v engine.Vertical) string {
	switch v {
	case engine.VerticalCode, engine.VerticalPackages:
		return "it"
	case engine.VerticalDocs:
		return "general,it"
	case engine.VerticalPapers:
		return "science"
	case engine.VerticalNews:
		return "news"
	default:
		return "general"
	}
}

func searxngHitVertical(category string, requested engine.Vertical) engine.Vertical {
	switch strings.ToLower(strings.TrimSpace(category)) {
	case "news":
		return engine.VerticalNews
	case "science":
		return engine.VerticalPapers
	case "it":
		switch requested {
		case engine.VerticalCode, engine.VerticalPackages, engine.VerticalDocs:
			return requested
		default:
			return engine.VerticalWeb
		}
	default:
		switch requested {
		case engine.VerticalNews, engine.VerticalDocs:
			return requested
		default:
			return engine.VerticalWeb
		}
	}
}

func searxngTimeRange(tr engine.TimeRange) string {
	switch tr {
	case engine.TimeRangeDay:
		return "day"
	case engine.TimeRangeWeek:
		return "week"
	case engine.TimeRangeMonth:
		return "month"
	case engine.TimeRangeYear:
		return "year"
	default:
		return ""
	}
}

func searxngSafeSearch(ss engine.SafeSearch) string {
	switch ss {
	case engine.SafeSearchOff:
		return "0"
	case engine.SafeSearchStrict:
		return "2"
	default:
		return "1"
	}
}
