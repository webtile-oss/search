// Package router implements zero-LLM deterministic rule-based query routing across
// Tier A primary-source vertical engines, Tier B web metasearch, and Tier C BYOK engines (M2, Q4).
package router

import (
	"regexp"
	"strings"

	"github.com/webtile-oss/search/internal/engine"
)

var (
	doiPattern        = regexp.MustCompile(`(?i)\b10\.\d{4,9}/[^\s,;]+`)
	arxivPattern      = regexp.MustCompile(`(?i)\barxiv:\d{4}\.\d{4,5}(?:v\d+)?\b`)
	devSlugPattern    = regexp.MustCompile(`^[a-z0-9]+(?:[-_][a-z0-9]+)+$`)
	versionTokPattern = regexp.MustCompile(`^v?\d+\.\d+(?:\.\d+)?$`)
)

// RouteResult describes the router selection along with short-circuit fallback and query normalization hints.
type RouteResult struct {
	Info               engine.RoutingInfo
	Selected           []engine.Engine
	WebFallback        []engine.Engine
	NormalizedQuery    string
	ShortCircuit       bool
	ShortCircuitEco    string
	WebFallbackDomains []string
}

// Route selects the ordered slice of searchable engines for q and returns RoutingInfo explaining the selection.
func Route(q engine.Query, all []engine.Engine) (engine.RoutingInfo, []engine.Engine) {
	rr := RoutePlan(q, all)
	return rr.Info, rr.Selected
}

// RoutePlan selects engines for q and includes normalized-query and web-fallback metadata for Pipeline.
func RoutePlan(q engine.Query, all []engine.Engine) RouteResult {
	excluded := make(map[string]bool, len(q.ExcludeEngines))
	for _, id := range q.ExcludeEngines {
		if norm := strings.ToLower(strings.TrimSpace(id)); norm != "" {
			excluded[norm] = true
		}
	}

	byID := make(map[string]engine.Engine, len(all))
	searchable := make([]engine.Engine, 0, len(all))
	for _, e := range all {
		if e == nil || !e.SupportsSearch() {
			continue
		}
		id := strings.ToLower(strings.TrimSpace(e.ID()))
		byID[id] = e
		if !excluded[id] {
			searchable = append(searchable, e)
		}
	}

	strippedQuery := StripEcosystemPrefixes(q.Query)

	// 1. Explicit IncludeEngines override (allows invoking opt-in engines like gdelt unless key-missing).
	if len(q.IncludeEngines) > 0 {
		var selected []engine.Engine
		seen := make(map[string]bool, len(q.IncludeEngines))
		for _, rawID := range q.IncludeEngines {
			id := strings.ToLower(strings.TrimSpace(rawID))
			if id == "" || excluded[id] || seen[id] {
				continue
			}
			e, ok := byID[id]
			if !ok {
				continue
			}
			if e.RequiresKey() && !e.KeyConfigured() {
				continue
			}
			seen[id] = true
			selected = append(selected, e)
		}
		resolved := q.Vertical
		if resolved == "" || resolved == engine.VerticalAuto {
			resolved = inferResolvedFromSelection(selected)
		}
		return RouteResult{
			Info:            buildRoutingInfo(q.Vertical, resolved, selected, "explicit includeEngines override"),
			Selected:        selected,
			NormalizedQuery: strippedQuery,
		}
	}

	// 2. Explicit non-auto vertical.
	if q.Vertical != "" && q.Vertical != engine.VerticalAuto {
		selected, webFB, shortCircuit, reason := routeExplicitVerticalPlan(q.Vertical, q.Query, searchable, byID, excluded)
		return RouteResult{
			Info:            buildRoutingInfo(q.Vertical, q.Vertical, selected, reason),
			Selected:        selected,
			WebFallback:     webFB,
			NormalizedQuery: strippedQuery,
			ShortCircuit:    shortCircuit,
		}
	}

	// 3. Auto vertical: exact identifier short-circuits first.
	if doiPattern.MatchString(q.Query) || arxivPattern.MatchString(q.Query) {
		selected := selectPaperIDEngines(q.Query, searchable, byID, excluded)
		webFB := selectWebEngines(searchable)
		reason := "exact DOI/arXiv paper identifier"
		shortCircuit := true
		if len(selected) == 0 {
			selected = webFB
			webFB = nil
			shortCircuit = false
			reason = "exact DOI/arXiv identifier fallback to web"
		}
		return RouteResult{
			Info:            buildRoutingInfo(engine.VerticalAuto, engine.VerticalPapers, selected, reason),
			Selected:        selected,
			WebFallback:     webFB,
			NormalizedQuery: strippedQuery,
			ShortCircuit:    shortCircuit,
		}
	}

	if eco, _, ok := extractExplicitEcoPrefix(q.Query); ok {
		selected := selectPackageEngineByEco(eco, byID, excluded)
		webFB := selectWebEngines(searchable)
		reason := "explicit package ecosystem prefix " + eco + ":"
		var fbDomains []string
		if eco == "pypi" {
			fbDomains = []string{"pypi.org"}
		}
		if eco == "pypi" || len(selected) == 0 {
			// PyPI supports exact lookup only; add web fallback so search queries still succeed.
			selected = appendUniqueEngines(selected, webFB...)
			webFB = nil
			if eco == "pypi" {
				reason = "explicit pypi: prefix with web search fallback"
			} else {
				reason = "package prefix fallback to web"
			}
		}
		return RouteResult{
			Info:               buildRoutingInfo(engine.VerticalAuto, engine.VerticalPackages, selected, reason),
			Selected:           selected,
			WebFallback:        webFB,
			NormalizedQuery:    strippedQuery,
			ShortCircuit:       true,
			ShortCircuitEco:    eco,
			WebFallbackDomains: fbDomains,
		}
	}

	// 4. General auto routing (Q4: ALWAYS include enabled Tier B + Tier C web engines + at most 1-2 Tier A vertical engines).
	detected := detectHeuristicVertical(q.Query)
	selected := selectWebEngines(searchable)

	if detected != engine.VerticalWeb {
		tierA := selectHeuristicTierA(detected, q.Query, searchable, byID, excluded)
		selected = appendUniqueEngines(selected, tierA...)
	}
	// Recency intent on a topic routed elsewhere (code, docs…): also ask the dated news engines.
	if detected != engine.VerticalNews && hasRecencyIntent(q.Query) {
		for _, e := range selectVerticalTierA(engine.VerticalNews, searchable, 2) {
			if !excluded[strings.ToLower(e.ID())] {
				selected = appendUniqueEngines(selected, e)
			}
		}
	}

	reason := "auto web metasearch"
	if detected != engine.VerticalWeb {
		reason = "auto web + bounded " + string(detected) + " enrichment"
	}
	return RouteResult{
		Info:            buildRoutingInfo(engine.VerticalAuto, detected, selected, reason),
		Selected:        selected,
		NormalizedQuery: strippedQuery,
	}
}

