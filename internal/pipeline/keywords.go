package pipeline

import (
	"strings"
	"unicode"

	"github.com/webtile-oss/search/internal/engine"
)

// maxCoreKeywords bounds the keyword-reduced retry query. Measured against GitHub,
// Stack Exchange and HN Algolia on 2026-12-19: three content words returned results
// for every sampled query, while five or more returned nothing.
const maxCoreKeywords = 3

// longQueryWords is the word count from which conjunctive and keyword-focused engines receive
// the core keywords directly: in the 2026-12-19 benchmark, conjunctive engines returned
// nothing for 7+ word questions, so the full-sentence request only cost quota and time.
const longQueryWords = 7

// fillerWords are dropped when reducing a query to its core keywords: function words and
// generic request words that conjunctive upstreams would otherwise require verbatim.
var fillerWords = map[string]struct{}{
	"a": {}, "an": {}, "the": {}, "and": {}, "or": {}, "of": {}, "for": {}, "to": {},
	"in": {}, "on": {}, "at": {}, "by": {}, "from": {}, "with": {}, "without": {},
	"into": {}, "about": {}, "vs": {}, "versus": {}, "via": {},
	"how": {}, "what": {}, "why": {}, "when": {}, "where": {}, "which": {}, "who": {},
	"is": {}, "are": {}, "was": {}, "be": {}, "do": {}, "does": {}, "can": {},
	"should": {}, "i": {}, "my": {}, "me": {}, "we": {}, "you": {}, "your": {},
	"it": {}, "its": {}, "this": {}, "that": {}, "these": {}, "those": {},
	"best": {}, "good": {}, "example": {}, "examples": {}, "tutorial": {},
	"guide": {}, "using": {}, "use": {}, "simple": {}, "easy": {}, "way": {},
	"ways": {}, "get": {}, "make": {},
}

// coreKeywords reduces a long free-text query to at most maxCoreKeywords content words,
// keeping their original order and spelling. It returns ok=false when the query is
// already short, carries search operators or quotes, or cannot be reduced.
func coreKeywords(query string) (string, bool) {
	fields := strings.Fields(query)
	if len(fields) <= maxCoreKeywords {
		return "", false
	}
	core := make([]string, 0, maxCoreKeywords)
	for _, f := range fields {
		if strings.ContainsAny(f, `":`) || strings.HasPrefix(f, "-") || f == "OR" || f == "AND" || f == "NOT" {
			// Operators (site:, repo:, "phrases", -exclusions, boolean words) carry intent
			// that dropping words would silently change.
			return "", false
		}
		word := strings.TrimFunc(f, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		if word == "" {
			continue
		}
		if _, filler := fillerWords[strings.ToLower(word)]; filler {
			continue
		}
		core = append(core, word)
		if len(core) == maxCoreKeywords {
			break
		}
	}
	if len(core) == 0 {
		return "", false
	}
	reduced := strings.Join(core, " ")
	if strings.EqualFold(reduced, strings.Join(fields, " ")) {
		return "", false
	}
	return reduced, true
}

// contentWords returns the lowercased non-filler words of query, in order.
func contentWords(query string) []string {
	var out []string
	for _, f := range strings.Fields(query) {
		word := strings.ToLower(strings.TrimFunc(f, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }))
		if word == "" {
			continue
		}
		if _, filler := fillerWords[word]; filler {
			continue
		}
		out = append(out, word)
	}
	return out
}

// focusQuery rewrites q for engines that cannot use a long natural-language question:
// conjunctive engines (engine.ConjunctiveEngine) and keyword-focused engines
// (engine.KeywordFocusedEngine) receive the core keywords when the query has at least
// longQueryWords words. It returns the query to send, a telemetry note ("" when unchanged),
// and, for keyword-focused engines, the content words a hit title must share.
func focusQuery(q engine.Query, e engine.Engine) (engine.Query, string, []string) {
	if len(strings.Fields(q.Query)) < longQueryWords {
		return q, "", nil
	}
	conj := false
	if ce, ok := e.(engine.ConjunctiveEngine); ok && ce.ConjunctiveMatch() {
		conj = true
	}
	focused := false
	if ke, ok := e.(engine.KeywordFocusedEngine); ok && ke.PrefersCoreKeywords() {
		focused = true
	}
	if !conj && !focused {
		return q, "", nil
	}
	core, ok := coreKeywords(q.Query)
	if !ok {
		return q, "", nil
	}
	out := q
	out.Query = core
	note := "core keywords \"" + core + "\""
	if focused {
		return out, note, contentWords(q.Query)
	}
	return out, note, nil
}

// filterByTitleWords keeps hits whose title contains at least one of words (whole-word match).
func filterByTitleWords(hits []engine.RawHit, words []string) (kept []engine.RawHit, dropped int) {
	if len(words) == 0 {
		return hits, 0
	}
	want := make(map[string]struct{}, len(words))
	for _, w := range words {
		want[w] = struct{}{}
	}
	for _, h := range hits {
		match := false
		for _, tok := range strings.FieldsFunc(strings.ToLower(h.Title), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			if _, ok := want[tok]; ok {
				match = true
				break
			}
		}
		if match {
			kept = append(kept, h)
		} else {
			dropped++
		}
	}
	return kept, dropped
}
