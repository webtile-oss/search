package fusion

import (
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/engine"
)

const (
	fieldedOverlapWeight  = 0.040
	docsSubdomainBonus    = 0.022
	docsPathBonus         = 0.020
	docsHintDomainBonus   = 0.025
	brandDomainBonus      = 0.012
	tutorialSurfacePen    = -0.008
	changelogSurfacePen   = -0.005
	staleDatedPen         = -0.008
	codeHostLabelsPen     = -0.014
	codeHostTrackerPen    = -0.008
	boilerplateSnippetPen = -0.006
	upstreamConsensusStep = 0.004
	upstreamConsensusMax  = 0.012
	freshnessNewsMax      = 0.012
	freshnessNewsHalfDays = 14.0
	freshnessWebMax       = 0.003
	freshnessWebHalfDays  = 30.0
	minPositiveScore      = 0.0001
	staleAgeYears         = 3
)

var (
	queryStopWords = map[string]bool{
		"a": true, "about": true, "an": true, "and": true, "are": true, "as": true,
		"at": true, "be": true, "by": true, "can": true, "do": true, "does": true,
		"for": true, "from": true, "how": true, "in": true, "into": true, "is": true,
		"it": true, "its": true, "my": true, "of": true, "on": true, "or": true,
		"that": true, "the": true, "this": true, "to": true, "use": true, "using": true,
		"via": true, "vs": true, "was": true, "were": true, "what": true, "when": true,
		"where": true, "which": true, "who": true, "why": true, "with": true, "your": true,
	}

	changelogIntentTokens = map[string]bool{
		"announcement": true, "announcements": true, "blog": true, "blogs": true,
		"changelog": true, "changelogs": true, "deprecated": true, "deprecation": true,
		"history": true, "news": true, "release": true, "releases": true,
		// Recency intent: rank dated results by the news freshness curve.
		"latest": true, "recent": true, "recently": true, "newest": true, "today": true,
		"yesterday": true, "outage": true, "outages": true, "breaking": true, "announced": true,
	}

	tutorialIntentTokens = map[string]bool{
		"beginner": true, "beginners": true, "bootcamp": true, "cheatsheet": true,
		"course": true, "courses": true, "handbook": true, "tutorial": true, "tutorials": true,
	}

	issueIntentTokens = map[string]bool{
		"broken": true, "bug": true, "bugs": true, "crash": true, "error": true,
		"errors": true, "exception": true, "fix": true, "fixed": true, "issue": true,
		"issues": true, "panic": true, "pr": true, "pull": true, "stacktrace": true,
		"traceback": true, "workaround": true,
	}

	secondLevelPublicSuffixes = map[string]bool{
		"ac": true, "co": true, "com": true, "edu": true, "gov": true,
		"ne": true, "net": true, "or": true, "org": true,
	}

	docsSubdomains = map[string]bool{
		"api": true, "devdocs": true, "developer": true, "developers": true,
		"doc": true, "docs": true, "guide": true, "guides": true, "help": true,
		"kb": true, "learn": true, "man": true, "manual": true, "pkg": true,
		"ref": true, "reference": true, "support": true,
	}

	docsPathSegments = map[string]bool{
		"api": true, "doc": true, "docs": true, "documentation": true,
		"guide": true, "guides": true, "kb": true, "learn": true,
		"library": true, "manual": true, "ref": true, "reference": true, "spec": true,
	}

	blogSubdomains = map[string]bool{
		"blog": true, "blogs": true, "changelog": true, "community": true,
		"discuss": true, "forum": true, "forums": true, "news": true,
		"press": true, "status": true, "updates": true,
	}

	blogPathSegments = map[string]bool{
		"announcement": true, "announcements": true, "blog": true, "blogs": true,
		"changelog": true, "changelogs": true, "news": true,
		"release-notes": true, "whats-new": true,
	}

	tutorialPathSegments = map[string]bool{
		"bootcamp": true, "cheat-sheet": true, "cheatsheet": true, "course": true,
		"courses": true, "interview-questions": true, "tutorial": true, "tutorials": true,
	}

	tutorialDomainFragments = []string{
		"tutorial", "school", "geeksforgeeks", "javatpoint", "w3schools", "tutorialspoint",
	}

	hostingPlatformDomains = map[string]bool{
		"bitbucket.org": true, "codeberg.org": true, "crates.io": true, "dev.to": true,
		"facebook.com": true, "gitea.com": true, "github.com": true, "github.org": true,
		"gitlab.com": true, "hashnode.dev": true, "linkedin.com": true, "medium.com": true,
		"npmjs.com": true, "pypi.org": true, "quora.com": true, "reddit.com": true,
		"sourceforge.net": true, "stackexchange.com": true, "stackoverflow.com": true,
		"substack.com": true, "twitter.com": true, "x.com": true, "ycombinator.com": true,
		"youtube.com": true,
	}

	codeHostDomains = map[string]bool{
		"bitbucket.org": true, "codeberg.org": true, "gitea.com": true,
		"github.com": true, "github.org": true, "gitlab.com": true,
	}

	codeHostTrackerSegments = map[string]bool{
		"actions": true, "branches": true, "commits": true, "forks": true,
		"issues": true, "pull": true, "pulls": true, "releases": true,
		"security": true, "stargazers": true, "tags": true,
	}

	sharedPathDocsHosts = map[string]bool{
		"docs.rs": true, "hexdocs.pm": true, "javadoc.io": true,
		"pkg.go.dev": true, "rubydoc.info": true,
	}

	brandSuffixes = []string{
		"lang", "-lang", "js", "-js", "rs", "db", "hq", "cli", "app", "dev", "io",
	}

	boilerplateSnippetMarkers = []string{
		"you signed in with another tab or window",
		"saved searches use saved searches to filter your results",
		"reload to refresh your session",
	}
)