func selectPaperIDEngines(query string, searchable []engine.Engine, byID map[string]engine.Engine, excluded map[string]bool) []engine.Engine {
	if doiPattern.MatchString(query) {
		return pickOrderedEnabled([]string{"crossref", "openalex"}, searchable, byID, excluded, engine.VerticalPapers, 2)
	}
	if arxivPattern.MatchString(query) {
		return pickOrderedEnabled([]string{"arxiv", "openalex"}, searchable, byID, excluded, engine.VerticalPapers, 2)
	}
	return selectVerticalTierA(engine.VerticalPapers, searchable, 3)
}

func routeExplicitVerticalPlan(v engine.Vertical, query string, searchable []engine.Engine, byID map[string]engine.Engine, excluded map[string]bool) (selected, webFB []engine.Engine, shortCircuit bool, reason string) {
	reason = "explicit vertical " + string(v)
	switch v {
	case engine.VerticalWeb:
		return selectWebEngines(searchable), nil, false, reason
	case engine.VerticalDocs:
		selected = selectWebEngines(searchable)
		for _, e := range searchable {
			if e.Enabled() && hasVertical(e, engine.VerticalDocs) {
				selected = appendUniqueEngines(selected, e)
			}
		}
		if gh, ok := byID["github"]; ok && !excluded["github"] && gh.Enabled() {
			selected = appendUniqueEngines(selected, gh)
		}
		return selected, nil, false, reason
	case engine.VerticalNews:
		for _, e := range searchable {
			if e.Enabled() && hasVertical(e, engine.VerticalNews) {
				selected = appendUniqueEngines(selected, e)
			}
		}
		selected = appendUniqueEngines(selected, selectWebEngines(searchable)...)
		return selected, nil, false, reason
	case engine.VerticalPapers:
		if doiPattern.MatchString(query) || arxivPattern.MatchString(query) {
			selected = selectPaperIDEngines(query, searchable, byID, excluded)
			return selected, selectWebEngines(searchable), true, "explicit papers exact DOI/arXiv identifier"
		}
		for _, e := range searchable {
			if e.Enabled() && hasVertical(e, engine.VerticalPapers) {
				selected = appendUniqueEngines(selected, e)
			}
		}
		return selected, selectWebEngines(searchable), true, reason
	case engine.VerticalCode, engine.VerticalDiscussions:
		for _, e := range searchable {
			if e.Enabled() && hasVertical(e, v) {
				selected = appendUniqueEngines(selected, e)
			}
		}
		return selected, selectWebEngines(searchable), true, reason
	default:
		for _, e := range searchable {
			if e.Enabled() && hasVertical(e, v) {
				selected = appendUniqueEngines(selected, e)
			}
		}
		return selected, nil, false, reason
	}
}

