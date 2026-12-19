package pipeline

import (
	"strings"
	"unicode"
)

// maxCoreKeywords bounds the keyword-reduced retry query. Measured against GitHub,
// Stack Exchange and HN Algolia on 2026-12-19: three content words returned results
// for every sampled query, while five or more returned nothing.
const maxCoreKeywords = 3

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