type queryContext struct {
	meaningful           []string
	wantsChangelogOrNews bool
	wantsTutorial        bool
	wantsIssuesOrPR      bool
	explicitVertical     bool
	hasTimeRange         bool
	explicitYear         int
	referenceYear        int
	referenceTime        time.Time
}

type docFeatures struct {
	hostSet            map[string]bool
	pathSet            map[string]bool
	titleSet           map[string]bool
	snippetSet         map[string]bool
	subdomains         []string
	brand              string
	regDomain          string
	tld                string
	pathSegments       []string
	rawPath            string
	boilerplateSnippet bool
	datedYear          int
}

type brandMatchResult struct {
	matched        bool
	tokenIdx       int
	sharedDocsHost bool
}

func analyzeQuery(q engine.Query, explicitVertical bool, refYear int, refTime time.Time) queryContext {
	raw := tokenize(q.Query)
	meaningful := make([]string, 0, len(raw))
	qc := queryContext{
		wantsChangelogOrNews: q.Vertical == engine.VerticalNews,
		explicitVertical:     explicitVertical,
		hasTimeRange:         q.TimeRange != "" && q.TimeRange != engine.TimeRangeAny,
		referenceYear:        refYear,
		referenceTime:        refTime,
	}
	for _, tok := range raw {
		if changelogIntentTokens[tok] || isYearToken(tok) {
			qc.wantsChangelogOrNews = true
		}
		if isYearToken(tok) {
			if y, err := strconv.Atoi(tok); err == nil && y > qc.explicitYear {
				qc.explicitYear = y
			}
		}
		if tutorialIntentTokens[tok] {
			qc.wantsTutorial = true
		}
		if issueIntentTokens[tok] {
			qc.wantsIssuesOrPR = true
		}
		if !queryStopWords[tok] {
			meaningful = append(meaningful, tok)
		}
	}
	if len(meaningful) == 0 {
		meaningful = raw
	}
	qc.meaningful = meaningful
	return qc
}