func selectWebEngines(searchable []engine.Engine) []engine.Engine {
	var selected []engine.Engine
	for _, e := range searchable {
		if !e.Enabled() {
			continue
		}
		if _, fallback := e.(engine.FallbackEngine); fallback {
			// Fallback engines run only as cooldown substitutes (pipeline.findHealthySubstitute).
			continue
		}
		if e.Tier() == engine.TierB || e.Tier() == engine.TierC || hasVertical(e, engine.VerticalWeb) {
			selected = append(selected, e)
		}
	}
	return selected
}

func selectVerticalTierA(v engine.Vertical, searchable []engine.Engine, limit int) []engine.Engine {
	var selected []engine.Engine
	for _, e := range searchable {
		if !e.Enabled() || e.Tier() != engine.TierA {
			continue
		}
		if hasVertical(e, v) {
			selected = append(selected, e)
			if limit > 0 && len(selected) >= limit {
				break
			}
		}
	}
	return selected
}

func selectHeuristicTierA(v engine.Vertical, query string, searchable []engine.Engine, byID map[string]engine.Engine, excluded map[string]bool) []engine.Engine {
	const maxTierA = 2
	switch v {
	case engine.VerticalCode:
		return pickOrderedEnabled([]string{"github", "stackexchange"}, searchable, byID, excluded, engine.VerticalCode, maxTierA)
	case engine.VerticalPackages:
		lower := strings.ToLower(query)
		var pref []string
		switch {
		case strings.Contains(lower, "npm") || strings.Contains(lower, "node"):
			pref = []string{"npm", "github"}
		case strings.Contains(lower, "cargo") || strings.Contains(lower, "crate") || strings.Contains(lower, "rust"):
			pref = []string{"crates", "github"}
		case strings.Contains(lower, "go ") || strings.Contains(lower, "golang") || strings.Contains(lower, "go.dev"):
			pref = []string{"gopkg", "github"}
		default:
			pref = []string{"npm", "crates", "gopkg"}
		}
		return pickOrderedEnabled(pref, searchable, byID, excluded, engine.VerticalPackages, maxTierA)
	case engine.VerticalPapers:
		return pickOrderedEnabled([]string{"openalex", "arxiv", "crossref"}, searchable, byID, excluded, engine.VerticalPapers, maxTierA)
	case engine.VerticalDiscussions:
		return pickOrderedEnabled([]string{"hn", "stackexchange"}, searchable, byID, excluded, engine.VerticalDiscussions, maxTierA)
	case engine.VerticalReference:
		return pickOrderedEnabled([]string{"wikipedia"}, searchable, byID, excluded, engine.VerticalReference, maxTierA)
	case engine.VerticalDocs:
		return pickOrderedEnabled([]string{"github"}, searchable, byID, excluded, engine.VerticalDocs, maxTierA)
	case engine.VerticalNews:
		return selectVerticalTierA(engine.VerticalNews, searchable, maxTierA)
	default:
		return nil
	}
}

