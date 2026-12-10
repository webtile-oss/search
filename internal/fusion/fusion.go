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

// Fuse normalizes, domain-filters, deduplicates, scores, optionally reranks, and caps hits.
func Fuse(ctx context.Context, q engine.Query, responses []EngineHitSet, norm engine.URLNormalizer, reranker engine.Reranker) (FusedResult, error) {
	includeDomains := normalizeDomainFilters(q.IncludeDomains)
	excludeDomains := normalizeDomainFilters(q.ExcludeDomains)
	explicitVertical := q.Vertical != "" && q.Vertical != engine.VerticalAuto && q.Vertical != engine.VerticalWeb

	byCanonical := make(map[string]*candidateEntry)
	order := make([]string, 0)

	for _, hs := range responses {
		for idx, hit := range hs.Hits {
			nu, err := normalizeURL(hit.URL, norm)
			if err != nil || nu.CanonicalID == "" || nu.Domain == "" {
				continue
			}
			if !matchesDomainFilters(nu.Domain, includeDomains, excludeDomains) {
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
	queryTokens := tokenize(q.Query)
	for _, cid := range order {
		item := byCanonical[cid].item
		item.Score = computeScore(item, queryTokens, explicitVertical)
		items = append(items, item)
	}

	if reranker != nil && len(items) > 0 {
		if scores, err := reranker.Rerank(ctx, q.Query, items); err == nil && len(scores) == len(items) {
			for i, s := range scores {
				if !math.IsNaN(s) && !math.IsInf(s, 0) {
					items[i].Score += s
				}
			}
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].Score != items[j].Score {
			return items[i].Score > items[j].Score
		}
		if len(items[i].Sources) != len(items[j].Sources) {
			return len(items[i].Sources) > len(items[j].Sources)
		}
		return items[i].CanonicalID < items[j].CanonicalID
	})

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
		items = items[:maxResults]
		truncated = true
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
	if len(hit.Structured) > 0 && (len(dst.Structured) == 0 || preferTierA) {
		dst.Structured = cloneMap(hit.Structured)
	}
	if dst.Vertical == "" || (preferTierA && hit.Vertical != "") {
		dst.Vertical = hit.Vertical
	}
}

func computeScore(item engine.ResultItem, queryTokens []string, explicitVertical bool) float64 {
	var rrf float64
	for _, s := range item.Sources {
		w := 1.0
		switch s.Tier {
		case engine.TierA:
			if explicitVertical {
				w = 1.15
			}
		case engine.TierC:
			w = 1.10
		}
		rrf += w / (60.0 + float64(s.Rank))
	}
	overlap := termOverlap(queryTokens, item.Title+" "+item.Snippet)
	score := rrf + 0.05*overlap
	if item.Cloaked {
		score *= 0.5
	}
	return score
}

func termOverlap(queryTokens []string, text string) float64 {
	if len(queryTokens) == 0 {
		return 0
	}
	docSet := make(map[string]bool)
	for _, tok := range tokenize(text) {
		docSet[tok] = true
	}
	matched := 0
	for _, qt := range queryTokens {
		if docSet[qt] {
			matched++
		}
	}
	return float64(matched) / float64(len(queryTokens))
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
			excess := len(b) - maxChars
			runes := []rune(items[0].Snippet)
			if len(runes) > excess+3 {
				items[0].Snippet = string(runes[:len(runes)-excess-3]) + "..."
			} else {
				items[0].Snippet = ""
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