func defaultReferenceTime() time.Time {
	return time.Now().UTC()
}

func scoreItems(items []engine.ResultItem, q engine.Query, explicitVertical bool, refYear int, refTime time.Time, boostDomains []string) {
	if len(items) == 0 {
		return
	}
	qc := analyzeQuery(q, explicitVertical, refYear, refTime)
	feats := make([]docFeatures, len(items))
	for i := range items {
		feats[i] = extractDocFeatures(items[i])
	}

	n := len(items)
	m := len(qc.meaningful)
	tokenWeights := make([]float64, m)
	tokenRarity := make([]float64, m)
	var totalWeight float64

	if n >= 4 && m > 0 {
		df := make([]int, m)
		for i := range feats {
			for k, qt := range qc.meaningful {
				if matchesAnyField(&feats[i], qt) {
					df[k]++
				}
			}
		}
		for k := range qc.meaningful {
			rarity := 0.0
			if df[k] > 0 {
				rarity = 1.0 - float64(df[k])/float64(n)
			}
			tokenRarity[k] = rarity
			w := 1.0 + rarity
			if k == 0 && m >= 2 {
				w += 0.25
			}
			tokenWeights[k] = w
			totalWeight += w
		}
	} else {
		for k := range qc.meaningful {
			tokenRarity[k] = 0.5
			tokenWeights[k] = 1.0
			totalWeight += 1.0
		}
	}

	for i := range items {
		score := computeItemScore(items[i], &feats[i], qc, tokenWeights, tokenRarity, totalWeight, n)
		if len(boostDomains) > 0 && matchesDomainFilters(items[i].Domain, boostDomains, nil) {
			score += docsHintDomainBonus
		}
		items[i].Score = score
	}
}

func computeItemScore(
	item engine.ResultItem,
	feat *docFeatures,
	qc queryContext,
	tokenWeights []float64,
	tokenRarity []float64,
	totalWeight float64,
	candidateCount int,
) float64 {
	var rrf float64
	for _, s := range item.Sources {
		w := 1.0
		if s.Tier == engine.TierA && qc.explicitVertical {
			w = 1.15
		}
		rrf += w / (60.0 + float64(s.Rank))
	}

	var overlap float64
	if totalWeight > 0 {
		var matchedWeight float64
		for k, qt := range qc.meaningful {
			fieldScore := bestFieldMatch(feat, qt)
			if fieldScore > 0 {
				matchedWeight += tokenWeights[k] * fieldScore
			}
		}
		overlap = matchedWeight / totalWeight
	}

	bm := matchHostBrand(feat, qc.meaningful, tokenRarity)
	authority := computeAuthorityBonus(feat, bm, qc.meaningful, tokenRarity, candidateCount)
	quality := computeQualityAdjustment(item, feat, bm, qc)
	consensus := computeUpstreamConsensusBonus(item)
	freshness := computeFreshnessBonus(item, qc)

	score := rrf + fieldedOverlapWeight*overlap + authority + quality + consensus + freshness
	if score < minPositiveScore {
		score = minPositiveScore
	}
	if item.Cloaked {
		score *= 0.5
	}
	return score
}