func pickOrderedEnabled(preferredIDs []string, searchable []engine.Engine, byID map[string]engine.Engine, excluded map[string]bool, v engine.Vertical, limit int) []engine.Engine {
	var out []engine.Engine
	for _, id := range preferredIDs {
		if excluded[id] {
			continue
		}
		if e, ok := byID[id]; ok && e.Enabled() {
			out = appendUniqueEngines(out, e)
			if len(out) >= limit {
				return out
			}
		}
	}
	for _, e := range selectVerticalTierA(v, searchable, limit) {
		out = appendUniqueEngines(out, e)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func selectPackageEngineByEco(eco string, byID map[string]engine.Engine, excluded map[string]bool) []engine.Engine {
	id := ecosystemEngineID(eco)
	if id == "" || excluded[id] {
		return nil
	}
	if e, ok := byID[id]; ok && e.Enabled() {
		return []engine.Engine{e}
	}
	return nil
}

func ecosystemEngineID(eco string) string {
	switch eco {
	case "npm":
		return "npm"
	case "pypi":
		return "pypi"
	case "cargo":
		return "crates"
	case "go":
		return "gopkg"
	default:
		return ""
	}
}

var goCompilerDirectives = map[string]bool{
	"embed":              true,
	"generate":           true,
	"build":              true,
	"noinline":           true,
	"linkname":           true,
	"nosplit":            true,
	"wasmexport":         true,
	"wasmimport":         true,
	"norace":             true,
	"notinheap":          true,
	"uintptrescapes":     true,
	"noescape":           true,
	"nowritebarrier":     true,
	"nowritebarrierrec":  true,
	"yeswritebarrierrec": true,
	"systemstack":        true,
	"uintptrkeepalive":   true,
	"keepalive":          true,
	"nointerface":        true,
	"registerparams":     true,
}

func isGoCompilerDirective(rest string) bool {
	lower := strings.ToLower(strings.TrimSpace(rest))
	if lower == "" {
		return false
	}
	if strings.HasPrefix(lower, "cgo_") {
		return true
	}
	return goCompilerDirectives[lower]
}

func parseEcoPrefixToken(raw string) (eco, pkg string, ok bool) {
	tok := strings.Trim(raw, "\"'`,;!?()")
	lower := strings.ToLower(tok)
	for _, prefix := range []string{"npm:", "pypi:", "cargo:", "go:"} {
		if strings.HasPrefix(lower, prefix) {
			rest := strings.TrimSpace(tok[len(prefix):])
			if rest == "" || !isValidPkgToken(rest) {
				return "", "", false
			}
			ecoName := strings.TrimSuffix(prefix, ":")
			if ecoName == "go" && isGoCompilerDirective(rest) {
				return "", "", false
			}
			return ecoName, rest, true
		}
	}
	return "", "", false
}

func extractExplicitEcoPrefix(query string) (eco, pkg string, ok bool) {
	fields := strings.Fields(query)
	if len(fields) == 0 {
		return "", "", false
	}
	return parseEcoPrefixToken(fields[0])
}

// StripEcosystemPrefixes removes a leading npm:/pypi:/cargo:/go: prefix from the leading
// query token while preserving Go compiler directives and the rest of the query.
func StripEcosystemPrefixes(query string) string {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return ""
	}
	fields := strings.Fields(trimmed)
	if _, pkg, ok := parseEcoPrefixToken(fields[0]); ok {
		fields[0] = pkg
	}
	return strings.Join(fields, " ")
}

func detectHeuristicVertical(query string) engine.Vertical {
	lower := " " + strings.ToLower(query) + " "

	if containsAny(lower, []string{
		" arxiv ", " doi ", " citation ", " citations ", " paper ", " papers ",
		" study ", " studies ", " journal ", " proceedings ", " et al ", " abstract ",
	}) {
		return engine.VerticalPapers
	}

	if containsAny(lower, []string{
		" npm install ", " pip install ", " cargo add ", " go get ",
		" crate ", " crates ", " npm ", " pypi ", " cargo ", " package ",
	}) {
		return engine.VerticalPackages
	}

	if containsAny(lower, []string{
		" documentation ", " docs ", " api reference ", " reference manual ",
		" cheat sheet ", " official guide ", " manual ",
	}) {
		return engine.VerticalDocs
	}

	if containsAny(lower, []string{
		" panic:", " traceback ", " stacktrace ", " stack trace ", " exception ",
		" segfault ", " nil pointer ", " github.com/", " github ", " repository ",
		" golang ", " typescript ", " rust ", " python ", " kubernetes ", " docker ",
		" compiler ", " regex ", " struct ", " func ",
	}) {
		return engine.VerticalCode
	}

	if containsAny(lower, []string{
		" hn ", " hacker news ", " hackernews ", " stackoverflow ", " stack overflow ",
		" stackexchange ", " discussion ", " forum ", " opinions ",
	}) {
		return engine.VerticalDiscussions
	}

	if containsAny(lower, []string{
		" wikipedia ", " wiki ", " definition of ", " what is ", " who is ", " history of ",
	}) {
		return engine.VerticalReference
	}

	if containsAny(lower, []string{
		" breaking news ", " latest news ", " news ", " announced today ",
	}) || hasRecencyIntent(query) {
		return engine.VerticalNews
	}

	return engine.VerticalWeb
}

func containsAny(haystack string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			return true
		}
	}
	return false
}

