// Package fusion implements deterministic cross-engine URL deduplication,
// subdomain-aware domain filtering, weighted Reciprocal Rank Fusion (k=60),
// lexical term-overlap scoring, optional reranking, and token-budget capping (m5).
package fusion

import (
	"context"
	"encoding/json"
	"math"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/webtile-oss/search/internal/engine"
)

// EngineHitSet groups raw hits returned by a single upstream engine invocation.
type EngineHitSet struct {
	EngineID string
	Tier     engine.Tier
	Hits     []engine.RawHit
}

// FusedResult holds deduplicated, ranked, and budget-capped ResultItems.
type FusedResult struct {
	Results         []engine.ResultItem
	TotalCandidates int
	Truncated       bool
}

type candidateEntry struct {
	item        engine.ResultItem
	seenEngines map[string]bool
	hasTierA    bool
}

// Options configures per-invocation fusion behavior without altering query-wide filters.
type Options struct {
	WebIncludeDomains []string
	// BoostDomains softly promotes matching domains (e.g. heuristic docs domain) without hard-dropping other hits.
	BoostDomains []string
	// ReferenceYear optionally overrides the current UTC year used for stale-date checks (defaults to current UTC year).
	ReferenceYear int
	// ReferenceTime optionally overrides the current UTC clock used for recency scoring (defaults to current UTC time).
	ReferenceTime time.Time
}

// Fuse normalizes, domain-filters, deduplicates, scores, optionally reranks, and caps hits.
func Fuse(ctx context.Context, q engine.Query, responses []EngineHitSet, norm engine.URLNormalizer, reranker engine.Reranker) (FusedResult, error) {
	return FuseWithOptions(ctx, q, responses, norm, reranker, Options{})
}

// FuseWithOptions behaves like Fuse while also applying Options.WebIncludeDomains strictly to
// web-lane (Tier B / Tier C) hit sets so Tier A hits like github and llms_txt are preserved.
func FuseWithOptions(ctx context.Context, q engine.Query, responses []EngineHitSet, norm engine.URLNormalizer, reranker engine.Reranker, opts Options) (FusedResult, error) {
	includeDomains := normalizeDomainFilters(q.IncludeDomains)
	excludeDomains := normalizeDomainFilters(q.ExcludeDomains)
	webIncludeDomains := normalizeDomainFilters(opts.WebIncludeDomains)
	boostDomains := normalizeDomainFilters(opts.BoostDomains)
	explicitVertical := q.Vertical != "" && q.Vertical != engine.VerticalAuto && q.Vertical != engine.VerticalWeb

	byCanonical := make(map[string]*candidateEntry)
	order := make([]string, 0)

	for _, hs := range responses {
		isWebLane := hs.Tier == engine.TierB || hs.Tier == engine.TierC
		for idx, hit := range hs.Hits {
			nu, err := normalizeURL(hit.URL, norm)
			if err != nil || nu.CanonicalID == "" || nu.Domain == "" {
				continue
			}
			if !matchesDomainFilters(nu.Domain, includeDomains, excludeDomains) {
				continue
			}
			if isWebLane && len(webIncludeDomains) > 0 && !matchesDomainFilters(nu.Domain, webIncludeDomains, nil) {
				continue
			}

			rank := idx + 1
			src := engine.SourceAttribution{
				Engine: hs.EngineID,
				Tier:   hs.Tier,
				Rank:   rank,
			}

			existing, ok := byCanonical[nu.CanonicalID]
			if !ok {
				entry := &candidateEntry{
					item: engine.ResultItem{
						URL:         nu.Canonical,
						CanonicalID: nu.CanonicalID,
						Title:       strings.TrimSpace(hit.Title),
						Snippet:     strings.TrimSpace(hit.Snippet),
						Domain:      nu.Domain,
						Vertical:    hit.Vertical,
						PublishedAt: strings.TrimSpace(hit.PublishedAt),
						Sources:     []engine.SourceAttribution{src},
						Cloaked:     nu.Cloaked,
						License:     strings.TrimSpace(hit.License),
						Attribution: strings.TrimSpace(hit.Attribution),
						Structured:  cloneMap(hit.Structured),
					},
					seenEngines: map[string]bool{hs.EngineID: true},
					hasTierA:    hs.Tier == engine.TierA,
				}
				byCanonical[nu.CanonicalID] = entry
				order = append(order, nu.CanonicalID)
				continue
			}

			if !existing.seenEngines[hs.EngineID] {
				existing.seenEngines[hs.EngineID] = true
				existing.item.Sources = append(existing.item.Sources, src)
			}
			if nu.Cloaked {
				existing.item.Cloaked = true
			}
			mergeMetadata(&existing.item, &existing.hasTierA, hs.Tier, hit)
		}
	}

	items := make([]engine.ResultItem, 0, len(order))
	for _, cid := range order {
		items = append(items, byCanonical[cid].item)
	}
	refTime := opts.ReferenceTime.UTC()
	refYear := opts.ReferenceYear
	if refTime.IsZero() {
		now := defaultReferenceTime()
		if refYear > 0 && refYear != now.Year() {
			refTime = time.Date(refYear, time.December, 31, 23, 59, 59, 0, time.UTC)
		} else {
			refTime = now
		}
	}
	if refYear <= 0 {
		refYear = refTime.Year()
	}
	scoreItems(items, q, explicitVertical, refYear, refTime, boostDomains)

	if reranker != nil && len(items) > 0 {
		if scores, err := reranker.Rerank(ctx, q.Query, items); err == nil && len(scores) == len(items) {
			for i, s := range scores {
				if !math.IsNaN(s) && !math.IsInf(s, 0) {
					items[i].Score += s
				}
			}
		}
	}

	sortResultItems(items)

	totalCandidates := len(items)
	truncated := false

	maxSnippet := q.MaxSnippetChars
	if maxSnippet <= 0 {
		maxSnippet = 320
	}
	for i := range items {
		items[i].Snippet = truncateRunes(items[i].Snippet, maxSnippet)
	}

	maxResults := q.MaxResults
	if maxResults <= 0 {
		maxResults = 10
	}
	if len(items) > maxResults {
		if q.Vertical == "" || q.Vertical == engine.VerticalAuto {
			items = selectWithAutoTierACap(items, maxResults)
		} else {
			items = items[:maxResults]
		}
		truncated = true
	} else if (q.Vertical == "" || q.Vertical == engine.VerticalAuto) && len(items) > 1 {
		items = selectWithAutoTierACap(items, maxResults)
	}

	for i := range items {
		items[i].Rank = i + 1
	}

	maxResp := q.MaxResponseChars
	if maxResp > 0 {
		var budgetTrimmed bool
		items, budgetTrimmed = enforceResponseBudget(items, maxResp)
		if budgetTrimmed {
			truncated = true
		}
	}

	return FusedResult{
		Results:         items,
		TotalCandidates: totalCandidates,
		Truncated:       truncated,
	}, nil
}