func extractDocFeatures(item engine.ResultItem) docFeatures {
	var f docFeatures
	host := strings.TrimRight(strings.ToLower(strings.TrimSpace(item.Domain)), ".")
	if host != "" {
		labels := strings.Split(host, ".")
		suffixLen := 1
		if len(labels) >= 3 && len(labels[len(labels)-1]) == 2 && secondLevelPublicSuffixes[labels[len(labels)-2]] {
			suffixLen = 2
		}
		regIdx := len(labels) - suffixLen - 1
		if regIdx >= 0 {
			f.brand = labels[regIdx]
			f.regDomain = strings.Join(labels[regIdx:], ".")
			f.tld = strings.Join(labels[regIdx+1:], ".")
			if regIdx > 0 {
				f.subdomains = labels[:regIdx]
			}
		}
		f.hostSet = make(map[string]bool)
		if f.brand != "" {
			for _, tok := range tokenize(f.brand) {
				addTokenVariants(f.hostSet, tok)
			}
		}
		for _, sub := range f.subdomains {
			if sub == "www" {
				continue
			}
			for _, tok := range tokenize(sub) {
				addTokenVariants(f.hostSet, tok)
			}
		}
	}

	if u, err := url.Parse(item.URL); err == nil && u.Path != "" {
		f.rawPath = strings.ToLower(u.Path)
		for _, seg := range strings.Split(strings.Trim(f.rawPath, "/"), "/") {
			if seg != "" {
				f.pathSegments = append(f.pathSegments, seg)
			}
		}
		f.pathSet = buildVariantSet(f.rawPath)
	}

	f.titleSet = buildVariantSet(item.Title)

	if isBoilerplateSnippet(item.Snippet) {
		f.boilerplateSnippet = true
	} else {
		f.snippetSet = buildVariantSet(item.Snippet)
	}

	f.datedYear = extractItemYear(item.PublishedAt, f.pathSegments)
	return f
}

func buildVariantSet(text string) map[string]bool {
	toks := tokenize(text)
	if len(toks) == 0 {
		return nil
	}
	out := make(map[string]bool, len(toks)*2)
	for _, tok := range toks {
		addTokenVariants(out, tok)
	}
	return out
}

func addTokenVariants(dst map[string]bool, tok string) {
	if tok == "" {
		return
	}
	dst[tok] = true
	if len(tok) < 4 {
		return
	}
	if strings.HasSuffix(tok, "ies") && len(tok) >= 5 {
		dst[tok[:len(tok)-3]+"y"] = true
		return
	}
	if strings.HasSuffix(tok, "sses") && len(tok) >= 6 {
		dst[tok[:len(tok)-2]] = true
		return
	}
	if strings.HasSuffix(tok, "s") &&
		!strings.HasSuffix(tok, "ss") &&
		!strings.HasSuffix(tok, "us") &&
		!strings.HasSuffix(tok, "is") &&
		!strings.HasSuffix(tok, "as") &&
		!strings.HasSuffix(tok, "os") {
		dst[tok[:len(tok)-1]] = true
		if (strings.HasSuffix(tok, "shes") || strings.HasSuffix(tok, "ches") ||
			strings.HasSuffix(tok, "xes") || strings.HasSuffix(tok, "zes")) && len(tok) >= 5 {
			dst[tok[:len(tok)-2]] = true
		}
	}
}

func tokenMatchesSet(set map[string]bool, qt string) bool {
	if len(set) == 0 || qt == "" {
		return false
	}
	if set[qt] {
		return true
	}
	if len(qt) < 4 {
		return false
	}
	if strings.HasSuffix(qt, "ies") && len(qt) >= 5 && set[qt[:len(qt)-3]+"y"] {
		return true
	}
	if strings.HasSuffix(qt, "sses") && len(qt) >= 6 && set[qt[:len(qt)-2]] {
		return true
	}
	if strings.HasSuffix(qt, "s") &&
		!strings.HasSuffix(qt, "ss") &&
		!strings.HasSuffix(qt, "us") &&
		!strings.HasSuffix(qt, "is") &&
		!strings.HasSuffix(qt, "as") &&
		!strings.HasSuffix(qt, "os") {
		if set[qt[:len(qt)-1]] {
			return true
		}
		if (strings.HasSuffix(qt, "shes") || strings.HasSuffix(qt, "ches") ||
			strings.HasSuffix(qt, "xes") || strings.HasSuffix(qt, "zes")) && len(qt) >= 5 && set[qt[:len(qt)-2]] {
			return true
		}
	}
	return false
}