func hasVertical(e engine.Engine, v engine.Vertical) bool {
	for _, ev := range e.Verticals() {
		if ev == v {
			return true
		}
	}
	return false
}

func appendUniqueEngines(dst []engine.Engine, src ...engine.Engine) []engine.Engine {
	seen := make(map[string]bool, len(dst))
	for _, e := range dst {
		seen[strings.ToLower(e.ID())] = true
	}
	for _, e := range src {
		id := strings.ToLower(e.ID())
		if !seen[id] {
			seen[id] = true
			dst = append(dst, e)
		}
	}
	return dst
}

func inferResolvedFromSelection(selected []engine.Engine) engine.Vertical {
	if len(selected) == 0 {
		return engine.VerticalWeb
	}
	var candidate engine.Vertical
	for _, e := range selected {
		vs := e.Verticals()
		if len(vs) == 0 {
			continue
		}
		if candidate == "" {
			candidate = vs[0]
		} else if candidate != vs[0] {
			return engine.VerticalWeb
		}
	}
	if candidate == "" {
		return engine.VerticalWeb
	}
	return candidate
}

func buildRoutingInfo(req, res engine.Vertical, selected []engine.Engine, reason string) engine.RoutingInfo {
	if req == "" {
		req = engine.VerticalAuto
	}
	ids := make([]string, 0, len(selected))
	for _, e := range selected {
		ids = append(ids, e.ID())
	}
	return engine.RoutingInfo{
		RequestedVertical: req,
		ResolvedVertical:  res,
		SelectedEngines:   ids,
		Reason:            reason,
	}
}

var docsStopWords = map[string]bool{
	"docs": true, "doc": true, "documentation": true, "api": true,
	"reference": true, "guide": true, "manual": true, "tutorial": true,
	"spec": true, "specification": true, "official": true, "latest": true,
	"how": true, "to": true, "use": true, "with": true, "in": true,
	"for": true, "the": true, "and": true, "or": true, "of": true,
	"a": true, "an": true, "on": true, "cheat": true, "sheet": true,
	"library": true, "package": true, "module": true, "crate": true,
	"sdk": true, "framework": true, "getting": true, "started": true,
}

var docsEcoKeywords = map[string]string{
	"npm":        "npm",
	"node":       "npm",
	"nodejs":     "npm",
	"javascript": "npm",
	"typescript": "npm",
	"pypi":       "pypi",
	"pip":        "pypi",
	"python":     "pypi",
	"cargo":      "cargo",
	"crate":      "cargo",
	"crates":     "cargo",
	"rust":       "cargo",
	"go":         "go",
	"golang":     "go",
}

// ExtractDocsPackageHint extracts an ecosystem and candidate package/library token from a docs query
// so pipeline can resolve the authoritative documentation domain via package registries (M2).
func ExtractDocsPackageHint(query string) (ecosystem, pkg string, ok bool) {
	if eco, p, found := extractExplicitEcoPrefix(query); found {
		return eco, p, true
	}

	var detectedEco string
	var candidates []string
	for _, raw := range strings.Fields(query) {
		tok := strings.Trim(raw, "\"'`,;!?()[]{}")
		if tok == "" {
			continue
		}
		lower := strings.ToLower(tok)
		if eco, isEco := docsEcoKeywords[lower]; isEco {
			if detectedEco == "" {
				detectedEco = eco
			}
			continue
		}
		if docsStopWords[lower] {
			continue
		}
		if len(tok) >= 2 && isValidPkgToken(tok) {
			candidates = append(candidates, tok)
		}
	}

	if len(candidates) == 0 {
		return "", "", false
	}
	return detectedEco, candidates[0], true
}

func isValidPkgToken(tok string) bool {
	for _, r := range tok {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '.' || r == '/' || r == '@':
		default:
			return false
		}
	}
	return true
}