func sortResultItems(items []engine.ResultItem) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].Score != items[j].Score {
			return items[i].Score > items[j].Score
		}
		if len(items[i].Sources) != len(items[j].Sources) {
			return len(items[i].Sources) > len(items[j].Sources)
		}
		return items[i].CanonicalID < items[j].CanonicalID
	})
}

func isTierAOnly(item engine.ResultItem) bool {
	if len(item.Sources) == 0 {
		return false
	}
	for _, s := range item.Sources {
		if s.Tier != engine.TierA {
			return false
		}
	}
	return true
}

// selectWithAutoTierACap ensures Tier A-only hits do not crowd out web/multi-tier results on
// vertical: "auto" while backfilling unused slots if fewer web hits exist.
func selectWithAutoTierACap(items []engine.ResultItem, maxResults int) []engine.ResultItem {
	tierACap := max(1, min(2, maxResults/2))
	selected := make([]engine.ResultItem, 0, min(len(items), maxResults))
	var overflowTierA []engine.ResultItem
	tierACount := 0

	for _, it := range items {
		if isTierAOnly(it) {
			if len(selected) < maxResults && tierACount < tierACap {
				selected = append(selected, it)
				tierACount++
			} else {
				overflowTierA = append(overflowTierA, it)
			}
			continue
		}
		if len(selected) < maxResults {
			selected = append(selected, it)
		}
	}

	backfilled := false
	for len(selected) < maxResults && len(overflowTierA) > 0 {
		selected = append(selected, overflowTierA[0])
		overflowTierA = overflowTierA[1:]
		backfilled = true
	}
	if backfilled {
		sortResultItems(selected)
	}
	return selected
}

func mergeMetadata(dst *engine.ResultItem, hasTierA *bool, tier engine.Tier, hit engine.RawHit) {
	preferTierA := tier == engine.TierA && !*hasTierA
	if preferTierA {
		*hasTierA = true
	}

	if t := strings.TrimSpace(hit.Title); t != "" && (dst.Title == "" || preferTierA) {
		dst.Title = t
	}
	if s := strings.TrimSpace(hit.Snippet); s != "" {
		if dst.Snippet == "" || preferTierA || (tier == engine.TierA && len(s) > len(dst.Snippet)) {
			dst.Snippet = s
		}
	}
	if dst.PublishedAt == "" || (preferTierA && strings.TrimSpace(hit.PublishedAt) != "") {
		if p := strings.TrimSpace(hit.PublishedAt); p != "" {
			dst.PublishedAt = p
		}
	}
	if dst.License == "" || (preferTierA && strings.TrimSpace(hit.License) != "") {
		if l := strings.TrimSpace(hit.License); l != "" {
			dst.License = l
		}
	}
	if dst.Attribution == "" || (preferTierA && strings.TrimSpace(hit.Attribution) != "") {
		if a := strings.TrimSpace(hit.Attribution); a != "" {
			dst.Attribution = a
		}
	}
	if len(hit.Structured) > 0 {
		dst.Structured = mergeStructuredMetadata(dst.Structured, hit.Structured, preferTierA)
	}
	if dst.Vertical == "" || (preferTierA && hit.Vertical != "") {
		dst.Vertical = hit.Vertical
	}
}