func matchesAnyField(f *docFeatures, qt string) bool {
	return tokenMatchesSet(f.hostSet, qt) ||
		tokenMatchesSet(f.titleSet, qt) ||
		tokenMatchesSet(f.pathSet, qt) ||
		tokenMatchesSet(f.snippetSet, qt)
}

func bestFieldMatch(f *docFeatures, qt string) float64 {
	if tokenMatchesSet(f.hostSet, qt) || tokenMatchesSet(f.titleSet, qt) {
		return 1.0
	}
	if tokenMatchesSet(f.pathSet, qt) {
		return 0.85
	}
	if tokenMatchesSet(f.snippetSet, qt) {
		return 0.55
	}
	return 0
}

func matchHostBrand(f *docFeatures, meaningful []string, tokenRarity []float64) brandMatchResult {
	if len(meaningful) == 0 {
		return brandMatchResult{}
	}

	best := brandMatchResult{}
	bestScore := -1.0
	consider := func(idx int, sharedDocs bool) {
		sc := tokenRarity[idx]
		if idx == 0 {
			sc += 0.25
		}
		if !best.matched || sc > bestScore {
			best = brandMatchResult{
				matched:        true,
				tokenIdx:       idx,
				sharedDocsHost: sharedDocs,
			}
			bestScore = sc
		}
	}

	// Read the Docs subdomains: <project>.readthedocs.{io,org}
	if (f.regDomain == "readthedocs.io" || f.regDomain == "readthedocs.org") && len(f.subdomains) > 0 {
		proj := f.subdomains[len(f.subdomains)-1]
		for k, qt := range meaningful {
			if brandMatchesQuery(proj, meaningful, k) {
				consider(k, true)
			} else if len(qt) >= 2 && strings.ReplaceAll(proj, "-", "") == qt {
				consider(k, true)
			}
		}
		if best.matched {
			return best
		}
	}

	// Shared package/language docs hosts: docs.rs/<crate>, pkg.go.dev/<pkg>, hexdocs.pm/<pkg>, etc.
	fullHost := strings.Join(append(append([]string(nil), f.subdomains...), f.regDomain), ".")
	if sharedPathDocsHosts[fullHost] && len(f.pathSegments) > 0 {
		firstSeg := f.pathSegments[0]
		for k := range meaningful {
			if brandMatchesQuery(firstSeg, meaningful, k) {
				consider(k, true)
			}
		}
		if best.matched {
			return best
		}
	}

	if len(f.brand) < 2 {
		return brandMatchResult{}
	}
	for k := range meaningful {
		if brandMatchesQuery(f.brand, meaningful, k) {
			consider(k, false)
		}
	}
	return best
}

func brandMatchesQuery(brand string, meaningful []string, idx int) bool {
	qt := meaningful[idx]
	if len(qt) < 2 || len(brand) < 2 {
		return false
	}
	if brand == qt {
		return true
	}
	if qt == brand+"lang" {
		return true
	}
	if len(qt) >= 3 {
		for _, sfx := range brandSuffixes {
			if brand == qt+sfx {
				return true
			}
		}
	}
	// Singular/plural match between brand label and query token.
	varSet := make(map[string]bool, 3)
	addTokenVariants(varSet, brand)
	if tokenMatchesSet(varSet, qt) {
		return true
	}
	if idx+1 < len(meaningful) {
		next := meaningful[idx+1]
		if brand == qt+next || brand == qt+"-"+next {
			return true
		}
	}
	return false
}