// SelectTierARescue selects enabled, non-excluded, not-yet-selected Tier A engines
// to rescue degraded Tier B web searches (hn, wikipedia, plus github for dev/tool queries).
func SelectTierARescue(q engine.Query, all []engine.Engine, alreadySelected []string) []engine.Engine {
	excluded := make(map[string]bool, len(q.ExcludeEngines))
	for _, raw := range q.ExcludeEngines {
		if id := strings.ToLower(strings.TrimSpace(raw)); id != "" {
			excluded[id] = true
		}
	}
	seen := make(map[string]bool, len(alreadySelected))
	for _, raw := range alreadySelected {
		if id := strings.ToLower(strings.TrimSpace(raw)); id != "" {
			seen[id] = true
		}
	}

	byID := make(map[string]engine.Engine, len(all))
	for _, e := range all {
		if e == nil || !e.SupportsSearch() || !e.Enabled() || e.Tier() != engine.TierA {
			continue
		}
		byID[strings.ToLower(strings.TrimSpace(e.ID()))] = e
	}

	preferred := []string{"hn", "wikipedia"}
	if IsCodeDevToolQuery(q.Query) {
		preferred = append(preferred, "github")
	}

	var rescue []engine.Engine
	for _, id := range preferred {
		if excluded[id] || seen[id] {
			continue
		}
		if e, ok := byID[id]; ok {
			seen[id] = true
			rescue = append(rescue, e)
		}
	}
	return rescue
}

// IsCodeDevToolQuery reports whether query looks like a code, developer, CI/CD,
// release, or technical tool query that benefits from GitHub during Tier A rescue.
func IsCodeDevToolQuery(query string) bool {
	v := detectHeuristicVertical(query)
	if v == engine.VerticalCode || v == engine.VerticalPackages || v == engine.VerticalDocs {
		return true
	}

	lower := " " + strings.ToLower(strings.TrimSpace(query)) + " "
	if containsAny(lower, []string{
		" ci/cd ", " cicd ", " ci cd ", " ci ", " cd ",
		" runner ", " runners ", " actions ", " workflow ", " workflows ",
		" cli ", " sdk ", " api ", " ide ", " mcp ", " adapter ",
		" plugin ", " plugins ", " linter ", " bundler ", " runtime ",
		" daemon ", " proxy ", " webhook ", " devops ", " terraform ",
		" ansible ", " helm ", " nix ", " wasm ", " webassembly ",
		" grpc ", " graphql ", " oauth ", " jwt ", " postgres ",
		" sqlite ", " redis ", " valkey ", " searxng ", " linux ",
		" macos ", " homebrew ", " brew ", " release notes ", " changelog ",
		" hackathon ", " hackathons ", " devpost ", " open source ", " oss ",
		" git ", " ssh ", " tls ", " http ", " json ", " yaml ", " toml ", " sql ",
		" go ", " c++ ", " c# ", " java ", " zig ", " swift ", " kotlin ",
		" ruby ", " php ", " elixir ", " bash ", " shell ", " dockerfile ",
		" makefile ", " cmake ", " pnpm ", " yarn ", " bun ", " deno ",
		" ruff ", " pytest ", " vitest ", " vite ", " react ", " nextjs ",
		" next.js ", " svelte ", " tailwind ",
	}) {
		return true
	}

	for _, raw := range strings.Fields(strings.ToLower(query)) {
		tok := strings.Trim(raw, "\"'`,;!?()[]{}")
		if tok == "" {
			continue
		}
		if versionTokPattern.MatchString(tok) {
			return true
		}
		if devSlugPattern.MatchString(tok) && hasASCIILetter(tok) {
			return true
		}
		if isOwnerRepoSlug(tok) {
			return true
		}
	}
	return false
}

func hasASCIILetter(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'a' && s[i] <= 'z' {
			return true
		}
	}
	return false
}

func isOwnerRepoSlug(tok string) bool {
	if strings.Contains(tok, "://") || strings.Count(tok, "/") != 1 {
		return false
	}
	left, right, ok := strings.Cut(tok, "/")
	if !ok || left == "" || right == "" {
		return false
	}
	return hasASCIILetter(left) && hasASCIILetter(right) && isValidPkgToken(left) && isValidPkgToken(right)
}

// recencyPhrases mark time-sensitive questions. Auto routing adds the dated news engines
// (hn by date, wikinews) for them while keeping every web engine.
var recencyPhrases = []string{
	" latest ", " recent ", " recently ", " this week ", " this month ", " today ", " yesterday ",
	" outage ", " outages ", " just released ", " newly released ", " announced ",
}

func hasRecencyIntent(query string) bool {
	return containsAny(" "+strings.ToLower(strings.TrimSpace(query))+" ", recencyPhrases)
}