func tokenize(s string) []string {
	fields := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(fields) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if f != "" && !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

func normalizeURL(raw string, norm engine.URLNormalizer) (engine.NormalizedURL, error) {
	if norm != nil {
		return norm.Normalize(raw)
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return engine.NormalizedURL{}, err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return engine.NormalizedURL{}, url.InvalidHostError(u.Scheme)
	}
	if u.User != nil {
		return engine.NormalizedURL{}, url.InvalidHostError("credentials")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return engine.NormalizedURL{}, url.InvalidHostError("empty host")
	}
	u.Scheme = scheme
	u.Host = strings.ToLower(u.Host)
	canonical := u.String()
	cid := host + u.EscapedPath()
	if u.RawQuery != "" {
		cid += "?" + u.RawQuery
	}
	return engine.NormalizedURL{
		Canonical:   canonical,
		CanonicalID: cid,
		Domain:      host,
	}, nil
}

func normalizeDomainFilters(patterns []string) []string {
	if len(patterns) == 0 {
		return nil
	}
	out := make([]string, 0, len(patterns))
	for _, p := range patterns {
		d := strings.ToLower(strings.TrimSpace(p))
		d = strings.TrimPrefix(d, "*.")
		d = strings.TrimPrefix(d, ".")
		if h, _, ok := strings.Cut(d, ":"); ok {
			d = h
		}
		d = strings.TrimRight(d, ".")
		if d != "" {
			out = append(out, d)
		}
	}
	return out
}

func matchesDomainFilters(host string, include, exclude []string) bool {
	if len(include) > 0 {
		matched := false
		for _, pat := range include {
			if matchDomain(host, pat) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, pat := range exclude {
		if matchDomain(host, pat) {
			return false
		}
	}
	return true
}

func matchDomain(host, pattern string) bool {
	return host == pattern || strings.HasSuffix(host, "."+pattern)
}

func truncateRunes(s string, maxChars int) string {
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
	return string(runes[:maxChars-3]) + "..."
}

func enforceResponseBudget(items []engine.ResultItem, maxChars int) ([]engine.ResultItem, bool) {
	if len(items) == 0 || maxChars <= 0 {
		return items, false
	}
	trimmed := false
	for len(items) > 1 {
		b, err := json.Marshal(items)
		if err != nil || len(b) <= maxChars {
			return items, trimmed
		}
		items = items[:len(items)-1]
		trimmed = true
	}
	b, err := json.Marshal(items)
	if err == nil && len(b) > maxChars && len(items) == 1 {
		trimmed = true
		items[0].Structured = nil
		b, err = json.Marshal(items)
		if err == nil && len(b) > maxChars {
			origRunes := []rune(items[0].Snippet)
			lo, hi := 0, len(origRunes)
			best := ""
			for lo <= hi {
				mid := lo + (hi-lo)/2
				candidate := truncateRunes(string(origRunes), mid)
				items[0].Snippet = candidate
				cb, cerr := json.Marshal(items)
				if cerr == nil && len(cb) <= maxChars {
					best = candidate
					lo = mid + 1
				} else {
					hi = mid - 1
				}
			}
			items[0].Snippet = best
			if b2, err2 := json.Marshal(items); err2 == nil && len(b2) > maxChars {
				items[0].Attribution = ""
				items[0].License = ""
			}
		}
	}
	return items, trimmed
}

func cloneMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func mergeStructuredMetadata(dst, src map[string]any, preferSrc bool) map[string]any {
	if len(src) == 0 {
		return dst
	}
	if len(dst) == 0 {
		return cloneMap(src)
	}

	var base, other map[string]any
	if preferSrc {
		base = cloneMap(src)
		other = dst
	} else {
		base = cloneMap(dst)
		other = src
	}

	mergedUpstreams := mergeUpstreamEngineLists(
		extractStructuredEngines(dst),
		extractStructuredEngines(src),
	)
	if len(mergedUpstreams) > 0 {
		base["upstreamEngines"] = mergedUpstreams
		base["upstreamCount"] = len(mergedUpstreams)
		if _, ok := base["upstreamEngine"]; !ok {
			base["upstreamEngine"] = mergedUpstreams[0]
		}
	}
	for _, key := range []string{"infobox", "upstreamPositions", "upstreamScore", "category"} {
		if _, exists := base[key]; !exists {
			if val, ok := other[key]; ok {
				base[key] = val
			}
		}
	}
	return base
}

func mergeUpstreamEngineLists(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	add := func(list []string) {
		for _, item := range list {
			name := strings.ToLower(strings.TrimSpace(item))
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, name)
		}
	}
	add(a)
	add(b)
	return out
}