func computeAuthorityBonus(
	f *docFeatures,
	bm brandMatchResult,
	meaningful []string,
	tokenRarity []float64,
	candidateCount int,
) float64 {
	if !bm.matched || isBlogOrChangelogSurface(f) {
		return 0
	}

	meaningfulCount := len(meaningful)
	spec := 0.85
	if candidateCount >= 4 && bm.tokenIdx < len(tokenRarity) {
		spec = 0.35 + 0.65*tokenRarity[bm.tokenIdx]
	}
	if bm.tokenIdx == 0 && meaningfulCount >= 2 {
		spec += 0.15
	}
	if spec < 0.35 {
		spec = 0.35
	} else if spec > 1.15 {
		spec = 1.15
	}

	// If the matched brand token is ubiquitous in the candidate pool (a shared context
	// platform like "github" in a query targeting another product) and this page misses a
	// rare discriminating query term, dampen the platform's docs authority bonus.
	if candidateCount >= 4 && bm.tokenIdx < len(tokenRarity) && tokenRarity[bm.tokenIdx] < 0.35 {
		for k, qt := range meaningful {
			if k != bm.tokenIdx && tokenRarity[k] >= 0.70 && !matchesAnyField(f, qt) {
				spec *= 0.5
				break
			}
		}
	}

	if bm.sharedDocsHost || hasDocsSubdomain(f.subdomains) {
		return docsSubdomainBonus * spec
	}
	if hostingPlatformDomains[f.regDomain] {
		return 0
	}
	if hasDocsPath(f.pathSegments) {
		return docsPathBonus * spec
	}
	if len(f.subdomains) == 0 || (len(f.subdomains) == 1 && f.subdomains[0] == "www") {
		return brandDomainBonus * spec
	}
	return 0
}

func computeQualityAdjustment(item engine.ResultItem, f *docFeatures, bm brandMatchResult, qc queryContext) float64 {
	var adj float64

	if !bm.matched && !qc.wantsTutorial && isThirdPartyTutorialSurface(f) {
		adj += tutorialSurfacePen
	}

	if !qc.wantsChangelogOrNews && isBlogOrChangelogSurface(f) {
		adj += changelogSurfacePen
		if f.datedYear >= 1995 && qc.referenceYear > 0 && f.datedYear <= qc.referenceYear-staleAgeYears {
			adj += staleDatedPen
		}
	}

	if codeHostDomains[f.regDomain] && len(f.pathSegments) >= 3 {
		section := f.pathSegments[2]
		if section == "labels" {
			adj += codeHostLabelsPen
		} else if !qc.wantsIssuesOrPR && !isTierAOnly(item) && codeHostTrackerSegments[section] {
			adj += codeHostTrackerPen
		}
	}

	if f.boilerplateSnippet {
		adj += boilerplateSnippetPen
	}

	return adj
}

func hasDocsSubdomain(subdomains []string) bool {
	for _, sub := range subdomains {
		if docsSubdomains[sub] {
			return true
		}
	}
	return false
}

func hasDocsPath(segments []string) bool {
	for i := 0; i < len(segments) && i < 2; i++ {
		if docsPathSegments[segments[i]] {
			return true
		}
	}
	return false
}

func isBlogOrChangelogSurface(f *docFeatures) bool {
	if f.tld == "blog" {
		return true
	}
	for _, sub := range f.subdomains {
		if blogSubdomains[sub] {
			return true
		}
	}
	for i := 0; i < len(f.pathSegments) && i < 3; i++ {
		if blogPathSegments[f.pathSegments[i]] {
			return true
		}
	}
	return false
}

func isThirdPartyTutorialSurface(f *docFeatures) bool {
	for _, seg := range f.pathSegments {
		if tutorialPathSegments[seg] {
			return true
		}
	}
	for _, frag := range tutorialDomainFragments {
		if strings.Contains(f.brand, frag) {
			return true
		}
	}
	return false
}

func isBoilerplateSnippet(snippet string) bool {
	lower := strings.ToLower(strings.TrimSpace(snippet))
	if lower == "" {
		return false
	}
	for _, marker := range boilerplateSnippetMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isYearToken(tok string) bool {
	if len(tok) != 4 {
		return false
	}
	y, err := strconv.Atoi(tok)
	return err == nil && y >= 1990 && y <= 2099
}

func extractItemYear(publishedAt string, pathSegments []string) int {
	if y := extractYearPrefix(strings.TrimSpace(publishedAt)); y > 0 {
		return y
	}
	for _, seg := range pathSegments {
		if y := extractYearPrefix(seg); y > 0 {
			return y
		}
	}
	return 0
}

func extractYearPrefix(s string) int {
	if len(s) < 4 {
		return 0
	}
	prefix := s[:4]
	if !isYearToken(prefix) {
		return 0
	}
	if len(s) == 4 || s[4] == '-' || s[4] == '/' || s[4] == '_' {
		y, _ := strconv.Atoi(prefix)
		return y
	}
	return 0
}

func extractStructuredEngines(structured map[string]any) []string {
	if len(structured) == 0 {
		return nil
	}
	var out []string
	switch v := structured["upstreamEngines"].(type) {
	case []string:
		out = append(out, v...)
	case []any:
		for _, elem := range v {
			if s, ok := elem.(string); ok {
				out = append(out, s)
			}
		}
	}
	if len(out) == 0 {
		if single, ok := structured["upstreamEngine"].(string); ok && strings.TrimSpace(single) != "" {
			out = append(out, single)
		}
	}
	return out
}

func canonicalUpstreamID(raw string) string {
	name := strings.ToLower(strings.TrimSpace(raw))
	switch name {
	case "duckduckgo", "duckduckgo news", "ddg":
		return "ddg"
	case "brave", "brave.news", "brave news":
		return "brave"
	case "bing", "bing news":
		return "bing"
	case "qwant", "qwant news":
		return "qwant"
	case "hackernews", "hacker news", "hn":
		return "hn"
	case "stackoverflow", "stack overflow", "stackexchange":
		return "stackexchange"
	case "wikipedia", "wikidata":
		return "wikipedia"
	default:
		return name
	}
}

func computeUpstreamConsensusBonus(item engine.ResultItem) float64 {
	rawUpstreams := extractStructuredEngines(item.Structured)
	if len(rawUpstreams) < 2 {
		return 0
	}

	directSources := make(map[string]bool, len(item.Sources))
	for _, s := range item.Sources {
		id := strings.ToLower(strings.TrimSpace(s.Engine))
		if id == "" || id == "searxng" {
			continue
		}
		directSources[canonicalUpstreamID(id)] = true
	}

	novel := make(map[string]bool, len(rawUpstreams))
	for _, up := range rawUpstreams {
		canon := canonicalUpstreamID(up)
		if canon == "" || directSources[canon] {
			continue
		}
		novel[canon] = true
	}
	// One novel upstream is already accounted for by SearXNG's own RRF contribution.
	if len(novel) <= 1 {
		return 0
	}
	extra := len(novel) - 1
	bonus := float64(extra) * upstreamConsensusStep
	if bonus > upstreamConsensusMax {
		return upstreamConsensusMax
	}
	return bonus
}

var freshnessTimeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05",
	"2006-01-02",
}

func parsePublishedTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range freshnessTimeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func computeFreshnessBonus(item engine.ResultItem, qc queryContext) float64 {
	if qc.referenceTime.IsZero() || strings.TrimSpace(item.PublishedAt) == "" {
		return 0
	}
	// Do not bias toward recent articles when the query explicitly names a historical year.
	if qc.explicitYear > 0 && qc.explicitYear < qc.referenceYear {
		return 0
	}
	pubTime, ok := parsePublishedTime(item.PublishedAt)
	if !ok {
		return 0
	}
	ageHours := qc.referenceTime.Sub(pubTime).Hours()
	if ageHours < -168 {
		return 0
	}
	ageDays := ageHours / 24.0
	if ageDays < 0 {
		ageDays = 0
	}
	if qc.wantsChangelogOrNews || qc.hasTimeRange {
		return freshnessNewsMax / (1.0 + ageDays/freshnessNewsHalfDays)
	}
	return freshnessWebMax / (1.0 + ageDays/freshnessWebHalfDays)
}
